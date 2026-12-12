package readers

import (
	"context"
	"net/url"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// Contracts reads OpenAPI, AsyncAPI and protobuf contracts.
//
// A contract inside a service's own folder says what that service provides:
// it adds aliases (server hosts, proto service names) and, for AsyncAPI, the
// topics it publishes and consumes. A contract kept under a clients/, vendor/
// or third_party/ folder, or one whose x-service names another service, is a
// copy of someone else's contract and so declares a dependency on them.
type Contracts struct{}

func (Contracts) Name() string { return "contracts" }

var clientDir = regexp.MustCompile(`(^|/)(clients?|vendor|third[-_]party|external|deps|upstream)(/|$)`)

func (c Contracts) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		switch {
		case hasExt(f.Abs, ".proto"):
			data, err := sc.Read(f)
			if err == nil {
				readProto(sc, f, data, b)
			}
		case hasExt(f.Abs, ".yaml", ".yml", ".json"):
			data, err := sc.Read(f)
			if err != nil {
				continue
			}
			head := strings.ToLower(string(data[:min(len(data), 4096)]))
			if !strings.Contains(head, "openapi") && !strings.Contains(head, "swagger") && !strings.Contains(head, "asyncapi") {
				continue
			}
			for _, doc := range decodeAll(data) {
				switch {
				case str(mapGet(doc, "asyncapi")) != "":
					readAsyncAPI(sc, f, doc, b)
				case str(mapGet(doc, "openapi")) != "" || str(mapGet(doc, "swagger")) != "":
					readOpenAPI(sc, f, doc, b)
				}
			}
		}
	}
	return b, nil
}

// contractRole decides whose contract this is. It returns the provider name
// and the consumer name (empty when the file is the provider's own).
func contractRole(sc *scope.Scope, f scope.File, doc *yaml.Node) (provider, consumer string) {
	owner := ownerName(sc, f)
	named := str(path(doc, "info", "x-service-name"))
	if named == "" {
		named = str(mapGet(doc, "x-service"))
	}
	isCopy := clientDir.MatchString(f.Rel)
	switch {
	case named != "" && owner != "" && resolve.Normalize(named) != resolve.Normalize(owner):
		return named, owner
	case isCopy && owner != "":
		if named == "" {
			named = str(path(doc, "info", "title"))
		}
		return named, owner
	case named != "":
		return named, ""
	default:
		return owner, ""
	}
}

func readOpenAPI(sc *scope.Scope, f scope.File, doc *yaml.Node, b *model.Batch) {
	provider, consumer := contractRole(sc, f, doc)
	if provider == "" {
		b.Warnings = append(b.Warnings, "openapi "+relSource(f)+": no owning service and no x-service-name")
		return
	}
	title := str(path(doc, "info", "title"))
	var hosts []string
	var line int
	for _, s := range seq(mapGet(doc, "servers")) {
		if u, err := url.Parse(str(mapGet(s, "url"))); err == nil && !resolve.IsLocalHost(u.Hostname()) && u.Hostname() != "" && !strings.ContainsAny(u.Hostname(), "{}") {
			hosts = append(hosts, strings.ToLower(u.Hostname()))
			line = s.Line
		}
	}
	if h := str(mapGet(doc, "host")); h != "" && !resolve.IsLocalHost(h) { // swagger 2
		hosts = append(hosts, strings.ToLower(strings.Split(h, ":")[0]))
	}
	origin := "contracts:openapi:" + relSource(f)
	fact := model.ServiceFact{Name: provider, Kind: model.KindService, Origin: origin}
	for _, h := range hosts {
		fact.Aliases = append(fact.Aliases, model.Alias{Alias: h, Service: provider, Origin: origin, Strength: model.StrengthStrong})
	}
	if title != "" {
		fact.Aliases = append(fact.Aliases, model.Alias{Alias: title, Service: provider, Origin: origin, Strength: model.StrengthFuzzy})
	}
	b.Services = append(b.Services, fact)
	if consumer != "" {
		target := provider
		b.Evidence = append(b.Evidence, model.Evidence{
			From: consumer, To: target, ToKind: model.KindService, EdgeKind: model.EdgeHTTP, Kind: model.Declared,
			Reader: "contracts:openapi", Source: relSource(f), Line: line, Commit: f.Root.Commit, Confidence: confContract,
			Detail: "client copy of the OpenAPI contract of " + provider,
		})
	}
}

