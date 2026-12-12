package readers

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// --- Helm values -----------------------------------------------------------

// Helm reads values*.yaml next to a Chart.yaml. The chart name is the service.
type Helm struct{}

func (Helm) Name() string { return "helm" }

var valuesFile = regexp.MustCompile(`^values([-.].*)?\.ya?ml$`)

func (Helm) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	charts := map[string]string{} // dir -> chart name
	for _, f := range sc.Files {
		if filepath.Base(f.Abs) != "Chart.yaml" {
			continue
		}
		data, err := sc.Read(f)
		if err != nil {
			continue
		}
		var c struct {
			Name string `yaml:"name"`
		}
		if yaml.Unmarshal(data, &c) == nil && c.Name != "" {
			charts[filepath.Dir(f.Abs)] = c.Name
		}
	}
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		chart, ok := charts[filepath.Dir(f.Abs)]
		if !ok || !valuesFile.MatchString(filepath.Base(f.Abs)) {
			continue
		}
		data, err := sc.Read(f)
		if err != nil {
			continue
		}
		docs := decodeAll(data)
		// An umbrella chart keeps one values block per service (cartService:,
		// frontend:). Then each block belongs to that service, not to the chart.
		blocks := map[string]string{}
		for _, doc := range docs {
			for _, kv := range mapPairs(doc) {
				if svc := umbrellaOwner(sc, kv[0].Value); svc != "" {
					blocks[kv[0].Value] = svc
				}
			}
		}
		umbrella := len(blocks) >= 2
		if !umbrella {
			b.Services = append(b.Services, model.ServiceFact{Name: chart, Kind: model.KindService, Origin: "helm:" + relSource(f)})
		}
		for _, doc := range docs {
			leaves(doc, "", func(key string, v *yaml.Node) {
				if strings.Contains(strings.ToLower(key), "secret") {
					return
				}
				from := chart
				if umbrella {
					top := key
					if i := strings.IndexByte(key, '.'); i >= 0 {
						top = key[:i]
					}
					if from = blocks[top]; from == "" {
						return // shared settings of an umbrella chart belong to no one service
					}
				}
				for _, t := range resolve.AnalyzeValue(key, v.Value) {
					b.Evidence = append(b.Evidence, model.Evidence{From: from, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind,
						Kind: model.Declared, Reader: "helm", Source: relSource(f), Line: v.Line, Commit: f.Root.Commit,
						Confidence: confManifest, Detail: t.Detail})
				}
			})
		}
	}
	return b, nil
}

// umbrellaOwner maps a top-level values key to a scope service: exact compact
// match first (cartService -> cartservice), then a service whose compact name
// prefixes the key (cartDatabase -> cartservice).
func umbrellaOwner(sc *scope.Scope, key string) string {
	if svc := serviceByCompactName(sc, key); svc != nil {
		return svc.Name
	}
	k := strings.ToLower(nonAlnumKey.ReplaceAllString(key, ""))
	best, bestLen, tie := "", 0, false
	for _, svc := range sc.Services {
		c := resolve.CompactKey(svc.Name)
		if len(c) >= 3 && strings.HasPrefix(k, c) {
			switch {
			case len(c) > bestLen:
				best, bestLen, tie = svc.Name, len(c), false
			case len(c) == bestLen && svc.Name != best:
				tie = true
			}
		}
	}
	if tie {
		return ""
	}
	return best
}

var nonAlnumKey = regexp.MustCompile(`[^A-Za-z0-9]+`)

// --- docker compose --------------------------------------------------------

// Compose reads docker-compose files: services, depends_on, links and
// environment. env_file entries are never opened.
type Compose struct{}

func (Compose) Name() string { return "compose" }

var composeFile = regexp.MustCompile(`^(docker-)?compose([-.].*)?\.ya?ml$`)

func (Compose) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		if !composeFile.MatchString(filepath.Base(f.Abs)) {
			continue
		}
		data, err := sc.Read(f)
		if err != nil {
			continue
		}
		for _, doc := range decodeAll(data) {
			readCompose(sc, f, doc, b)
		}
	}
	return b, nil
}

