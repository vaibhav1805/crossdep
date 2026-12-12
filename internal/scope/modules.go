package scope

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A folder with a build file is not always something that runs. This file
// tells deployable services apart from libraries, test projects, tool
// modules and base images, so those do not become service nodes.

// testSuffix matches folders named for tests: e2e-tests, basket.unittests,
// orders_test, ui-e2e.
var testSuffix = regexp.MustCompile(`(?i)[._-](tests?|unittests?|functionaltests?|integrationtests?|e2e)$`)

// underTestDir reports a folder inside (or named as) a test directory at any
// depth below the root: test/telemetry, tests/Basket.UnitTests, e2e-tests.
func underTestDir(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		low := strings.ToLower(part)
		if testDirs[low] || testSuffix.MatchString(low) {
			return true
		}
	}
	return false
}

// toolDirs hold programs developers run by hand or in CI (code generators,
// fuzzers, benchmarks, linters built as images): tools/, hack/, fuzz/,
// benches/. They are not part of the running system.
var toolDirs = map[string]bool{"tools": true, "hack": true, "fuzz": true, "benches": true, "benchmarks": true, "devservices": true, "devenv": true}

// underToolDir reports a folder inside a tools directory at any depth below
// the root (tools/mockery, relay/tools/bench-buffer).
func underToolDir(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if toolDirs[strings.ToLower(part)] {
			return true
		}
	}
	return false
}

var (
	mavenPackaging = regexp.MustCompile(`<packaging>\s*([a-z-]+)\s*</packaging>`)
	mavenDepBlock  = regexp.MustCompile(`(?s)<dependency>(.*?)</dependency>`)
	csprojSdk      = regexp.MustCompile(`<Project\s+Sdk="([^"]+)"`)
	csprojExe      = regexp.MustCompile(`<OutputType[^>]*>\s*(Win)?Exe\s*</OutputType>`)
	csprojTest     = regexp.MustCompile(`(?i)<IsTestProject>\s*true|Include="(Microsoft\.NET\.Test\.Sdk|xunit|xunit\.v3|NUnit|MSTest(\.TestFramework)?)"`)
	csprojHost     = regexp.MustCompile(`(?i)Aspire\.AppHost\.Sdk|<IsAspireHost>\s*true|Include="Aspire\.Hosting\.AppHost"`)
	dockerFrom     = regexp.MustCompile(`(?im)^\s*FROM\s+(?:--\S+\s+)*(\S+)`)
	goToolsTag     = regexp.MustCompile(`(?m)^//\s*(go:build|\+build)\s+tools\b`)
)

// moduleIndex holds what the folders of one root say about each other: which
// Maven artifacts other modules depend on, and which base images other
// Dockerfiles start FROM.
type moduleIndex struct {
	mavenDeps  map[string]map[string]bool // artifactId -> folders whose pom depends on it
	baseImages []string                   // compact names of FROM images ending in "base"
}

func newModuleIndex(root string, candidates map[string][]string) *moduleIndex {
	ix := &moduleIndex{mavenDeps: map[string]map[string]bool{}}
	for dir, ms := range candidates {
		for _, m := range ms {
			switch m {
			case "pom.xml":
				b, _ := readCapped(filepath.Join(dir, m))
				for _, blk := range mavenDepBlock.FindAllSubmatch(b, -1) {
					if mm := mavenArtID.FindSubmatch(blk[1]); mm != nil {
						id := string(mm[1])
						if ix.mavenDeps[id] == nil {
							ix.mavenDeps[id] = map[string]bool{}
						}
						ix.mavenDeps[id][dir] = true
					}
				}
			case "Dockerfile":
				b, _ := readCapped(filepath.Join(dir, m))
				for _, mm := range dockerFrom.FindAllSubmatch(b, -1) {
					img := string(mm[1])
					if i := strings.LastIndex(img, "/"); i >= 0 {
						img = img[i+1:]
					}
					if i := strings.IndexAny(img, ":@"); i >= 0 {
						img = img[:i]
					}
					if c := compact(img); strings.HasSuffix(c, "base") {
						ix.baseImages = append(ix.baseImages, c)
					}
				}
			}
		}
	}
	return ix
}

func has(ms []string, m string) bool {
	for _, x := range ms {
		if x == m {
			return true
		}
	}
	return false
}

