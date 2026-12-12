package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vaibhav1805/crossdep/internal/mcpserver"
	"github.com/vaibhav1805/crossdep/internal/store"
)

// scanShop scans testdata/shop with every input and returns the database path.
func scanShop(t *testing.T) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "shop.db")
	in := filepath.Join("..", "..", "testdata", "inputs")
	var out bytes.Buffer
	err := run([]string{"scan", "--db", db, filepath.Join("..", "..", "testdata", "shop"),
		"--graphify", filepath.Join(in, "graphify-graph.json"),
		"--observed", filepath.Join(in, "observed.prom"),
		"--mentions", filepath.Join(in, "mentions.jsonl")}, &out)
	if err != nil {
		t.Fatalf("scan: %v\n%s", err, out.String())
	}
	return db
}

func runJSON(t *testing.T, v any, args ...string) {
	t.Helper()
	var out bytes.Buffer
	if err := run(append(args, "--json"), &out); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	if err := json.Unmarshal(out.Bytes(), v); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out.String())
	}
}

type hop struct {
	Node       string   `json:"node"`
	Via        string   `json:"via"`
	EdgeKinds  []string `json:"edge_kinds"`
	Evidence   []string `json:"evidence_kinds"`
	Confidence float64  `json:"confidence"`
	Flags      []string `json:"flags"`
}

func findHop(hs []hop, node, via string) *hop {
	for i := range hs {
		if hs[i].Node == node && hs[i].Via == via {
			return &hs[i]
		}
	}
	return nil
}

func has(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func TestShopEndToEnd(t *testing.T) {
	db := scanShop(t)

	var deps struct {
		Service string `json:"service"`
		Deps    []hop  `json:"deps"`
	}
	runJSON(t, &deps, "deps", "orders", "--db", db)
	pay := findHop(deps.Deps, "payments", "")
	if pay == nil || !has(pay.EdgeKinds, "grpc") || pay.Confidence < 0.95 || !has(pay.Flags, "retiring-mentioned") {
		t.Fatalf("orders -> payments: %+v", pay)
	}
	if h := findHop(deps.Deps, "orders-db", ""); h == nil || !has(h.Evidence, "observed") {
		t.Fatalf("orders -> orders-db: %+v", h)
	}
	if findHop(deps.Deps, "orders-cache", "") == nil || findHop(deps.Deps, "topic:order.created", "") == nil {
		t.Fatalf("helm cache or published topic missing: %+v", deps.Deps)
	}

	// Kubernetes Service DNS name resolves to the right service for queries too.
	var dependents struct {
		Dependents []hop `json:"dependents"`
	}
	runJSON(t, &dependents, "dependents", "orders.shop.svc.cluster.local", "--db", db)
	for _, want := range [][2]string{{"web", ""}, {"inventory", ""}, {"payments", "topic:order.created"}, {"inventory", "topic:order.created"}} {
		if findHop(dependents.Dependents, want[0], want[1]) == nil {
			t.Errorf("dependent %v missing: %+v", want, dependents.Dependents)
		}
	}

	var conflicts []struct {
		From  string   `json:"from"`
		To    string   `json:"to"`
		Flags []string `json:"flags"`
	}
	runJSON(t, &conflicts, "conflicts", "--db", db)
	got := map[string][]string{}
	for _, c := range conflicts {
		got[c.From+">"+c.To] = c.Flags
	}
	if !has(got["inventory>orders"], "undeclared") {
		t.Errorf("inventory->orders should be undeclared: %v", got)
	}
	if !has(got["inventory>legacy-catalog"], "possibly-dead") {
		t.Errorf("inventory->legacy-catalog should be possibly-dead: %v", got)
	}

	// Code facts from Graphify land as inferred evidence.
	var edge struct {
		Evidence []struct {
			Kind   string `json:"kind"`
			Reader string `json:"reader"`
		} `json:"evidence"`
	}
	runJSON(t, &edge, "edge", "notifications", "payments", "--db", db)
	if len(edge.Evidence) == 0 || edge.Evidence[0].Reader != "graphify" || edge.Evidence[0].Kind != "inferred" {
		t.Fatalf("graphify evidence: %+v", edge)
	}
}

func TestSecretsNeverStored(t *testing.T) {
	db := scanShop(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, q := range []string{
		`SELECT COUNT(*) FROM nodes WHERE id LIKE '%leak%'`,
		`SELECT COUNT(*) FROM evidence WHERE to_raw LIKE '%leak%' OR detail LIKE '%hunter2%' OR source LIKE '%/.env'`,
		`SELECT COUNT(*) FROM aliases WHERE alias LIKE '%leak%'`,
	} {
		var n int
		if err := st.DB.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s -> %d %v", q, n, err)
		}
	}
}

func TestRefusesDatabaseInsideScannedRoot(t *testing.T) {
	root := t.TempDir()
	err := run([]string{"scan", "--db", filepath.Join(root, "x.db"), root}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "never writes into scanned repos") {
		t.Fatalf("got %v", err)
	}
}

func TestMCPTools(t *testing.T) {
	db := scanShop(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	ct, srvT := mcp.NewInMemoryTransports()
	if _, err := mcpserver.New(st, "test").Connect(ctx, srvT, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 8 {
		t.Fatalf("tools: %v %v", err, tools)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_dependents", Arguments: map[string]any{"service": "payments-svc", "depth": 2}})
	if err != nil || res.IsError {
		t.Fatalf("%v %+v", err, res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, `"service": "payments"`) || !strings.Contains(text, `"node": "orders"`) || !strings.Contains(text, `"node": "web"`) {
		t.Fatalf("blast radius of payments should reach orders then web:\n%s", text)
	}
	res, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_edge_evidence", Arguments: map[string]any{"from": "nobody", "to": "orders"}})
	if !res.IsError {
		t.Fatal("unknown service should be a tool error")
	}
}
