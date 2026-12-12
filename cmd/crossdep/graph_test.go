package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestGraphCommandMermaidAndDot(t *testing.T) {
	db := scanShop(t)
	mer := runText(t, "graph", "--db", db)
	for _, want := range []string{"flowchart LR", `n_orders["orders"]`, "n_orders ==>|grpc| n_payments", `n_orders_db[("orders-db")]:::database`, "classDef service"} {
		if !strings.Contains(mer, want) {
			t.Errorf("mermaid output lacks %q:\n%s", want, mer)
		}
	}
	dot := runText(t, "graph", "--db", db, "--format", "dot")
	if !strings.HasPrefix(dot, "digraph crossdep {") || !strings.Contains(dot, `"web" -> "orders"`) || !strings.HasSuffix(strings.TrimSpace(dot), "}") {
		t.Fatalf("dot output:\n%s", dot)
	}
	only := runText(t, "graph", "--db", db, "--format", "dot", "--service", "payments")
	for _, l := range strings.Split(only, "\n") {
		if strings.Contains(l, " -> ") && !strings.Contains(l, `"payments"`) {
			t.Errorf("--service payments kept an unrelated edge: %s", l)
		}
	}
	if !strings.Contains(only, `"orders" -> "payments"`) {
		t.Errorf("--service payments lost its dependents:\n%s", only)
	}
	code := runText(t, "graph", "--db", db, "--format", "dot", "--code")
	if !strings.Contains(code, "cluster_") || !strings.Contains(code, "constraint=false") {
		t.Errorf("--code should draw code clusters and code calls:\n%s", code)
	}
	if strings.Contains(dot, "cluster_") {
		t.Error("code clusters only with --code")
	}
	var out bytes.Buffer
	if err := run([]string{"graph", "--db", db, "--format", "png"}, &out); err == nil {
		t.Error("unknown format should fail")
	}
}