func readCompose(sc *scope.Scope, f scope.File, doc *yaml.Node, b *model.Batch) {
	origin := "compose:" + relSource(f)
	ev := func(from, to, toKind, edge string, line int, conf float64, detail string) {
		b.Evidence = append(b.Evidence, model.Evidence{From: from, To: to, ToKind: toKind, EdgeKind: edge, Kind: model.Declared,
			Reader: "compose", Source: relSource(f), Line: line, Commit: f.Root.Commit, Confidence: conf, Detail: detail})
	}
	for _, kv := range mapPairs(mapGet(doc, "services")) {
		name, svc := kv[0].Value, kv[1]
		fact := model.ServiceFact{Name: name, Kind: model.KindService, Origin: origin}
		// build context ties the compose name to a source directory.
		ctxPath := str(mapGet(svc, "build"))
		if ctxPath == "" {
			ctxPath = str(path(svc, "build", "context"))
		}
		if ctxPath != "" && !strings.Contains(ctxPath, "://") {
			dir := filepath.Clean(filepath.Join(filepath.Dir(f.Abs), ctxPath))
			if s := sc.ServiceByDir(dir); s != nil && resolve.Normalize(s.Name) != resolve.Normalize(name) {
				fact = model.ServiceFact{Name: s.Name, Kind: model.KindService, Origin: origin,
					Aliases: []model.Alias{{Alias: name, Service: s.Name, Origin: origin, Strength: model.StrengthStrong}}}
			}
		}
		if hn := str(mapGet(svc, "hostname")); hn != "" {
			fact.Aliases = append(fact.Aliases, model.Alias{Alias: hn, Service: fact.Name, Origin: origin, Strength: model.StrengthStrong})
		}
		if img := str(mapGet(svc, "image")); img != "" {
			if k := imageKind(img); k != "" {
				fact.Kind = k
			}
		}
		if fact.Kind == model.KindService && sc.ServiceByDir(filepath.Join(filepath.Dir(f.Abs), str(mapGet(svc, "build")))) == nil {
			if k := nameKind(name); k != "" && mapGet(svc, "build") == nil {
				fact.Kind = k // valkey-cart with image ${VALKEY_IMAGE}
			}
		}
		b.Services = append(b.Services, fact)
		from := fact.Name
		deps := mapGet(svc, "depends_on")
		for _, d := range seq(deps) {
			ev(from, d.Value, model.KindService, model.EdgeDepends, d.Line, confCompose, "compose depends_on")
		}
		for _, d := range mapPairs(deps) {
			ev(from, d[0].Value, model.KindService, model.EdgeDepends, d[0].Line, confCompose, "compose depends_on")
		}
		for _, l := range seq(mapGet(svc, "links")) {
			ev(from, strings.Split(l.Value, ":")[0], model.KindService, model.EdgeDepends, l.Line, confCompose, "compose link")
		}
		env := mapGet(svc, "environment")
		for _, e := range seq(env) {
			if k, v, ok := strings.Cut(e.Value, "="); ok {
				for _, t := range resolve.AnalyzeValue(k, v) {
					ev(from, t.Name, t.ToKind, t.EdgeKind, e.Line, confCompose, t.Detail)
				}
			}
		}
		for _, kv := range mapPairs(env) {
			for _, t := range resolve.AnalyzeValue(kv[0].Value, kv[1].Value) {
				ev(from, t.Name, t.ToKind, t.EdgeKind, kv[1].Line, confCompose, t.Detail)
			}
		}
	}
}

// imageKind recognises common infrastructure images so a compose "db" is a database.
// nameKind guesses a kind from a compose service name such as valkey-cart or
// orders-postgres, for images given only as ${VARIABLES}.
func nameKind(name string) string {
	for _, part := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r == '-' || r == '_' || r == '.' }) {
		if k := imageKind(part); k != "" {
			return k
		}
	}
	return ""
}

func imageKind(img string) string {
	base := strings.ToLower(img)
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	base = strings.Split(base, ":")[0]
	switch base {
	case "postgres", "postgresql", "postgis", "mysql", "mariadb", "mongo", "mongodb", "cassandra", "cockroach", "mssql-server", "clickhouse-server", "elasticsearch", "opensearch":
		return model.KindDatabase
	case "redis", "valkey", "memcached", "keydb", "dragonfly":
		return model.KindCache
	case "kafka", "cp-kafka", "redpanda", "rabbitmq", "nats", "pulsar", "activemq", "localstack":
		return model.KindBroker
	}
	return ""
}

// --- app config and env templates ----------------------------------------

// Config reads committed configuration: env templates (.env.example and
// friends), application.yml/properties, config*.yaml/json and appsettings.json.
// Real .env files are never opened; values under secret-looking keys are dropped.
type Config struct{}

func (Config) Name() string { return "config" }

var appConfig = regexp.MustCompile(`(?i)^(application|bootstrap|config|settings|appsettings)([-.][\w-]+)?\.(ya?ml|json|properties)$`)

func (Config) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		base := filepath.Base(f.Abs)
		isEnv := !scope.IsSecretFile(base) && (strings.Contains(strings.ToLower(base), ".env") || strings.HasSuffix(strings.ToLower(base), ".env.example"))
		if !isEnv && !appConfig.MatchString(base) {
			continue
		}
		owner := ownerName(sc, f)
		if owner == "" {
			continue
		}
		data, err := sc.Read(f)
		if err != nil {
			continue
		}
		conf := confAppConfig
		reader := "config"
		if isEnv {
			conf, reader = confEnvExample, "config:env-template"
		}
		emit := func(key, val string, line int) {
			for _, t := range resolve.AnalyzeValue(key, val) {
				b.Evidence = append(b.Evidence, model.Evidence{From: owner, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind,
					Kind: model.Declared, Reader: reader, Source: relSource(f), Line: line, Commit: f.Root.Commit, Confidence: conf, Detail: t.Detail})
			}
		}
		if isEnv || strings.HasSuffix(strings.ToLower(base), ".properties") {
			for i, l := range scope.Lines(data) {
				l = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "export "))
				if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "!") {
					continue
				}
				if k, v, ok := strings.Cut(l, "="); ok {
					emit(strings.TrimSpace(k), strings.TrimSpace(v), i+1)
				} else if k, v, ok := strings.Cut(l, ":"); ok && !isEnv {
					emit(strings.TrimSpace(k), strings.TrimSpace(v), i+1)
				}
			}
			continue
		}
		for _, doc := range decodeAll(data) {
			leaves(doc, "", func(key string, v *yaml.Node) { emit(key, v.Value, v.Line) })
		}
	}
	return b, nil
}
