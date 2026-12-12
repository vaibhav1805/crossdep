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

// composeDoc is one parsed compose document and the file it came from.
type composeDoc struct {
	f scope.File
	n *yaml.Node
}

// composeDocs parses every compose file that describes the system (not a
// test stack) and returns, per repo, each compose service and its kind, so
// an env key or depends_on in one file can name a service another file
// defines (compose.yaml and compose.observability.yaml).
func composeDocs(ctx context.Context, sc *scope.Scope) ([]composeDoc, map[*scope.Root]map[string]string) {
	project := map[*scope.Root]map[string]string{}
	var docs []composeDoc
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return docs, project
		}
		base := filepath.Base(f.Abs)
		if !composeFile.MatchString(base) || isTestConfig(f.Rel) {
			continue
		}
		stem := base
		for _, ext := range []string{".jinja", ".jinja2", ".j2", ".yml", ".yaml"} {
			stem = strings.TrimSuffix(stem, ext)
		}
		if testCompose.MatchString(stem) {
			continue
		}
		data, err := sc.Read(f)
		if err != nil {
			continue
		}
		if isTemplated(base) {
			data = stripTemplate(data)
		}
		for _, d := range decodeAll(data) {
			docs = append(docs, composeDoc{f, d})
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
	return docs, project
}

func isTemplated(base string) bool {
	l := strings.ToLower(base)
	return strings.HasSuffix(l, ".jinja") || strings.HasSuffix(l, ".jinja2") || strings.HasSuffix(l, ".j2")
}

var (
	templateTag   = regexp.MustCompile(`^\s*\{[%#].*[%#]\}\s*$`)
	templateExpr  = regexp.MustCompile(`\{\{[^}]*\}\}`)
	templatedOnly = regexp.MustCompile(`^\{\{[^}]*\}\}$|^\$\{[^}]*\}$|^\$[A-Za-z_][A-Za-z0-9_]*$`)
)

// stripTemplate makes a Jinja-templated YAML file parseable: control lines
// ({% if %}, {# #}) become blank, so line numbers stay, and {{ expressions }}
// become the placeholder "x". Both branches of an if are kept.
func stripTemplate(data []byte) []byte {
	lines := strings.Split(string(data), "\n")
	for i, l := range lines {
		if templateTag.MatchString(l) {
			lines[i] = ""
			continue
		}
		lines[i] = templateExpr.ReplaceAllString(l, "x")
	}
	return []byte(strings.Join(lines, "\n"))
}

// deployIndex knows which service a deployment file belongs to when the
// folder layout alone does not say: the compose services of each repo and
// the host paths they mount.
type deployIndex struct {
	names  map[*scope.Root]map[string]string // repo -> service name (scope or compose) -> kind
	mounts map[string][]string               // absolute host path -> compose services that mount it
	named  map[string][]string               // host file -> compose services whose command names it
}

func newDeployIndex(ctx context.Context, sc *scope.Scope) *deployIndex {
	ix := &deployIndex{names: map[*scope.Root]map[string]string{}, mounts: map[string][]string{}, named: map[string][]string{}}
	docs, project := composeDocs(ctx, sc)
	for _, r := range sc.Roots {
		ix.names[r] = map[string]string{}
		for n, k := range project[r] {
			ix.names[r][n] = k
		}
	}
	for _, s := range sc.Services {
		if _, ok := ix.names[s.Root][s.Name]; !ok {
			ix.names[s.Root][s.Name] = model.KindService
		}
	}
	for _, d := range docs {
		dir := filepath.Dir(d.f.Abs)
		for _, kv := range mapPairs(mapGet(d.n, "services")) {
			cmd := scalarText(mapGet(kv[1], "command")) + " " + scalarText(mapGet(kv[1], "entrypoint"))
			for _, v := range seq(mapGet(kv[1], "volumes")) {
				src, dst := str(mapGet(v, "source")), str(mapGet(v, "target"))
				if v.Kind == yaml.ScalarNode {
					parts := strings.Split(v.Value, ":")
					src = parts[0]
					if len(parts) > 1 {
						dst = parts[1]
					}
				}
				if !strings.HasPrefix(src, "./") && !strings.HasPrefix(src, "../") {
					continue // a named volume or an absolute host path
				}
				abs := filepath.Clean(filepath.Join(dir, src))
				if abs == dir || !strings.HasPrefix(abs, d.f.Root.Path+string(filepath.Separator)) {
					continue // the whole project folder, or outside the repo
				}
				if !containsStr(ix.mounts[abs], kv[0].Value) {
					ix.mounts[abs] = append(ix.mounts[abs], kv[0].Value)
				}
				// command: router -f /local/config/docker_compose.toml with
				// ./config mounted at /local/config names config/docker_compose.toml.
				if dst = strings.TrimSuffix(dst, "/"); dst != "" {
					for _, tok := range strings.FieldsFunc(cmd, func(r rune) bool { return r == ' ' || r == '=' || r == '"' || r == '\'' || r == '\n' || r == '\t' }) {
						if rest, ok := strings.CutPrefix(tok, dst+"/"); ok && rest != "" {
							file := filepath.Join(abs, filepath.FromSlash(rest))
							if !containsStr(ix.named[file], kv[0].Value) {
								ix.named[file] = append(ix.named[file], kv[0].Value)
							}
						}
					}
				}
			}
		}
	}
	return ix
}

