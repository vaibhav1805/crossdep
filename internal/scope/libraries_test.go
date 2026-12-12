package scope

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Library crates and packages are not services: only what builds a program
// is (getsentry/relay has 40 relay-* crates and one relay binary;
// getsentry/sentry keeps ESLint plugins and icon sets beside the app).
func TestLibraryCratesAndPackagesAreNotServices(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "Cargo.toml"), "[workspace]\nmembers = [\"relay\", \"relay-kafka\", \"tools/gen\"]\n")
	write(t, filepath.Join(root, "relay", "Cargo.toml"), "[package]\nname = \"relay\"\n")
	write(t, filepath.Join(root, "relay", "src", "main.rs"), "fn main() {}\n")
	write(t, filepath.Join(root, "relay-kafka", "Cargo.toml"), "[package]\nname = \"relay-kafka\"\n")
	write(t, filepath.Join(root, "relay-kafka", "src", "lib.rs"), "pub fn x() {}\n")
	write(t, filepath.Join(root, "scheduler", "Cargo.toml"), "[package]\nname = \"scheduler\"\n\n[[bin]]\nname = \"scheduler\"\npath = \"src/run.rs\"\n")
	write(t, filepath.Join(root, "in-docker", "Cargo.toml"), "[package]\nname = \"in-docker\"\n")
	write(t, filepath.Join(root, "in-docker", "Dockerfile"), "FROM rust\n")
	write(t, filepath.Join(root, "web", "package.json"), `{"name":"@acme/web","scripts":{"start":"node server.js"}}`)
	write(t, filepath.Join(root, "plain", "package.json"), `{"name":"@acme/plain"}`)
	write(t, filepath.Join(root, "icons", "package.json"), `{"name":"@acme/icons","exports":{".":"./index.ts"},"scripts":{"test":"jest"}}`)
	write(t, filepath.Join(root, "eslint-plugin", "package.json"), `{"name":"eslint-plugin-acme","peerDependencies":{"eslint":"*"}}`)
	write(t, filepath.Join(root, "cli", "package.json"), `{"name":"acme-cli","types":"index.d.ts","bin":{"acme":"cli.js"}}`)
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, s := range sc.Services {
		got[s.Name] = true
	}
	for _, want := range []string{"relay", "scheduler", "in-docker", "web", "plain", "cli"} {
		if !got[want] {
			t.Errorf("%s should be a service: %v", want, got)
		}
	}
	for _, not := range []string{"relay-kafka", "icons", "eslint-plugin", filepath.Base(root)} {
		if got[not] {
			t.Errorf("%s should not be a service: %v", not, got)
		}
	}
	if len(sc.NotServices) < 3 {
		t.Errorf("reasons should be recorded: %v", sc.NotServices)
	}
}

// Programs under tools/, fuzz/ and loadtest/ are run by developers, not
// deployed; a package.json with no name, scripts or dependencies is a stub.
func TestToolFoldersAndStubsAreNotServices(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "core", "Dockerfile"), "FROM x\n")
	write(t, filepath.Join(root, "jobs", "Dockerfile"), "FROM x\n")
	write(t, filepath.Join(root, "tools", "mockery", "Dockerfile"), "FROM x\n")
	write(t, filepath.Join(root, "tools", "gen", "go.mod"), "module example.com/gen\n")
	write(t, filepath.Join(root, "fuzz", "Cargo.toml"), "[package]\nname = \"fuzz\"\n\n[[bin]]\nname = \"f\"\n")
	write(t, filepath.Join(root, "loadtest", "console", "package.json"), `{"name":"console","scripts":{"start":"node ."}}`)
	write(t, filepath.Join(root, "build-utils", "package.json"), `{"type":"module"}`)
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sc.Services {
		got = append(got, s.Name)
	}
	if len(got) != 2 || got[0] != "core" || got[1] != "jobs" {
		t.Errorf("services: %v (not services: %v)", got, sc.NotServices)
	}
}

// A folder built into an image from its own sources stays a service when
// packages sit inside it; hidden and example folders are never services.
func TestServiceWithPackagesInside(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "api", "Dockerfile"), "FROM python\n")
	write(t, filepath.Join(root, "api", "pyproject.toml"), "[project]\nname = \"api\"\n")
	write(t, filepath.Join(root, "api", "providers", "vdb-a", "pyproject.toml"), "[project]\nname = \"vdb-a\"\n")
	write(t, filepath.Join(root, "api", "providers", "vdb-b", "pyproject.toml"), "[project]\nname = \"vdb-b\"\n")
	write(t, filepath.Join(root, "web", "Dockerfile"), "FROM node\n")
	write(t, filepath.Join(root, ".devcontainer", "Dockerfile"), "FROM x\n")
	write(t, filepath.Join(root, "examples", "todo", "package.json"), `{"name":"todo","scripts":{"start":"next"}}`)
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sc.Services {
		got = append(got, filepath.Base(s.Path))
	}
	if strings.Join(got, ",") != "api,web" {
		t.Errorf("services: %v (not services: %v)", got, sc.NotServices)
	}
}

// apps/api beside apps/web and apps/live is "api"; a lone api folder is
// named after its parent.
func TestGenericFolderNameWithSiblings(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"apps/api", "apps/web", "apps/live", "billing/api"} {
		write(t, filepath.Join(root, d, "Dockerfile"), "FROM x\n")
	}
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sc.Services {
		got = append(got, s.Name)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "api,billing,live,web" {
		t.Errorf("services: %v", got)
	}
}