func readAsyncAPI(sc *scope.Scope, f scope.File, doc *yaml.Node, b *model.Batch) {
	provider, consumer := contractRole(sc, f, doc)
	// Flows are always the named application's, also in a copied file.
	app, _ := provider, consumer
	if app == "" {
		b.Warnings = append(b.Warnings, "asyncapi "+relSource(f)+": no owning service and no x-service-name")
		return
	}
	version := str(mapGet(doc, "asyncapi"))
	add := func(topic, edge string, line int, detail string) {
		if topic == "" {
			return
		}
		b.Evidence = append(b.Evidence, model.Evidence{
			From: app, To: topic, ToKind: model.KindTopic, EdgeKind: edge, Kind: model.Declared,
			Reader: "contracts:asyncapi", Source: relSource(f), Line: line, Commit: f.Root.Commit, Confidence: confContract, Detail: detail,
		})
	}
	if strings.HasPrefix(version, "2") {
		// AsyncAPI 2.x describes operations from the client's side:
		// "publish" = messages the application receives, "subscribe" = messages it sends.
		for _, kv := range mapPairs(mapGet(doc, "channels")) {
			name := kv[0].Value
			if mapGet(kv[1], "subscribe") != nil {
				add(name, model.EdgePublish, kv[0].Line, "asyncapi 2 subscribe operation: application sends")
			}
			if mapGet(kv[1], "publish") != nil {
				add(name, model.EdgeConsume, kv[0].Line, "asyncapi 2 publish operation: application receives")
			}
		}
	} else {
		addresses := map[string]string{}
		for _, kv := range mapPairs(mapGet(doc, "channels")) {
			addr := str(mapGet(kv[1], "address"))
			if addr == "" {
				addr = kv[0].Value
			}
			addresses[kv[0].Value] = addr
		}
		for _, kv := range mapPairs(mapGet(doc, "operations")) {
			ref := str(path(kv[1], "channel", "$ref"))
			ch := ref[strings.LastIndex(ref, "/")+1:]
			topic := addresses[ch]
			if topic == "" {
				topic = ch
			}
			switch str(mapGet(kv[1], "action")) {
			case "send":
				add(topic, model.EdgePublish, kv[0].Line, "asyncapi 3 send operation "+kv[0].Value)
			case "receive":
				add(topic, model.EdgeConsume, kv[0].Line, "asyncapi 3 receive operation "+kv[0].Value)
			}
		}
	}
	b.Services = append(b.Services, model.ServiceFact{Name: app, Kind: model.KindService, Origin: "contracts:asyncapi:" + relSource(f)})
}

var (
	protoPkg = regexp.MustCompile(`^\s*package\s+([\w.]+)\s*;`)
	protoSvc = regexp.MustCompile(`^\s*service\s+(\w+)\s*\{?`)
)

// readProto takes the package and service names from a .proto file. This is a
// contract read, not a code parse: only those two declarations matter.
func readProto(sc *scope.Scope, f scope.File, data []byte, b *model.Batch) {
	owner := ownerName(sc, f)
	if owner == "" {
		return
	}
	pkg := ""
	type svc struct {
		name string
		line int
	}
	var svcs []svc
	for i, l := range scope.Lines(data) {
		if m := protoPkg.FindStringSubmatch(l); m != nil {
			pkg = m[1]
		}
		if m := protoSvc.FindStringSubmatch(l); m != nil {
			svcs = append(svcs, svc{m[1], i + 1})
		}
	}
	if strings.HasPrefix(pkg, "grpc.") || strings.HasPrefix(pkg, "google.") {
		return // standard health/reflection protos say nothing about who provides what
	}
	isCopy := clientDir.MatchString(f.Rel)
	for _, s := range svcs {
		fq := s.name
		if pkg != "" {
			fq = pkg + "." + s.name
		}
		if isCopy {
			// The provider is whoever declares the same proto service in its own folder.
			b.Evidence = append(b.Evidence, model.Evidence{
				From: owner, To: "grpc:" + fq, ToKind: model.KindService, EdgeKind: model.EdgeGRPC, Kind: model.Declared,
				Reader: "contracts:proto", Source: relSource(f), Line: s.line, Commit: f.Root.Commit, Confidence: confContract,
				Detail: "client copy of gRPC service " + fq,
			})
			continue
		}
		// Shared protos are often copied into every service (one demo.proto
		// declaring ten services). A service whose name matches a known service
		// belongs to it; otherwise only a single-service file names its owner.
		target := ""
		if m := serviceByCompactNameIn(sc, f.Root, s.name); m != nil {
			target = m.Name
		} else if m := serviceByCompactName(sc, s.name); m != nil {
			target = m.Name
		} else if len(svcs) == 1 {
			target = owner
		}
		if target == "" {
			continue
		}
		origin := "contracts:proto:" + relSource(f)
		b.Aliases = append(b.Aliases,
			model.Alias{Alias: "grpc:" + fq, Service: target, Origin: origin, Strength: model.StrengthStrong},
			model.Alias{Alias: fq, Service: target, Origin: origin, Strength: model.StrengthStrong},
		)
	}
}

// serviceByCompactName finds the one scope service whose compact name matches.
func serviceByCompactName(sc *scope.Scope, name string) *scope.Service {
	return serviceByCompactNameIn(sc, nil, name)
}

// serviceByCompactNameIn is serviceByCompactName limited to one repo (all
// repos when root is nil).
func serviceByCompactNameIn(sc *scope.Scope, root *scope.Root, name string) *scope.Service {
	key := resolve.CompactKey(name)
	var found *scope.Service
	for _, svc := range sc.Services {
		if root != nil && svc.Root != root {
			continue
		}
		names := append([]string{svc.Name}, svc.Aliases...)
		for _, n := range names {
			if resolve.CompactKey(n) == key {
				if found != nil && found != svc {
					return nil // ambiguous
				}
				found = svc
			}
		}
	}
	return found
}
