package scope

import (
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
