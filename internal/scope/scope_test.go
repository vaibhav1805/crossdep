package scope

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSecretFiles(t *testing.T) {
	for _, n := range []string{".env", ".env.production", "prod.env", "tls.key", "id_rsa", "db-secret.yaml", ".npmrc", "terraform.tfstate"} {
		if !IsSecretFile(n) {
			t.Errorf("%s should be secret", n)
		}
	}
	for _, n := range []string{".env.example", ".env.sample", "values.yaml", "application.properties"} {
		if IsSecretFile(n) {
			t.Errorf("%s should be readable", n)
		}
	}
}

func TestDiscovery(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "package.json"), `{"name":"monorepo"}`)
	write(t, filepath.Join(root, "svc", "a", "go.mod"), "module example.com/team/a-svc/v2\n")
	write(t, filepath.Join(root, "svc", "b", "package.json"), `{"name":"@acme/b"}`)
	write(t, filepath.Join(root, "svc", "b", ".env"), "X=1")
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.Services) != 2 {
		t.Fatalf("monorepo root must not be a service: %+v", sc.Services)
	}
	a := sc.Owner(filepath.Join(root, "svc", "a", "main.go"))
	if a == nil || a.Name != "a" {
		t.Fatalf("owner: %+v", a)
	}
	if len(a.Aliases) < 2 || a.Aliases[1] != "a-svc" {
		t.Fatalf("go module alias should skip the /v2 suffix: %v", a.Aliases)
	}
	for _, f := range sc.Files {
		if filepath.Base(f.Abs) == ".env" {
			t.Fatal(".env must not be listed")
		}
	}
	if len(sc.Skipped) != 1 {
		t.Fatalf("skipped: %v", sc.Skipped)
	}
}
