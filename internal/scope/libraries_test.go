package scope

import (
	"path/filepath"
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
