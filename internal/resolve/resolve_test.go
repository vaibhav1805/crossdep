package resolve

import (
	"reflect"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/model"
)

func TestAnalyzeValue(t *testing.T) {
	cases := []struct {
		key, val string
		want     []Target
	}{
		{"ORDERS_API_URL", "http://orders.shop.svc.cluster.local:8080/v1", []Target{{Name: "orders.shop.svc.cluster.local", EdgeKind: model.EdgeHTTP, ToKind: model.KindService}}},
		{"DATABASE_URL", "postgres://user:hunter2@orders-db:5432/orders", []Target{{Name: "orders-db", EdgeKind: model.EdgeDatabase, ToKind: model.KindDatabase}}},
		{"payments.grpc_addr", "payments:50051", []Target{{Name: "payments", EdgeKind: model.EdgeGRPC, ToKind: model.KindService}}},
		{"REDIS_HOST", "cache-1:6379", []Target{{Name: "cache-1", EdgeKind: model.EdgeCache, ToKind: model.KindCache}}},
		{"KAFKA_BROKERS", "k1:9092,k2:9092", []Target{{Name: "k1", EdgeKind: model.EdgeBroker, ToKind: model.KindBroker}, {Name: "k2", EdgeKind: model.EdgeBroker, ToKind: model.KindBroker}}},
		{"ORDER_EVENTS_TOPIC_OUT", "order.created", []Target{{Name: "order.created", EdgeKind: model.EdgePublish, ToKind: model.KindTopic}}},
		{"KAFKA_TOPIC_IN", "order.created", []Target{{Name: "order.created", EdgeKind: model.EdgeConsume, ToKind: model.KindTopic}}},
		{"ROUTING_TOPIC", "a.b", []Target{{Name: "a.b", EdgeKind: model.EdgeTopic, ToKind: model.KindTopic}}}, // "routing" must not read as "out"
		{"SESSION_SECRET", "http://evil:1", nil},
		{"API_KEY", "abc", nil},
		{"LOCAL_URL", "http://localhost:3000", nil},
		{"SERVICE_NAME", "orders", nil}, // own name, not a target
		{"PORT", "8080", nil},
		{"UPSTREAM", "${ORDERS_HOST}", nil},
	}
	for _, c := range cases {
		got := AnalyzeValue(c.key, c.val)
		for i := range got {
			got[i].Detail = ""
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("AnalyzeValue(%q, %q) = %+v, want %+v", c.key, c.val, got, c.want)
		}
	}
}

