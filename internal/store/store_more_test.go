package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/model"
)

func TestCreateRefusesForeignFilesAndReplacesOwnDatabase(t *testing.T) {
	dir := t.TempDir()
	foreign := filepath.Join(dir, "notes.db")
	if err := os.WriteFile(foreign, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(foreign); err == nil {
		t.Fatal("must not overwrite a file that is not a crossdep database")
	}
	if b, _ := os.ReadFile(foreign); string(b) != "precious" {
		t.Fatal("foreign file was changed")
	}
	other := filepath.Join(dir, "other.db")
	db, err := sql.Open("sqlite", other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE meta(key TEXT, value TEXT); INSERT INTO meta VALUES('tool','something-else')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Create(other); err == nil {
		t.Fatal("must not overwrite another tool's SQLite database")
	}
	own := filepath.Join(dir, "nested", "x.db")
	st, err := Create(own)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = Create(own) // a second scan replaces the first
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
}

func TestOpenChecks(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(filepath.Join(dir, "missing.db")); err == nil || !strings.Contains(err.Error(), "crossdep scan") {
		t.Fatalf("missing database: %v", err)
	}
	p := filepath.Join(dir, "x.db")
	st, err := Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`UPDATE meta SET value='0' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := Open(p); err == nil || !strings.Contains(err.Error(), "rescan") {
		t.Fatalf("old schema must ask for a rescan: %v", err)
	}
}

func TestResolveAndWalk(t *testing.T) {
	st := build(t, &model.Batch{
		Services: []model.ServiceFact{
			{Name: "web", Kind: model.KindService},
			{Name: "orders", Kind: model.KindService, Aliases: []model.Alias{{Alias: "orders.shop.svc.cluster.local", Service: "orders", Strength: model.StrengthStrong}}},
			{Name: "payments", Kind: model.KindService},
			{Name: "payments-worker", Kind: model.KindService},
			{Name: "ledger", Kind: model.KindService},
		},
		Evidence: []model.Evidence{
			ev("web", "orders", model.Declared, 0.8),
			ev("orders", "payments", model.Declared, 0.8),
			ev("payments", "ledger", model.Mentioned, 0.3),
		},
	})
	for in, want := range map[string]string{"orders.shop.svc.cluster.local": "orders", "orders.shop": "orders", "ORDERS": "orders", "web-service": "web"} {
		if got, err := st.Resolve(in); err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := st.Resolve("nothing-like-it"); err == nil {
		t.Fatal("unknown name must fail")
	}
	_, hops, err := st.Walk("web", true, 1, 0)
	if err != nil || len(hops) != 1 || hops[0].Node != "orders" {
		t.Fatalf("depth 1: %+v %v", hops, err)
	}
	_, hops, _ = st.Walk("web", true, 5, 0)
	if len(hops) != 3 {
		t.Fatalf("depth 5 reaches ledger: %+v", hops)
	}
	_, hops, _ = st.Walk("web", true, 5, 0.5)
	if len(hops) != 2 {
		t.Fatalf("min confidence drops the mention-only hop: %+v", hops)
	}
	_, hops, _ = st.Walk("ledger", false, 5, 0)
	if len(hops) != 3 {
		t.Fatalf("upstream walk: %+v", hops)
	}
	_, hops, _ = st.Walk("web", true, 0, 0)
	if len(hops) != 1 {
		t.Fatalf("depth 0 means 1: %+v", hops)
	}
}

func TestAmbiguousFuzzyName(t *testing.T) {
	st := build(t, &model.Batch{Services: []model.ServiceFact{
		{Name: "billing-api", Kind: model.KindService},
		{Name: "billing-worker", Kind: model.KindService},
	}})
	if _, err := st.Resolve("billing"); err == nil || !strings.Contains(err.Error(), "several") {
		t.Fatalf("two fuzzy matches must be reported, not guessed: %v", err)
	}
}

func TestConflictsFilterAndOrder(t *testing.T) {
	st := build(t, &model.Batch{
		Services: []model.ServiceFact{{Name: "a", Kind: model.KindService}, {Name: "b", Kind: model.KindService}, {Name: "c", Kind: model.KindService}},
		Evidence: []model.Evidence{
			ev("a", "b", model.Observed, 0.9),
			ev("a", "c", model.Mentioned, 0.3),
			ev("b", "unknown-host", model.Declared, 0.8),
		},
	})
	all, err := st.Conflicts("")
	if err != nil || len(all) < 2 {
		t.Fatalf("conflicts: %+v %v", all, err)
	}
	if !contains(all[0].Flags, "undeclared") {
		t.Fatalf("undeclared comes first: %+v", all)
	}
	only, _ := st.Conflicts("mentioned-only")
	if len(only) != 1 || only[0].To != "c" {
		t.Fatalf("filter: %+v", only)
	}
	none, _ := st.Conflicts("no-such-flag")
	if len(none) != 0 {
		t.Fatalf("unknown flag: %+v", none)
	}
}

func TestEvidenceIsKept(t *testing.T) {
	st := build(t, &model.Batch{Evidence: []model.Evidence{
		{From: "a", To: "b", ToKind: model.KindService, EdgeKind: model.EdgeGRPC, Kind: model.Declared, Reader: "contracts:proto", Source: "repo/a/b.proto", Line: 7, Confidence: 0.85, Detail: "client copy"},
	}})
	d, err := st.EdgeEvidence("a", "b")
	if err != nil || len(d.Evidence) != 1 {
		t.Fatalf("%+v %v", d, err)
	}
	e := d.Evidence[0]
	if e.Source != "repo/a/b.proto" || e.Line != 7 || e.Reader != "contracts:proto" {
		t.Fatalf("evidence fields: %+v", e)
	}
	if _, err := st.EdgeEvidence("b", "a"); err == nil {
		t.Fatal("no edge in the other direction")
	}
}
