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
		if !ok || !valuesFile.MatchString(filepath.Base(f.Abs)) || isTestConfig(f.Rel) {
			continue // a chart under testdata/ is a fixture, not this system's deployment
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
				if svc := umbrellaOwner(sc, f.Root, kv[0].Value); svc != "" {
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
// Only services of the chart's own repo count.
func umbrellaOwner(sc *scope.Scope, root *scope.Root, key string) string {
	if svc := serviceByCompactNameIn(sc, root, key); svc != nil {
		return svc.Name
	}
	k := strings.ToLower(nonAlnumKey.ReplaceAllString(key, ""))
	best, bestLen, tie := "", 0, false
	for _, svc := range sc.Services {
		if svc.Root != root {
			continue
		}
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

// testCompose matches compose files that start the stack for a test run
// (docker-compose.test.yml, compose.e2e.yaml): their depends_on lists what a
// test needs, not what the services call.
var testCompose = regexp.MustCompile(`(?i)(^|[._-])(test|tests|e2e|ci|integration)([._-]|$)`)

func (Compose) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	// First pass: every compose service of each repo and its kind, so an
	// env key or depends_on in one compose file can name a service another
	// file defines (compose.yaml and compose.observability.yaml).
	project := map[*scope.Root]map[string]string{}
	type doc struct {
		f scope.File
		n *yaml.Node
	}
	var docs []doc
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		if base := filepath.Base(f.Abs); !composeFile.MatchString(base) || testCompose.MatchString(strings.TrimSuffix(strings.TrimSuffix(base, ".yml"), ".yaml")) || isTestConfig(f.Rel) {
			continue
		}
		data, err := sc.Read(f)
		if err != nil {
			continue
		}
		for _, d := range decodeAll(data) {
			docs = append(docs, doc{f, d})
			if project[f.Root] == nil {
				project[f.Root] = map[string]string{}
			}
			for _, kv := range mapPairs(mapGet(d, "services")) {
				kind := imageKind(str(mapGet(kv[1], "image")))
				if kind == "" {
					kind = imageKind(kv[0].Value) // a built image named mysql is still MySQL
				}
				if kind == "" && mapGet(kv[1], "build") == nil {
					kind = nameKind(kv[0].Value)
				}
				if kind == "" {
					kind = model.KindService
				}
				project[f.Root][kv[0].Value] = kind
			}
		}
	}
	for _, d := range docs {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		readCompose(sc, d.f, d.n, b, project[d.f.Root])
	}
	return b, nil
}

func readCompose(sc *scope.Scope, f scope.File, doc *yaml.Node, b *model.Batch, project map[string]string) {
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
		if ctxPath == "" && fact.Name == name {
			if s := folderServiceFor(sc, f.Root, name, str(mapGet(svc, "image"))); s != nil {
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
		var depNodes []*yaml.Node
		for _, d := range seq(deps) {
			depNodes = append(depNodes, d)
		}
		for _, d := range mapPairs(deps) {
			depNodes = append(depNodes, d[0])
		}
		var depNames []string
		for _, d := range depNodes {
			depNames = append(depNames, d.Value)
		}
		keys := envKeys(mapGet(svc, "environment"))
		for _, d := range depNodes {
			// depends_on orders startup; it is a call only when the
			// service is also handed the target's address (CART_ADDR for
			// cart) or the target is a database, cache or broker, which a
			// service waits for only to use it. Values that name the
			// target give their own evidence.
			if k := keyNaming(keys, d.Value, depNames); k != "" {
				ev(from, d.Value, model.KindService, model.EdgeDepends, d.Line, confCompose, "compose depends_on, and env "+k+" names it")
				continue
			}
			if k := project[d.Value]; k != "" && k != model.KindService {
				ev(from, d.Value, k, model.EdgeDepends, d.Line, confCompose, "compose depends_on a "+k)
				continue
			}
			ev(from, d.Value, model.KindService, model.EdgeStartOrder, d.Line, confStartOrder, "compose depends_on (start order only)")
		}
		// An address key passed through from outside the repo (GRAFANA_HOST
		// with its value in .env, which is never read) still names the
		// service it points at when its prefix is a compose service name.
		envNode := mapGet(svc, "environment")
		passThrough := func(k, v string, line int) {
			if v != "" && !interpOnly.MatchString(strings.TrimSpace(v)) {
				return // a literal value is analysed below
			}
			if t := keyTarget(k, project, name); t != "" {
				ev(from, t, project[t], model.EdgeNetwork, line, confEnvName, "env "+k+" names "+t+" (value set outside the repo)")
			}
		}
		for _, e := range seq(envNode) {
			k, v, _ := strings.Cut(e.Value, "=")
			passThrough(k, v, e.Line)
		}
		for _, kv := range mapPairs(envNode) {
			passThrough(kv[0].Value, kv[1].Value, kv[1].Line)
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

// confStartOrder is the confidence of a depends_on link nothing else backs.
const confStartOrder = 0.4

// confEnvName is the confidence of an address key whose value is set
// outside the repo but whose name is a compose service (GRAFANA_HOST).
const confEnvName = 0.55

var interpOnly = regexp.MustCompile(`^\$\{[^}]*\}$|^\$[A-Za-z_][A-Za-z0-9_]*$`)

// keyTarget returns the compose service an address key names by its prefix
// (GRAFANA_HOST -> grafana, IMAGE_PROVIDER_PORT -> image-provider), or "".
// The service's own name and generic prefixes do not count.
func keyTarget(key string, project map[string]string, self string) string {
	m := addrKeySuffix.FindStringIndex(key)
	if m == nil {
		return ""
	}
	p := resolve.Normalize(key[:m[0]])
	if p == "" || p == resolve.Normalize(self) {
		return ""
	}
	hit := ""
	for n := range project {
		if resolve.Normalize(n) == p {
			if hit != "" {
				return ""
			}
			hit = n
		}
	}
	return hit
}

var addrKeySuffix = regexp.MustCompile(`(?i)[_.-]+(addr|address|host|hostname|url|uri|endpoint|service|svc|server|servers|port|dsn|conn|connection|connection_string)$`)

// envKeys lists the variable names of a compose environment block.
func envKeys(env *yaml.Node) []string {
	var keys []string
	for _, e := range seq(env) {
		k, _, _ := strings.Cut(e.Value, "=")
		keys = append(keys, k)
	}
	for _, kv := range mapPairs(env) {
		keys = append(keys, kv[0].Value)
	}
	return keys
}

// keyNaming returns the env key that names target as an address
// (SHIPPING_ADDR for shipping, VALKEY_ADDR for valkey-cart when no other
// depends_on target is valkey), or "".
func keyNaming(keys []string, target string, all []string) string {
	t := resolve.Normalize(target)
	words := strings.FieldsFunc(strings.ToLower(target), func(r rune) bool { return r == '-' || r == '_' || r == '.' })
	exact := map[string]bool{}
	for _, a := range all {
		exact[resolve.Normalize(a)] = true
	}
	var partial string
	for _, k := range keys {
		m := addrKeySuffix.FindStringIndex(k)
		if m == nil {
			continue
		}
		p := resolve.Normalize(k[:m[0]])
		if p == "" {
			continue
		}
		if p == t {
			return k
		}
		if exact[p] {
			continue // the key names another target
		}
		for _, w := range words {
			if resolve.Normalize(w) == p && partial == "" {
				partial = k
			}
		}
	}
	return partial
}

// folderServiceFor ties a compose service with no build context to a source
// folder service: the image's repository name is the folder's name
// (springcommunity/spring-petclinic-api-gateway), or exactly one folder name
// ends in "-<compose name>" (spring-petclinic-api-gateway for api-gateway).
func folderServiceFor(sc *scope.Scope, root *scope.Root, name, image string) *scope.Service {
	if image != "" {
		base := image
		if i := strings.LastIndexByte(base, '/'); i >= 0 {
			base = base[i+1:]
		}
		if i := strings.IndexAny(base, ":@"); i >= 0 {
			base = base[:i]
		}
		for _, s := range sc.Services {
			if s.Root != root {
				continue // another repo's folder of the same name is another service
			}
			if resolve.Normalize(s.Name) == resolve.Normalize(base) && resolve.Normalize(s.Name) != resolve.Normalize(name) {
				return s
			}
		}
	}
	var hit *scope.Service
	suffix := "-" + resolve.Normalize(name)
	for _, s := range sc.Services {
		if s.Root != root {
			continue
		}
		n := resolve.Normalize(s.Name)
		if n == resolve.Normalize(name) {
			return nil // the compose name is already a folder service
		}
		if strings.HasSuffix(n, suffix) {
			if hit != nil {
				return nil
			}
			hit = s
		}
	}
	if hit != nil {
		return hit
	}
	// Dotted package folders (tools.descartes.teastore.auth) deployed under a
	// short name (teastore-auth, image descartesresearch/teastore-auth):
	// every word of the deployed name is a word of the folder name, and both
	// end in the same word. Only one folder may match.
	for _, cand := range []string{imageBase(image), name} {
		if cand == "" {
			continue
		}
		hit = nil
		for _, s := range sc.Services {
			if s.Root != root || !wordsMatch(cand, s.Name) {
				continue
			}
			if hit != nil {
				hit = nil
				break
			}
			hit = s
		}
		if hit != nil {
			return hit
		}
	}
	return nil
}

func imageBase(image string) string {
	base := image
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[i+1:]
	}
	if i := strings.IndexAny(base, ":@"); i >= 0 {
		base = base[:i]
	}
	if strings.ContainsAny(base, "${}") {
		return ""
	}
	return base
}

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r == '-' || r == '_' || r == '.' || r == '/' })
}

// wordsMatch reports a deployed name whose words all appear in the folder
// name, in order, ending on the folder's last word: teastore-auth and
// tools.descartes.teastore.auth. A single word never matches this way.
func wordsMatch(deployed, folder string) bool {
	d, f := words(deployed), words(folder)
	if len(d) < 2 || len(f) <= len(d) || d[len(d)-1] != f[len(f)-1] {
		return false
	}
	j := 0
	for _, w := range f {
		if j < len(d) && w == d[j] {
			j++
		}
	}
	return j == len(d)
}

// imageKind recognises common infrastructure images so a compose "db" is a database.
// nameKind guesses a kind from a compose service name such as valkey-cart or
// orders-postgres, for images given only as ${VARIABLES}.
func nameKind(name string) string {
	// redis-insight, kafka-ui and opensearch-dashboards are front ends to
	// the store, and redis-init is a one-off job: none of them is the store.
	if toolSuffix.MatchString(name) {
		return ""
	}
	for _, part := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r == '-' || r == '_' || r == '.' }) {
		if k := imageKind(part); k != "" {
			return k
		}
	}
	return ""
}

