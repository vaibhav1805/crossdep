package readers

import (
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
