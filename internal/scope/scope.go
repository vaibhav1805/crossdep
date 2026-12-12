// Package scope walks the repositories to scan, finds the services in them and
// hands readers file contents. It is the only place that touches the scanned
// trees, and it only ever reads.
package scope

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// MaxFileSize caps what any reader may load.
const MaxFileSize = 2 << 20

// Root is one repository or directory given to scan.
type Root struct {
	Path   string
	Name   string
	Commit string // HEAD commit when the root is a git work tree
	Dirty  bool
}

// Service is a directory that holds one deployable unit.
type Service struct {
	Name     string
	Path     string // absolute
	Root     *Root
	Aliases  []string
	Markers  []string
	Declared bool // listed in crossdep.yaml
}

// File is one readable file inside a root.
type File struct {
	Abs  string
	Rel  string // relative to its root, forward slashes
	Root *Root
}

// ConfigService lets a user name a service explicitly.
type ConfigService struct {
	Name    string   `yaml:"name"`
	Path    string   `yaml:"path"`
	Aliases []string `yaml:"aliases"`
}

// Config is the optional crossdep.yaml.
type Config struct {
	Services []ConfigService `yaml:"services"`
	Ignore   []string        `yaml:"ignore"` // path globs relative to a root
}

// Scope is everything a scan may look at.
type Scope struct {
	Roots    []*Root
	Services []*Service
	Files    []File
	Config   Config
	Skipped  []string // secret files skipped, for the scan report
	// NotServices lists folders with a build marker that were kept out of the
	// service list (libraries, test projects, tool modules, base images),
	// as "root/rel: reason", for the scan report.
	NotServices []string
	// Deployed holds the names other readers learned a service is deployed
	// under (compose or Kubernetes names tied to its folder) during a scan,
	// so readers that run later can match them too.
	Deployed map[*Service][]string
}

// Learn records that the service named svc (in repo, when given) is deployed
// under alias. Unknown or ambiguous services are ignored.
func (sc *Scope) Learn(repo, svc, alias string) {
	var hit *Service
	for _, s := range sc.Services {
		if !strings.EqualFold(s.Name, svc) || (repo != "" && s.Root.Name != repo) {
			continue
		}
		if hit != nil {
			return
		}
		hit = s
	}
	if hit == nil || strings.EqualFold(alias, hit.Name) {
		return
	}
	if sc.Deployed == nil {
		sc.Deployed = map[*Service][]string{}
	}
	for _, a := range sc.Deployed[hit] {
		if strings.EqualFold(a, alias) {
			return
		}
	}
	sc.Deployed[hit] = append(sc.Deployed[hit], alias)
}

// Names gives a service's folder name, manifest aliases and learned
// deployed names.
func (sc *Scope) Names(s *Service) []string {
	out := append([]string{s.Name}, s.Aliases...)
	return append(out, sc.Deployed[s]...)
}

var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "dist": true, "build": true, "target": true,
	".venv": true, "venv": true, "__pycache__": true, ".terraform": true, ".idea": true, ".vscode": true,
	".crossdep": true, "obj": true,
}

// genericDirs are folder names that say nothing about the service; the parent
// folder names it instead (src/cartservice/src -> cartservice).
var genericDirs = map[string]bool{"src": true, "app": true, "service": true, "server": true, "main": true, "cmd": true, "api": true, "source": true,
	"html": true, "www": true, "public": true, "static": true}

// testDirs never become services of their own, though their files are still read.
var testDirs = map[string]bool{"test": true, "tests": true, "spec": true, "specs": true, "e2e": true, "__tests__": true, "testdata": true, "fixtures": true, "integration-tests": true,
	"loadtest": true, "loadtests": true, "load-test": true, "load-tests": true,
	// generated code folders (protobuf stubs and the like) are part of their parent service
	"genproto": true, "gen": true, "generated": true, "proto": true, "protos": true, "pb": true, "stubs": true}

