package readers

import (
	"strings"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/model"
)

// Findings from scanning getsentry/self-hosted, goharbor/harbor and
// juspay/hyperswitch.

// Compose files keep shared depends_on and environment in x-... anchors and
// pull them in with merge keys (getsentry/self-hosted). The merged blocks
// count for every service that uses them.
func TestComposeMergeKeysAndAnchors(t *testing.T) {
	sc := setup(t, map[string]string{
		"docker-compose.yml": `x-healthy: &healthy
  condition: service_healthy
x-restart: &restart
  restart: unless-stopped
x-defaults: &defaults
  <<: [*restart]
  depends_on:
    redis:
      <<: *healthy
    kafka:
      <<: *healthy
  environment: &env
    SNUBA: "http://snuba-api:1218"
services:
  web:
    <<: *defaults
    image: demo/app
  worker:
    <<: *defaults
    image: demo/app
    environment:
      <<: *env
      VROOM: "http://vroom:8085"
  cron:
    <<: *defaults
    image: demo/cron
    depends_on:
      redis:
        <<: *healthy
  snuba-api:
    image: demo/snuba
  vroom:
    image: demo/vroom
  redis:
    <<: *restart
    image: redis:7
  kafka:
    image: confluentinc/cp-kafka:7
`,
	})
	got := links(t, Compose{}, sc)
	wantLinks(t, got,
		"web->redis[depends]", "web->kafka[depends]", "web->snuba-api[http]",
		"worker->redis[depends]", "worker->kafka[depends]", "worker->snuba-api[http]", "worker->vroom[http]",
		"cron->redis[depends]", "cron->snuba-api[http]", // its own depends_on replaces the merged one
	)
}

// A URL to a public site is not a call to the service that shares its first
// label: https://static.example.com is not the service static, https://sentry.io
// is not sentry. In-cluster names still resolve.
func TestPublicHostsAreNotServices(t *testing.T) {
	sc := setup(t, map[string]string{
		"static/Dockerfile": "FROM node\n",
		"sentry/Dockerfile": "FROM python\n",
		"router/Dockerfile": "FROM rust\n",
		"orders/Dockerfile": "FROM golang\n",
		"web/Dockerfile":    "FROM node\n",
		"web/app.js": `const a = "https://static.example.com/js/x.js";
const b = "https://sentry.io/settings/";
const c = "https://router.invalid/v2";
const d = "http://orders.shop.svc.cluster.local:8080/orders";
const e = "http://router:8080/pay";
`,
		"web/nginx.conf": "location / { proxy_pass http://static.example.com; }\nlocation /o { proxy_pass http://orders.shop.svc:8080; }\n",
	})
	got := links(t, CodeLiterals{}, sc)
	wantLinks(t, got, "web->orders[http]", "web->router[http]")
}

// A chart under testdata/ and a compose file under loadtest/ describe test
// fixtures, not the system (goharbor/harbor, juspay/hyperswitch).
func TestFixtureChartsAndLoadtestComposeAreSkipped(t *testing.T) {
	sc := setup(t, map[string]string{
		"registry/Dockerfile":                       "FROM golang\n",
		"registry/pkg/chart/testdata/a/Chart.yaml":  "name: registry\n",
		"registry/pkg/chart/testdata/a/values.yaml": "cdn:\n  baseurl: https://example.cloudfront.net\n",
		"loadtest/docker-compose.yaml":              "services:\n  k6:\n    image: grafana/k6\n    depends_on: [influxdb]\n  influxdb:\n    image: influxdb\n",
	})
	if got := links(t, Helm{}, sc); len(got) != 0 {
		t.Errorf("testdata chart read: %v", got)
	}
	b, err := Compose{}.Read(t.Context(), sc)
	if err != nil || len(b.Services) != 0 || len(b.Evidence) != 0 {
		t.Errorf("loadtest compose read: %v %+v", err, b.Services)
	}
}

// redis-insight, kafka-ui and opensearch-dashboards are front ends, not stores.
func TestStoreFrontEndsAreServices(t *testing.T) {
	for name, want := range map[string]string{
		"redis-insight": "", "kafka-ui": "", "opensearch-dashboards": "", "redis-init": "", "postgres-exporter": "",
		"valkey-cart": model.KindCache, "orders-postgres": model.KindDatabase, "kafka0": "",
	} {
		if got := nameKind(name); got != want {
			t.Errorf("nameKind(%s) = %q, want %q", name, got, want)
		}
	}
}

