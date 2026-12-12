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

// docker-jitsi-meet: overlays under their own names (etherpad.yml), a
// network alias as the address everyone uses, defaults in the config
// templates an image fills from its environment, and an address key passed
// through with no value.
func TestOverlaysAliasesAndTemplateDefaults(t *testing.T) {
	sc := setup(t, map[string]string{
		"docker-compose.yml": `services:
  web:
    image: acme/web
    environment:
      - ETHERPAD_URL_BASE
  prosody:
    image: acme/prosody
    networks:
      meet:
        aliases:
          - ${XMPP_SERVER:-xmpp.meet.acme}
  jicofo:
    image: acme/jicofo
`,
		"etherpad.yml": `services:
  etherpad:
    image: etherpad/etherpad:2
`,
		"ci.yml":                             "jobs:\n  build:\n    services:\n      db:\n        image: postgres\n",
		"jicofo/Dockerfile":                  "FROM x\n",
		"jicofo/rootfs/defaults/jicofo.conf": `{{ $XMPP_SERVER := .Env.XMPP_SERVER | default "xmpp.meet.acme" -}}` + "\n",
	})
	got := links(t, Compose{}, sc)
	wantLinks(t, got, "web->etherpad[network]")
	b := read(t, Compose{}, sc)
	alias := false
	for _, f := range b.Services {
		for _, a := range f.Aliases {
			alias = alias || (f.Name == "prosody" && a.Alias == "xmpp.meet.acme")
		}
		if f.Name == "db" {
			t.Errorf("a CI file was read as compose")
		}
	}
	if !alias {
		t.Errorf("prosody has no alias xmpp.meet.acme: %+v", b.Services)
	}
	if find(read(t, Config{}, sc), "jicofo", "xmpp.meet.acme", "") == nil {
		t.Errorf("missing jicofo -> xmpp.meet.acme from the template default")
	}
}

// langgenius/dify: addresses live in env_file defaults, service names have
// underscores, profiles outside the default COMPOSE_PROFILES are not
// deployed, and one env file is shared by services it is not named after.
func TestEnvFileDefaultsAndProfiles(t *testing.T) {
	sc := setup(t, map[string]string{
		"docker/docker-compose.yaml": `services:
  api:
    image: acme/api
    env_file:
      - path: ./envs/api.env
        required: false
      - ./envs/db-mysql.defaults
      - ./envs/nginx.defaults
  plugin_daemon:
    image: acme/daemon
    env_file:
      - ./envs/api.env
  sandbox:
    image: acme/sandbox
  db_postgres:
    image: postgres:16
    profiles: [postgresql]
  db_mysql:
    image: mysql:8
    profiles: [mysql]
  nginx:
    image: nginx
    volumes:
      - ./nginx/conf.d:/etc/nginx/conf.d
  web:
    image: acme/web
`,
		"docker/.env.example":                       "COMPOSE_PROFILES=${VECTOR:-weaviate},postgresql\nDB_HOST=db_postgres\n",
		"docker/envs/api.defaults":                  "PLUGIN_DAEMON_URL=${PLUGIN_DAEMON_URL-http://plugin_daemon:5002}\nDB_HOST=${DB_HOST:-db_postgres}\n# CODE_EXECUTION_ENDPOINT=http://sandbox:8194\n# OTHER_ENDPOINT=http://elsewhere:1\nCLUSTER_HOSTNAME=node1\nVDB_ENDPOINT=https://your-endpoint\n",
		"docker/envs/db-mysql.defaults":             "DB_HOST=${DB_HOST:-db_mysql}\n",
		"docker/envs/nginx.defaults":                "NGINX_WEB_UPSTREAM=web:3000\n",
		"docker/nginx/conf.d/default.conf.template": "location / {\n  set $web_upstream web:3000;\n  proxy_pass http://$web_upstream;\n}\n",
		"docker/Caddyfile":                          ":80 {\n  reverse_proxy nginx:80\n}\n",
	})
	wantLinks(t, links(t, Compose{}, sc), "api->db_postgres[database]", "api->plugin_daemon[http]", "api->sandbox[http]")
	wantLinks(t, links(t, CodeLiterals{}, sc), "nginx->web[http]")
}

