package crossdeps

import "testing"

func TestTopicKey(t *testing.T) {
	cases := map[string]string{
		"exchange robot-shop, routing key orders":          "orders",
		"orders (exchange robot-shop, routing key orders)": "orders",
		"orders":                    "orders",
		"topic `order-events`":      "order-events",
		"queue: payments (durable)": "payments",
		"routing_key=cart.updated":  "cart.updated",
		"  shipping-requests  ":     "shipping-requests",
	}
	for in, want := range cases {
		if got := TopicKey(in); got != want {
			t.Errorf("TopicKey(%q) = %q, want %q", in, got, want)
		}
	}
}
