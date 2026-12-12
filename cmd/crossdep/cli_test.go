package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vaibhav1805/crossdep/internal/mcpserver"
	"github.com/vaibhav1805/crossdep/internal/store"
)

func runText(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := run(args, &out); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out.String())
	}
	return out.String()
}

func TestCLIHelpVersionAndErrors(t *testing.T) {
	for _, args := range [][]string{nil, {"help"}, {"--help"}} {
		if out := runText(t, args...); !strings.Contains(out, "crossdep") || !strings.Contains(out, "scan") {
			t.Fatalf("usage for %v: %s", args, out)
		}
	}
	if out := runText(t, "version"); !strings.HasPrefix(out, "crossdep ") {
		t.Fatal(out)
	}
	db := scanShop(t)
	bad := []struct {
		args []string
		want string
	}{
		{[]string{"scan"}, "at least one ROOT"},
		{[]string{"deps", "--db", db}, "needs one SERVICE"},
		{[]string{"deps", "a", "b", "--db", db}, "needs one SERVICE"},
		{[]string{"edge", "web", "--db", db}, "needs FROM and TO"},
		{[]string{"frobnicate", "--db", db}, "unknown command"},
		{[]string{"services", "--db", filepath.Join(t.TempDir(), "none.db")}, "crossdep scan"},
		{[]string{"deps", "no-such-service", "--db", db}, "no service"},
		{[]string{"deps", "web", "--depth", "x", "--db", db}, "invalid value"},
		{[]string{"scan", filepath.Join(t.TempDir(), "missing")}, "no such file"},
	}
	for _, c := range bad {
		err := run(c.args, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: got %v, want %q", c.args, err, c.want)
		}
	}
}

func TestCLITextOutputs(t *testing.T) {
	db := scanShop(t)
	if out := runText(t, "services", "--db", db); !strings.Contains(out, "NODE") || !strings.Contains(out, "orders") {
		t.Fatalf("services: %s", out)
	}
	if out := runText(t, "services", "--kind", "topic", "--db", db); strings.Contains(out, "\norders ") {
		t.Fatalf("kind filter: %s", out)
	}
	// Flags may come after the positional argument.
	if out := runText(t, "deps", "web", "--depth", "2", "--db", db); !strings.Contains(out, "web depends on:") || !strings.Contains(out, "DEPTH") {
		t.Fatalf("deps: %s", out)
	}
	if out := runText(t, "dependents", "payments", "--db", db); !strings.Contains(out, "is depended on by:") {
		t.Fatalf("dependents: %s", out)
	}
	if out := runText(t, "edge", "web", "orders", "--db", db); !strings.Contains(out, "web -> orders") || !strings.Contains(out, "READER") {
		t.Fatalf("edge: %s", out)
	}
	if out := runText(t, "conflicts", "--db", db); !strings.Contains(out, "FLAGS") {
		t.Fatalf("conflicts: %s", out)
	}
	if out := runText(t, "conflicts", "--flag", "no-such-flag", "--db", db); !strings.Contains(out, "no conflicts") {
		t.Fatalf("conflicts filter: %s", out)
	}
}

func TestScanJSONAndRescan(t *testing.T) {
	db := filepath.Join(t.TempDir(), "shop.db")
	shop := filepath.Join("..", "..", "testdata", "shop")
	type summary struct {
		Services int `json:"services"`
		Edges    int `json:"edges"`
	}
	var res struct {
		Summary summary `json:"summary"`
		Skipped int     `json:"secret_files_skipped"`
	}
	runJSON(t, &res, "scan", shop, "--db", db)
	sum := res.Summary
	if sum.Services == 0 || sum.Edges == 0 {
		t.Fatalf("summary: %+v", sum)
	}
	if res.Skipped == 0 {
		t.Fatal("the shop fixture has a .env that must be skipped and counted")
	}
	first := sum
	runJSON(t, &res, "scan", shop, "--db", db)
	sum = res.Summary
	if sum.Services != first.Services || sum.Edges != first.Edges {
		t.Fatalf("a rescan replaces the database with the same result: %+v vs %+v", first, sum)
	}
}

func TestScanNeverWritesIntoRoots(t *testing.T) {
	shop, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "shop"))
	before := listTree(t, shop)
	scanShop(t)
	if after := listTree(t, shop); after != before {
		t.Fatalf("scan changed the scanned tree:\n%s\nvs\n%s", before, after)
	}
}

func listTree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil {
			b.WriteString(p + " " + info.ModTime().String() + "\n")
		}
		return nil
	})
	return b.String()
}

func TestMCPAllTools(t *testing.T) {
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
	tools, _ := cs.ListTools(ctx, nil)
	for _, tl := range tools.Tools {
		if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
			t.Errorf("%s must be marked read-only", tl.Name)
		}
	}
	call := func(name string, args map[string]any) (string, bool) {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return res.Content[0].(*mcp.TextContent).Text, res.IsError
	}
	text, isErr := call("list_services", map[string]any{})
	var nodes []map[string]any
	if isErr || json.Unmarshal([]byte(text), &nodes) != nil || len(nodes) == 0 {
		t.Fatalf("list_services: %s", text)
	}
	text, _ = call("list_services", map[string]any{"kind": "topic"})
	if strings.Contains(text, `"kind": "service"`) {
		t.Fatalf("kind filter: %s", text)
	}
	if text, isErr = call("get_dependencies", map[string]any{"service": "web"}); isErr || !strings.Contains(text, `"node": "orders"`) {
		t.Fatalf("get_dependencies: %s", text)
	}
	if text, isErr = call("get_edge_evidence", map[string]any{"from": "web", "to": "orders"}); isErr || !strings.Contains(text, `"evidence"`) {
		t.Fatalf("get_edge_evidence: %s", text)
	}
	if text, isErr = call("list_conflicts", map[string]any{}); isErr || !strings.HasPrefix(strings.TrimSpace(text), "[") {
		t.Fatalf("list_conflicts: %s", text)
	}
	if _, isErr = call("get_dependencies", map[string]any{"service": "no-such"}); !isErr {
		t.Fatal("unknown service is a tool error")
	}
}
