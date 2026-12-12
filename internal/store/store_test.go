package store

import (
	"path/filepath"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

func ev(from, to string, kind model.EvidenceKind, conf float64) model.Evidence {
	return model.Evidence{From: from, To: to, ToKind: model.KindService, EdgeKind: model.EdgeHTTP, Kind: kind, Reader: "t", Source: "t", Confidence: conf}
}

func build(t *testing.T, batch *model.Batch) *Store {
	t.Helper()
	sc := &scope.Scope{}
	st, err := Create(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.Build(sc, batch, ScanInfo{}); err != nil {
		t.Fatal(err)
	}
	return st
}

func edge(t *testing.T, st *Store, from, to string) Edge {
	t.Helper()
	d, err := st.EdgeEvidence(from, to)
	if err != nil {
		t.Fatal(err)
	}
	return d.Edge
}

func TestIndependentSourcesRaiseConfidence(t *testing.T) {
	st := build(t, &model.Batch{Evidence: []model.Evidence{
		ev("a", "b", model.Declared, 0.8), ev("a", "b", model.Declared, 0.6), // same kind: no boost
		ev("a", "b", model.Observed, 0.9),
		ev("c", "d", model.Declared, 0.8), ev("c", "d", model.Declared, 0.8),
	}})
	if got := edge(t, st, "a", "b").Confidence; got != 0.98 { // 1 - 0.2*0.1
		t.Fatalf("a->b %v", got)
	}
	if got := edge(t, st, "c", "d").Confidence; got != 0.8 {
		t.Fatalf("repeating one kind must not raise confidence: %v", got)
	}
}

func TestFlags(t *testing.T) {
	st := build(t, &model.Batch{
		ObservedClients: []string{"a"},
		Evidence: []model.Evidence{
			ev("a", "b", model.Observed, 0.9), // undeclared
			ev("a", "c", model.Declared, 0.8), // possibly dead: a is traced, a->c never seen
			ev("x", "c", model.Declared, 0.8), // x is not traced: no verdict
			{From: "a", To: "b", ToKind: model.KindService, EdgeKind: model.EdgeMention, Kind: model.Mentioned, Reader: "m", Source: "T-1", Confidence: 0.3, Detail: "We will decommission b"},
			{From: "p", To: "orders.done", ToKind: model.KindTopic, EdgeKind: model.EdgePublish, Kind: model.Declared, Reader: "t", Source: "t", Confidence: 0.8},
		},
	})
	has := func(e Edge, f string) bool { return contains(e.Flags, f) }
	if e := edge(t, st, "a", "b"); !has(e, "undeclared") || !has(e, "retiring-mentioned") {
		t.Fatalf("a->b %v", e.Flags)
	}
	if e := edge(t, st, "a", "c"); !has(e, "possibly-dead") {
		t.Fatalf("a->c %v", e.Flags)
	}
	if e := edge(t, st, "x", "c"); has(e, "possibly-dead") {
		t.Fatalf("x->c %v", e.Flags)
	}
	if e := edge(t, st, "p", "orders.done"); !has(e, "no-known-consumer") {
		t.Fatalf("topic %v", e.Flags)
	}
}

func TestAliasesJoinNames(t *testing.T) {
	st := build(t, &model.Batch{
		Services: []model.ServiceFact{{Name: "payments", Aliases: []model.Alias{{Alias: "payments-svc.shop.svc.cluster.local", Service: "payments", Strength: model.StrengthStrong}}}},
		Evidence: []model.Evidence{ev("orders", "payments-svc.shop.svc.cluster.local", model.Declared, 0.8), ev("orders", "payments-api", model.Observed, 0.9)},
	})
	e := edge(t, st, "orders", "payments")
	if e.EvidenceCount != 2 || !contains(e.Flags, "fuzzy-match") {
		t.Fatalf("%+v", e)
	}
}
