package readers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "modernc.org/sqlite" // read-only access to code-review-graph databases

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// crossLinks collects code links that cross a service boundary, one evidence
// row per service pair (with a count and sample) so big graphs stay small.
type crossLinks struct {
	reader string
	pairs  map[[2]string]*pairAcc
	// seen, placed and cross count links read, links with both ends inside a
	// scanned service, and links between two different services.
	seen, placed, cross int
	links               []model.CodeLink
	perPair             map[[2]string]int
	check               *linkCheck
}

// maxLinksPerPair caps the code-level links kept per service pair.
const maxLinksPerPair = 25

type pairAcc struct {
	count     int
	best      float64
	relations map[string]int
	source    string
	line      int
	commit    string
}

// note summarises what a code graph held, so an empty result can be told
// apart from a graph whose paths matched no service.
func (c *crossLinks) note(b *model.Batch, file string) {
	msg := fmt.Sprintf("%s %s: %d code links, %d inside known services, %d across services (%d service pairs)",
		c.reader, filepath.Base(filepath.Dir(file))+"/"+filepath.Base(file), c.seen, c.placed, c.cross, len(c.pairs))
	if c.seen > 0 && c.placed == 0 {
		b.Warnings = append(b.Warnings, msg+"; its paths matched no scanned service, check the scan roots")
		return
	}
	if extra := c.check.summary(); extra != "" {
		msg += "; " + extra
	}
	if c.placed > 0 && len(c.pairs) == 0 {
		// The usual case: services call each other over the network, which a
		// code graph cannot see. Service edges come from the other readers.
		msg += "; services here talk over the network, not through shared code, so service edges come from contracts, config and code addresses"
	}
	b.Notes = append(b.Notes, msg)
}

func newCrossLinks(reader string, sc *scope.Scope) *crossLinks {
	return &crossLinks{reader: reader, pairs: map[[2]string]*pairAcc{}, perPair: map[[2]string]int{}, check: newLinkCheck(sc)}
}

// add records one link. callerFile and calleeFile are absolute paths of the
// code at each end, when the graph gives them; they let the link check ask
// whether the caller really imports the callee.
func (c *crossLinks) add(from, to *scope.Service, relation string, conf float64, source string, line int, caller, callee, callerFile, calleeFile string) {
	c.seen++
	if from == nil || to == nil {
		return
	}
	c.placed++
	if from == to {
		return
	}
	c.cross++
	if !c.check.accept(from, to, callerFile, calleeFile) {
		return
	}
	k := [2]string{from.Name, to.Name}
	a := c.pairs[k]
	if a == nil {
		a = &pairAcc{relations: map[string]int{}, commit: from.Root.Commit}
		c.pairs[k] = a
	}
	a.count++
	a.relations[relation]++
	if caller != "" && callee != "" && c.perPair[k] < maxLinksPerPair {
		c.perPair[k]++
		c.links = append(c.links, model.CodeLink{From: from.Name, To: to.Name, Caller: caller, Callee: callee,
			Relation: relation, Source: source, Line: line, Reader: c.reader})
	}
	if conf > a.best || a.source == "" {
		a.best, a.source, a.line = conf, source, line
	}
}

func (c *crossLinks) emit(b *model.Batch) {
	b.CodeLinks = append(b.CodeLinks, c.links...)
	keys := make([][2]string, 0, len(c.pairs))
	for k := range c.pairs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+keys[i][1] < keys[j][0]+keys[j][1] })
	for _, k := range keys {
		a := c.pairs[k]
		var rels []string
		for r, n := range a.relations {
			rels = append(rels, fmt.Sprintf("%s x%d", r, n))
		}
		sort.Strings(rels)
		b.Evidence = append(b.Evidence, model.Evidence{From: k[0], To: k[1], ToKind: model.KindService, EdgeKind: model.EdgeCode,
			Kind: model.Inferred, Reader: c.reader, Source: a.source, Line: a.line, Commit: a.commit, Confidence: a.best,
			Detail: fmt.Sprintf("%d cross-service code links (%s)", a.count, strings.Join(rels, ", "))})
	}
}

// locate maps a path from a code graph to the service that owns it. Relative
// paths are tried against base (the graph file's repo) and every root.
func locate(sc *scope.Scope, base, p string) *scope.Service {
	if p == "" {
		return nil
	}
	p = filepath.FromSlash(p)
	if filepath.IsAbs(p) {
		return sc.Owner(filepath.Clean(p))
	}
	tries := []string{filepath.Join(base, p)}
	for _, r := range sc.Roots {
		tries = append(tries, filepath.Join(r.Path, p), filepath.Join(filepath.Dir(r.Path), p))
	}
	for _, t := range tries {
		if _, err := os.Stat(t); err == nil {
			if s := sc.Owner(filepath.Clean(t)); s != nil {
				return s
			}
		}
	}
	// The file may be gone (stale graph); fall back to the deepest prefix match.
	for _, t := range tries {
		if s := sc.Owner(filepath.Clean(t)); s != nil {
			return s
		}
	}
	return nil
}

