package readers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/scope"
)

// linkCheck decides whether a code link that crosses a service boundary is a
// dependency between running services. Code graphs report two kinds of link
// that are not:
//
//   - links into a shared library: every service imports ts-common, but
//     ts-common never runs on its own, so it is not a service they call.
//   - name-only matches: a graph that resolves calls by name links
//     TravelService.create in one service to a class of the same name in
//     another. A real link needs the caller to import the callee's package.
//
// Rejected links are counted and reported in the reader's note.
type linkCheck struct {
	sc       *scope.Scope
	libs     map[string][]string // library service -> services that build against it
	text     map[string]string   // abs file -> content, for import checks
	pkg      map[string]string   // abs file -> declared package or namespace
	library  map[[2]string]int   // pair -> links set aside as library use
	nameOnly map[[2]string]int   // pair -> links set aside as name-only matches
	nonCode  map[[2]string]int   // pair -> links from or to docs and other non-code files
}

func newLinkCheck(sc *scope.Scope) *linkCheck {
	return &linkCheck{sc: sc, libs: libraries(sc), text: map[string]string{}, pkg: map[string]string{},
		library: map[[2]string]int{}, nameOnly: map[[2]string]int{}, nonCode: map[[2]string]int{}}
}

// accept reports whether a link from a file in one service to a file in
// another should count as a service dependency. Empty paths skip the import
// check (the graph did not say where the code lives).
func (lc *linkCheck) accept(from, to *scope.Service, callerFile, calleeFile string) bool {
	k := [2]string{from.Name, to.Name}
	if _, ok := lc.libs[to.Name]; ok {
		lc.library[k]++
		return false
	}
	// A README that names another service's README, or a manifest that a
	// graph read as code, says nothing about calls.
	// A build file that lists another module (an all-in-one image's pom
	// bundling every service's war) is packaging, not a call.
	if (callerFile != "" && (!hasExt(callerFile, codeExts...) || buildFile(callerFile))) ||
		(calleeFile != "" && (!hasExt(calleeFile, codeExts...) || buildFile(calleeFile))) {
		lc.nonCode[k]++
		return false
	}
	if callerFile == "" || calleeFile == "" {
		return true
	}
	if !lc.imports(callerFile, calleeFile) {
		lc.nameOnly[k]++
		return false
	}
	return true
}

func (lc *linkCheck) read(abs string) string {
	if t, ok := lc.text[abs]; ok {
		return t
	}
	t := ""
	if !scope.IsSecretFile(abs) {
		if b, err := scope.ReadExternal(abs, maxLiteralFile); err == nil {
			t = string(b)
		}
	}
	lc.text[abs] = t
	return t
}

var (
	jvmPackage = regexp.MustCompile(`(?m)^\s*package\s+([\w.]+)`)
	csNamespc  = regexp.MustCompile(`(?m)^\s*namespace\s+([\w.]+)`)
)

// imports checks, per language, that the caller's source names the callee's
// package or module. Languages without a check are accepted.
func (lc *linkCheck) imports(callerFile, calleeFile string) bool {
	caller := lc.read(callerFile)
	if caller == "" {
		return true // unreadable: no grounds to reject
	}
	stem := strings.TrimSuffix(filepath.Base(calleeFile), filepath.Ext(calleeFile))
	switch strings.ToLower(filepath.Ext(calleeFile)) {
	case ".java", ".kt", ".scala", ".groovy":
		pkg := lc.declared(calleeFile, jvmPackage)
		if pkg == "" {
			return true
		}
		return strings.Contains(caller, pkg+"."+stem) || regexp.MustCompile(`import\s+(static\s+)?`+regexp.QuoteMeta(pkg)+`\.\*`).MatchString(caller)
	case ".cs":
		ns := lc.declared(calleeFile, csNamespc)
		if ns == "" {
			return true
		}
		// Extension methods are often declared in the framework's own
		// namespace (namespace Microsoft.Extensions.Hosting), so every
		// service that uses the framework "imports" them. That names the
		// framework, not the service that extends it.
		if frameworkNS(ns) {
			return false
		}
		return strings.Contains(caller, "using "+ns) || strings.Contains(caller, ns+".")
	case ".go":
		dir := filepath.Base(filepath.Dir(calleeFile))
		return regexp.MustCompile(`"[^"\n]*/` + regexp.QuoteMeta(dir) + `"`).MatchString(caller)
	case ".py":
		return regexp.MustCompile(`(?m)^\s*(from|import)\s+[\w.]*\b` + regexp.QuoteMeta(stem) + `\b`).MatchString(caller)
	case ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx":
		return regexp.MustCompile(`(require\(|from\s+|import\s*\()\s*['"][^'"\n]*\b` + regexp.QuoteMeta(stem) + `(\.\w+)?['"]`).MatchString(caller)
	}
	return true
}

// buildFile reports a build manifest, which graphs may read as code.
func buildFile(path string) bool {
	b := strings.ToLower(filepath.Base(path))
	switch b {
	case "pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts",
		"package.json", "go.mod", "cargo.toml", "pyproject.toml", "setup.py", "build.xml":
		return true
	}
	return hasExt(b, ".csproj", ".fsproj", ".vbproj", ".sln", ".props", ".targets")
}

// frameworkNS reports a .NET namespace that belongs to the platform, not to
// the project that declares something in it.
func frameworkNS(ns string) bool {
	for _, p := range []string{"System", "Microsoft"} {
		if ns == p || strings.HasPrefix(ns, p+".") {
			return true
		}
	}
	return false
}

