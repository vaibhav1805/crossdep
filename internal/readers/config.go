package readers

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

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

var composeFile = regexp.MustCompile(`^(docker-)?compose([-.].*)?\.ya?ml(\.(jinja2?|j2))?$`)

// testCompose matches compose files that start the stack for a test run
// (docker-compose.test.yml, compose.e2e.yaml): their depends_on lists what a
// test needs, not what the services call.
var testCompose = regexp.MustCompile(`(?i)(^|[._-])(test|tests|e2e|ci|integration|gcb|cloudbuild)([._-]|$)`)

func (Compose) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	// First pass: every compose service of each repo and its kind, so an
	// env key or depends_on in one compose file can name a service another
	// file defines (compose.yaml and compose.observability.yaml).
	docs, project := composeDocs(ctx, sc)
	if ctx.Err() != nil {
		return b, ctx.Err()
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
	// Services behind a profile that the project's default COMPOSE_PROFILES
	// leaves out (db_mysql next to db_postgres) are not part of the system
	// as deployed: they get no node, and addresses naming them no link.
	vars := exampleVars(sc, f)
	off := inactiveServices(sc, f, doc)
	if len(off) > 0 {
		kept := b.Evidence
		defer func() {
			out := b.Evidence[:len(kept)]
			for _, e := range b.Evidence[len(kept):] {
				if !off[resolve.Normalize(e.To)] {
					out = append(out, e)
				}
			}
			b.Evidence = out
		}()
		var names []string
		for n := range off {
			names = append(names, n)
		}
		sort.Strings(names)
		b.Notes = append(b.Notes, fmt.Sprintf("compose: %s leaves out %d services whose profile is not in the default COMPOSE_PROFILES (%s)", relSource(f), len(names), trimLit(strings.Join(names, ", "))))
	}
	applyExtends(doc)
	primary := primaryServices(sc, f, origin, doc, off)
	// Names of this file's own services: a default found in code counts
	// only when it names one of them.
	local := map[string]string{}
	imageOf := map[string]string{}
	proxyName := ""
	for _, kv := range mapPairs(mapGet(doc, "services")) {
		if off[resolve.Normalize(kv[0].Value)] {
			continue
		}
		local[kv[0].Value] = kv[0].Value
		imageOf[resolve.Normalize(kv[0].Value)] = str(mapGet(kv[1], "image"))
		for _, k := range []string{"hostname", "container_name"} {
			if v := str(mapGet(kv[1], k)); v != "" && !strings.ContainsAny(v, "${}") {
				local[v] = kv[0].Value
			}
		}
		img := str(mapGet(kv[1], "image"))
		if i := strings.LastIndex(img, "/"); i >= 0 {
			img = img[i+1:]
		}
		if strings.HasPrefix(img, "traefik") && proxyName == "" {
			proxyName = kv[0].Value
		}
	}
	for _, kv := range mapPairs(mapGet(doc, "services")) {
		name, svc := kv[0].Value, kv[1]
		if off[resolve.Normalize(name)] {
			continue
		}
		fact, ctxPath := composeFact(sc, f, origin, name, svc)
		// Several services run from one image (api, api-worker, api-clock):
		// one of them is the source service, the rest are services of
		// their own in this deployment.
		if fact.Name != name && !primary[name] {
			fact = model.ServiceFact{Name: name, Kind: model.KindService, Origin: origin}
		}
		// container_name: nginx on a service called proxy ties it to the
		// nginx folder, and is a name other containers reach it by.
		if cn := str(mapGet(svc, "container_name")); cn != "" && !strings.ContainsAny(cn, "${}") {
			if fact.Name == name && ctxPath == "" {
				if s := sc.ServiceByName(f.Root, cn); s != nil && resolve.Normalize(s.Name) != resolve.Normalize(name) {
					fact = model.ServiceFact{Name: s.Name, Kind: model.KindService, Origin: origin,
						Aliases: []model.Alias{{Alias: name, Service: s.Name, Origin: origin, Strength: model.StrengthStrong}}}
				}
			}
			if resolve.Normalize(cn) != resolve.Normalize(fact.Name) {
				fact.Aliases = append(fact.Aliases, model.Alias{Alias: cn, Service: fact.Name, Origin: origin, Strength: model.StrengthStrong})
			}
		}
		if hn := str(mapGet(svc, "hostname")); hn != "" {
			fact.Aliases = append(fact.Aliases, model.Alias{Alias: hn, Service: fact.Name, Origin: origin, Strength: model.StrengthStrong})
		}
		for _, a := range networkAliases(svc) {
			fact.Aliases = append(fact.Aliases, model.Alias{Alias: a, Service: fact.Name, Origin: origin, Strength: model.StrengthStrong})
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
			// depends_on: [${DB_HOST:-postgresql}] names the default.
			if strings.Contains(d.Value, "${") {
				d.Value = strings.TrimSpace(resolve.ExpandDefaults(withVars(d.Value, vars)))
			}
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
			if v != "" && !interpOnly.MatchString(strings.TrimSpace(withVars(v, vars))) {
				return // a literal value is analysed below
			}
			if d := strings.TrimSpace(resolve.ExpandDefaults(v)); d != "" && !strings.Contains(d, "$") {
				return // ${API_URL:-http://localhost:3000}: the default is the value
			}
			if t := keyTarget(k, project, name); t != "" {
				ev(from, t, project[t], model.EdgeNetwork, line, confEnvName, "env "+k+" names "+t+" (value set outside the repo)")
				return
			}
			// Passed through with no value at all: the code's own default
			// applies unless the operator overrides it
			// (getEnv('_APP_BROWSER_HOST', 'http://appwrite-browser:3000/v1')),
			// and counts when it names a service of this deployment.
			if v != "" {
				return
			}
			for _, d := range codeDefaults(sc, f.Root)[k] {
				for _, t := range resolve.AnalyzeValue(addrKeyFor(k), d) {
					if to := local[t.Name]; to != "" && to != name {
						ev(from, to, project[to], t.EdgeKind, line, confEnvName, "env "+k+" passed through; the code default is "+trimLit(d))
					}
				}
			}
		}
		for _, e := range seq(envNode) {
			k, v, _ := strings.Cut(e.Value, "=")
			passThrough(k, v, e.Line)
		}
		for _, kv := range mapPairs(envNode) {
			passThrough(kv[0].Value, kv[1].Value, kv[1].Line)
		}
		// Traefik routes to every service that carries its router labels.
		if proxyName != "" && proxyName != name {
			routed, line := false, 0
			lab := mapGet(svc, "labels")
			for _, l := range seq(lab) {
				k, v, _ := strings.Cut(l.Value, "=")
				if strings.TrimSpace(k) == "traefik.enable" && strings.TrimSpace(v) == "false" {
					routed, line = false, 0
					break
				}
				if strings.HasPrefix(k, "traefik.http.routers.") || strings.HasPrefix(k, "traefik.http.services.") || strings.HasPrefix(k, "traefik.tcp.routers.") || strings.HasPrefix(k, "traefik.tcp.services.") {
					if !routed {
						routed, line = true, l.Line
					}
				}
			}
			for _, kv := range mapPairs(lab) {
				k := kv[0].Value
				if k == "traefik.enable" && kv[1].Value == "false" {
					routed = false
					break
				}
				if strings.HasPrefix(k, "traefik.http.routers.") || strings.HasPrefix(k, "traefik.http.services.") || strings.HasPrefix(k, "traefik.tcp.") {
					if !routed {
						routed, line = true, kv[0].Line
					}
				}
			}
			if routed {
				ev(proxyName, name, model.KindService, model.EdgeHTTP, line, confCompose, "traefik router labels on "+name)
			}
		}
		for _, l := range seq(mapGet(svc, "links")) {
			ev(from, strings.Split(l.Value, ":")[0], model.KindService, model.EdgeDepends, l.Line, confCompose, "compose link")
		}
		env := mapGet(svc, "environment")
		for _, e := range seq(env) {
			if k, v, ok := strings.Cut(e.Value, "="); ok {
				for _, t := range resolve.AnalyzeValue(k, withVars(v, vars)) {
					ev(from, t.Name, t.ToKind, t.EdgeKind, e.Line, confCompose, t.Detail)
				}
			}
		}
		for _, kv := range mapPairs(env) {
			for _, t := range resolve.AnalyzeValue(kv[0].Value, withVars(kv[1].Value, vars)) {
				ev(from, t.Name, t.ToKind, t.EdgeKind, kv[1].Line, confCompose, t.Detail)
			}
		}
		// env_file: the file itself may hold secrets and is never opened,
		// but the committed defaults next to it (api.env -> api.defaults,
		// api.env.example) say which addresses the service is given.
		for _, ef := range envFileDefaults(sc, f, svc) {
			// A database handed the project's shared env file reads its
			// own settings from it; it does not call the others.
			if fact.Kind != model.KindService || storeImage(str(mapGet(svc, "image"))) || strings.HasSuffix(resolve.Normalize(name), "minio") {
				break
			}
			data, err := sc.ReadEnvFile(ef)
			if err != nil {
				continue
			}
			seen := map[string]bool{}
			// In a *.defaults file a commented assignment documents the
			// built-in default (# CODE_EXECUTION_ENDPOINT=http://sandbox:8194).
			documented := strings.HasSuffix(ef.Rel, ".defaults")
			// api-worker.defaults is the file of api and worker; another
			// service that also loads it is not given those addresses to use.
			sameImage := false
			for o := range fileOwners(ef.Rel, project) {
				// netbox.env is also the file of netbox-worker, which runs
				// the netbox image under another command.
				sameImage = sameImage || (imageOf[o] != "" && imageOf[o] == str(mapGet(svc, "image")) && strings.HasPrefix(resolve.Normalize(name), o))
			}
			if owners := fileOwners(ef.Rel, project); len(owners) > 0 && !owners[resolve.Normalize(name)] && !sameImage {
				continue
			}
			for i, l := range strings.Split(string(data), "\n") {
				l = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "export "))
				commented := false
				if documented && commentedAssign.MatchString(l) {
					l, commented = strings.TrimSpace(strings.TrimPrefix(l, "#")), true
				}
				k, v, ok := strings.Cut(l, "=")
				if !ok || strings.HasPrefix(l, "#") {
					continue
				}
				if commented { // only when it names a service this file deploys
					ts := resolve.AnalyzeValue(strings.TrimSpace(k), strings.TrimSpace(v))
					if len(ts) != 1 || nameIn(project, ts[0].Name) == "" || off[resolve.Normalize(ts[0].Name)] {
						continue
					}
				}
				for _, t := range resolve.AnalyzeValue(strings.TrimSpace(k), strings.TrimSpace(v)) {
					if resolve.Normalize(t.Name) == resolve.Normalize(name) || seen[t.Name+t.EdgeKind] {
						continue
					}
					// One env file shared by several services: a key that
					// starts with another service's name is that service's
					// setting (NGINX_SOCKET_IO_UPSTREAM in the file api loads).
					if o := keyOwner(k, project); o != "" && resolve.Normalize(o) != resolve.Normalize(name) && resolve.Normalize(o) != resolve.Normalize(t.Name) {
						continue
					}
					seen[t.Name+t.EdgeKind] = true
					b.Evidence = append(b.Evidence, model.Evidence{From: from, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind, Kind: model.Declared,
						Reader: "compose", Source: relSource(ef), Line: i + 1, Commit: ef.Root.Commit, Confidence: confEnvExample,
						Detail: t.Detail + " (defaults of an env_file of " + name + ")"})
				}
			}
		}
	}
}

