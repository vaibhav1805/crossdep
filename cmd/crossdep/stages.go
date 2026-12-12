package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/vaibhav1805/crossdep/internal/crossdeps"
	"github.com/vaibhav1805/crossdep/internal/describe"
	"github.com/vaibhav1805/crossdep/internal/embed"
	"github.com/vaibhav1805/crossdep/internal/llm"
	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/readers"
	"github.com/vaibhav1805/crossdep/internal/scope"
	"github.com/vaibhav1805/crossdep/internal/store"
)

// inputs are the files the readers take besides the repos.
type inputs struct {
	config                            string
	graphify, crg, observed, mentions []string
	docs                              string // structure docs folder holding crossdeps.yaml files
}

type docsOpts struct {
	budget, parallel int
	services         []string
	force            bool
}

func outsideRoots(path string, roots []string, what string) error {
	for _, r := range roots {
		ar, err := filepath.Abs(r)
		if err != nil {
			return err
		}
		if path == ar || strings.HasPrefix(path, ar+string(filepath.Separator)) {
			return fmt.Errorf("%s %s would be written inside scanned root %s; crossdep never writes into scanned repos, pick a folder elsewhere", what, path, ar)
		}
	}
	return nil
}

// collect runs the readers. withClaims adds the crossdeps.yaml claims from
// in.docs; the check in `crossdep yaml` leaves them out so the model never
// backs itself.
func collect(ctx context.Context, sc *scope.Scope, in inputs, withClaims bool) (*model.Batch, []string, error) {
	rs := readers.Default()
	rs = append(rs, readers.Graphify{Files: in.graphify}, readers.CodeReviewGraph{Files: in.crg})
	if len(in.observed) > 0 {
		rs = append(rs, readers.Observed{Files: in.observed})
	}
	if len(in.mentions) > 0 {
		rs = append(rs, readers.Mentions{Files: in.mentions})
	}
	if withClaims && in.docs != "" {
		rs = append(rs, readers.CrossdepsYAML{Dir: in.docs})
	}
	batch := &model.Batch{}
	var names []string
	for _, r := range rs {
		b, err := r.Read(ctx, sc)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", r.Name(), err)
		}
		batch.Merge(b)
		names = append(names, r.Name())
		learnAliases(sc, b)
	}
	return batch, names, nil
}

func docsCmd(roots []string, outDir string, in inputs, o docsOpts, asJSON bool, out io.Writer) error {
	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return err
	}
	if err := outsideRoots(absOut, roots, "docs folder"); err != nil {
		return err
	}
	sc, err := scope.New(roots, in.config)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	client, err := llm.FromEnv(ctx)
	if err != nil {
		return err
	}
	res, err := describe.Run(ctx, sc, describe.Options{Client: client, Out: absOut, Budget: o.budget, Services: o.services,
		Force: o.force, Parallel: o.parallel, GraphFiles: in.graphify,
		Log: func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }})
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, res)
	}
	fmt.Fprintf(out, "wrote %d doc(s), %d unchanged, %d kept (edited by a person), %d failed\n",
		len(res.Written), len(res.Unchanged), len(res.Kept), len(res.Failed))
	fmt.Fprintf(out, "claims kept: %d; dropped by the quote check: %d; quotes moved to the right lines: %d\n", res.Claims, res.Rejected, res.Relocated)
	for _, k := range sortedMapKeys(res.Failed) {
		fmt.Fprintf(out, "failed: %s: %s\n", k, res.Failed[k])
	}
	fmt.Fprintln(out, "docs:", absOut)
	return nil
}

