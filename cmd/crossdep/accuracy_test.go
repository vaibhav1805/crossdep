package main

// Accuracy on real repos: each testdata/real/<repo>.yaml lists the
// dependencies a public multi-service project documents, from its own
// README, manifests or code. The test scans the clone named by the file's
// env variable and checks recall and precision against that list. It is
// skipped when the variable is unset; .github/workflows/real-data.yml sets
// them. With CROSSDEP_REAL_REPORT set, a Markdown table row per repo is
// appended to that file.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/vaibhav1805/crossdep/internal/store"
)

type truthFile struct {
	Repo          string   `yaml:"repo"`
	Commit        string   `yaml:"commit"`
	Env           string   `yaml:"env"`
	Complete      []string `yaml:"complete"`
	IgnoreTargets []string `yaml:"ignore_targets"`
	Edges         []string `yaml:"edges"`
	MinRecall     float64  `yaml:"min_recall"`
	MinPrecision  float64  `yaml:"min_precision"`
}

type pair struct{ from, to string }

func (p pair) String() string { return p.from + " -> " + p.to }

func parsePair(s string) (pair, error) {
	a, b, ok := strings.Cut(s, "->")
	if !ok {
		return pair{}, fmt.Errorf("edge %q: want \"a -> b\"", s)
	}
	return pair{strings.TrimSpace(a), strings.TrimSpace(b)}, nil
}

func loadTruth(t *testing.T, path string) truthFile {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var tf truthFile
	if err := yaml.Unmarshal(b, &tf); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if tf.Env == "" || len(tf.Edges) == 0 || tf.MinRecall == 0 || tf.MinPrecision == 0 {
		t.Fatalf("%s: env, edges, min_recall and min_precision are required", path)
	}
	return tf
}

// score compares found edges with the truth list. Recall counts every
// expected edge. Precision counts found edges that start at a service whose
// outgoing edges are all listed, minus ignored targets.
func score(tf truthFile, found []pair) (recall, precision float64, missed, extra []string, judged int) {
	want := map[pair]bool{}
	for _, e := range tf.Edges {
		p, _ := parsePair(e)
		want[p] = true
	}
	have := map[pair]bool{}
	for _, p := range found {
		have[p] = true
	}
	hit := 0
	for p := range want {
		if have[p] {
			hit++
		} else {
			missed = append(missed, p.String())
		}
	}
	complete := map[string]bool{}
	for _, c := range tf.Complete {
		complete[c] = true
	}
	ignore := map[string]bool{}
	for _, i := range tf.IgnoreTargets {
		ignore[i] = true
	}
	right := 0
	for p := range have {
		if !complete[p.from] || ignore[p.to] {
			continue
		}
		judged++
		if want[p] {
			right++
		} else {
			extra = append(extra, p.String())
		}
	}
	recall = float64(hit) / float64(len(want))
	precision = 1
	if judged > 0 {
		precision = float64(right) / float64(judged)
	}
	sort.Strings(missed)
	sort.Strings(extra)
	return
}

// canonical rewrites the names in a truth file to node ids, the way a
// query resolves them: a name that is no node id but is the alias of
// exactly one node means that node (teastore-db is the compose service db).
func canonical(t *testing.T, db string, tf truthFile) truthFile {
	t.Helper()
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ids := map[string]bool{}
	alias := map[string][]string{}
	rows, err := st.DB.Query(`SELECT id FROM nodes`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		ids[id] = true
	}
	rows.Close()
	rows, err = st.DB.Query(`SELECT alias, node_id FROM aliases`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var a, id string
		_ = rows.Scan(&a, &id)
		alias[a] = append(alias[a], id)
	}
	rows.Close()
	canon := func(n string) string {
		if ids[n] {
			return n
		}
		if m := alias[strings.ToLower(n)]; len(m) == 1 {
			return m[0]
		}
		return n
	}
	for i, e := range tf.Edges {
		if p, err := parsePair(e); err == nil {
			tf.Edges[i] = canon(p.from) + " -> " + canon(p.to)
		}
	}
	for i, c := range tf.Complete {
		tf.Complete[i] = canon(c)
	}
	for i, c := range tf.IgnoreTargets {
		tf.IgnoreTargets[i] = canon(c)
	}
	return tf
}

func foundEdges(t *testing.T, db string) []pair {
	t.Helper()
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Start-order links (compose depends_on alone) are left out, as queries do.
	rows, err := st.DB.Query(`SELECT from_id, to_id FROM edges e WHERE ` + st.EdgeFilter("e"))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.from, &p.to); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestRealAccuracy(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "testdata", "real", "*.yaml"))
	if len(files) == 0 {
		t.Fatal("no testdata/real/*.yaml")
	}
	for _, f := range files {
		tf := loadTruth(t, f)
		name := strings.TrimSuffix(filepath.Base(f), ".yaml")
		t.Run(name, func(t *testing.T) {
			root := realRepo(t, tf.Env)
			r := scanReal(t, root)
			found := foundEdges(t, r.db)
			tf = canonical(t, r.db, tf)
			recall, precision, missed, extra, judged := score(tf, found)
			t.Logf("%s: %d edges found, recall %.2f (%d expected), precision %.2f (%d judged)", name, len(found), recall, len(tf.Edges), precision, judged)
			if len(missed) > 0 {
				t.Logf("missed: %s", strings.Join(missed, ", "))
			}
			if len(extra) > 0 {
				t.Logf("not in the expected list: %s", strings.Join(extra, ", "))
			}
			if out := os.Getenv("CROSSDEP_REAL_REPORT"); out != "" {
				fh, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
				if err == nil {
					fmt.Fprintf(fh, "| %s | %d | %d | %.2f | %.2f | %s |\n", tf.Repo, len(found), len(tf.Edges), recall, precision, strings.Join(missed, ", "))
					fh.Close()
				}
			}
			if recall < tf.MinRecall {
				t.Errorf("recall %.2f below %.2f; missed %v", recall, tf.MinRecall, missed)
			}
			if precision < tf.MinPrecision {
				t.Errorf("precision %.2f below %.2f; unexpected %v", precision, tf.MinPrecision, extra)
			}
		})
	}
}

// TestScore checks the scoring on a small case, so the real-data numbers
// mean what they say.
func TestScore(t *testing.T) {
	tf := truthFile{
		Complete:      []string{"a"},
		IgnoreTargets: []string{"log"},
		Edges:         []string{"a -> b", "a -> c", "x -> y"},
	}
	found := []pair{{"a", "b"}, {"a", "z"}, {"a", "log"}, {"q", "r"}, {"x", "y"}}
	recall, precision, missed, extra, _ := score(tf, found)
	if recall < 0.66 || recall > 0.67 {
		t.Errorf("recall %v, want 2/3", recall)
	}
	if precision != 0.5 {
		t.Errorf("precision %v, want 1/2 (a->b right, a->z wrong, a->log ignored, q->r not judged)", precision)
	}
	if strings.Join(missed, ",") != "a -> c" || strings.Join(extra, ",") != "a -> z" {
		t.Errorf("missed %v extra %v", missed, extra)
	}
	for _, f := range mustGlob(t, filepath.Join("..", "..", "testdata", "real", "*.yaml")) {
		tf := loadTruth(t, f)
		for _, e := range tf.Edges {
			if _, err := parsePair(e); err != nil {
				t.Errorf("%s: %v", f, err)
			}
		}
	}
}

func mustGlob(t *testing.T, pat string) []string {
	t.Helper()
	m, err := filepath.Glob(pat)
	if err != nil || len(m) == 0 {
		t.Fatalf("glob %s: %v", pat, err)
	}
	return m
}