// envFileDefaults returns the committed default or example files that stand
// next to a compose service's env_file entries.
func envFileDefaults(sc *scope.Scope, f scope.File, svc *yaml.Node) []scope.File {
	var paths []string
	n := mapGet(svc, "env_file")
	if n == nil {
		return nil
	}
	if n.Kind == yaml.ScalarNode {
		paths = append(paths, n.Value)
	}
	for _, e := range seq(n) {
		if e.Kind == yaml.ScalarNode {
			paths = append(paths, e.Value)
		} else if p := str(mapGet(e, "path")); p != "" {
			paths = append(paths, p)
		}
	}
	files := scopeFiles(sc)
	var out []scope.File
	seen := map[string]bool{}
	for _, p := range paths {
		if strings.ContainsAny(p, "${}") {
			continue
		}
		abs := filepath.Clean(filepath.Join(filepath.Dir(f.Abs), p))
		stem := strings.TrimSuffix(abs, ".env")
		for _, c := range []string{abs, abs + ".example", abs + ".sample", abs + ".defaults", abs + ".template", abs + ".dist", stem + ".defaults", stem + ".env.defaults"} {
			if ef, ok := files[c]; ok && !seen[c] && !scope.IsSecretFile(c) {
				seen[c] = true
				out = append(out, ef)
			}
			// The env file itself, only on request and only when committed.
			if c == abs && scope.ReadCommittedEnv && scope.IsSecretFile(c) && !seen[c] {
				if st, err := os.Stat(c); err == nil && !st.IsDir() {
					seen[c] = true
					out = append(out, scope.File{Abs: c, Rel: strings.TrimPrefix(strings.TrimPrefix(c, f.Root.Path), string(filepath.Separator)), Root: f.Root})
				}
			}
		}
	}
	return out
}