// Harbor generates its compose file and env files from Jinja templates kept
// under prepare/templates/<service>/. The compose template is read, an env
// template belongs to the service its folder is named after, a templated
// value still names its target by key, and the nginx template is the
// proxy's routing table.
func TestTemplatedDeployment(t *testing.T) {
	sc := setup(t, map[string]string{
		"make/core/Dockerfile":    "FROM x\n",
		"make/db/Dockerfile":      "FROM x\n",
		"make/nginx/Dockerfile":   "FROM x\n",
		"make/portal/Dockerfile":  "FROM x\n",
		"make/prepare/Dockerfile": "FROM python\n",
		"make/prepare/templates/docker_compose/docker-compose.yml.jinja": `services:
  core:
    image: goharbor/harbor-core:{{version}}
    depends_on:
      - registry
{% if external_database == False %}
      - postgresql
{% endif %}
  postgresql:
    image: goharbor/harbor-db:{{version}}
    container_name: harbor-db
  registry:
    image: goharbor/registry-photon:{{reg_version}}
  proxy:
    image: goharbor/nginx-photon:{{version}}
    container_name: nginx
    depends_on:
      - core
`,
		"make/prepare/templates/core/env.jinja":         "REGISTRY_URL={{registry_url}}\nCORE_URL={{core_url}}\nPOSTGRESQL_HOST={{harbor_db_host}}\nLOG_LEVEL={{log_level}}\n",
		"make/prepare/templates/nginx/nginx.conf.jinja": "upstream core {\n  server core:8080;\n}\nupstream portal {\n  server portal:8080;\n}\n",
	})
	root := sc.Roots[0].Name
	sc.Roots[0].Name = "harbor" // the image prefix harbor- is the repo name
	defer func() { sc.Roots[0].Name = root }()
	got := links(t, Compose{}, sc)
	wantLinks(t, got, "core->postgresql[depends]", "core->registry[start-order]", "nginx->core[start-order]")
	got = links(t, Config{}, sc)
	wantLinks(t, got, "core->registry[network]", "core->postgresql[network]")
	got = links(t, CodeLiterals{}, sc)
	wantLinks(t, got, "nginx->core[http]", "nginx->portal[http]")
}

// A config file mounted into a container and named on its command line
// belongs to that service, and TOML config is read (juspay/hyperswitch).
// A table that lists many third-party endpoints is not a dependency list.
func TestMountedTomlConfig(t *testing.T) {
	connectors := "[connectors]\n"
	for _, c := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n"} {
		connectors += c + `.base_url = "https://api.` + c + `pay.com/"` + "\n"
	}
	sc := setup(t, map[string]string{
		"docker-compose.yml": `services:
  server:
    image: acme/router
    command: /local/bin/router -f /local/config/docker_compose.toml
    volumes:
      - ./config:/local/config
  loki:
    image: grafana/loki
    volumes:
      - ./config:/etc/loki
  pg:
    image: postgres:16
  kafka0:
    image: confluentinc/cp-kafka:7
`,
		"config/docker_compose.toml": `# comment
[master_database]
host = "pg"
port = 5432

[events.kafka]
brokers = ["kafka0:29092"]

[email.smtp]
host = 'mailhog'
` + connectors,
		"config/development.toml": "[master_database]\nhost = \"devdb\"\n",
	})
	b := read(t, Config{}, sc)
	for _, to := range []string{"pg", "kafka0", "mailhog"} {
		if find(b, "server", to, "") == nil {
			t.Errorf("missing server -> %s: %+v", to, b.Evidence)
		}
	}
	for _, e := range b.Evidence {
		if e.From == "loki" || strings.Contains(e.To, "pay.com") || e.To == "devdb" {
			t.Errorf("unexpected evidence %s -> %s (%s)", e.From, e.To, e.Source)
		}
	}
	if len(b.Notes) != 1 || !strings.Contains(b.Notes[0], "14 third-party endpoints") {
		t.Errorf("notes: %v", b.Notes)
	}
}

// A bucket URL names a bucket, not a host; its endpoint parameter names the
// store. A constant in capitals is not a host name.
func TestBucketsAndConstantsAreNotHosts(t *testing.T) {
	sc := setup(t, map[string]string{
		"docker-compose.yml": `services:
  vroom:
    image: acme/vroom
    environment:
      BUCKET_PROFILES: "s3://profiles?region=us-east-1&endpoint=http://seaweedfs:8333"
      BUCKET_PLAIN: "gs://uploads"
  seaweedfs:
    image: chrislusf/seaweedfs
`,
		"self-hosted/Dockerfile": "FROM x\n",
		"web/Dockerfile":         "FROM node\n",
		"web/index.js":           "const mode = 'SELF_HOSTED';\nconst other = \"SELF-HOSTED\";\n",
	})
	wantLinks(t, links(t, Compose{}, sc), "vroom->seaweedfs[http]")
	wantLinks(t, links(t, CodeLiterals{}, sc))
}

// Client stubs are looked for only in repos that have .proto files; the
// result for those repos is unchanged.
func TestGRPCStubsOnlyInReposWithProtos(t *testing.T) {
	a := map[string]string{
		"proto/shop.proto": "syntax = \"proto3\";\npackage shop;\nservice CartService { rpc Get(Req) returns (Res); }\n",
		"cart/Dockerfile":  "FROM golang\n",
		"cart/main.go":     "package main\nfunc main() { pb.RegisterCartServiceServer(s, &srv{}) }\n",
		"web/Dockerfile":   "FROM golang\n",
		"web/main.go":      "package main\nfunc main() { c := pb.NewCartServiceClient(conn); c.Get(ctx, r) }\n",
		"README.md":        "x\n",
	}
	sc := setup(t, a)
	wantLinks(t, links(t, GRPCStubs{}, sc), "web->cart[grpc]")
}