// --- Graphify ----------------------------------------------------------------

// Graphify reads graph.json written by Graphify (networkx node-link format:
// nodes[id,label,source_file,source_location,repo?], links[source,target,
// relation,confidence EXTRACTED|INFERRED|AMBIGUOUS,source_file,source_location]).
// Files are the ones given on the command line plus any graphify-out/graph.json
// found inside a scanned root.
type Graphify struct{ Files []string }

func (Graphify) Name() string { return "graphify" }

var graphifyRelations = map[string]bool{"calls": true, "imports": true, "imports_from": true, "uses": true, "depends_on": true,
	"references": true, "instantiates": true, "extends": true, "implements": true, "inherits": true, "indirect_call": true,
	"re_exports": true, "uses_component": true, "references_constant": true}

var graphifyConf = map[string]float64{"EXTRACTED": 0.6, "INFERRED": 0.45, "AMBIGUOUS": 0.25}

func (g Graphify) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	files := append([]string{}, g.Files...)
	for _, f := range sc.Files {
		if filepath.Base(f.Abs) == "graph.json" && filepath.Base(filepath.Dir(f.Abs)) == "graphify-out" {
			files = append(files, f.Abs)
		}
	}
	for _, p := range dedupe(files) {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		data, err := scope.ReadExternal(p, 512<<20)
		if err != nil {
			b.Warnings = append(b.Warnings, "graphify: "+err.Error())
			continue
		}
		var gj struct {
			Nodes []struct {
				ID             string `json:"id"`
				Label          string `json:"label"`
				SourceFile     string `json:"source_file"`
				SourceLocation string `json:"source_location"`
				Repo           string `json:"repo"`
			} `json:"nodes"`
			Links []struct {
				Source         string `json:"source"`
				Target         string `json:"target"`
				Relation       string `json:"relation"`
				Confidence     string `json:"confidence"`
				SourceFile     string `json:"source_file"`
				SourceLocation string `json:"source_location"`
			} `json:"links"`
		}
		if err := json.Unmarshal(data, &gj); err != nil {
			b.Warnings = append(b.Warnings, fmt.Sprintf("graphify %s: %v", p, err))
			continue
		}
		base := filepath.Dir(p)
		if filepath.Base(base) == "graphify-out" {
			base = filepath.Dir(base)
		}
		owner := map[string]*scope.Service{}
		qid := map[string]string{}
		nodeFile := map[string]string{}
		for _, n := range gj.Nodes {
			if n.SourceFile == "" {
				continue // external library node
			}
			svc := locate(sc, base, n.SourceFile)
			if svc == nil && n.Repo != "" {
				svc = serviceByName(sc, n.Repo)
			}
			owner[n.ID] = svc
			if svc == nil {
				continue
			}
			nodeFile[n.ID] = absFile(sc, base, n.SourceFile)
			rel := repoRel(svc.Root, base, n.SourceFile)
			id := svc.Root.Name + ":" + n.ID
			qid[n.ID] = id
			line := 0
			fmt.Sscanf(strings.TrimPrefix(n.SourceLocation, "L"), "%d", &line)
			label := n.Label
			if label == "" {
				label = n.ID
			}
			b.CodeNodes = append(b.CodeNodes, model.CodeNode{ID: id, Repo: svc.Root.Name, Label: label, File: rel, Line: line, Service: svc.Name})
		}
		cl := newCrossLinks("graphify", sc)
		for _, l := range gj.Links {
			if !graphifyRelations[l.Relation] {
				continue
			}
			conf, ok := graphifyConf[strings.ToUpper(l.Confidence)]
			if !ok {
				conf = 0.4
			}
			line := 0
			fmt.Sscanf(strings.TrimPrefix(l.SourceLocation, "L"), "%d", &line)
			callerFile := nodeFile[l.Source]
			if l.SourceFile != "" {
				callerFile = absFile(sc, base, l.SourceFile)
			}
			calleeFile := nodeFile[l.Target]
			// A depends_on link comes from a build file. The link check sets
			// these aside: building against another running service's module
			// is packaging (an all-in-one image bundling every war), not a call.
			cl.add(owner[l.Source], owner[l.Target], l.Relation, conf, filepath.ToSlash(l.SourceFile), line, qid[l.Source], qid[l.Target], callerFile, calleeFile)
		}
		cl.emit(b)
		cl.note(b, p)
	}
	return b, nil
}

// repoRel turns a code graph path into a path relative to the repo root.
func repoRel(root *scope.Root, base, p string) string {
	p = filepath.FromSlash(p)
	abs := p
	if !filepath.IsAbs(p) {
		abs = filepath.Join(base, p)
		if _, err := os.Stat(abs); err != nil {
			if alt := filepath.Join(root.Path, p); fileExists(alt) {
				abs = alt
			}
		}
	}
	if rel, err := filepath.Rel(root.Path, abs); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(p)
}