var (
	scopeFilesMu    sync.Mutex
	scopeFilesCache = map[*scope.Scope]map[string]scope.File{}
)

// scopeFiles indexes a scope's files by absolute path.
func scopeFiles(sc *scope.Scope) map[string]scope.File {
	scopeFilesMu.Lock()
	defer scopeFilesMu.Unlock()
	if m, ok := scopeFilesCache[sc]; ok {
		return m
	}
	m := make(map[string]scope.File, len(sc.Files))
	for _, f := range sc.Files {
		m[f.Abs] = f
	}
	scopeFilesCache = map[*scope.Scope]map[string]scope.File{sc: m}
	return m
}

var commentedAssign = regexp.MustCompile(`^#\s?[A-Z][A-Z0-9_]*=\S+$`)

var composeProfiles = regexp.MustCompile(`(?m)^\s*COMPOSE_PROFILES\s*=\s*"?([^"\n#]*)`)

// inactiveServices returns the services of a compose file that the default
// COMPOSE_PROFILES of the project (.env.example beside the file) leaves
// out. With no such default, every service counts.
func inactiveServices(sc *scope.Scope, f scope.File, doc *yaml.Node) map[string]bool {
	files := scopeFiles(sc)
	var active map[string]bool
	for _, n := range []string{".env.example", "env.example", ".env.sample", ".env.template", ".env.defaults", ".env.dist"} {
		ef, ok := files[filepath.Join(filepath.Dir(f.Abs), n)]
		if !ok {
			continue
		}
		data, err := sc.Read(ef)
		if err != nil {
			continue
		}
		if m := composeProfiles.FindSubmatch(data); m != nil {
			active = map[string]bool{}
			for _, p := range strings.Split(resolve.ExpandDefaults(string(m[1])), ",") {
				if p = strings.TrimSpace(p); p != "" && !strings.ContainsAny(p, "${}") {
					active[p] = true
				}
			}
			break
		}
	}
	if len(active) == 0 {
		return nil
	}
	off := map[string]bool{}
	for _, kv := range mapPairs(mapGet(doc, "services")) {
		profs := seq(mapGet(kv[1], "profiles"))
		if len(profs) == 0 {
			continue
		}
		on := false
		for _, p := range profs {
			on = on || active[p.Value]
		}
		if !on {
			off[resolve.Normalize(kv[0].Value)] = true
		}
	}
	return off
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
	if hit == "" {
		// WHITEBOARD_COLLAB_SERVER_URL_BASE: the key starts with the name.
		for n := range project {
			nn := resolve.Normalize(n)
			if len(nn) >= 5 && nn != resolve.Normalize(self) && strings.HasPrefix(p, nn+"-") {
				if hit != "" {
					return ""
				}
				hit = n
			}
		}
	}
	return hit
}

