package scope

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func TestServiceNaming(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "src", "cartservice", "src", "cartservice.csproj"), `<Project Sdk="Microsoft.NET.Sdk.Web"/>`)
	write(t, filepath.Join(root, "src", "cartservice", "tests", "cartservice.tests.csproj"), "<Project/>")
	write(t, filepath.Join(root, "src", "checkout", "Dockerfile"), "FROM scratch")
	write(t, filepath.Join(root, "src", "checkout", "genproto", "Dockerfile"), "FROM scratch")
	write(t, filepath.Join(root, "src", "pyapp", "pyproject.toml"), "[project]\nname = \"py-app\"\n")
	write(t, filepath.Join(root, "src", "java", "pom.xml"), "<project><artifactId>java-svc</artifactId></project>")
	write(t, filepath.Join(root, "node_modules", "x", "package.json"), `{"name":"x"}`)
	write(t, filepath.Join(root, "src", "web", "obj", "Dockerfile"), "FROM scratch")
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]*Service{}
	for _, s := range sc.Services {
		names[s.Name] = s
	}
	cart := names["cartservice"]
	if cart == nil || filepath.Base(cart.Path) != "src" {
		t.Fatalf("a generic src folder takes its parent's name: %+v", sc.Services)
	}
	if _, ok := names["checkout"]; !ok {
		t.Fatalf("a generated genproto folder must not hide its parent service: %v", keys(names))
	}
	if _, ok := names["tests"]; ok {
		t.Fatal("test folders are not services")
	}
	if _, ok := names["genproto"]; ok {
		t.Fatal("generated folders are not services")
	}
	if names["pyapp"] == nil || names["pyapp"].Aliases[0] != "py-app" {
		t.Fatalf("pyproject name alias: %+v", names["pyapp"])
	}
	if names["java"] == nil || names["java"].Aliases[0] != "java-svc" {
		t.Fatalf("maven artifactId alias: %+v", names["java"])
	}
	if names["x"] != nil || names["obj"] != nil {
		t.Fatalf("node_modules and obj are skipped: %v", keys(names))
	}
	for _, f := range sc.Files {
		if f.Rel == "src/cartservice/tests/cartservice.tests.csproj" {
			return // files in test folders are still readable
		}
	}
	t.Fatal("test folder files should still be listed")
}

func TestCsprojAlias(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "svc", "basket", "Basket.Api.csproj"), `<Project Sdk="Microsoft.NET.Sdk.Web"/>`)
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.Services) != 1 || !contains(sc.Services[0].Aliases, "Basket.Api") {
		t.Fatalf("csproj stem is an alias: %+v", sc.Services)
	}
}

func TestOneNestedServiceIsKept(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "api", "go.mod"), "module api\n")
	write(t, filepath.Join(root, "api", "worker", "Dockerfile"), "FROM scratch")
	write(t, filepath.Join(root, "mono", "package.json"), `{"name":"mono"}`)
	write(t, filepath.Join(root, "mono", "a", "package.json"), `{"name":"a"}`)
	write(t, filepath.Join(root, "mono", "b", "package.json"), `{"name":"b"}`)
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sc.Services {
		got = append(got, s.Name)
	}
	if !contains(got, "worker") || !contains(got, "a") || !contains(got, "b") || contains(got, "mono") {
		t.Fatalf("one nested service keeps its parent, two make it a workspace: %v", got)
	}
	// "api" is a generic name, so the service at root/api is named after the root folder.
	if len(got) != 4 {
		t.Fatalf("services: %v", got)
	}
}