var markers = []string{"mix.exs", "go.mod", "package.json", "pyproject.toml", "setup.py", "requirements.txt", "pom.xml", "build.gradle", "build.gradle.kts", "Cargo.toml", "Dockerfile", "Gemfile", "composer.json", "crossdep.service"}

// envTemplate matches env files that are meant to be committed without values.
var envTemplate = regexp.MustCompile(`(?i)\.env\.(example|sample|template|dist|defaults)$|^(example|sample)\.env$`)

// IsSecretFile reports files that are never opened.
func IsSecretFile(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	if envTemplate.MatchString(base) {
		return false
	}
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") {
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".crt", ".cer", ".der", ".gpg", ".asc", ".kdbx", ".tfstate", ".tfvars"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	return strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") || strings.HasPrefix(base, "id_ecdsa") ||
		base == ".npmrc" || base == ".pypirc" || base == ".netrc" || base == "credentials" || base == "credentials.json" ||
		strings.Contains(base, "secret")
}

// New builds a scope over the given roots. configPath may be empty; when it
// is, a crossdep.yaml at the top of the first root is used if present.
func New(roots []string, configPath string) (*Scope, error) {
	s := &Scope{}
	for _, r := range roots {
		abs, err := filepath.Abs(r)
		if err != nil {
			return nil, err
		}
		st, err := os.Stat(abs)
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("%s is not a directory", r)
		}
		root := &Root{Path: abs, Name: filepath.Base(abs)}
		root.Commit, root.Dirty = gitHead(abs)
		s.Roots = append(s.Roots, root)
	}
	if configPath == "" && len(s.Roots) > 0 {
		p := filepath.Join(s.Roots[0].Path, "crossdep.yaml")
		if _, err := os.Stat(p); err == nil {
			configPath = p
		}
	}
	if configPath != "" {
		b, err := os.ReadFile(configPath)
		if err != nil {
			return nil, err
		}
		if err := yaml.Unmarshal(b, &s.Config); err != nil {
			return nil, fmt.Errorf("%s: %w", configPath, err)
		}
	}
	for _, root := range s.Roots {
		if err := s.walk(root); err != nil {
			return nil, err
		}
	}
	s.finishServices()
	return s, nil
}

func (s *Scope) ignored(root *Root, rel string) bool {
	for _, g := range s.Config.Ignore {
		if ok, _ := filepath.Match(g, rel); ok {
			return true
		}
		if strings.HasPrefix(rel, strings.TrimSuffix(g, "/**")+"/") && strings.HasSuffix(g, "/**") {
			return true
		}
	}
	return false
}