var addrKeySuffix = regexp.MustCompile(`(?i)[_.-]+(addr|address|host|hostname|url|uri|endpoint|service|svc|server|servers|port|dsn|conn|connection|connection_string|(url|uri)[_.-]base|base[_.-](url|uri))$`)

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
	// The compose name is the folder's own name when the service took its
	// name from the folder above (dify/api is the service "dify").
	for _, s := range sc.Services {
		if s.Root == root && resolve.Normalize(filepath.Base(s.Path)) == resolve.Normalize(name) && resolve.Normalize(s.Name) != resolve.Normalize(name) && sc.ServiceByName(root, name) == nil {
			return s
		}
	}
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
			// goharbor/harbor-db is the db folder of the harbor repo.
			if rest, ok := strings.CutPrefix(resolve.Normalize(base), resolve.Normalize(root.Name)+"-"); ok && rest == resolve.Normalize(s.Name) && rest != resolve.Normalize(name) {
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

var appConfig = regexp.MustCompile(`(?i)^(application|bootstrap|config|settings|appsettings)([-.][\w-]+)?\.(ya?ml|json|properties|toml)$`)

// envTemplateFile matches env files kept as templates for a config
// generator (templates/core/env.jinja).
var envTemplateFile = regexp.MustCompile(`(?i)(^|\.)env\.(jinja2?|j2|tmpl|tpl|template)$`)

// isConfigToml reports a TOML file in a config folder (config/docker_compose.toml,
// config/development.toml): Rust services keep one file per environment there.
func isConfigToml(rel string) bool {
	l := strings.ToLower(filepath.ToSlash(rel))
	if !strings.HasSuffix(l, ".toml") {
		return false
	}
	dir := filepath.Base(filepath.Dir(l))
	return dir == "config" || dir == "configs" || dir == "conf"
}

func (Config) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	ix := newDeployIndex(ctx, sc)
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		base := filepath.Base(f.Abs)
		isEnv := !scope.IsSecretFile(base) && (strings.Contains(strings.ToLower(base), ".env") || strings.HasSuffix(strings.ToLower(base), ".env.example") || envTemplateFile.MatchString(base))
		isToml := strings.HasSuffix(strings.ToLower(base), ".toml")
		if base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.") || strings.HasSuffix(base, ".Dockerfile") {
			readDockerfileEnv(sc, f, b)
			continue
		}
		lb := strings.ToLower(base)
		if strings.HasSuffix(f.Rel, ".sh") && len(ix.named[f.Abs]) > 0 {
			readShellDefaults(sc, ix, f, b)
		}
		if envDefaultFile(f.Rel) {
			readEnvDefaults(sc, ix, f, b)
		}
		isMounted := !isEnv && ix.mounted(f) && (strings.HasSuffix(lb, ".yml") || strings.HasSuffix(lb, ".yaml") || strings.HasSuffix(lb, ".json") || isToml) && !composeFile.MatchString(base)
		if !isEnv && !appConfig.MatchString(base) && !isConfigToml(f.Rel) && !isMounted {
			continue
		}
		if isEnv && scope.UnderExampleDir(f.Root.Path, f.Abs) {
			continue // a sample app's settings, not the system's
		}
		if isTestConfig(f.Rel) { // test resources point at test doubles, not the deployed system
			continue
		}
		owners := ix.owners(sc, f)
		if len(owners) == 0 {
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
		start := len(b.Evidence)
		var groups []string // top-level key of each evidence row added for this file
		emit := func(key, val string, line int) {
			top, _, _ := strings.Cut(key, ".")
			for _, owner := range owners {
				for _, t := range resolve.AnalyzeValue(key, val) {
					b.Evidence = append(b.Evidence, model.Evidence{From: owner, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind,
						Kind: model.Declared, Reader: reader, Source: relSource(f), Line: line, Commit: f.Root.Commit, Confidence: conf, Detail: t.Detail})
					groups = append(groups, top)
				}
				// address: auth in a config file mounted into a container:
				// a bare word that is a service of the same deployment.
				if isMounted && resolve.IsAddressKey(key) {
					if t := nameIn(ix.names[f.Root], val); t != "" && resolve.Normalize(t) != resolve.Normalize(owner) {
						b.Evidence = append(b.Evidence, model.Evidence{From: owner, To: t, ToKind: ix.names[f.Root][t], EdgeKind: model.EdgeNetwork,
							Kind: model.Declared, Reader: reader, Source: relSource(f), Line: line, Commit: f.Root.Commit, Confidence: conf,
							Detail: "address in " + key})
						groups = append(groups, top)
					}
				}
				// REGISTRY_URL={{registry_url}}: the value is filled in by a
				// generator, but the key names the service it points at.
				if isEnv && templatedOnly.MatchString(strings.TrimSpace(val)) {
					if t := keyTarget(key, ix.names[f.Root], owner); t != "" {
						b.Evidence = append(b.Evidence, model.Evidence{From: owner, To: t, ToKind: ix.names[f.Root][t], EdgeKind: model.EdgeNetwork,
							Kind: model.Declared, Reader: reader, Source: relSource(f), Line: line, Commit: f.Root.Commit, Confidence: confEnvName,
							Detail: "env " + key + " names " + t + " (value filled in from a template)"})
						groups = append(groups, top)
					}
				}
			}
		}
		done := func() {
			if n := dropCatalogues(b, start, groups, ix.names[f.Root]); n > 0 {
				b.Notes = append(b.Notes, fmt.Sprintf("config: %s lists %d third-party endpoints in one table; they are not added as dependencies", relSource(f), n))
			}
		}
		if isToml {
			tomlLeaves(data, emit)
			done()
			continue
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
			done()
			continue
		}
		for _, doc := range decodeAll(data) {
			leaves(doc, "", func(key string, v *yaml.Node) { emit(key, v.Value, v.Line) })
		}
		done()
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

// maxTableEndpoints is how many unknown hosts one config table may name
// before it is read as a catalogue of third-party endpoints (hyperswitch's
// [connectors] lists some 190 payment processors) rather than as the
// services this one depends on.
const maxTableEndpoints = 12

// dropCatalogues removes, from the evidence added since start, the rows of
// any top-level config table that names more than maxTableEndpoints hosts
// which are not services of the repo. It returns how many hosts it dropped.
func dropCatalogues(b *model.Batch, start int, groups []string, known map[string]string) int {
	isKnown := func(to string) bool {
		for n := range known {
			if resolve.Normalize(n) == resolve.Normalize(to) {
				return true
			}
		}
		return false
	}
	unknown := map[string]map[string]bool{} // table -> unknown hosts
	for i, e := range b.Evidence[start:] {
		if strings.HasPrefix(e.To, "topic:") || e.EdgeKind == model.EdgeTopic || isKnown(e.To) {
			continue
		}
		if unknown[groups[i]] == nil {
			unknown[groups[i]] = map[string]bool{}
		}
		unknown[groups[i]][e.To] = true
	}
	dropped := 0
	keep := b.Evidence[:start]
	for i, e := range b.Evidence[start:] {
		if hosts := unknown[groups[i]]; len(hosts) > maxTableEndpoints && hosts[e.To] {
			continue
		}
		keep = append(keep, e)
	}
	for _, hosts := range unknown {
		if len(hosts) > maxTableEndpoints {
			dropped += len(hosts)
		}
	}
	b.Evidence = keep
	return dropped
}

var imageVar = regexp.MustCompile(`^\$\{?([A-Z][A-Z0-9_]*?)_IMAGE(?::?-[^}]*)?\}?$`)

// sourceRepoService returns the service of another scanned repo that a
// deployment file points at by image: the image has an owner
// (getsentry/relay, ghcr.io/getsentry/relay:nightly) and its last part is
// the name of another repo, or of the service at that repo's top. Repos
// that merely share a service name are never joined this way.
func sourceRepoService(sc *scope.Scope, root *scope.Root, image string) *scope.Service {
	image = strings.TrimSpace(image)
	// image: "$RELAY_IMAGE" (the value sits in .env, which is not read):
	// the variable is named after the repo that publishes the image.
	if m := imageVar.FindStringSubmatch(image); m != nil {
		image = "var/" + strings.ToLower(m[1])
	} else if i := strings.IndexAny(image, "$"); i >= 0 && !strings.Contains(image[:i], "/") {
		return nil
	}
	if i := strings.LastIndexByte(image, '@'); i >= 0 {
		image = image[:i]
	}
	if i := strings.LastIndexByte(image, ':'); i > strings.LastIndexByte(image, '/') {
		image = image[:i]
	}
	i := strings.LastIndexByte(image, '/')
	if i <= 0 || i == len(image)-1 {
		return nil // no owner: postgres, redis
	}
	base := resolve.Normalize(image[i+1:])
	if base == "" || strings.ContainsAny(base, "${}") {
		return nil
	}
	owner := image[:i]
	if j := strings.LastIndexByte(owner, '/'); j >= 0 {
		owner = owner[j+1:] // ghcr.io/supabase/gotrue -> supabase
	}
	var hit *scope.Service
	for _, r := range sc.Roots {
		if r == root {
			continue
		}
		top := sc.ServiceByDir(r.Path)
		rn := resolve.Normalize(r.Name)
		// getlago/api is the repo lago-api: the repo name ends in the
		// image name and starts with (part of) the owner.
		pre, isSuffix := strings.CutSuffix(rn, "-"+base)
		byName := rn == base || isSuffix && len(pre) >= 3 && strings.Contains(resolve.Normalize(owner), pre)
		match := byName || publishes(r, owner+"/"+image[i+1:])
		if top != nil && !match {
			match = resolve.Normalize(top.Name) == base
			for _, a := range top.Aliases {
				match = match || resolve.Normalize(a) == base
			}
		}
		if !match {
			continue
		}
		s := top
		if s == nil {
			var in []*scope.Service
			for _, c := range sc.Services {
				if c.Root != r {
					continue
				}
				in = append(in, c)
				if n := resolve.Normalize(c.Name); n == base || n == resolve.Normalize(r.Name) {
					s = c
				}
			}
			if s == nil && len(in) == 1 {
				s = in[0]
			}
		}
		if s == nil {
			continue
		}
		if byName {
			return s // the name says so; a CI job elsewhere may build the same image for tests
		}
		if hit != nil && hit != s {
			return nil // two repos claim the image
		}
		hit = s
	}
	return hit
}

var envDefault = regexp.MustCompile(`\.Env\.([A-Z][A-Z0-9_]*)\s*\|\s*default\s+"([^"\n]+)"`)

// envDefaultFile reports config templates that an image's entrypoint fills
// from the environment (rootfs/defaults/jicofo.conf, *.tpl, *.tmpl).
func envDefaultFile(rel string) bool {
	l := "/" + strings.ToLower(rel)
	if isTestConfig(rel) {
		return false
	}
	for _, ext := range []string{".conf", ".cfg", ".properties", ".tpl", ".tmpl", ".template", ".lua", ".ini", ".hcl", ".json", ".js", ".yaml", ".yml", ".xml"} {
		if strings.HasSuffix(l, ext) && (strings.Contains(l, "/rootfs/") || strings.Contains(l, "/defaults/") || strings.Contains(l, "/templates/") || ext == ".tpl" || ext == ".tmpl" || ext == ".template") {
			return true
		}
	}
	return false
}

// readEnvDefaults reads {{ .Env.XMPP_SERVER | default "xmpp.meet.jitsi" }}:
// the address a service uses unless the environment says otherwise.
func readEnvDefaults(sc *scope.Scope, ix *deployIndex, f scope.File, b *model.Batch) {
	owners := ix.owners(sc, f)
	if len(owners) == 0 {
		return
	}
	data, err := sc.Read(f)
	if err != nil || !bytes.Contains(data, []byte(".Env.")) {
		return
	}
	seen := map[string]bool{}
	for i, l := range strings.Split(string(data), "\n") {
		for _, m := range envDefault.FindAllStringSubmatch(l, -1) {
			for _, t := range resolve.AnalyzeValue(m[1], m[2]) {
				for _, owner := range owners {
					if seen[owner+t.Name] || resolve.Normalize(owner) == resolve.Normalize(t.Name) {
						continue
					}
					seen[owner+t.Name] = true
					b.Evidence = append(b.Evidence, model.Evidence{From: owner, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind, Kind: model.Declared,
						Reader: "config", Source: relSource(f), Line: i + 1, Commit: f.Root.Commit, Confidence: confAppConfig,
						Detail: "default of env " + m[1] + " in a config template"})
				}
			}
		}
	}
}

// nameIn returns the service that a bare word names exactly, or "".
func nameIn(names map[string]string, val string) string {
	val = strings.TrimSpace(val)
	if val == "" || strings.ContainsAny(val, "/: ${}") {
		return ""
	}
	for n := range names {
		if resolve.Normalize(n) == resolve.Normalize(val) {
			return n
		}
	}
	return ""
}

var envAssign = regexp.MustCompile(`(?m)^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*"?([^"\n#]*?)"?\s*(?:#.*)?$`)
var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// exampleVars reads the variables a compose project documents in the
// .env.example beside its compose file (POSTGRES_HOST=db). Secret-looking
// keys are left out.
func exampleVars(sc *scope.Scope, f scope.File) map[string]string {
	files := scopeFiles(sc)
	out := map[string]string{}
	for _, n := range []string{".env.example", "env.example", ".env.sample", ".env.template", ".env.defaults", ".env.dist"} {
		ef, ok := files[filepath.Join(filepath.Dir(f.Abs), n)]
		if !ok {
			continue
		}
		data, err := sc.Read(ef)
		if err != nil {
			continue
		}
		for _, m := range envAssign.FindAllStringSubmatch(string(data), -1) {
			if _, dup := out[m[1]]; !dup && !resolve.IsSecretKey(m[1]) && m[2] != "" {
				out[m[1]] = m[2]
			}
		}
	}
	return out
}

// withVars fills ${VAR} references that have no default from the
// project's documented variables; unknown ones stay as they are.
func withVars(v string, vars map[string]string) string {
	if len(vars) == 0 || !strings.Contains(v, "$") {
		return v
	}
	return envRef.ReplaceAllStringFunc(v, func(ref string) string {
		name := strings.Trim(ref, "${}")
		if val, ok := vars[name]; ok && !strings.Contains(val, "$") {
			return val
		}
		if resolve.IsSecretKey(name) {
			return "x" // postgres://user:${POSTGRES_PASSWORD}@db: only the host matters
		}
		return ref
	})
}

var (
	publishMu    sync.Mutex
	publishCache = map[string]string{}
)

// publishes reports that a repo's own release files (CI workflows,
// Makefile, goreleaser, top-level compose and Dockerfile) name the image
// owner/name: the repo auth publishes supabase/gotrue.
func publishes(r *scope.Root, image string) bool {
	if image == "" || strings.HasPrefix(image, "var/") {
		return false
	}
	publishMu.Lock()
	text, ok := publishCache[r.Path]
	if !ok {
		var sb strings.Builder
		pats := []string{".github/workflows/*.yml", ".github/workflows/*.yaml", "Makefile", "makefile", ".goreleaser.y*ml", ".gitlab-ci.yml", "justfile", "Justfile", "docker-bake.hcl"}
		for _, pat := range pats {
			ms, _ := filepath.Glob(filepath.Join(r.Path, pat))
			for _, m := range ms {
				if st, err := os.Stat(m); err != nil || st.IsDir() || st.Size() > 512<<10 {
					continue
				}
				if data, err := os.ReadFile(m); err == nil {
					sb.Write(data)
					sb.WriteByte('\n')
				}
			}
		}
		text = sb.String()
		publishCache[r.Path] = text
	}
	publishMu.Unlock()
	// The image must be published, not just used: a list entry of its own
	// (images: | supabase/gotrue), or on a build, tag or push line. A CI
	// job that runs against image: supabase/postgres does not publish it.
	for _, l := range strings.Split(text, "\n") {
		i := strings.Index(l, image)
		if i < 0 {
			continue
		}
		end := i + len(image)
		if (i > 0 && isNameByte(l[i-1])) || (end < len(l) && isNameByte(l[end])) {
			continue
		}
		t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "- "))
		ll := strings.ToLower(l)
		if strings.HasPrefix(t, "image:") || strings.Contains(ll, "github.com/") || strings.Contains(ll, "/repos/") {
			continue
		}
		if rest := l[end:]; strings.HasPrefix(rest, ":ci") || strings.HasPrefix(rest, ":test") || strings.HasPrefix(rest, ":local") || strings.HasPrefix(rest, ":dev") {
			continue // built for a test run, not released
		}
		if k, _, ok := strings.Cut(ll, ":"); ok && (strings.Contains(k, "image") || strings.Contains(k, "repository")) && !strings.Contains(k, " ") {
			return true // REGISTRY_IMAGE: getlago/api, image-name: getlago/front
		}
		bare := !strings.ContainsAny(t, " \t=") // docker.io/supabase/storage-api:latest
		if bare || strings.Contains(ll, "docker push") || strings.Contains(ll, "docker build") || strings.Contains(ll, "buildx build") ||
			strings.Contains(ll, " -t ") || strings.Contains(ll, "tags:") || strings.Contains(ll, "images:") {
			return true
		}
	}
	return false
}

