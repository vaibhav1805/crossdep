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
		b.Services = append(b.Services, model.ServiceFact{Name: chart, Kind: model.KindService, Origin: "helm:" + relSource(f)})
		for _, doc := range decodeAll(data) {
			leaves(doc, "", func(key string, v *yaml.Node) {
				if strings.Contains(strings.ToLower(key), "secret") {
					return
				}
				for _, t := range resolve.AnalyzeValue(key, v.Value) {
					b.Evidence = append(b.Evidence, model.Evidence{From: chart, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind,
						Kind: model.Declared, Reader: "helm", Source: relSource(f), Line: v.Line, Commit: f.Root.Commit,
						Confidence: confManifest, Detail: t.Detail})
				}
			})
		}
	}
	return b, nil
}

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
func imageKind(img string) string {
	base := strings.ToLower(img)
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	base = strings.Split(base, ":")[0]
	switch base {
	case "postgres", "postgis", "mysql", "mariadb", "mongo", "mongodb", "cassandra", "cockroach", "mssql-server", "clickhouse-server", "elasticsearch", "opensearch":
		return model.KindDatabase
	case "redis", "valkey", "memcached", "keydb":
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