func TestConfigServicesAndIgnore(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "crossdep.yaml"), "services:\n  - {name: billing, path: legacy/billing, aliases: [bill]}\n  - {name: ghost, path: nowhere}\nignore: [\"examples/**\", \"*.tmp\"]\n")
	write(t, filepath.Join(root, "legacy", "billing", "Makefile"), "all:\n")
	write(t, filepath.Join(root, "examples", "demo", "go.mod"), "module demo\n")
	write(t, filepath.Join(root, "notes.tmp"), "x")
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.Services) != 1 || sc.Services[0].Name != "billing" || !sc.Services[0].Declared || sc.Services[0].Aliases[0] != "bill" {
		t.Fatalf("declared service only: %+v", sc.Services)
	}
	for _, f := range sc.Files {
		if f.Rel == "notes.tmp" || f.Rel == "examples/demo/go.mod" {
			t.Fatalf("ignored file listed: %s", f.Rel)
		}
	}
	if _, err := New([]string{root}, filepath.Join(root, "missing.yaml")); err == nil {
		t.Fatal("a missing config path is an error")
	}
	write(t, filepath.Join(root, "bad.yaml"), "services: [unclosed\n")
	if _, err := New([]string{root}, filepath.Join(root, "bad.yaml")); err == nil {
		t.Fatal("bad YAML in the config is an error")
	}
	if _, err := New([]string{filepath.Join(root, "notes.tmp")}, ""); err == nil {
		t.Fatal("a file is not a scan root")
	}
	if _, err := New([]string{filepath.Join(root, "nope")}, ""); err == nil {
		t.Fatal("a missing root is an error")
	}
}

func TestSymlinksAreNotFollowed(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	write(t, filepath.Join(outside, "go.mod"), "module outside\n")
	write(t, filepath.Join(root, "a", "go.mod"), "module a\n")
	if err := os.Symlink(filepath.Join(outside, "go.mod"), filepath.Join(root, "a", "linked.mod")); err != nil {
		t.Skip("symlinks unsupported")
	}
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range sc.Files {
		if filepath.Base(f.Abs) == "linked.mod" {
			t.Fatal("symlinked file listed")
		}
	}
}

func TestReadCaps(t *testing.T) {
	root := t.TempDir()
	big := make([]byte, 9<<20)
	write(t, filepath.Join(root, "big.json"), string(big))
	if _, err := ReadExternal(filepath.Join(root, "big.json"), 1<<20); err == nil {
		t.Fatal("over the cap must fail")
	}
	if b, err := ReadExternal(filepath.Join(root, "big.json"), 16<<20); err != nil || len(b) != len(big) {
		t.Fatal("under the cap reads whole", err)
	}
	if _, err := (&Scope{}).Read(File{Abs: filepath.Join(root, "big.json")}); err == nil {
		t.Fatal("files over MaxFileSize are refused")
	}
	write(t, filepath.Join(root, ".env"), "X=1")
	if _, err := (&Scope{}).Read(File{Abs: filepath.Join(root, ".env")}); err == nil {
		t.Fatal("secret files are refused even when asked for directly")
	}
	if _, err := ReadExternal(filepath.Join(root, ".env"), 1<<20); err == nil {
		t.Fatal("secret files are refused on the command line too")
	}
	if got := Lines([]byte("a\r\nb\nc")); len(got) != 3 || got[0] != "a" {
		t.Fatalf("lines: %q", got)
	}
}

func keys(m map[string]*Service) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func TestNestedFolderNamedAfterParentJoinsIt(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "ratings", "Dockerfile"), "FROM php")
	write(t, filepath.Join(root, "ratings", "html", "composer.json"), `{"name":"shop/ratings-api"}`)
	write(t, filepath.Join(root, "ratings", "html", "src", "Kernel.php"), "<?php\n")
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.Services) != 1 || sc.Services[0].Name != "ratings" || sc.Services[0].Path != filepath.Join(root, "ratings") {
		t.Fatalf("ratings/html takes its name from ratings and belongs to it: %+v", sc.Services)
	}
	if o := sc.Owner(filepath.Join(root, "ratings", "html", "src", "Kernel.php")); o == nil || o.Name != "ratings" {
		t.Fatalf("owner of the nested file: %+v", o)
	}
}