func isNameByte(c byte) bool {
	return c == '-' || c == '_' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// keyOwner returns the compose service whose name starts an env key
// (NGINX_PORT -> nginx, SSRF_PROXY_HTTP_URL -> ssrf_proxy), or "".
func keyOwner(key string, project map[string]string) string {
	k := resolve.Normalize(key)
	best := ""
	for n := range project {
		nn := resolve.Normalize(n)
		if len(nn) >= 3 && strings.HasPrefix(k, nn+"-") && len(nn) > len(resolve.Normalize(best)) {
			best = n
		}
	}
	return best
}

// fileOwners returns the compose services an env file is named after
// (api-worker.defaults -> api, worker; ssrf-proxy.defaults -> ssrf_proxy),
// normalised, or nothing when its name is not about services.
func fileOwners(rel string, project map[string]string) map[string]bool {
	stem := filepath.Base(rel)
	for _, ext := range []string{".defaults", ".example", ".sample", ".template", ".dist", ".env"} {
		stem = strings.TrimSuffix(stem, ext)
	}
	stem = resolve.Normalize(strings.TrimPrefix(stem, "."))
	if stem == "" {
		return nil
	}
	out := map[string]bool{}
	for n := range project {
		nn := resolve.Normalize(n)
		if nn == stem {
			return map[string]bool{nn: true}
		}
		for _, tok := range strings.Split(stem, "-") {
			if tok == nn {
				out[nn] = true
			}
		}
	}
	return out
}

// codeDefaults indexes, per repo, the defaults source code gives to
// environment variables: getEnv('KEY', 'value'), os.getenv("KEY", "value"),
// ENV.fetch("KEY", "value"), and declarations that list a name and its
// default on nearby lines ('name' => 'KEY', ... 'default' => 'value').
var (
	codeDefaultMu    sync.Mutex
	codeDefaultCache = map[*scope.Root]map[string][]string{}
	envCallDefault   = regexp.MustCompile("[\"']([A-Z_][A-Z0-9_]{3,})[\"']\\s*,\\s*[\"']([^\"'\\s{}$]{2,})[\"']")
	envDeclName      = regexp.MustCompile("[\"']?name[\"']?\\s*(?:=>|:|=)\\s*[\"']([A-Z_][A-Z0-9_]{3,})[\"']")
	envDeclDefault   = regexp.MustCompile("[\"']?default[\"']?\\s*(?:=>|:|=)\\s*[\"']([^\"'\\s{}$]{2,})[\"']")
)

func codeDefaults(sc *scope.Scope, root *scope.Root) map[string][]string {
	codeDefaultMu.Lock()
	defer codeDefaultMu.Unlock()
	if m, ok := codeDefaultCache[root]; ok {
		return m
	}
	m := map[string][]string{}
	add := func(k, v string) {
		for _, have := range m[k] {
			if have == v {
				return
			}
		}
		m[k] = append(m[k], v)
	}
	for _, f := range sc.Files {
		if f.Root != root || !hasExt(f.Abs, codeExts...) || isTestPath(f.Rel) {
			continue
		}
		data, err := sc.Read(f)
		if err != nil || !bytes.Contains(data, []byte("_HOST")) && !bytes.Contains(data, []byte("_URL")) && !bytes.Contains(data, []byte("_ENDPOINT")) && !bytes.Contains(data, []byte("_ADDR")) {
			continue
		}
		pending, left := "", 0
		for _, line := range strings.Split(string(data), "\n") {
			for _, mm := range envCallDefault.FindAllStringSubmatch(line, -1) {
				if looseAddrKey(mm[1]) || strings.Contains(mm[2], "://") {
					add(mm[1], mm[2])
				}
			}
			if mm := envDeclName.FindStringSubmatch(line); mm != nil {
				pending, left = mm[1], 8
				continue
			}
			if left > 0 {
				left--
				if mm := envDeclDefault.FindStringSubmatch(line); mm != nil && (looseAddrKey(pending) || strings.Contains(mm[1], "://")) {
					add(pending, mm[1])
					left = 0
				}
			}
		}
	}
	codeDefaultCache[root] = m
	return m
}

// composeFact names the service a compose entry stands for: itself, or the
// source service its build context or image points at.
func composeFact(sc *scope.Scope, f scope.File, origin, name string, svc *yaml.Node) (model.ServiceFact, string) {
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
	// An image published by another scanned repo joins this service
	// to that repo's own service (image getsentry/relay -> repo relay).
	if ctxPath == "" && fact.Name == name {
		if s := sourceRepoService(sc, f.Root, str(mapGet(svc, "image"))); s != nil {
			fact = model.ServiceFact{Name: s.Name, Kind: model.KindService, Origin: origin, Repo: s.Root.Name,
				Aliases: []model.Alias{{Alias: name, Service: s.Root.Name + "/" + s.Name, Origin: origin, Strength: model.StrengthStrong}}}
		}
	}
	return fact, ctxPath
}

// primaryServices picks, among compose services that point at the same
// source service, the one that is that service: the one of its name, else
// of the image's name, else the shortest name with no command of its own.
func primaryServices(sc *scope.Scope, f scope.File, origin string, doc *yaml.Node, off map[string]bool) map[string]bool {
	type cand struct {
		name string
		svc  *yaml.Node
	}
	groups := map[string][]cand{}
	for _, kv := range mapPairs(mapGet(doc, "services")) {
		name, svc := kv[0].Value, kv[1]
		if off[resolve.Normalize(name)] {
			continue
		}
		if fact, _ := composeFact(sc, f, origin, name, svc); fact.Name != name {
			key := fact.Repo + "/" + fact.Name
			groups[key] = append(groups[key], cand{name, svc})
		}
	}
	all := map[string]bool{}
	for _, kv := range mapPairs(mapGet(doc, "services")) {
		all[resolve.Normalize(kv[0].Value)] = true
	}
	out := map[string]bool{}
	for key, list := range groups {
		target := resolve.Normalize(key[strings.LastIndex(key, "/")+1:])
		named := false
		for _, c := range list {
			named = named || resolve.Normalize(c.name) == target
		}
		if all[target] && !named {
			continue // the service of that name is in this file, built from source
		}
		best, bestRank := "", 99
		for _, c := range list {
			img := str(mapGet(c.svc, "image"))
			if i := strings.LastIndex(img, "/"); i >= 0 {
				img = img[i+1:]
			}
			img, _, _ = strings.Cut(img, ":")
			n := resolve.Normalize(c.name)
			rank := 3
			switch {
			case len(list) == 1 || n == target:
				rank = 0
			case n == resolve.Normalize(img):
				rank = 1
			case mapGet(c.svc, "command") == nil && mapGet(c.svc, "entrypoint") == nil:
				rank = 2
			}
			if rank < bestRank || rank == bestRank && (len(c.name) < len(best) || len(c.name) == len(best) && c.name < best) {
				best, bestRank = c.name, rank
			}
		}
		out[best] = true
	}
	return out
}

// looseAddrKey accepts keys that carry an address word anywhere
// (_APP_DB_HOST_DOCUMENTSDB), for lookups that are checked against the
// deployment's own service names afterwards.
func looseAddrKey(k string) bool {
	if resolve.IsAddressKey(k) {
		return true
	}
	for _, p := range strings.FieldsFunc(strings.ToUpper(k), func(r rune) bool { return r == '_' || r == '-' || r == '.' }) {
		switch p {
		case "HOST", "URL", "URI", "ENDPOINT", "ADDR", "ADDRESS":
			return true
		}
	}
	return false
}

func addrKeyFor(k string) string {
	if resolve.IsAddressKey(k) {
		return k
	}
	return k + "_HOST"
}

// applyExtends copies into a service what it inherits from the service it
// extends in the same file: keys it does not set, and the entries of
// environment, depends_on and labels it adds to.
func applyExtends(doc *yaml.Node) {
	svcs := map[string]*yaml.Node{}
	for _, kv := range mapPairs(mapGet(doc, "services")) {
		svcs[kv[0].Value] = kv[1]
		// <<: *base copies the keys the service does not set itself.
		svc := kv[1]
		if svc.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i+1 < len(svc.Content); i += 2 {
			if svc.Content[i].Value != "<<" {
				continue
			}
			bases := []*yaml.Node{svc.Content[i+1]}
			if svc.Content[i+1].Kind == yaml.SequenceNode {
				bases = svc.Content[i+1].Content
			}
			for _, base := range bases {
				if base.Kind == yaml.AliasNode {
					base = base.Alias
				}
				if base == nil || base.Kind != yaml.MappingNode {
					continue
				}
				for j := 0; j+1 < len(base.Content); j += 2 {
					k := base.Content[j].Value
					if k == "<<" {
						continue
					}
					has := false
					for x := 0; x+1 < len(svc.Content); x += 2 {
						has = has || svc.Content[x].Value == k
					}
					if !has {
						svc.Content = append(svc.Content, base.Content[j], base.Content[j+1])
					}
				}
			}
		}
	}
	done := map[string]bool{}
	var apply func(name string, depth int)
	apply = func(name string, depth int) {
		svc := svcs[name]
		if svc == nil || done[name] || depth > 4 || svc.Kind != yaml.MappingNode {
			return
		}
		done[name] = true
		ext := mapGet(svc, "extends")
		if ext == nil {
			return
		}
		baseName := ext.Value
		if ext.Kind == yaml.MappingNode {
			if mapGet(ext, "file") != nil {
				return
			}
			baseName = str(mapGet(ext, "service"))
		}
		base := svcs[baseName]
		if base == nil || base == svc || base.Kind != yaml.MappingNode {
			return
		}
		apply(baseName, depth+1)
		for _, kv := range mapPairs(base) {
			k := kv[0].Value
			if k == "extends" || k == "container_name" || k == "hostname" || k == "ports" || k == "profiles" {
				continue
			}
			own := mapGet(svc, k)
			switch {
			case own == nil:
				svc.Content = append(svc.Content, kv[0], kv[1])
			case (k == "environment" || k == "depends_on" || k == "labels") && own.Kind == kv[1].Kind && own.Kind != yaml.ScalarNode:
				merged := *own
				merged.Content = append(append([]*yaml.Node{}, kv[1].Content...), own.Content...)
				*own = merged
			}
		}
	}
	for name := range svcs {
		apply(name, 0)
	}
}

// readShellDefaults reads the defaults an image's entrypoint script gives
// its address variables: export BACKEND_URI=${BACKEND_URI:-http://backend:6060}.
var shellDefault = regexp.MustCompile(`^\s*(?:export\s+)?([A-Z_][A-Z0-9_]*)=\$\{([A-Z_][A-Z0-9_]*):?-([^}]+)\}\s*$`)

func readShellDefaults(sc *scope.Scope, ix *deployIndex, f scope.File, b *model.Batch) {
	data, err := sc.Read(f)
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for i, l := range strings.Split(string(data), "\n") {
		m := shellDefault.FindStringSubmatch(l)
		if m == nil || m[1] != m[2] {
			continue
		}
		for _, t := range resolve.AnalyzeValue(m[1], strings.Trim(m[3], `"'`)) {
			for _, owner := range ix.named[f.Abs] {
				if seen[owner+t.Name] || resolve.Normalize(owner) == resolve.Normalize(t.Name) {
					continue
				}
				seen[owner+t.Name] = true
				b.Evidence = append(b.Evidence, model.Evidence{From: owner, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind, Kind: model.Declared,
					Reader: "config", Source: relSource(f), Line: i + 1, Commit: f.Root.Commit, Confidence: confAppConfig,
					Detail: "default of env " + m[1] + " in the image's entrypoint script"})
			}
		}
	}
}

// storeImage reports an object store image: it holds data and calls nothing.
func storeImage(img string) bool {
	if i := strings.LastIndex(img, "/"); i >= 0 {
		img = img[i+1:]
	}
	img, _, _ = strings.Cut(img, ":")
	switch strings.ToLower(img) {
	case "minio", "seaweedfs", "rustfs", "azurite":
		return true
	}
	return false
}