// repoDirs returns the repo folders under a docs folder: dir itself when it
// has services/, otherwise each child that does.
func repoDirs(dir string) ([]string, error) {
	if st, err := os.Stat(filepath.Join(dir, "services")); err == nil && st.IsDir() {
		return []string{dir}, nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if st, err := os.Stat(filepath.Join(dir, e.Name(), "services")); e.IsDir() && err == nil && st.IsDir() {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no <repo>/services folders under %s; run `crossdep docs` first", dir)
	}
	return out, nil
}

func yamlCmd(dir string, checkRoots []string, in inputs, asJSON bool, out io.Writer) error {
	dirs, err := repoDirs(dir)
	if err != nil {
		return err
	}
	var st *store.Store
	if len(checkRoots) > 0 {
		tmp, err := os.MkdirTemp("", "crossdep-check-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		sc, err := scope.New(checkRoots, in.config)
		if err != nil {
			return err
		}
		batch, names, err := collect(context.Background(), sc, in, false)
		if err != nil {
			return err
		}
		if st, err = store.Create(filepath.Join(tmp, "check.db")); err != nil {
			return err
		}
		defer st.Close()
		if _, err := st.Build(sc, batch, store.ScanInfo{Readers: names}); err != nil {
			return err
		}
	}
	type row struct {
		Repo, File                                 string
		Services, Deps, Backed, Unbacked, Rejected int
	}
	var rows []row
	for _, d := range dirs {
		f, err := crossdeps.FromDocs(d, time.Now())
		if err != nil {
			return err
		}
		r := row{Repo: f.Repo, File: filepath.Join(d, crossdeps.FileName), Services: len(f.Services), Rejected: len(f.Rejected)}
		for _, s := range f.Services {
			r.Deps += len(s.Dependencies)
		}
		if st != nil {
			r.Backed, r.Unbacked = crossdeps.Verify(f, st)
		}
		if err := f.Save(r.File); err != nil {
			return err
		}
		rows = append(rows, r)
	}
	if asJSON {
		return printJSON(out, rows)
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "REPO\tSERVICES\tDEPENDENCIES\tBACKED BY READERS\tMODEL ONLY\tREJECTED CLAIMS\tFILE")
	for _, r := range rows {
		b, u := fmt.Sprint(r.Backed), fmt.Sprint(r.Unbacked)
		if st == nil {
			b, u = "-", "-"
		}
		fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\t%d\t%s\n", r.Repo, r.Services, r.Deps, b, u, r.Rejected, r.File)
	}
	return tw.Flush()
}

func ingestCmd(dbPath, docsDir string, asJSON bool, out io.Writer) error {
	st, err := store.OpenRW(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	emb, err := embed.FromEnv()
	if err != nil {
		return err
	}
	sum, err := st.IngestDocs(context.Background(), docsDir, emb, nil)
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, sum)
	}
	printIngest(out, sum)
	return nil
}

func printIngest(out io.Writer, s *store.IngestSummary) {
	fmt.Fprintf(out, "docs: %d (%d added, %d updated, %d unchanged, %d removed), %d passages", s.Docs, s.Added, s.Updated, s.Unchanged, s.Removed, s.Chunks)
	if s.Embedder != "" {
		fmt.Fprintf(out, ", %d embedded and %d reused with %s", s.Embedded, s.Reused, s.Embedder)
	} else {
		fmt.Fprint(out, ", keyword search only (no embedder configured)")
	}
	fmt.Fprintln(out)
	if len(s.Unmatched) > 0 {
		fmt.Fprintf(out, "docs for services not in the graph: %s\n", strings.Join(s.Unmatched, ", "))
	}
}

func findCmd(st *store.Store, q, mode string, limit int, asJSON bool, out io.Writer) error {
	emb, err := embed.FromEnv()
	if err != nil {
		return err
	}
	res, err := st.Find(context.Background(), q, mode, limit, emb)
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, res)
	}
	if res.Note != "" {
		fmt.Fprintln(out, "note:", res.Note)
	}
	if len(res.Hits) == 0 {
		fmt.Fprintln(out, "no matching services")
		return nil
	}
	for i, h := range res.Hits {
		fmt.Fprintf(out, "%d. %s  (score %.4f, %s)\n", i+1, h.Service, h.Score, res.Mode)
		for _, p := range h.Passages {
			fmt.Fprintf(out, "   %s: %s\n", p.Heading, trunc(strings.Join(strings.Fields(p.Text), " "), 160))
			if len(p.Refs) > 0 {
				fmt.Fprintf(out, "     evidence: %s\n", strings.Join(p.Refs, ", "))
			}
		}
	}
	return nil
}

func ownerCmd(st *store.Store, q string, asJSON bool, out io.Writer) error {
	o, err := st.Owner(q)
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, o)
	}
	fmt.Fprintf(out, "%s is owned by %s (%s)\n", q, o.Service, o.How)
	if o.Node != nil {
		fmt.Fprintf(out, "code node: %s (%s:%d)\n", o.Node.ID, o.Node.File, o.Node.Line)
	}
	for _, p := range o.Passages {
		fmt.Fprintf(out, "doc %s: %s\n", p.Heading, trunc(strings.Join(strings.Fields(p.Text), " "), 160))
	}
	return nil
}

func edgeCode(st *store.Store, from, to string, asJSON bool, out io.Writer) error {
	fid, tid, links, err := st.EdgeCode(from, to)
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, map[string]any{"from": fid, "to": tid, "code": links})
	}
	if len(links) == 0 {
		fmt.Fprintf(out, "%s -> %s: no code linked to this edge\n", fid, tid)
		return nil
	}
	fmt.Fprintf(out, "%s -> %s: %d code link(s)\n", fid, tid, len(links))
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ROLE\tCALLER\tCALLEE\tSEEN AT\tREADER")
	for _, l := range links {
		at := l.File
		if l.Line > 0 {
			at = fmt.Sprintf("%s:%d", l.File, l.Line)
		}
		caller, callee := codeName(l.Caller), codeName(l.Callee)
		// with no code-graph node to name, show what the reader cited
		if l.Symbol != "" && l.Role == "handler" && l.Callee == nil {
			callee = l.Symbol
		}
		if l.Symbol != "" && l.Role == "caller" && l.Caller == nil {
			caller = l.Symbol
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", l.Role, caller, callee, at, l.Reader)
	}
	return tw.Flush()
}

func codeName(n *store.CodeNode) string {
	if n == nil {
		return "-"
	}
	if n.Label != "" {
		return fmt.Sprintf("%s (%s:%d)", n.Label, n.File, n.Line)
	}
	return n.ID
}

func sortedMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

// learnAliases hands the deployed names one reader tied to a folder service
// to the readers after it (code literals match "http://vets-service/" to
// spring-petclinic-vets-service once compose has said so).
func learnAliases(sc *scope.Scope, b *model.Batch) {
	for _, f := range b.Services {
		for _, a := range f.Aliases {
			if a.Strength == model.StrengthStrong || a.Strength == model.StrengthExact {
				sc.Learn(f.Repo, f.Name, a.Alias)
			}
		}
	}
	for _, a := range b.Aliases {
		if a.Strength == model.StrengthStrong || a.Strength == model.StrengthExact {
			sc.Learn("", a.Service, a.Alias)
		}
	}
}