// supabase: the gateway's routes are in a config file mounted into it, and
// the database host is a variable documented in .env.example.
func TestMountedGatewayConfigAndDocumentedVars(t *testing.T) {
	sc := setup(t, map[string]string{
		"docker/docker-compose.yml": `services:
  api-gw:
    image: envoyproxy/envoy:v1
    volumes:
      - ./volumes/api/cds.yaml:/etc/envoy/cds.yaml:ro
  auth:
    image: acme/gotrue
    environment:
      DB_URL: postgres://admin:${POSTGRES_PASSWORD}@${POSTGRES_HOST}:${POSTGRES_PORT}/app
  rest:
    image: postgrest/postgrest
    environment:
      PGRST_DB_HOST: ${POSTGRES_HOST}
  db:
    image: postgres:16
`,
		"docker/.env.example":         "POSTGRES_HOST=db\nPOSTGRES_PORT=5432\nPOSTGRES_PASSWORD=change-me\n",
		"docker/volumes/api/cds.yaml": "resources:\n  - name: auth\n    endpoint:\n      socket_address:\n        address: auth\n        port_value: 9999\n  - name: other\n    endpoint:\n      socket_address:\n        address: 0.0.0.0\n",
	})
	wantLinks(t, links(t, Compose{}, sc), "auth->db[database]", "rest->db[database]")
	wantLinks(t, links(t, Config{}, sc), "api-gw->auth[network]")
}

// Appwrite: many services run one image, hosts are passed through with no
// value and defaulted in code, profiles extend a base service, and Traefik
// finds its backends by label.
func TestSharedImageExtendsAndCodeDefaults(t *testing.T) {
	sc := setup(t, map[string]string{
		"acme/Dockerfile":    "FROM php\n",
		"acme/composer.json": "{}\n",
		"acme/docker-compose.yml": `services:
  traefik:
    image: traefik:3
  acme:
    image: acme-dev
    build: .
    labels:
      - traefik.enable=true
      - traefik.http.routers.acme.rule=PathPrefix(` + "`/`" + `)
    depends_on:
      - ${_APP_DB_HOST:-postgresql}
    environment:
      - _APP_DB_HOST
      - _APP_BROWSER_HOST
      - _APP_USAGE_DSN
      - PUBLIC_URL=${PUBLIC_URL:-http://localhost:3000}
  acme-worker:
    image: acme-dev
    entrypoint: worker
    depends_on:
      - redis
    environment:
      - _APP_EXECUTOR_HOST
  acme-worker-stats:
    extends:
      service: acme-worker
    entrypoint: worker-stats
  postgresql:
    image: postgres:16
  redis:
    image: redis:7
  browser:
    image: acme/browser:1
  clickhouse:
    image: clickhouse/clickhouse-server
  executor:
    image: runtimes/executor
    hostname: exc1
`,
		"acme/app/init.php": `<?php
$a = getEnv('_APP_BROWSER_HOST', 'http://browser:3000/v1');
$vars = [
    [
        'name' => '_APP_EXECUTOR_HOST',
        'description' => 'x',
        'default' => 'http://exc1/v1',
    ],
    [
        'name' => '_APP_USAGE_DSN',
        'default' => 'http://user:pass@clickhouse:8123/db',
    ],
];
$other = 'http://user:pass@clickhouse:8123/db';
`,
		"acme/src/lib.rs": "fn main() {}\n#[cfg(test)]\nmod tests {\n    fn t() { let _ = \"http://redis:6379\"; }\n}\n",
	})
	got := links(t, Compose{}, sc)
	wantLinks(t, got,
		"traefik->acme[http]",
		"acme->postgresql[depends]",
		"acme->browser[http]",
		"acme->clickhouse[http]",
		"acme-worker->redis[depends]",
		"acme-worker->executor[http]",
		"acme-worker-stats->redis[depends]",
		"acme-worker-stats->executor[http]",
	)
	for _, l := range got {
		if strings.HasPrefix(l, "acme->acme") || strings.Contains(l, "localhost") {
			t.Errorf("unexpected link %s", l)
		}
	}
	lit := links(t, CodeLiterals{}, sc)
	wantLinks(t, lit, "acme->browser[http]", "acme->clickhouse[http]", "acme->exc1[http]")
	for _, l := range lit {
		if strings.Contains(l, "redis") {
			t.Errorf("a Rust test module was read: %s", l)
		}
	}
}