func (s *Scope) walk(root *Root) error {
	candidates := map[string][]string{}
	err := filepath.WalkDir(root.Path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, never fatal
		}
		rel, _ := filepath.Rel(root.Path, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if p != root.Path && (skipDirs[d.Name()] || s.ignored(root, rel)) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil // never follow links out of the tree
		}
		if s.ignored(root, rel) {
			return nil
		}
		if IsSecretFile(d.Name()) {
			s.Skipped = append(s.Skipped, filepath.Join(root.Name, rel))
			return nil
		}
		for _, m := range markers {
			if d.Name() == m {
				dir := filepath.Dir(p)
				candidates[dir] = append(candidates[dir], m)
			}
		}
		if strings.HasSuffix(d.Name(), ".csproj") || strings.HasSuffix(d.Name(), ".fsproj") {
			dir := filepath.Dir(p)
			candidates[dir] = append(candidates[dir], d.Name())
		}
		s.Files = append(s.Files, File{Abs: p, Rel: rel, Root: root})
		return nil
	})
	if err != nil {
		return err
	}
	declared := map[string]bool{}
	for _, cs := range s.Config.Services {
		dir := filepath.Join(root.Path, filepath.FromSlash(cs.Path))
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		declared[dir] = true
		s.Services = append(s.Services, &Service{Name: cs.Name, Path: dir, Root: root, Aliases: cs.Aliases, Declared: true})
	}
	kinds := newModuleIndex(root.Path, candidates)
	for dir, ms := range candidates {
		if declared[dir] || underTestDir(root.Path, dir) {
			continue
		}
		if rel, _ := filepath.Rel(root.Path, dir); hiddenDir(rel) {
			s.NotServices = append(s.NotServices, root.Name+"/"+filepath.ToSlash(rel)+": tooling folder (hidden)")
			continue
		}
		if underExampleDir(root.Path, dir) {
			rel, _ := filepath.Rel(root.Path, dir)
			s.NotServices = append(s.NotServices, root.Name+"/"+filepath.ToSlash(rel)+": example (under an examples folder)")
			continue
		}
		if underToolDir(root.Path, dir) {
			rel, _ := filepath.Rel(root.Path, dir)
			s.NotServices = append(s.NotServices, root.Name+"/"+filepath.ToSlash(rel)+": developer tool (under a tools folder)")
			continue
		}
		if why := kinds.notAService(dir, ms); why != "" {
			rel, _ := filepath.Rel(root.Path, dir)
			s.NotServices = append(s.NotServices, root.Name+"/"+filepath.ToSlash(rel)+": "+why)
			continue
		}
		svc := &Service{Path: dir, Root: root, Markers: ms}
		svc.Name, svc.Aliases = nameService(dir, ms)
		s.Services = append(s.Services, svc)
	}
	return nil
}

// finishServices drops workspace directories that only contain other services
// (a monorepo root with a package.json, for example) unless the user declared them.
func (s *Scope) finishServices() {
	var keep []*Service
	for _, a := range s.Services {
		// A folder holding two or more services is a workspace (a monorepo
		// root), not a service. One nested service is just a sub-module.
		children := 0
		if !a.Declared {
			for _, b := range s.Services {
				if a != b && strings.HasPrefix(b.Path, a.Path+string(filepath.Separator)) {
					children++
				}
			}
		}
		// Unless it is built into an image itself from its own sources: a
		// Dockerfile next to a language manifest (realtime: Dockerfile,
		// mix.exs, with assets/ and .devcontainer/ below) is the service.
		container := children >= 2 && !builtFromOwnSources(a)
		if !container && !sameNameInside(s.Services, a) && !s.memberOf(a) {
			keep = append(keep, a)
		}
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].Path < keep[j].Path })
	s.Services = keep
}

// memberOf reports a folder with a manifest but no Dockerfile that sits
// inside a service built from its own sources: a workspace member or
// plug-in package of that service (api/providers/vdb/vdb-milvus inside
// api, assets/ inside a Phoenix app), not a service of its own.
func (s *Scope) memberOf(a *Service) bool {
	if a.Declared {
		return false
	}
	for _, m := range a.Markers {
		if m == "Dockerfile" {
			return false
		}
	}
	for _, b := range s.Services {
		if b != a && strings.HasPrefix(a.Path, b.Path+string(filepath.Separator)) && builtFromOwnSources(b) {
			rel, _ := filepath.Rel(b.Root.Path, a.Path)
			s.NotServices = append(s.NotServices, b.Root.Name+"/"+filepath.ToSlash(rel)+": package inside the "+b.Name+" service")
			return true
		}
	}
	return false
}

// builtFromOwnSources reports a folder with a Dockerfile and a manifest
// that is not just a JavaScript workspace file.
func builtFromOwnSources(a *Service) bool {
	docker, own := false, false
	for _, m := range a.Markers {
		switch m {
		case "Dockerfile":
			docker = true
		case "mix.exs", "go.mod", "pyproject.toml", "setup.py", "requirements.txt", "Gemfile", "composer.json":
			own = true
		}
	}
	return docker && own
}