// absFile resolves a code graph path to an existing absolute path, or "".
func absFile(sc *scope.Scope, base, p string) string {
	if p == "" {
		return ""
	}
	p = filepath.FromSlash(p)
	if filepath.IsAbs(p) {
		if fileExists(p) {
			return p
		}
		return ""
	}
	tries := []string{filepath.Join(base, p)}
	for _, r := range sc.Roots {
		tries = append(tries, filepath.Join(r.Path, p), filepath.Join(filepath.Dir(r.Path), p))
	}
	for _, t := range tries {
		if fileExists(t) {
			return filepath.Clean(t)
		}
	}
	return ""
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func serviceByName(sc *scope.Scope, name string) *scope.Service {
	for _, s := range sc.Services {
		if s.Name == name || s.Root.Name == name && s.Path == s.Root.Path {
			return s
		}
	}
	return nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		abs, err := filepath.Abs(s)
		if err != nil {
			abs = s
		}
		if !seen[abs] {
			seen[abs] = true
			out = append(out, abs)
		}
	}
	return out
}

// --- code-review-graph ---------------------------------------------------------

// CodeReviewGraph reads the SQLite graph.db that code-review-graph keeps
// (tables nodes[qualified_name,file_path] and edges[kind,source_qualified,
// target_qualified,file_path,line,confidence]). The database is opened
// read-only and immutable. Files given on the command line plus any
// .code-review-graph/graph.db inside a scanned root are read.
type CodeReviewGraph struct{ Files []string }

func (CodeReviewGraph) Name() string { return "code-review-graph" }

var crgKinds = []string{"CALLS", "IMPORTS_FROM", "INHERITS", "REFERENCES", "DEPENDS_ON", "IMPLEMENTS"}

func (c CodeReviewGraph) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	files := append([]string{}, c.Files...)
	for _, f := range sc.Files {
		if filepath.Base(f.Abs) == "graph.db" && filepath.Base(filepath.Dir(f.Abs)) == ".code-review-graph" {
			files = append(files, f.Abs)
		}
	}
	for _, p := range dedupe(files) {
		if err := c.readDB(ctx, sc, p, b); err != nil {
			b.Warnings = append(b.Warnings, fmt.Sprintf("code-review-graph %s: %v", p, err))
		}
	}
	return b, nil
}

func (c CodeReviewGraph) readDB(ctx context.Context, sc *scope.Scope, p string, b *model.Batch) error {
	db, err := sql.Open("sqlite", "file:"+p+"?mode=ro&immutable=1")
	if err != nil {
		return err
	}
	defer db.Close()
	base := filepath.Dir(p)
	if filepath.Base(base) == ".code-review-graph" {
		base = filepath.Dir(base)
	}
	files := map[string]string{} // qualified_name -> file_path
	rows, err := db.QueryContext(ctx, `SELECT qualified_name, file_path FROM nodes`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var q, f string
		if err := rows.Scan(&q, &f); err != nil {
			rows.Close()
			return err
		}
		files[q] = f
	}
	rows.Close()
	ph := strings.TrimSuffix(strings.Repeat("?,", len(crgKinds)), ",")
	args := make([]any, len(crgKinds))
	for i, k := range crgKinds {
		args[i] = k
	}
	rows, err = db.QueryContext(ctx, `SELECT kind, source_qualified, target_qualified, file_path, COALESCE(line,0), COALESCE(confidence,1.0)
	  FROM edges WHERE kind IN (`+ph+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	cache := map[string]*scope.Service{}
	own := func(fp string) *scope.Service {
		if s, ok := cache[fp]; ok {
			return s
		}
		s := locate(sc, base, fp)
		cache[fp] = s
		return s
	}
	cl := newCrossLinks("code-review-graph", sc)
	for rows.Next() {
		var kind, src, tgt, fp string
		var line int
		var conf float64
		if err := rows.Scan(&kind, &src, &tgt, &fp, &line, &conf); err != nil {
			return err
		}
		from := own(fp)
		toFile := files[tgt]
		if toFile == "" && kind == "IMPORTS_FROM" {
			toFile = tgt // import targets are file paths
		}
		if toFile == "" {
			continue // unresolved bare name: no way to place it
		}
		to := own(toFile)
		var caller, callee string
		if from != nil && to != nil {
			caller, callee = from.Root.Name+":crg:"+src, to.Root.Name+":crg:"+tgt
		}
		cl.add(from, to, strings.ToLower(kind), 0.6*clamp(conf), filepath.ToSlash(fp), line, caller, callee,
			absFile(sc, base, fp), absFile(sc, base, toFile))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cl.emit(b)
	cl.note(b, p)
	return nil
}

func clamp(f float64) float64 {
	if f <= 0 || f > 1 {
		return 1
	}
	return f
}