// Bank of Anthos: a ConfigMap of one name in the main manifests and in a
// variant build; each workload reads the one beside it.
func TestConfigMapFromTheWorkloadsFolder(t *testing.T) {
	cm := func(addr string) string {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: api-config\ndata:\n  BALANCES_API_ADDR: \"" + addr + "\"\n"
	}
	dep := func(name string, env bool) string {
		s := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    spec:\n      containers:\n        - name: c\n          image: x/" + name + "\n"
		if env {
			s += "          envFrom:\n            - configMapRef:\n                name: api-config\n"
		}
		return s
	}
	sc := setup(t, map[string]string{
		"manifests/config.yaml":          cm("balancereader:8080"),
		"manifests/frontend.yaml":        dep("frontend", true),
		"manifests/balance.yaml":         dep("balancereader", false),
		"manifests/monolith.yaml":        dep("monolith", false),
		"src/monolith/config.yaml":       cm("monolith:8080"),
		"src/frontend/k8s/frontend.yaml": dep("frontend", true),
	})
	got := links(t, Kubernetes{}, sc)
	wantLinks(t, got, "frontend->balancereader[network]")
	for _, l := range got {
		if l == "frontend->monolith[network]" {
			t.Errorf("read the variant's ConfigMap: %v", got)
		}
	}
}

// Penpot and Plane: the files a Dockerfile.<name> copies in belong to that
// service, and its entrypoint script holds the address defaults; a
// database loading the shared env file calls nothing; a vendor's site, a
// package import and a name in a table of labels are not addresses.
func TestEntrypointDefaultsAndNonAddresses(t *testing.T) {
	sc := setup(t, map[string]string{
		"docker/docker-compose.yaml": `services:
  acme-frontend:
    image: acme/frontend:1
  acme-backend:
    image: acme/backend:1
    env_file: .env
  acme-minio:
    image: minio/minio
    env_file: .env
  acme-redis:
    image: valkey/valkey:8
`,
		"docker/.env.example":        "REDIS_HOST=acme-redis\n",
		"docker/Dockerfile.frontend": "FROM nginx\nCOPY ./files/entrypoint.sh /entrypoint.sh\n",
		"docker/files/entrypoint.sh": "#!/bin/sh\nexport ACME_BACKEND_URI=${ACME_BACKEND_URI:-http://acme-backend:6060}\nexport WORKERS=${WORKERS:-4}\n",
		"backend/Dockerfile":         "FROM clojure\n",
		"backend/deps.edn":           "{}\n",
		"backend/src/audit.js":       "const initiators = {\"acme-frontend\": \"app\"};\nconst site = \"https://backend.so/contact\";\nimport x from \"@acme/frontend\";\n",
		"frontend/Dockerfile":        "FROM node\n",
		"frontend/package.json":      "{}\n",
	})
	wantLinks(t, links(t, Config{}, sc), "frontend->acme-backend[http]")
	wantLinks(t, links(t, Compose{}, sc), "backend->acme-redis[cache]")
	if got := links(t, CodeLiterals{}, sc); len(got) != 0 {
		t.Errorf("code literals: %v", got)
	}
}

// NetBox: a worker made with a YAML merge key (<<: *base) inherits the
// base's settings, and a file named after the base service is the file of
// every service on its image.
func TestMergeKeyInheritsEnvFile(t *testing.T) {
	sc := setup(t, map[string]string{
		"docker-compose.yml": `services:
  netbox: &netbox
    image: acme/netbox:1
    env_file: env/netbox.env
  netbox-worker:
    <<: *netbox
    command: [rqworker]
  postgres:
    image: postgres:16
`,
		"env/netbox.env.example": "DB_HOST=postgres\n",
	})
	wantLinks(t, links(t, Compose{}, sc), "netbox->postgres[database]", "netbox-worker->postgres[database]")
}