func TestHostCandidates(t *testing.T) {
	got := HostCandidates("orders.shop.svc.cluster.local")
	want := []string{"orders.shop.svc.cluster.local", "orders.shop", "orders"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if got := HostCandidates("api.stripe.com"); len(got) != 1 {
		t.Fatalf("public host must not shorten: %v", got)
	}
	if got := HostCandidates("payments.shop"); !reflect.DeepEqual(got, []string{"payments.shop", "payments"}) {
		t.Fatalf("name.namespace: %v", got)
	}
}

func TestNames(t *testing.T) {
	if Normalize("@shop/Web_App") != "web-app" {
		t.Fatal(Normalize("@shop/Web_App"))
	}
	if FuzzyKey("payments-service-api") != "payments" {
		t.Fatal(FuzzyKey("payments-service-api"))
	}
}

func TestAnalyzeValueRealWorldCases(t *testing.T) {
	cases := []struct {
		key, val string
		want     []Target
	}{
		// .NET appsettings: only the last key segment decides whether a value is an address.
		{"Kestrel.EndpointDefaults.Protocols", "Http2", nil},
		{"Logging.LogLevel.Default", "Information", nil},
		{"Logging.Hosting.Lifetime", "Information", nil},
		{"CartStore.connectionString", "redis-cart:6379", []Target{{Name: "redis-cart", EdgeKind: model.EdgeCache, ToKind: model.KindCache}}},
		{"Orders.Host", "orders", []Target{{Name: "orders", EdgeKind: model.EdgeNetwork, ToKind: model.KindService}}},
		// A well-known port beats a guess from the key name.
		{"CART_SERVICE_ADDR", "redis-cart:6379", []Target{{Name: "redis-cart", EdgeKind: model.EdgeCache, ToKind: model.KindCache}}},
		{"DB_HOST", "pg:5432", []Target{{Name: "pg", EdgeKind: model.EdgeDatabase, ToKind: model.KindDatabase}}},
		{"GRPC_UPSTREAM", "inventory:7000", []Target{{Name: "inventory", EdgeKind: model.EdgeGRPC, ToKind: model.KindService}}},
		{"GRPC_URL", "http://inventory:7000", []Target{{Name: "inventory", EdgeKind: model.EdgeGRPC, ToKind: model.KindService}}},
		{"TARGET", "dns:///shipping:50051", []Target{{Name: "shipping", EdgeKind: model.EdgeGRPC, ToKind: model.KindService}}},
		{"JDBC_URL", "jdbc:mysql://db-main:3306/app", []Target{{Name: "db-main", EdgeKind: model.EdgeDatabase, ToKind: model.KindDatabase}}},
		{"AMQP_URL", "amqp://guest:guest@rabbit:5672", []Target{{Name: "rabbit", EdgeKind: model.EdgeBroker, ToKind: model.KindBroker}}},
		// Things that are not targets.
		{"UPSTREAM_HOST", "10.0.0.4:80", nil},
		{"BASE_URL", "http://${HOST}:80", nil},
		{"HOME_URL", "https://app.example.com", nil},
		{"SITE_HOST", "dev.local", nil},
		{"CLUSTER_URL", "http://orders.shop.svc.cluster.local", []Target{{Name: "orders.shop.svc.cluster.local", EdgeKind: model.EdgeHTTP, ToKind: model.KindService}}},
		{"TIMEOUT_ADDR", "30", nil},
		{"REDIS_PASSWORD", "redis:6379", nil},
		{"CLIENT_ID", "orders:80", nil},
		{"DESCRIPTION", "talks to orders:80 sometimes", nil},
		{"LONG_URL", "http://" + string(make([]byte, 3000)), nil},
		{"TOPIC", "true", nil},
		{"EVENTS_TOPIC", "kafka://broker:9092", []Target{{Name: "broker", EdgeKind: model.EdgeBroker, ToKind: model.KindBroker}}},
	}
	for _, c := range cases {
		got := AnalyzeValue(c.key, c.val)
		for i := range got {
			got[i].Detail = ""
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("AnalyzeValue(%q, %q) = %+v, want %+v", c.key, c.val, got, c.want)
		}
	}
}

func TestCompactAndFuzzyKeys(t *testing.T) {
	for in, want := range map[string]string{
		"cartService":     "cart",
		"cartservice":     "cart",
		"Cart_Service":    "cart",
		"product-catalog": "productcatalog",
		"emailserver":     "email",
		"payments-api":    "payments",
		"svc":             "svc",
	} {
		if got := CompactKey(in); got != want {
			t.Errorf("CompactKey(%q) = %q, want %q", in, got, want)
		}
	}
	if FuzzyKey("orders-svc") != "orders" || FuzzyKey("orders") != "orders" {
		t.Fatal(FuzzyKey("orders-svc"))
	}
	if !IsLocalHost("api.localhost") || IsLocalHost("orders.svc.cluster.local") || !IsLocalHost("printer.local") {
		t.Fatal("local host rules")
	}
}

// TestAnalyzeValueNotHosts covers values that look like addresses but name no
// service (issue 12).
func TestAnalyzeValueNotHosts(t *testing.T) {
	for _, c := range [][2]string{
		{"RABBITMQ_HOST", "unset"},
		{"DB_HOST", "none"},
		{"MauiCallback", "maui://authcallback"},
		{"CallBackUrl", "http://webapp:5100"},
		{"RedirectUri", "https://shop.acme.io/signin-oidc"},
		{"AppLink", "myapp://login"},
	} {
		if got := AnalyzeValue(c[0], c[1]); len(got) != 0 {
			t.Errorf("%s=%s: want nothing, got %+v", c[0], c[1], got)
		}
	}
	for _, c := range [][2]string{
		{"RABBITMQ_HOST", "rabbitmq"},
		{"ZK", "zookeeper://zk"},
		{"Custom", "thing://orders:9000"},
		{"uri", "lb://customers-service"},
	} {
		if got := AnalyzeValue(c[0], c[1]); len(got) != 1 {
			t.Errorf("%s=%s: want one target, got %+v", c[0], c[1], got)
		}
	}
}

// Spring, shell and compose defaults all expand, nested ones innermost first.
func TestExpandDefaults(t *testing.T) {
	for in, want := range map[string]string{
		"http://${TRAIN_SERVICE_HOST:ts-train-service}:${TRAIN_SERVICE_PORT:14567}": "http://ts-train-service:14567",
		"${API_URL:-http://api:5001}":            "http://api:5001",
		"${API_URL-http://api:5001}":             "http://api:5001",
		"${A:-${B:-http://api:5001}}":            "http://api:5001",
		"jdbc:mysql://${H:ts-travel-mysql}:3306": "jdbc:mysql://ts-travel-mysql:3306",
	} {
		if got := expandDefaults(in); got != want {
			t.Errorf("expandDefaults(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOtelEnvRefsAndSchemaKeys(t *testing.T) {
	if got := ExpandDefaults("${env:JAEGER_HOST}:${env:JAEGER_GRPC_PORT}"); got != "${JAEGER_HOST}:${JAEGER_GRPC_PORT}" {
		t.Fatalf("unset collector env refs must stay unexpanded, got %q", got)
	}
	if got := ExpandDefaults("${env:OTEL_HOST:-collector}:4317"); got != "collector:4317" {
		t.Fatalf("collector env default: got %q", got)
	}
	if ts := AnalyzeValue("receivers.otlp.protocols.grpc.endpoint", "${env:JAEGER_HOST}:${env:JAEGER_GRPC_PORT}"); len(ts) != 0 {
		t.Fatalf("unset env refs are not hosts: %+v", ts)
	}
	if ts := AnalyzeValue("$schema", "https://flagd.dev/schema/v0/flags.json"); len(ts) != 0 {
		t.Fatalf("$schema is not a dependency: %+v", ts)
	}
}