var toolSuffix = regexp.MustCompile(`(?i)[-_.](ui|insight|dashboards?|admin|console|commander|exporter|init|setup|migrate|migrations?|backup|proxy|bouncer|operator)$`)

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
		if base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.") || strings.HasSuffix(base, ".Dockerfile") {
			readDockerfileEnv(sc, f, b)
			continue
		}
		if !isEnv && !appConfig.MatchString(base) {
			continue
		}
		if isTestConfig(f.Rel) { // test resources point at test doubles, not the deployed system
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

// isTestConfig reports config under a test folder (src/test/resources,
// tests/, testdata/).
func isTestConfig(rel string) bool {
	l := "/" + strings.ToLower(rel)
	for _, d := range []string{"/test/", "/tests/", "/testdata/", "/e2e/", "/__tests__/", "/it/resources/", "/loadtest/", "/loadtests/", "/load-test/", "/load-tests/"} {
		if strings.Contains(l, d) {
			return true
		}
	}
	return false
}

var dockerEnv = regexp.MustCompile(`(?i)^\s*ENV\s+(.*)$`)
var envPair = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)=("[^"]*"|'[^']*'|\S+)`)

// readDockerfileEnv reads ENV defaults baked into an image (ENV CART_HOST=cart),
// which name the services the container talks to when nothing overrides them.
func readDockerfileEnv(sc *scope.Scope, f scope.File, b *model.Batch) {
	owner := ownerName(sc, f)
	if owner == "" {
		return
	}
	data, err := sc.Read(f)
	if err != nil {
		return
	}
	lines := scope.Lines(data)
	for i := 0; i < len(lines); i++ {
		m := dockerEnv.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		start := i + 1
		body := m[1]
		for strings.HasSuffix(strings.TrimSpace(body), "\\") && i+1 < len(lines) {
			body = strings.TrimSuffix(strings.TrimSpace(body), "\\") + " " + lines[i+1]
			i++
		}
		pairs := envPair.FindAllStringSubmatch(body, -1)
		if len(pairs) == 0 { // legacy form: ENV KEY value
			if k, v, ok := strings.Cut(strings.TrimSpace(body), " "); ok {
				pairs = [][]string{{"", k, strings.TrimSpace(v)}}
			}
		}
		for _, p := range pairs {
			for _, t := range resolve.AnalyzeValue(p[1], p[2]) {
				b.Evidence = append(b.Evidence, model.Evidence{From: owner, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind,
					Kind: model.Declared, Reader: "config:dockerfile", Source: relSource(f), Line: start, Commit: f.Root.Commit,
					Confidence: confEnvExample, Detail: t.Detail + " (Dockerfile ENV default)"})
			}
		}
	}
}