// TestNotServices keeps libraries, test projects, tool modules and base images
// out of the service list (issue 8).
func TestNotServices(t *testing.T) {
	root := t.TempDir()
	web := `<Project Sdk="Microsoft.NET.Sdk.Web"/>`
	write(t, filepath.Join(root, "src", "Basket.API", "Basket.API.csproj"), web)
	write(t, filepath.Join(root, "src", "OrderProcessor", "OrderProcessor.csproj"), `<Project Sdk="Microsoft.NET.Sdk.Worker"/>`)
	write(t, filepath.Join(root, "src", "ClientApp", "ClientApp.csproj"), `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><OutputType>Exe</OutputType></PropertyGroup></Project>`)
	write(t, filepath.Join(root, "src", "EventBus", "EventBus.csproj"), `<Project Sdk="Microsoft.NET.Sdk"/>`)
	write(t, filepath.Join(root, "src", "Shop.AppHost", "Shop.AppHost.csproj"), `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><OutputType>Exe</OutputType></PropertyGroup><ItemGroup><PackageReference Include="Aspire.Hosting.AppHost"/></ItemGroup></Project>`)
	write(t, filepath.Join(root, "src", "Basket.Checks", "Basket.Checks.csproj"), `<Project Sdk="MSTest.Sdk"/>`)
	write(t, filepath.Join(root, "test", "telemetry", "package.json"), `{"name":"telemetry"}`)
	write(t, filepath.Join(root, "e2e-tests", "package.json"), `{"name":"e2e"}`)
	write(t, filepath.Join(root, "internal", "tools", "go.mod"), "module example.com/tools\n")
	write(t, filepath.Join(root, "internal", "tools", "tools.go"), "//go:build tools\n\npackage tools\n")
	write(t, filepath.Join(root, "libs", "entities", "pom.xml"), `<project><artifactId>entities</artifactId><packaging>jar</packaging></project>`)
	write(t, filepath.Join(root, "svc", "auth", "pom.xml"), `<project><artifactId>auth</artifactId><packaging>war</packaging><dependencies><dependency><artifactId>entities</artifactId></dependency></dependencies></project>`)
	write(t, filepath.Join(root, "svc", "auth", "Dockerfile"), "FROM acme/shop-base:latest\n")
	write(t, filepath.Join(root, "utilities", "dockerbase", "Dockerfile"), "FROM tomcat:10\n")
	write(t, filepath.Join(root, "utilities", "database", "Dockerfile"), "FROM mariadb:10\n")
	write(t, filepath.Join(root, "utilities", "dockerbase", "pom.xml"), `<project><artifactId>dockerbase</artifactId><packaging>pom</packaging></project>`)
	sc, err := New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range sc.Services {
		names = append(names, s.Name)
	}
	want := []string{"Basket.API", "ClientApp", "OrderProcessor", "auth", "database"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("services %v, want %v; kept out: %v", names, want, sc.NotServices)
	}
	if len(sc.NotServices) != 6 {
		t.Errorf("not-services report: %v", sc.NotServices)
	}
}

// A committed env file is read only as a plain file inside the repo, and
// short secret keys are dropped with the long ones.
func TestReadEnvFileStaysInRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside.env")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(repo, 0o755))
	must(os.WriteFile(outside, []byte("CACHE_URL=redis://cache:6379\n"), 0o644))
	must(os.WriteFile(filepath.Join(repo, "app.env"), []byte("CACHE_URL=redis://cache:6379\nDB_PASS=hunter2\nREDIS_PWD=hunter3\n"), 0o644))
	must(os.Symlink(outside, filepath.Join(repo, "link.env")))
	for _, args := range [][]string{{"init", "-q"}, {"add", "app.env", "link.env"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "x"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	ReadCommittedEnv = true
	defer func() { ReadCommittedEnv = false }()
	root := &Root{Path: repo}
	s := &Scope{}

	data, err := s.ReadEnvFile(File{Abs: filepath.Join(repo, "app.env"), Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hunter") || !strings.Contains(string(data), "cache:6379") {
		t.Errorf("committed env read wrong: %q", data)
	}
	if _, err := s.ReadEnvFile(File{Abs: filepath.Join(repo, "link.env"), Root: root}); err == nil {
		t.Error("a committed symlink to a file outside the repo was read")
	}
	if _, err := s.ReadEnvFile(File{Abs: outside, Root: root}); err == nil {
		t.Error("an env file outside the repo was read")
	}
	ReadCommittedEnv = false
	if _, err := s.ReadEnvFile(File{Abs: filepath.Join(repo, "app.env"), Root: root}); err == nil {
		t.Error("the env file was read with the flag off")
	}
}
