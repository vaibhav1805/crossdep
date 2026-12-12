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