// scalarText joins a scalar or a list of scalars (compose command and
// entrypoint take both forms).
func scalarText(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	if n.Kind == yaml.ScalarNode {
		return n.Value
	}
	var parts []string
	for _, c := range seq(n) {
		parts = append(parts, c.Value)
	}
	return strings.Join(parts, " ")
}

func containsStr(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// maxMountOwners caps how many services may share one mounted config file
// before it stops saying anything about any one of them.
const maxMountOwners = 6

// owners returns the services a config file, env template or proxy config
// belongs to:
//  1. a folder between the file and its enclosing service that is named
//     after another service of the repo (prepare/templates/core/env.jinja
//     configures core, not prepare; relay/config.yml configures relay);
//  2. else the compose services whose command names the file through a
//     mount (router -f /local/config/docker_compose.toml);
//  3. else the enclosing service folder;
//  4. else the compose services that mount the file or a folder above it
//     (./nginx.conf:/etc/nginx/nginx.conf), unless too many share it.
func (ix *deployIndex) owners(sc *scope.Scope, f scope.File) []string {
	enclosing := sc.Owner(f.Abs)
	stop := f.Root.Path
	self := ""
	if enclosing != nil {
		stop, self = enclosing.Path, resolve.Normalize(enclosing.Name)
	}
	names := ix.names[f.Root]
	for dir := filepath.Dir(f.Abs); len(dir) > len(stop) && strings.HasPrefix(dir, stop); dir = filepath.Dir(dir) {
		want := resolve.Normalize(filepath.Base(dir))
		if want == "" || want == self {
			continue
		}
		for n := range names {
			if resolve.Normalize(n) == want {
				return []string{n}
			}
		}
	}
	if svcs := ix.named[f.Abs]; len(svcs) > 0 {
		return svcs
	}
	if enclosing != nil {
		return []string{enclosing.Name}
	}
	for p := f.Abs; len(p) > len(f.Root.Path); p = filepath.Dir(p) {
		if svcs := ix.mounts[p]; len(svcs) > 0 {
			if len(svcs) > maxMountOwners {
				return nil
			}
			// When a command picks one file of a mounted folder
			// (-f /local/config/docker_compose.toml), the others
			// (development.toml, sandbox.toml) are not in use here.
			for file := range ix.named {
				if strings.HasPrefix(file, p+string(filepath.Separator)) {
					return nil
				}
			}
			return svcs
		}
	}
	return nil
}

// withCompose adds the repo's compose service names to a name table, so a
// proxy config can point at services that only compose defines.
func (ix *deployIndex) withCompose(root *scope.Root, names map[string]string) map[string]string {
	out := make(map[string]string, len(names)+len(ix.names[root]))
	for k, v := range names {
		out[k] = v
	}
	for n := range ix.names[root] {
		if k := resolve.Normalize(n); k != "" {
			if _, ok := out[k]; !ok {
				out[k] = n
			}
		}
	}
	return out
}

var (
	tomlSection = regexp.MustCompile(`^\[\[?\s*([^\]]+?)\s*\]\]?\s*(#.*)?$`)
	tomlPair    = regexp.MustCompile(`^([A-Za-z0-9_.\-"]+)\s*=\s*(.+)$`)
	tomlString  = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"|'([^']*)'`)
)

// tomlLeaves reports each string value of a TOML file with its dotted key
// ([redis] host = "cache" -> redis.host). Arrays of strings report each
// element. Numbers, booleans and multi-line values are skipped: only
// addresses matter here.
func tomlLeaves(data []byte, fn func(key, val string, line int)) {
	section := ""
	for i, raw := range strings.Split(string(data), "\n") {
		l := strings.TrimSpace(raw)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if m := tomlSection.FindStringSubmatch(l); m != nil {
			section = strings.ReplaceAll(m[1], `"`, "")
			continue
		}
		m := tomlPair.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		key := join(section, strings.ReplaceAll(m[1], `"`, ""))
		for _, s := range tomlString.FindAllStringSubmatch(m[2], -1) {
			v := s[1]
			if v == "" {
				v = s[2]
			}
			if v != "" {
				fn(key, v, i+1)
			}
		}
	}
}