// sameNameInside reports a folder that takes its name from a service folder
// above it (ratings/html with a composer.json inside ratings/ with a
// Dockerfile). It is part of that service, not a second service of the same
// name.
func sameNameInside(all []*Service, a *Service) bool {
	if a.Declared {
		return false
	}
	for _, b := range all {
		if b != a && b.Name == a.Name && strings.HasPrefix(a.Path, b.Path+string(filepath.Separator)) {
			b.Aliases = append(b.Aliases, a.Aliases...)
			return true
		}
	}
	return false
}

var (
	goModule   = regexp.MustCompile(`(?m)^module\s+(\S+)`)
	pyName     = regexp.MustCompile(`(?m)^\s*name\s*=\s*["']([^"']+)["']`)
	mavenArtID = regexp.MustCompile(`<artifactId>([^<]+)</artifactId>`)
)

func nameService(dir string, ms []string) (string, []string) {
	name := filepath.Base(dir)
	if genericDirs[strings.ToLower(name)] && !hasServiceSiblings(dir) {
		if parent := filepath.Base(filepath.Dir(dir)); parent != "." && parent != string(filepath.Separator) {
			name = parent
		}
	}
	var aliases []string
	add := func(a string) {
		if a != "" && a != name {
			aliases = append(aliases, a)
		}
	}
	read := func(f string) []byte {
		b, err := readCapped(filepath.Join(dir, f))
		if err != nil {
			return nil
		}
		return b
	}
	for _, m := range ms {
		switch m {
		case "go.mod":
			if mm := goModule.FindSubmatch(read(m)); mm != nil {
				mod := string(mm[1])
				add(mod)
				parts := strings.Split(mod, "/")
				last := parts[len(parts)-1]
				if regexp.MustCompile(`^v\d+$`).MatchString(last) && len(parts) > 1 {
					last = parts[len(parts)-2]
				}
				add(last)
			}
		case "package.json":
			var pj struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(read(m), &pj) == nil {
				add(pj.Name)
			}
		case "pyproject.toml", "setup.py":
			if mm := pyName.FindSubmatch(read(m)); mm != nil {
				add(string(mm[1]))
			}
		case "pom.xml":
			if mm := mavenArtID.FindSubmatch(read(m)); mm != nil {
				add(string(mm[1]))
			}
		default:
			if strings.HasSuffix(m, "proj") { // .csproj / .fsproj: the project file names the service
				add(strings.TrimSuffix(m, filepath.Ext(m)))
			}
		}
	}
	return name, aliases
}

// Owner returns the deepest service whose directory holds path, or nil.
func (s *Scope) Owner(abs string) *Service {
	var best *Service
	for _, svc := range s.Services {
		if abs == svc.Path || strings.HasPrefix(abs, svc.Path+string(filepath.Separator)) {
			if best == nil || len(svc.Path) > len(best.Path) {
				best = svc
			}
		}
	}
	return best
}

// RootOf returns the root that holds abs, or nil.
func (s *Scope) RootOf(abs string) *Root {
	for _, r := range s.Roots {
		if abs == r.Path || strings.HasPrefix(abs, r.Path+string(filepath.Separator)) {
			return r
		}
	}
	return nil
}

// ServiceByName returns root's service called name (case-insensitive), or nil.
func (s *Scope) ServiceByName(root *Root, name string) *Service {
	for _, svc := range s.Services {
		if svc.Root == root && strings.EqualFold(svc.Name, name) {
			return svc
		}
	}
	return nil
}

// ServiceByDir returns the service rooted exactly at dir.
func (s *Scope) ServiceByDir(dir string) *Service {
	for _, svc := range s.Services {
		if svc.Path == dir {
			return svc
		}
	}
	return nil
}

// Read loads a file that the scope listed. Secret files and big files are refused.
func (s *Scope) Read(f File) ([]byte, error) {
	if IsSecretFile(f.Abs) {
		return nil, errors.New("secret file refused")
	}
	return readCapped(f.Abs)
}

func readCapped(p string) ([]byte, error) {
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if st.Size() > MaxFileSize {
		return nil, fmt.Errorf("%s: larger than %d bytes", p, MaxFileSize)
	}
	return os.ReadFile(p)
}

