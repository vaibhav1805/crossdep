package main

import (
	"bytes"
	"github.com/vaibhav1805/crossdep/internal/scope"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/store"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, s := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func allEdges(t *testing.T, db string) []string {
	t.Helper()
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.DB.Query(`SELECT from_id, to_id FROM edges`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a, b string
		_ = rows.Scan(&a, &b)
		out = append(out, a+"->"+b)
	}
	sort.Strings(out)
	return out
}

// A deployment repo's service is the source repo's service only when a
// deployment file points at that repo: by the image it publishes
// (acme/relay, acme/gotrue from the auth repo's release workflow) or by a
// variable named after it ($RELAY_IMAGE). The source repo's own compose
// file, which runs it alone for development, then adds nothing.
func TestDeploymentJoinsSourceRepoByImage(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, filepath.Join(dir, "selfhosted"), map[string]string{
		"docker-compose.yml": `services:
  relay:
    image: "$RELAY_IMAGE"
    environment:
      KAFKA_URL: kafka://kafka:9092
  auth:
    image: acme/gotrue:v2
    environment:
      DB_HOST: db
  kafka:
    image: confluentinc/cp-kafka:7
  db:
    image: postgres:16
`,
	})
	writeTree(t, filepath.Join(dir, "relay"), map[string]string{
		"Dockerfile":         "FROM rust\n",
		"Cargo.toml":         "[package]\nname = \"relay\"\n",
		"src/main.rs":        "fn main() {}\n",
		"docker-compose.yml": "services:\n  relay:\n    build: .\n    environment:\n      KAFKA_URL: kafka://devkafka:9092\n  devkafka:\n    image: confluentinc/cp-kafka:7\n",
	})
	writeTree(t, filepath.Join(dir, "auth"), map[string]string{
		"Dockerfile":                    "FROM golang\n",
		"go.mod":                        "module github.com/acme/auth\n",
		".github/workflows/publish.yml": "jobs:\n  publish:\n    steps:\n      - with:\n          images: |\n            acme/gotrue\n            ghcr.io/acme/gotrue\n",
	})
	db := scanPaths(t, filepath.Join(dir, "selfhosted"), filepath.Join(dir, "relay"), filepath.Join(dir, "auth"))
	got := strings.Join(allEdges(t, db), " ")
	for _, want := range []string{"relay->kafka", "auth->db"} {
		if !strings.Contains(" "+got+" ", " "+want+" ") {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	for _, bad := range []string{"selfhosted/relay", "selfhosted/auth", "devkafka"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %s in %s", bad, got)
		}
	}
}

// With no such pointer, services of the same name in two repos stay apart.
func TestSameNameWithoutPointerStaysApart(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, filepath.Join(dir, "selfhosted"), map[string]string{
		"docker-compose.yml": "services:\n  relay:\n    image: relay-local\n    environment:\n      KAFKA_URL: kafka://kafka:9092\n  kafka:\n    image: confluentinc/cp-kafka:7\n",
	})
	writeTree(t, filepath.Join(dir, "other"), map[string]string{
		"relay/Dockerfile": "FROM rust\n",
		"api/Dockerfile":   "FROM rust\n",
	})
	db := scanPaths(t, filepath.Join(dir, "selfhosted"), filepath.Join(dir, "other"))
	got := strings.Join(allEdges(t, db), " ")
	if !strings.Contains(got, "selfhosted/relay->kafka") {
		t.Errorf("want selfhosted/relay->kafka, got %s", got)
	}
}

// getlago/api is the repo lago-api. The services that run its image under
// other commands are services of their own, and a compose "pdf" is not
// merged into a compose "pdf-worker" for looking alike.
func TestSharedImageJoinsOnceAndKeepsWorkersApart(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, filepath.Join(dir, "lago"), map[string]string{
		"docker-compose.yml": `services:
  api:
    image: getlago/api:v1
    environment:
      DATABASE_URL: postgresql://lago@db:5432/lago
      LAGO_PDF_URL: http://pdf:3000
  api-worker:
    image: getlago/api:v1
    command: ["./worker.sh"]
    environment:
      DATABASE_URL: postgresql://lago@db:5432/lago
      LAGO_PDF_URL: http://pdf:3000
  pdf-worker:
    image: getlago/api:v1
    command: ["./pdf.sh"]
    environment:
      DATABASE_URL: postgresql://lago@db:5432/lago
  pdf:
    image: acme/gotenberg:8
  db:
    image: postgres:16
`,
	})
	writeTree(t, filepath.Join(dir, "lago-api"), map[string]string{
		"Dockerfile": "FROM ruby\n",
		"Gemfile":    "source 'https://rubygems.org'\n",
	})
	db := scanPaths(t, filepath.Join(dir, "lago"), filepath.Join(dir, "lago-api"))
	got := " " + strings.Join(allEdges(t, db), " ") + " "
	for _, want := range []string{"lago-api->db", "lago-api->pdf", "api-worker->db", "api-worker->pdf", "pdf-worker->db"} {
		if !strings.Contains(got, " "+want+" ") {
			t.Errorf("missing %s in%s", want, got)
		}
	}
	if strings.Contains(got, " pdf->db ") || strings.Contains(got, "lago/api->") {
		t.Errorf("services merged or left unjoined:%s", got)
	}
}

// An env file that git tracks is read only with --committed-env, and never
// its secret-looking keys.
func TestCommittedEnvIsOptIn(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "platform")
	writeTree(t, dir, map[string]string{
		"docker-compose.yml": "services:\n  api:\n    image: acme/api:1\n    env_file: backend.env\n  cache:\n    image: valkey/valkey:8\n  vault:\n    image: acme/vault:1\n",
		"backend.env":        "CACHE_URL=redis://user:hunter2@cache:6379/0\nVAULT_TOKEN=http://vault:8200\n",
	})
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git: %v %s", err, out)
		}
	}
	if got := allEdges(t, scanPaths(t, dir)); len(got) != 0 {
		t.Errorf("env file read without the flag: %v", got)
	}
	// An env file git does not track is refused even with the flag.
	loose := filepath.Join(t.TempDir(), "loose")
	writeTree(t, loose, map[string]string{
		"docker-compose.yml": "services:\n  api:\n    image: acme/api:1\n    env_file: backend.env\n  cache:\n    image: valkey/valkey:8\n",
		"backend.env":        "CACHE_URL=redis://cache:6379/0\n",
	})
	var lout bytes.Buffer
	ldb := filepath.Join(t.TempDir(), "l.db")
	if err := run([]string{"scan", "--committed-env", "--db", ldb, loose}, &lout); err != nil {
		t.Fatal(err)
	}
	scope.ReadCommittedEnv = false
	if got := allEdges(t, ldb); len(got) != 0 {
		t.Errorf("untracked env file was read: %v", got)
	}
	db := filepath.Join(t.TempDir(), "x.db")
	var out bytes.Buffer
	if err := run([]string{"scan", "--committed-env", "--db", db, dir}, &out); err != nil {
		t.Fatal(err)
	}
	scope.ReadCommittedEnv = false
	// CACHE_URL is read; the VAULT_TOKEN line is dropped whole, so no link to vault.
	if got := strings.Join(allEdges(t, db), " "); got != "api->cache" {
		t.Errorf("with the flag: %q", got)
	}
	data, _ := os.ReadFile(db)
	if bytes.Contains(data, []byte("hunter2")) {
		t.Errorf("a credential reached the database")
	}
}
