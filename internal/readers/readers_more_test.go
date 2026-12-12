package readers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

func read(t *testing.T, r Reader, sc *scope.Scope) *model.Batch {
	t.Helper()
	b, err := r.Read(context.Background(), sc)
	if err != nil {
		t.Fatalf("%s: %v", r.Name(), err)
	}
	return b
}

func fact(b *model.Batch, name string) *model.ServiceFact {
	for i, f := range b.Services {
		if f.Name == name {
			return &b.Services[i]
		}
	}
	return nil
}

func hasAlias(aliases []model.Alias, alias, service string) bool {
	for _, a := range aliases {
		if a.Alias == alias && a.Service == service {
			return true
		}
	}
	return false
}

func noEvidenceTo(t *testing.T, b *model.Batch, to string) {
	t.Helper()
	for _, e := range b.Evidence {
		if e.To == to {
			t.Fatalf("unexpected evidence to %q: %+v", to, e)
		}
	}
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// --- contracts -----------------------------------------------------------------

func TestOpenAPIProviderAndClientCopy(t *testing.T) {
	sc := setup(t, map[string]string{
		"orders/go.mod":                   "module orders\n",
		"orders/openapi.yaml":             "openapi: 3.0.0\ninfo: {title: Orders API, version: '1'}\nservers:\n  - url: http://orders.internal:8080/v1\n  - url: http://localhost:8080\npaths: {}\n",
		"web/package.json":                `{"name":"web"}`,
		"web/clients/orders/openapi.yaml": "openapi: 3.0.0\ninfo: {title: orders, version: '1'}\npaths: {}\n",
		"web/specs/billing.yaml":          "openapi: 3.1.0\ninfo: {title: B, version: '1', x-service-name: billing}\npaths: {}\n",
		"swagger.json":                    `{"swagger":"2.0","info":{"title":"x","version":"1"},"paths":{}}`,
	})
	b := read(t, Contracts{}, sc)
	f := fact(b, "orders")
	if f == nil || !hasAlias(f.Aliases, "orders.internal", "orders") || !hasAlias(f.Aliases, "Orders API", "orders") {
		t.Fatalf("provider facts: %+v", b.Services)
	}
	if hasAlias(f.Aliases, "localhost", "orders") {
		t.Fatal("localhost server must not be an alias")
	}
	if e := find(b, "web", "orders", model.EdgeHTTP); e == nil || e.Kind != model.Declared {
		t.Fatalf("client copy should give web -> orders: %+v", b.Evidence)
	}
	if find(b, "web", "billing", model.EdgeHTTP) == nil {
		t.Fatalf("x-service-name in another service's folder means web consumes billing: %+v", b.Evidence)
	}
	if len(b.Warnings) != 1 || !strings.Contains(b.Warnings[0], "no owning service") {
		t.Fatalf("an unowned contract with no x-service-name should warn: %v", b.Warnings)
	}
}

func TestAsyncAPIv3(t *testing.T) {
	sc := setup(t, map[string]string{
		"pay/go.mod": "module pay\n",
		"pay/asyncapi.yaml": `asyncapi: 3.0.0
info: {title: pay, version: '1'}
channels:
  created: {address: payment.created}
  orders: {}
operations:
  sendCreated: {action: send, channel: {$ref: '#/channels/created'}}
  onOrder: {action: receive, channel: {$ref: '#/channels/orders'}}
`,
	})
	b := read(t, Contracts{}, sc)
	if find(b, "pay", "payment.created", model.EdgePublish) == nil {
		t.Fatalf("send uses the channel address: %+v", b.Evidence)
	}
	if find(b, "pay", "orders", model.EdgeConsume) == nil {
		t.Fatalf("receive falls back to the channel name: %+v", b.Evidence)
	}
}

func TestProtoSharedCopiesAndClients(t *testing.T) {
	demo := "syntax = \"proto3\";\npackage hipstershop;\nservice CartService {\n rpc Add(A) returns (B) {}\n}\nservice AdService {\n rpc Get(A) returns (B) {}\n}\nservice ShippingService {}\n"
	sc := setup(t, map[string]string{
		"cartservice/go.mod":            "module cart\n",
		"cartservice/protos/demo.proto": demo,
		"adservice/go.mod":              "module ad\n",
		"adservice/protos/demo.proto":   demo,
		"adservice/health.proto":        "package grpc.health.v1;\nservice Health {}\n",
		"solo/go.mod":                   "module solo\n",
		"solo/api.proto":                "package solo.v1;\nservice Thing {}\n",
		"web/go.mod":                    "module web\n",
		"web/clients/cart.proto":        "package hipstershop;\nservice CartService {}\n",
	})
	b := read(t, Contracts{}, sc)
	if !hasAlias(b.Aliases, "grpc:hipstershop.CartService", "cartservice") || !hasAlias(b.Aliases, "grpc:hipstershop.AdService", "adservice") {
		t.Fatalf("each proto service belongs to the service of the same name: %+v", b.Aliases)
	}
	if hasAlias(b.Aliases, "grpc:hipstershop.CartService", "adservice") {
		t.Fatal("a copy of demo.proto must not give adservice the cart alias")
	}
	for _, a := range b.Aliases {
		if strings.Contains(a.Alias, "ShippingService") {
			t.Fatalf("no shipping service in scope and the file has many services: %+v", a)
		}
		if strings.Contains(a.Alias, "grpc.health") {
			t.Fatalf("health protos are skipped: %+v", a)
		}
	}
	if !hasAlias(b.Aliases, "solo.v1.Thing", "solo") {
		t.Fatalf("a single-service proto belongs to its owner: %+v", b.Aliases)
	}
	if find(b, "web", "grpc:hipstershop.CartService", model.EdgeGRPC) == nil {
		t.Fatalf("a client copy is declared gRPC use: %+v", b.Evidence)
	}
}

func TestContractsIgnoreOrdinaryYAMLAndBadInput(t *testing.T) {
	sc := setup(t, map[string]string{
		"a/go.mod":      "module a\n",
		"a/values.yaml": "replicas: 2\n",
		"a/broken.yaml": "openapi: [unclosed\n",
		"a/empty.json":  "",
		"a/bad.proto":   "service {{{",
	})
	b := read(t, Contracts{}, sc)
	if len(b.Evidence) != 0 || len(b.Aliases) != 0 {
		t.Fatalf("nothing should be found: %+v", b)
	}
}

// --- kubernetes ------------------------------------------------------------------

func TestKubernetesServicesAnnotationsAndExternalName(t *testing.T) {
	sc := setup(t, map[string]string{"deploy/app.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: orders
  namespace: shop
  annotations: {crossdep.io/depends-on: "audit, ledger"}
spec:
  template:
    metadata: {labels: {app: orders-app}}
    spec:
      initContainers:
        - name: migrate
          env: [{name: DATABASE_URL, value: "postgres://orders-db:5432/o"}]
      containers:
        - name: orders
          env:
            - {name: PAYMENTS_URL, value: "http://payments.shop.svc.cluster.local:8080"}
            - name: CACHE_HOST
              valueFrom: {configMapKeyRef: {name: cfg, key: cache}}
---
apiVersion: v1
kind: Service
metadata: {name: orders-svc, namespace: shop}
spec:
  selector: {app: orders-app}
---
apiVersion: v1
kind: Service
metadata: {name: stripe}
spec: {type: ExternalName, externalName: api.stripe.com}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: cfg}
data: {cache: "redis-main:6379"}
---
apiVersion: v1
kind: List
items:
  - apiVersion: batch/v1
    kind: CronJob
    metadata: {name: nightly}
    spec:
      jobTemplate:
        spec:
          template:
            spec:
              containers:
                - name: n
                  env: [{name: ORDERS_URL, value: "http://orders-svc.shop:80"}]
`,
		"chart/templates/deploy.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: {{ .Values.name }}}\n",
	})
	b := read(t, Kubernetes{}, sc)
	o := fact(b, "orders")
	if o == nil || !hasAlias(o.Aliases, "orders-app", "orders") {
		t.Fatalf("workload fact with label alias: %+v", b.Services)
	}
	for _, a := range []string{"orders-svc", "orders-svc.shop", "orders-svc.shop.svc", "orders-svc.shop.svc.cluster.local"} {
		if !hasAlias(b.Aliases, a, "orders") {
			t.Fatalf("Service DNS %s should point at the selected workload: %+v", a, b.Aliases)
		}
	}
	checks := []struct{ from, to, edge string }{
		{"orders", "orders-db", model.EdgeDatabase},
		{"orders", "payments.shop.svc.cluster.local", model.EdgeHTTP},
		{"orders", "redis-main", model.EdgeCache},
		{"orders", "audit", model.EdgeDepends},
		{"orders", "ledger", model.EdgeDepends},
		{"stripe", "api.stripe.com", model.EdgeNetwork},
		{"nightly", "orders-svc.shop", model.EdgeHTTP},
	}
	for _, c := range checks {
		if find(b, c.from, c.to, c.edge) == nil {
			t.Errorf("missing %s -> %s (%s)", c.from, c.to, c.edge)
		}
	}
	if fact(b, "{{ .Values.name }}") != nil {
		t.Fatal("chart templates are not read as manifests")
	}
}

// --- helm --------------------------------------------------------------------------

func TestHelmSingleChart(t *testing.T) {
	sc := setup(t, map[string]string{
		"orders/go.mod":                 "module orders\n",
		"orders/chart/Chart.yaml":       "name: orders-chart\nversion: 0.1.0\n",
		"orders/chart/values.yaml":      "env:\n  paymentsUrl: http://payments:8080\n  dbSecret: postgres://x:y@leak:5432/z\nimage: {tag: '1'}\n",
		"orders/chart/values-prod.yaml": "env:\n  kafkaBrokers: k1:9092\n",
		"other/values.yaml":             "paymentsUrl: http://nope:1\n",
	})
	b := read(t, Helm{}, sc)
	if fact(b, "orders-chart") == nil {
		t.Fatalf("a chart is a service: %+v", b.Services)
	}
	if find(b, "orders-chart", "payments", model.EdgeHTTP) == nil || find(b, "orders-chart", "k1", model.EdgeBroker) == nil {
		t.Fatalf("values files of the chart: %+v", b.Evidence)
	}
	noEvidenceTo(t, b, "leak")
	noEvidenceTo(t, b, "nope")
}

func TestHelmUmbrellaChart(t *testing.T) {
	sc := setup(t, map[string]string{
		"src/cartservice/go.mod": "module cart\n",
		"src/frontend/go.mod":    "module frontend\n",
		"helm-chart/Chart.yaml":  "name: onlineboutique\n",
		"helm-chart/values.yaml": "cartService:\n  redisAddr: redis-cart:6379\ncartDatabase:\n  connectionString: redis-cart:6379\nfrontend:\n  productCatalogAddr: productcatalogservice:3550\nglobal:\n  collectorAddr: otel:4317\n",
	})
	b := read(t, Helm{}, sc)
	if fact(b, "onlineboutique") != nil {
		t.Fatal("an umbrella chart is not a service")
	}
	if find(b, "cartservice", "redis-cart", model.EdgeCache) == nil {
		t.Fatalf("cartService block belongs to cartservice: %+v", b.Evidence)
	}
	if find(b, "frontend", "productcatalogservice", "") == nil {
		t.Fatalf("frontend block belongs to frontend: %+v", b.Evidence)
	}
	noEvidenceTo(t, b, "otel")
	for _, e := range b.Evidence {
		if e.From == "onlineboutique" {
			t.Fatalf("no evidence from the umbrella chart: %+v", e)
		}
	}
}

// --- compose -------------------------------------------------------------------------

func TestComposeEverything(t *testing.T) {
	sc := setup(t, map[string]string{
		"src/orders/go.mod": "module orders\n",
		"src/orders/.env":   "SECRET_DB=postgres://a:b@hidden:5432/x\n",
		"docker-compose.yml": `services:
  orders-api:
    build: ./src/orders
    hostname: orders.local
    env_file: [src/orders/.env]
    environment:
      - PAYMENTS_URL=http://payments:8080
      - NOT_A_PAIR
    depends_on: [db, valkey-cart]
    links: ["audit:audit-alias"]
  payments:
    image: example/payments:1
    environment:
      REDIS_HOST: cache:6379
    depends_on:
      db: {condition: service_healthy}
  db:
    image: postgres:16
  valkey-cart:
    image: ${VALKEY_IMAGE}
  cache:
    image: docker.io/library/redis:7
  bus:
    image: confluentinc/cp-kafka:7.6.0
`,
	})
	b := read(t, Compose{}, sc)
	o := fact(b, "orders")
	if o == nil || !hasAlias(o.Aliases, "orders-api", "orders") || !hasAlias(o.Aliases, "orders.local", "orders") {
		t.Fatalf("build context maps the compose name to the source service: %+v", b.Services)
	}
	kinds := map[string]string{"db": model.KindDatabase, "valkey-cart": model.KindCache, "cache": model.KindCache, "bus": model.KindBroker, "payments": model.KindService}
	for n, k := range kinds {
		if f := fact(b, n); f == nil || f.Kind != k {
			t.Errorf("%s kind: %+v, want %s", n, f, k)
		}
	}
	for _, c := range []struct{ from, to, edge string }{
		{"orders", "payments", model.EdgeHTTP},
		{"orders", "db", model.EdgeDepends},
		{"orders", "valkey-cart", model.EdgeDepends},
		{"orders", "audit", model.EdgeDepends},
		{"payments", "cache", model.EdgeCache},
		{"payments", "db", model.EdgeDepends},
	} {
		if find(b, c.from, c.to, c.edge) == nil {
			t.Errorf("missing %s -> %s (%s)", c.from, c.to, c.edge)
		}
	}
	noEvidenceTo(t, b, "hidden")
}

// --- app config -------------------------------------------------------------------------

func TestConfigFiles(t *testing.T) {
	sc := setup(t, map[string]string{
		"gateway/go.mod":       "module api\n",
		"gateway/.env.example": "export ORDERS_URL=http://orders:8080\n# COMMENT_URL=http://x:1\nAPI_KEY=http://keyhost:1\n",
		"gateway/src/main/resources/application.properties": "spring.datasource.url=jdbc:postgresql://pg-main:5432/app\nbroker.host: rabbit:5672\n",
		"gateway/appsettings.json":                          `{"Kestrel":{"EndpointDefaults":{"Protocols":"Http2"}},"Logging":{"LogLevel":{"Default":"Information"}},"CartStore":{"connectionString":"redis-cart:6379"}}`,
		"gateway/config.yaml":                               "upstreams:\n  inventory:\n    grpc_addr: inventory:50051\n  password: http://pwhost:1\n",
		"gateway/settings.toml":                             "x = 'http://not-read:1'\n",
		"gateway/.env":                                      "REAL=http://real-secret:1\n",
	})
	b := read(t, Config{}, sc)
	for _, c := range []struct{ to, edge string }{
		{"orders", model.EdgeHTTP},
		{"pg-main", model.EdgeDatabase},
		{"rabbit", model.EdgeBroker},
		{"redis-cart", model.EdgeCache},
		{"inventory", model.EdgeGRPC},
	} {
		if find(b, "gateway", c.to, c.edge) == nil {
			t.Errorf("missing gateway -> %s (%s): %+v", c.to, c.edge, b.Evidence)
		}
	}
	for _, bad := range []string{"x", "keyhost", "Http2", "Information", "pwhost", "not-read", "real-secret"} {
		noEvidenceTo(t, b, bad)
	}
	if e := find(b, "gateway", "orders", ""); e == nil || e.Reader != "config:env-template" || e.Line != 1 {
		t.Fatalf("env template evidence: %+v", e)
	}
}

// --- runtime -----------------------------------------------------------------------------

func TestObservedReader(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "edges.jsonl", `{"client":"web","server":"orders","protocol":"http","calls":10,"window_start":"2026-01-01T00:00:00Z","window_end":"2026-01-02T00:00:00Z"}
{"client":"orders","server":"pg","protocol":"database","calls":3}
{"client":"orders","server":"kafka","protocol":"kafka","calls":1}
{"client":"web","server":"x","protocol":"weird","calls":1}
{"client":"","server":"orders"}
{not json
traces_service_graph_request_total{client="a",server="b"} 0
`)
	b := read(t, Observed{Files: []string{p, filepath.Join(dir, "missing.jsonl")}}, setup(t, nil))
	for _, c := range []struct{ from, to, edge string }{
		{"web", "orders", model.EdgeHTTP}, {"orders", "pg", model.EdgeDatabase}, {"orders", "kafka", model.EdgeBroker}, {"web", "x", model.EdgeNetwork},
	} {
		e := find(b, c.from, c.to, c.edge)
		if e == nil || e.Kind != model.Observed {
			t.Errorf("missing observed %s -> %s (%s)", c.from, c.to, c.edge)
		}
	}
	if e := find(b, "web", "orders", ""); e.WindowFrom == "" || e.Detail != "10 calls" {
		t.Fatalf("window and calls: %+v", e)
	}
	if find(b, "a", "b", "") != nil {
		t.Fatal("zero-call Prometheus series are not calls")
	}
	if len(b.Warnings) != 2 {
		t.Fatalf("want a warning for the bad line and one for the missing file: %v", b.Warnings)
	}
	got := strings.Join(b.ObservedClients, ",")
	if !strings.Contains(got, "web") || !strings.Contains(got, "orders") {
		t.Fatalf("observed clients: %v", b.ObservedClients)
	}
}

func TestMentionsReader(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("x", 500)
	p := writeFile(t, dir, "m.jsonl", "# comment\n"+`{"from":"orders","to":"legacy-billing","source":"PAY-12","text":"`+long+`"}`+"\n{bad\n"+`{"from":"orders"}`+"\n")
	b := read(t, Mentions{Files: []string{p, filepath.Join(dir, "nope")}}, setup(t, nil))
	if len(b.Evidence) != 1 {
		t.Fatalf("one valid mention: %+v", b.Evidence)
	}
	e := b.Evidence[0]
	if e.Kind != model.Mentioned || e.Source != "PAY-12" || len(e.Detail) != 200 {
		t.Fatalf("mention: %+v (detail %d)", e, len(e.Detail))
	}
	if len(b.Warnings) != 1 {
		t.Fatalf("missing file warns: %v", b.Warnings)
	}
}

func TestLiveSourcesAreStubs(t *testing.T) {
	if _, err := (PrometheusServiceGraph{}).Edges(context.Background(), "", ""); err != ErrNotImplemented {
		t.Fatal(err)
	}
	if _, err := (Jira{}).Mentions(context.Background(), nil); err != ErrNotImplemented {
		t.Fatal(err)
	}
}

// --- code graphs -------------------------------------------------------------------------

func graphJSON(t *testing.T, nodes []map[string]string, links []map[string]string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"directed": true, "nodes": nodes, "links": links})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestGraphifyCrossServiceLinks(t *testing.T) {
	sc := setup(t, map[string]string{
		"a/go.mod": "module example.com/a\n", "a/main.go": "package main\n\nimport \"example.com/b\"\n",
		"b/go.mod": "module example.com/b\n", "b/lib.go": "package b\n", "b/util.go": "package b\n",
	})
	root := sc.Roots[0].Path
	nodes := []map[string]string{
		{"id": "a_main", "source_file": "a/main.go"},
		{"id": "b_lib", "source_file": "b/lib.go"},
		{"id": "b_util", "source_file": filepath.Join(root, "b/util.go")},
		{"id": "ext", "label": "fmt"},
		{"id": "gone", "source_file": "b/deleted.go"},
	}
	links := []map[string]string{
		{"source": "a_main", "target": "b_lib", "relation": "calls", "confidence": "EXTRACTED", "source_file": "a/main.go", "source_location": "L12"},
		{"source": "a_main", "target": "b_util", "relation": "imports_from", "confidence": "INFERRED", "source_file": "a/main.go", "source_location": "L3"},
		{"source": "a_main", "target": "gone", "relation": "calls", "confidence": "AMBIGUOUS"},
		{"source": "b_lib", "target": "b_util", "relation": "calls", "confidence": "EXTRACTED"},
		{"source": "a_main", "target": "ext", "relation": "calls"},
		{"source": "a_main", "target": "b_lib", "relation": "contains"},
	}
	out := filepath.Join(root, "graphify-out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, out, "graph.json", string(graphJSON(t, nodes, links)))
	sc, _ = scope.New([]string{root}, "") // rescan so graphify-out/graph.json is in scope
	b := read(t, Graphify{}, sc)
	if len(b.Evidence) != 1 {
		t.Fatalf("one service pair: %+v", b.Evidence)
	}
	e := b.Evidence[0]
	if e.From != "a" || e.To != "b" || e.Kind != model.Inferred || e.Confidence != 0.6 || e.Line != 12 || !strings.Contains(e.Detail, "3 cross-service code links") {
		t.Fatalf("evidence: %+v", e)
	}
	if len(b.Notes) != 1 || !strings.Contains(b.Notes[0], "5 code links, 4 inside known services, 3 across services (1 service pairs)") {
		t.Fatalf("note: %v %v", b.Notes, b.Warnings)
	}
}

func TestGraphifyBadAndUnplacedGraphs(t *testing.T) {
	sc := setup(t, map[string]string{"a/go.mod": "module a\n"})
	dir := t.TempDir()
	bad := writeFile(t, dir, "bad.json", "{not json")
	elsewhere := writeFile(t, dir, "elsewhere.json", string(graphJSON(t,
		[]map[string]string{{"id": "x", "source_file": "/nowhere/x.go"}, {"id": "y", "source_file": "/nowhere/y.go"}},
		[]map[string]string{{"source": "x", "target": "y", "relation": "calls"}})))
	b := read(t, Graphify{Files: []string{bad, elsewhere, filepath.Join(dir, "missing.json")}}, sc)
	if len(b.Evidence) != 0 || len(b.Warnings) != 3 {
		t.Fatalf("bad json, unplaced paths and a missing file each warn: %v", b.Warnings)
	}
	if !strings.Contains(strings.Join(b.Warnings, "\n"), "matched no scanned service") {
		t.Fatalf("unplaced graph warning: %v", b.Warnings)
	}
}

func TestCodeReviewGraphBadFile(t *testing.T) {
	sc := setup(t, map[string]string{"a/go.mod": "module a\n"})
	dir := t.TempDir()
	notDB := writeFile(t, dir, "graph.db", "this is not sqlite")
	b := read(t, CodeReviewGraph{Files: []string{notDB}}, sc)
	if len(b.Evidence) != 0 || len(b.Warnings) != 1 {
		t.Fatalf("a broken database is a warning, not an error: %+v", b)
	}
}

func TestDefaultReadersHaveUniqueNames(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range Default() {
		if seen[r.Name()] {
			t.Fatalf("duplicate reader %s", r.Name())
		}
		seen[r.Name()] = true
	}
	if len(seen) < 5 {
		t.Fatalf("readers: %v", seen)
	}
}

func TestReadersStopOnCancelledContext(t *testing.T) {
	sc := setup(t, map[string]string{"a/go.mod": "module a\n", "a/openapi.yaml": "openapi: 3.0.0\n"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, r := range []Reader{Contracts{}, Kubernetes{}, Helm{}, Compose{}, Aspire{}, Config{}, SpringCloud{}, Monitoring{}, RegistryEnums{}} {
		if _, err := r.Read(ctx, sc); err == nil {
			t.Errorf("%s ignored a cancelled context", r.Name())
		}
	}
}