// ReadExternal reads a file given on the command line (a Graphify export, a
// telemetry dump). It applies the same size and secret rules.
func ReadExternal(p string, max int64) ([]byte, error) {
	if IsSecretFile(p) {
		return nil, errors.New("secret file refused")
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if st.Size() > max {
		return nil, fmt.Errorf("%s: larger than %d bytes", p, max)
	}
	return os.ReadFile(p)
}

// Lines splits content into lines for line-number reporting.
func Lines(b []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

// gitHead returns HEAD and whether the tree has uncommitted changes. It runs
// only read-only git commands and returns empty values outside a work tree.
func gitHead(dir string) (string, bool) {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "-q", "HEAD").Output()
	if err != nil {
		return "", false
	}
	head := strings.TrimSpace(string(out))
	st, err := exec.Command("git", "-C", dir, "status", "--porcelain", "--untracked-files=no").Output()
	return head, err == nil && len(bytes.TrimSpace(st)) > 0
}

// ReadCommittedEnv, off by default, lets ReadEnvFile open an env file that
// a compose env_file names and git tracks (backend.env, env/netbox.env).
// Such a file is published with the repo, so it is configuration, not a
// private secret; lines under secret-looking keys and URL credentials are
// still dropped before anything is analysed.
var ReadCommittedEnv bool

// ReadEnvFile reads a file as Read does and, when ReadCommittedEnv is set,
// also a secret-named env file that git tracks.
func (s *Scope) ReadEnvFile(f File) ([]byte, error) {
	if !IsSecretFile(f.Abs) {
		return s.Read(f)
	}
	if !ReadCommittedEnv || f.Root == nil || !strings.HasSuffix(strings.ToLower(f.Abs), "env") {
		return nil, errors.New("secret file refused")
	}
	rel, err := filepath.Rel(f.Root.Path, f.Abs)
	if err != nil {
		return nil, err
	}
	// Only a plain file inside the scanned repo: an env_file path can climb
	// out of the repo (../../.env), and a committed symlink can point at a
	// file elsewhere on the machine.
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, errors.New("secret file refused: outside the repo")
	}
	if st, err := os.Lstat(f.Abs); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("secret file refused: not a regular file")
	}
	if exec.Command("git", "-C", f.Root.Path, "ls-files", "--error-unmatch", "--", rel).Run() != nil {
		return nil, errors.New("secret file refused: not tracked by git")
	}
	data, err := readCapped(f.Abs)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		k, _, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export ")), "=")
		if envSecretKey.MatchString(k) || envPassKey.MatchString(k) {
			out = append(out, "") // keep line numbers
			continue
		}
		out = append(out, urlCreds.ReplaceAllString(line, "://x@"))
	}
	return []byte(strings.Join(out, "\n")), nil
}

var (
	envSecretKey = regexp.MustCompile(`(?i)(password|passwd|secret|token|private|credential|api_?key|access_?key|_key$|_salt$|pepper)`)
	urlCreds     = regexp.MustCompile(`://[^/@\s]*@`)
	// envPassKey covers the short forms (DB_PASS, REDIS_PWD, JWT_...).
	envPassKey = regexp.MustCompile(`(?i)(pass|pwd|jwt|signing)`)
)

// hasServiceSiblings reports that the folders beside dir are projects of
// their own (apps/api next to apps/web and apps/live): the parent then
// names a group, and "api" is the service's name.
func hasServiceSiblings(dir string) bool {
	parent := filepath.Dir(dir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return false
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || filepath.Join(parent, e.Name()) == dir {
			continue
		}
		for _, m := range []string{"Dockerfile", "package.json", "go.mod", "pyproject.toml", "pom.xml", "Cargo.toml", "build.gradle", "Gemfile"} {
			if _, err := os.Stat(filepath.Join(parent, e.Name(), m)); err == nil {
				n++
				break
			}
		}
	}
	return n >= 2
}