func compact(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// notAService returns why a candidate folder is not a service, or "".
func (ix *moduleIndex) notAService(dir string, ms []string) string {
	read := func(f string) []byte {
		b, _ := readCapped(filepath.Join(dir, f))
		return b
	}
	for _, m := range ms {
		if !strings.HasSuffix(m, ".csproj") && !strings.HasSuffix(m, ".fsproj") {
			continue
		}
		b := read(m)
		switch {
		case csprojTest.Match(b) || strings.Contains(string(firstSdk(b)), "Test"):
			return ".NET test project"
		case csprojHost.Match(b):
			return ".NET Aspire host (its wiring is read, it is not a service)"
		case has(ms, "Dockerfile"):
			return ""
		case strings.Contains(firstSdk(b), ".Web") || strings.Contains(firstSdk(b), ".Worker") || csprojExe.Match(b):
			return ""
		default:
			return ".NET class library"
		}
	}
	if has(ms, "go.mod") && !has(ms, "Dockerfile") && strings.EqualFold(filepath.Base(dir), "tools") {
		if goToolsTag.Match(read("tools.go")) {
			return "Go tools module"
		}
	}
	if has(ms, "pom.xml") && !has(ms, "Dockerfile") {
		b := read("pom.xml")
		pkg := "jar"
		if mm := mavenPackaging.FindSubmatch(b); mm != nil {
			pkg = string(mm[1])
		}
		if pkg == "jar" && !strings.Contains(string(b), "spring-boot-maven-plugin") {
			if mm := mavenArtID.FindSubmatch(b); mm != nil {
				for user := range ix.mavenDeps[string(mm[1])] {
					if user != dir {
						return "Maven library (other modules depend on it)"
					}
				}
			}
		}
	}
	if has(ms, "Cargo.toml") && !has(ms, "Dockerfile") {
		if why := notARustService(dir, read("Cargo.toml")); why != "" {
			return why
		}
	}
	if has(ms, "package.json") && len(ms) == 1 {
		if why := notAJSService(read("package.json")); why != "" {
			return why
		}
	}
	// A folder named ...base whose Dockerfile builds an image that other
	// Dockerfiles here start FROM (teastore-base) is a base image.
	if has(ms, "Dockerfile") && len(ix.baseImages) > 0 && isBaseName(filepath.Base(dir)) {
		return "base image other Dockerfiles build FROM"
	}
	return ""
}

func firstSdk(b []byte) string {
	if mm := csprojSdk.FindSubmatch(b); mm != nil {
		return string(mm[1])
	}
	return ""
}

// isBaseName reports folder names for base images: base, dockerbase,
// teastore.dockerbase, base-image. database and codebase are not.
func isBaseName(name string) bool {
	ws := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r == '-' || r == '_' || r == '.' })
	if len(ws) == 0 {
		return false
	}
	last := ws[len(ws)-1]
	if last == "image" && len(ws) > 1 {
		last = ws[len(ws)-2]
	}
	return last == "base" || last == "dockerbase" || last == "baseimage"
}

var (
	cargoPackage = regexp.MustCompile(`(?m)^\s*\[package\]`)
	cargoBin     = regexp.MustCompile(`(?m)^\s*\[\[bin\]\]`)
)

// notARustService tells Cargo crates that build no program apart from those
// that do. A Cargo.toml with no [package] is a workspace root; a crate with
// no src/main.rs, src/bin/ or [[bin]] target is a library other crates link
// (relay-kafka, hyperswitch's api_models). Neither runs on its own.
func notARustService(dir string, manifest []byte) string {
	if len(manifest) == 0 {
		return ""
	}
	if !cargoPackage.Match(manifest) {
		return "Cargo workspace root"
	}
	if cargoBin.Match(manifest) {
		return ""
	}
	for _, p := range []string{"src/main.rs", "src/bin"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(p))); err == nil {
			return ""
		}
	}
	return "Rust library crate (no binary target)"
}

// runScripts are the package.json scripts that start a program.
var runScripts = regexp.MustCompile(`^(start|serve|server|dev|develop|preview)([:._-].*)?$`)

// notAJSService reports a package.json that describes a library and has
// nothing to run: it is written for others to import (exports, types or
// peerDependencies) and has no start, serve or dev script
// and no bin. Such a folder (an ESLint plugin, an icon set, a shared
// component package) is part of the app above it. Only folders whose single
// build file is the package.json are judged; one with a Dockerfile or
// another manifest stays a service, and so does a bare package.json.
func notAJSService(manifest []byte) string {
	var pkg struct {
		Name    string                     `json:"name"`
		Deps    map[string]json.RawMessage `json:"dependencies"`
		Scripts map[string]json.RawMessage `json:"scripts"`
		Bin     json.RawMessage            `json:"bin"`
		Exports json.RawMessage            `json:"exports"`
		Types   json.RawMessage            `json:"types"`
		Typings json.RawMessage            `json:"typings"`
		Peers   map[string]json.RawMessage `json:"peerDependencies"`
	}
	if len(manifest) == 0 || json.Unmarshal(manifest, &pkg) != nil {
		return ""
	}
	set := func(r json.RawMessage) bool { return len(r) > 0 && string(r) != "null" }
	if pkg.Name == "" && len(pkg.Scripts) == 0 && len(pkg.Deps) == 0 && !set(pkg.Bin) {
		return "package.json stub (no name, scripts or dependencies)"
	}
	if set(pkg.Bin) {
		return ""
	}
	for name := range pkg.Scripts {
		if runScripts.MatchString(name) {
			return ""
		}
	}
	if set(pkg.Exports) || set(pkg.Types) || set(pkg.Typings) || len(pkg.Peers) > 0 {
		return "JS library package (nothing to run)"
	}
	return ""
}

// hiddenDir reports a path with a dot folder in it (.devcontainer, .docker,
// .github): editor, CI and dev tooling, never a deployed service.
func hiddenDir(rel string) bool {
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if len(part) > 1 && part[0] == '.' && part != ".." {
			return true
		}
	}
	return false
}

var exampleDirs = map[string]bool{"examples": true, "example": true, "samples": true, "sample": true, "demos": true, "quickstarts": true, "quickstart": true, "tutorials": true, "playground": true, "playgrounds": true}

// underExampleDir reports a folder below an examples directory that is
// itself below the repo root: sample apps that use the system. A repo
// whose services all sit under examples/ keeps them (see keepOnlyExamples).
func underExampleDir(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for _, p := range parts[:len(parts)-1] {
		if exampleDirs[strings.ToLower(p)] {
			return true
		}
	}
	return false
}

// UnderExampleDir is underExampleDir for readers.
func UnderExampleDir(root, path string) bool { return underExampleDir(root, path) }
