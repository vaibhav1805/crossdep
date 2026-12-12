package main

import (
	"bytes"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/store"
)

// testdata/workspace holds three small repos and a tool checkout, scanned
// together the way a developer keeps them side by side:
//
//   - alpha and beta both have a "user" and a "redis" (issue 2)
//   - alpha deploys its load-gen folder as "load" in compose and Kubernetes (issue 3)
//   - gamma has a test compose file that starts every service (issue 4)
//   - tool has an example script that names alpha's load-gen and beta's user-db
//   - alpha's web calls beta's billing: the one real cross-repo edge
var workspaceRepos = []string{"alpha", "beta", "gamma", "tool"}

func workspaceRoot(name string) string {
	return filepath.Join("..", "..", "testdata", "workspace", name)
}

func scanRoots(t *testing.T, names ...string) string {
	t.Helper()
	var paths []string
	for _, n := range names {
		paths = append(paths, workspaceRoot(n))
	}
	return scanPaths(t, paths...)
}

func scanPaths(t *testing.T, paths ...string) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "ws.db")
	var out bytes.Buffer
	if err := run(append([]string{"scan", "--db", db}, paths...), &out); err != nil {
		t.Fatalf("scan %v: %v\n%s", paths, err, out.String())
	}
	return db
}

func depNodes(t *testing.T, db, cmd, name string, extra ...string) map[string][]string {
	t.Helper()
	var res struct {
		Deps       []hop `json:"deps"`
		Dependents []hop `json:"dependents"`
	}
	runJSON(t, &res, append([]string{cmd, name, "--db", db}, extra...)...)
	out := map[string][]string{}
	for _, h := range append(res.Deps, res.Dependents...) {
		out[h.Node] = h.Flags
	}
	return out
}

func keys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestWorkspaceKeepsReposApart(t *testing.T) {
	db := scanRoots(t, workspaceRepos...)

	var out bytes.Buffer
	err := run([]string{"deps", "user", "--db", db}, &out)
	if err == nil || !strings.Contains(err.Error(), "alpha/user") || !strings.Contains(err.Error(), "beta/user") {
		t.Fatalf("a name two repos share should ask which one, got %v", err)
	}

	cases := []struct {
		cmd, name string
		want      []string
	}{
		{"deps", "alpha/user", []string{"alpha/redis"}},
		{"deps", "beta/user", []string{"log-server", "user-db"}},
		{"deps", "billing", []string{"beta/redis"}},
		{"dependents", "web", []string{"load-gen"}},
		{"deps", "vote", []string{"gamma/redis"}},
		{"deps", "result", []string{"db"}},
		{"deps", "web", []string{"alpha/user", "billing"}},
		{"deps", "tool", nil},
	}
	for _, c := range cases {
		got := keys(depNodes(t, db, c.cmd, c.name))
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s %s = %v, want %v", c.cmd, c.name, got, c.want)
		}
	}

	if flags := depNodes(t, db, "deps", "web")["billing"]; !has(flags, "cross-repo") {
		t.Errorf("web -> billing crosses repos and should say so, flags %v", flags)
	}
	if flags := depNodes(t, db, "deps", "alpha/user")["alpha/redis"]; has(flags, "cross-repo") {
		t.Errorf("alpha/user -> alpha/redis stays in alpha, flags %v", flags)
	}

	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var n int
	if err := st.DB.QueryRow(`SELECT count(*) FROM nodes WHERE id IN ('load','alpha/load')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the load deployment should be the load-gen folder, not its own node (%d found, %v)", n, err)
	}
}

// Scanning repos together finds what scanning each alone finds, plus the
// edges between them, and nothing else.
func TestWorkspaceMatchesSingleRepoScans(t *testing.T) {
	var paths []string
	for _, r := range workspaceRepos {
		paths = append(paths, workspaceRoot(r))
	}
	if crossing := sameAsAlone(t, paths); crossing != 1 {
		t.Errorf("want one cross-repo edge (web -> billing), got %d", crossing)
	}
}

// The five accuracy repos share many service names (cart, checkout, user,
// payment, shipping, redis) and call nothing in each other. Together they
// must give exactly the edges each gives alone.
func TestRealWorkspace(t *testing.T) {
	var paths []string
	for _, env := range []string{"CROSSDEP_REAL_ROBOT_SHOP", "CROSSDEP_REAL_MICROSERVICES_DEMO", "CROSSDEP_REAL_OTEL_DEMO",
		"CROSSDEP_REAL_PETCLINIC", "CROSSDEP_REAL_TRAIN_TICKET"} {
		paths = append(paths, realRepo(t, env))
	}
	if crossing := sameAsAlone(t, paths); crossing != 0 {
		t.Errorf("these repos do not call each other, yet %d cross-repo edges were found", crossing)
	}
}

// sameAsAlone scans the roots together and one by one, reports every edge
// found only one way, and returns how many edges cross repos.
func sameAsAlone(t *testing.T, paths []string) int {
	t.Helper()
	together := edgeNames(t, scanPaths(t, paths...))
	alone := map[[3]string]bool{}
	for _, p := range paths {
		r := filepath.Base(p)
		for e := range edgeNames(t, scanPaths(t, p)) {
			alone[[3]string{r, e[1], e[2]}] = true
		}
	}
	for e, cross := range together {
		if cross {
			continue
		}
		if !alone[e] {
			t.Errorf("only found together: %v", e)
		}
	}
	for e := range alone {
		if _, ok := together[e]; !ok {
			t.Errorf("only found alone: %v", e)
		}
	}
	crossing := 0
	for e, cross := range together {
		if cross {
			crossing++
			t.Logf("cross-repo: %v", e)
		}
	}
	return crossing
}

// edgeNames maps each edge to {repo of the caller, caller name, target name}
// with repo prefixes dropped, and whether it crosses repos.
func edgeNames(t *testing.T, db string) map[[3]string]bool {
	t.Helper()
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	repo, name := map[string]string{}, map[string]string{}
	rows, err := st.DB.Query(`SELECT id, coalesce(repo,'') FROM nodes`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, r string
		if err := rows.Scan(&id, &r); err != nil {
			t.Fatal(err)
		}
		repo[id], name[id] = r, strings.TrimPrefix(id, r+"/")
	}
	rows.Close()
	out := map[[3]string]bool{}
	for _, p := range foundEdges(t, db) {
		fr, tr := repo[p.from], repo[p.to]
		out[[3]string{fr, name[p.from], name[p.to]}] = fr != "" && tr != "" && fr != tr
	}
	return out
}
