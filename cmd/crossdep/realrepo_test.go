package main

// Real-data tests. They scan public multi-service repos cloned at a pinned
// commit and check dependencies documented by those projects. They are
// skipped unless the clone paths are set, so `go test ./...` stays offline.
// .github/workflows/real-data.yml clones the repos, runs Graphify and
// code-review-graph in them, and sets these variables:
//
//	CROSSDEP_REAL_MICROSERVICES_DEMO  GoogleCloudPlatform/microservices-demo @ d2e4dbdd50def1eb3afd8a73e0900628fd95fa53
//	CROSSDEP_REAL_OTEL_DEMO           open-telemetry/opentelemetry-demo     @ bc82e79f8e7224c4604e9f6bf1df2d81cd471d73
//	CROSSDEP_REAL_TRAIN_TICKET        FudanSELab/train-ticket               @ 313886e99befb94be6cd45f085c98e0019f59829
//	CROSSDEP_REAL_ROBOT_SHOP          instana/robot-shop                    @ 55292e2199f2fb00a165b1f7d3045fe7f8922038
//	CROSSDEP_REAL_PETCLINIC           spring-petclinic/spring-petclinic-microservices @ 13ada3ceb08d51569ce8a0fbb20f34ca64a6ef8c
//
// testdata/real/*.yaml holds the expected edges for each repo (accuracy_test.go).

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func realRepo(t *testing.T, env string) string {
	t.Helper()
	p := os.Getenv(env)
	if p == "" {
		t.Skipf("%s not set; see .github/workflows/real-data.yml", env)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("%s=%s: %v", env, p, err)
	}
	return p
}

type scanResult struct {
	db    string
	notes []string
}

func scanReal(t *testing.T, root string) scanResult {
	t.Helper()
	db := filepath.Join(t.TempDir(), "real.db")
	var res struct {
		Summary struct {
			Services int      `json:"services"`
			Notes    []string `json:"notes"`
			Warnings []string `json:"warnings"`
		} `json:"summary"`
	}
	runJSON(t, &res, "scan", root, "--db", db)
	t.Logf("services=%d notes=%v warnings=%v", res.Summary.Services, res.Summary.Notes, res.Summary.Warnings)
	return scanResult{db: db, notes: res.Summary.Notes}
}

func direct(t *testing.T, db, svc string, downstream bool) []string {
	t.Helper()
	cmd := "deps"
	if !downstream {
		cmd = "dependents"
	}
	var res struct {
		Deps       []hop `json:"deps"`
		Dependents []hop `json:"dependents"`
	}
	runJSON(t, &res, cmd, svc, "--db", db)
	hs := append(res.Deps, res.Dependents...)
	var out []string
	for _, h := range hs {
		if h.Via == "" {
			out = append(out, h.Node)
		}
	}
	sort.Strings(out)
	return out
}

func wantAll(t *testing.T, label string, got []string, want ...string) {
	t.Helper()
	have := map[string]bool{}
	for _, g := range got {
		have[g] = true
	}
	for _, w := range want {
		if !have[w] {
			t.Errorf("%s: missing %s (got %v)", label, w, got)
		}
	}
}

func TestRealMicroservicesDemo(t *testing.T) {
	root := realRepo(t, "CROSSDEP_REAL_MICROSERVICES_DEMO")
	r := scanReal(t, root)
	// The architecture diagram in the project's README.
	wantAll(t, "frontend deps", direct(t, r.db, "frontend", true),
		"adservice", "cartservice", "checkoutservice", "currencyservice", "productcatalogservice", "recommendationservice", "shippingservice")
	wantAll(t, "checkoutservice deps", direct(t, r.db, "checkoutservice", true),
		"cartservice", "currencyservice", "emailservice", "paymentservice", "productcatalogservice", "shippingservice")
	wantAll(t, "recommendationservice deps", direct(t, r.db, "recommendationservice", true), "productcatalogservice")
	wantAll(t, "cartservice deps", direct(t, r.db, "cartservice", true), "redis-cart")
	wantAll(t, "loadgenerator deps", direct(t, r.db, "loadgenerator", true), "frontend")
	wantAll(t, "productcatalogservice dependents", direct(t, r.db, "productcatalogservice", false),
		"checkoutservice", "frontend", "recommendationservice")

	var nodes []struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}
	runJSON(t, &nodes, "services", "--db", r.db)
	kinds := map[string]string{}
	for _, n := range nodes {
		kinds[n.ID] = n.Kind
	}
	if kinds["redis-cart"] != "cache" {
		t.Errorf("redis-cart should be a cache: %q", kinds["redis-cart"])
	}
	for _, bad := range []string{"src", "onlineboutique", "http2", "information", "genproto", "tests"} {
		if _, ok := kinds[bad]; ok {
			t.Errorf("%q must not be a node", bad)
		}
	}
	checkCodeGraphNotes(t, root, r.notes)
}

func TestRealOpenTelemetryDemo(t *testing.T) {
	root := realRepo(t, "CROSSDEP_REAL_OTEL_DEMO")
	r := scanReal(t, root)
	// The project's architecture page, address env and code. The frontend
	// gets quotes through shipping's /get-quote, so it has no quote edge;
	// its depends_on quote only orders startup (issue 6).
	wantAll(t, "checkout deps", direct(t, r.db, "checkout", true),
		"cart", "currency", "email", "kafka", "payment", "product-catalog", "shipping")
	wantAll(t, "frontend deps", direct(t, r.db, "frontend", true),
		"ad", "cart", "checkout", "currency", "product-catalog", "recommendation", "shipping")
	var nodes []struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}
	runJSON(t, &nodes, "services", "--db", r.db)
	kinds := map[string]string{}
	for _, n := range nodes {
		kinds[n.ID] = n.Kind
	}
	if kinds["valkey-cart"] != "cache" {
		t.Errorf("valkey-cart should be a cache: %q", kinds["valkey-cart"])
	}
	checkCodeGraphNotes(t, root, r.notes)
}

// checkCodeGraphNotes checks that graphs built in the clone were read and
// placed in services. Both demos talk only over gRPC/HTTP, so zero
// cross-service code links is the right answer there.
func checkCodeGraphNotes(t *testing.T, root string, notes []string) {
	t.Helper()
	all := strings.Join(notes, "\n")
	for dir, reader := range map[string]string{"graphify-out/graph.json": "graphify", ".code-review-graph/graph.db": "code-review-graph"} {
		if _, err := os.Stat(filepath.Join(root, dir)); err != nil {
			t.Logf("%s not built; skipping its check", dir)
			continue
		}
		if !strings.Contains(all, reader+" ") || strings.Contains(all, reader+" "+filepath.Base(filepath.Dir(dir))+"/"+filepath.Base(dir)+": 0 code links") {
			t.Errorf("%s output was not read: %s", reader, all)
		}
		if strings.Contains(all, " 0 inside known services") {
			t.Errorf("%s links matched no service: %s", reader, all)
		}
	}
}