func (lc *linkCheck) declared(abs string, re *regexp.Regexp) string {
	if p, ok := lc.pkg[abs]; ok {
		return p
	}
	p := ""
	if m := re.FindStringSubmatch(lc.read(abs)); m != nil {
		p = m[1]
	}
	lc.pkg[abs] = p
	return p
}

// summary is the text added to a reader's note.
func (lc *linkCheck) summary() string {
	var parts []string
	if n := sumPairs(lc.library); n > 0 {
		names := map[string]bool{}
		for k := range lc.library {
			names[k[1]] = true
		}
		parts = append(parts, fmt.Sprintf("%d links into shared libraries (%s) kept out of service edges", n, strings.Join(sortedKeys(names), ", ")))
	}
	if n := sumPairs(lc.nameOnly); n > 0 {
		parts = append(parts, fmt.Sprintf("%d links across %d service pairs matched only by name, without an import, and were dropped", n, len(lc.nameOnly)))
	}
	if n := sumPairs(lc.nonCode); n > 0 {
		parts = append(parts, fmt.Sprintf("%d links between docs, build files or other non-code files were dropped", n))
	}
	return strings.Join(parts, "; ")
}

func sumPairs(m map[[2]string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// libraries finds scanned services that other services build against: a
// Maven artifact listed as a dependency in another service's pom.xml, an
// npm package in another package.json, a Go module required in another
// go.mod, a crate in another Cargo.toml. A folder with its own Dockerfile
// is never called a library, since it ships as an image.
func libraries(sc *scope.Scope) map[string][]string {
	type artifact struct{ svc, name, kind string }
	var arts []artifact
	builds := map[string]map[string]string{} // service -> build file -> content
	for _, s := range sc.Services {
		builds[s.Name] = map[string]string{}
		for _, f := range []string{"pom.xml", "package.json", "go.mod", "Cargo.toml", "build.gradle", "build.gradle.kts"} {
			b, err := scope.ReadExternal(filepath.Join(s.Path, f), 1<<20)
			if err != nil {
				continue
			}
			text := string(b)
			builds[s.Name][f] = text
			switch f {
			case "pom.xml":
				if a := ownArtifactID(text); a != "" {
					arts = append(arts, artifact{s.Name, a, f})
				}
			case "package.json":
				var pj struct {
					Name string `json:"name"`
				}
				if json.Unmarshal(b, &pj) == nil && pj.Name != "" {
					arts = append(arts, artifact{s.Name, pj.Name, f})
				}
			case "go.mod":
				if m := goModuleLine.FindStringSubmatch(text); m != nil {
					arts = append(arts, artifact{s.Name, m[1], f})
				}
			case "Cargo.toml":
				if m := cargoName.FindStringSubmatch(text); m != nil {
					arts = append(arts, artifact{s.Name, m[1], f})
				}
			}
		}
	}
	libs := map[string][]string{}
	for _, a := range arts {
		svc := serviceNamed(sc, a.svc)
		if svc == nil || svc.Declared || hasImageFile(svc.Path) {
			continue
		}
		for _, other := range sc.Services {
			if other.Name == a.svc || strings.HasPrefix(other.Path, svc.Path+string(filepath.Separator)) {
				continue
			}
			text, ok := builds[other.Name][a.kind]
			if !ok {
				continue
			}
			if dependsOn(a.kind, text, a.name) {
				libs[a.svc] = append(libs[a.svc], other.Name)
			}
		}
	}
	return libs
}

var (
	goModuleLine = regexp.MustCompile(`(?m)^module\s+(\S+)`)
	cargoName    = regexp.MustCompile(`(?m)^\s*name\s*=\s*"([^"]+)"`)
	pomParent    = regexp.MustCompile(`(?s)<parent>.*?</parent>`)
	pomDeps      = regexp.MustCompile(`(?s)<dependency>.*?</dependency>`)
)

// ownArtifactID is the project's own artifactId, not its parent's.
func ownArtifactID(pom string) string {
	pom = pomParent.ReplaceAllString(pom, "")
	if m := mavenArtifact.FindStringSubmatch(pom); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

var mavenArtifact = regexp.MustCompile(`<artifactId>([^<]+)</artifactId>`)

func dependsOn(kind, text, name string) bool {
	q := regexp.QuoteMeta(name)
	switch kind {
	case "pom.xml":
		for _, d := range pomDeps.FindAllString(text, -1) {
			if regexp.MustCompile(`<artifactId>\s*` + q + `\s*</artifactId>`).MatchString(d) {
				return true
			}
		}
		return false
	case "package.json":
		return regexp.MustCompile(`"` + q + `"\s*:`).MatchString(text)
	case "go.mod":
		return regexp.MustCompile(`(?m)^\s*(require\s+)?` + q + `\s+v`).MatchString(text)
	case "Cargo.toml":
		return regexp.MustCompile(`(?m)^\s*` + q + `\s*=`).MatchString(text)
	}
	return false
}

func hasImageFile(dir string) bool {
	for _, f := range []string{"Dockerfile", "Containerfile", "dockerfile"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			return true
		}
	}
	return false
}

func serviceNamed(sc *scope.Scope, name string) *scope.Service {
	for _, s := range sc.Services {
		if s.Name == name {
			return s
		}
	}
	return nil
}
