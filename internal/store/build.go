package store

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// Resolution penalties: a guess at identity weakens the evidence.
const (
	fuzzyPenalty     = 0.85
	ambiguousPenalty = 0.7
	maxConfidence    = 0.99
)

var strengthRank = map[string]int{model.StrengthExact: 3, model.StrengthStrong: 2, model.StrengthFuzzy: 1}

type node struct {
	id, name, kind, path, repo, commit, origin string
}

type aliasRow struct {
	alias, node, origin, strength string
}

type evRow struct {
	model.Evidence
	fromID, toID, resolution string
}

// Builder resolves raw names to nodes in memory, then writes everything.
type Builder struct {
	nodes    map[string]*node
	aliases  map[string]map[string]aliasRow
	observed map[string]bool
	joined   map[string]map[string]bool // repo -> nodes of other repos its deployment files point at
	evidence []evRow
	warnings []string
	notes    []string
	// Several repos in one scan: nodes belong to the repo whose files name
	// them, and a name resolves inside its own repo first (see repos.go).
	multi bool
	roots map[string]bool
	ctx   string // repo of the fact or evidence being resolved
	cross bool   // whether a lookup may land on another repo's service
}

func newBuilder() *Builder {
	return &Builder{nodes: map[string]*node{}, aliases: map[string]map[string]aliasRow{}, observed: map[string]bool{}, roots: map[string]bool{}}
}

func (b *Builder) addNode(id, kind, path, repo, commit, origin string) *node {
	if n, ok := b.nodes[id]; ok {
		return n
	}
	name := id
	if repo != "" && strings.HasPrefix(id, resolve.Normalize(repo)+"/") {
		name = strings.TrimPrefix(id, resolve.Normalize(repo)+"/")
	}
	n := &node{id: id, name: name, kind: kind, path: path, repo: repo, commit: commit, origin: origin}
	b.nodes[id] = n
	b.addAlias(id, id, origin, model.StrengthExact)
	if name != id {
		b.addAlias(name, id, origin, model.StrengthExact) // "user" names robot-shop/user as much as sock-shop/user
	}
	return n
}

func (b *Builder) addAlias(alias, nodeID, origin, strength string) {
	a := resolve.Normalize(alias)
	if a == "" {
		return
	}
	m := b.aliases[a]
	if m == nil {
		m = map[string]aliasRow{}
		b.aliases[a] = m
	}
	if old, ok := m[nodeID]; ok && strengthRank[old.strength] >= strengthRank[strength] {
		return
	}
	m[nodeID] = aliasRow{alias: a, node: nodeID, origin: origin, strength: strength}
}

func isTopic(n *node) bool { return n.kind == model.KindTopic }

// lookupWhere finds the node for a raw name among the nodes keep accepts (all
// when keep is nil). wantTopic limits the search to topic nodes (or to
// non-topic nodes when false).
func (b *Builder) lookupWhere(raw string, wantTopic, allowFuzzy bool, keep func(*node) bool) (string, string) {
	cands := []string{raw}
	if !wantTopic {
		cands = resolve.HostCandidates(raw)
	} else {
		cands = []string{"topic:" + raw, raw}
	}
	for _, c := range cands {
		m := b.aliases[resolve.Normalize(c)]
		best, bestRank, tie := "", 0, false
		for id, row := range m {
			if isTopic(b.nodes[id]) != wantTopic || (keep != nil && !keep(b.nodes[id])) {
				continue
			}
			r := strengthRank[row.strength]
			switch {
			case r > bestRank:
				best, bestRank, tie = id, r, false
			case r == bestRank && id != best:
				tie = true
				if id < best {
					best = id
				}
			}
		}
		if best != "" {
			if tie {
				return best, "ambiguous"
			}
			if bestRank == strengthRank[model.StrengthFuzzy] {
				return best, "fuzzy"
			}
			return best, "exact"
		}
	}
	if !allowFuzzy || wantTopic {
		return "", ""
	}
	for _, c := range cands {
		key := resolve.FuzzyKey(c)
		matches := map[string]bool{}
		for alias, m := range b.aliases {
			if resolve.FuzzyKey(alias) != key {
				continue
			}
			for id := range m {
				if !isTopic(b.nodes[id]) && (keep == nil || keep(b.nodes[id])) {
					matches[id] = true
				}
			}
		}
		if len(matches) == 1 {
			for id := range matches {
				return id, "fuzzy"
			}
		}
		if len(matches) > 1 {
			ids := sortedKeys(matches)
			return ids[0], "ambiguous"
		}
	}
	return "", ""
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (b *Builder) addScope(sc *scope.Scope) {
	count := map[string]int{}
	for _, svc := range sc.Services {
		count[resolve.Normalize(svc.Name)]++
	}
	for _, svc := range sc.Services {
		id := resolve.Normalize(svc.Name)
		if count[id] > 1 || b.multi { // several repos: qualify with the repo (unqualify drops it again when unique)
			id = resolve.Normalize(svc.Root.Name) + "/" + id
		}
		rel, _ := filepath.Rel(svc.Root.Path, svc.Path)
		n := b.addNode(id, model.KindService, filepath.ToSlash(filepath.Join(svc.Root.Name, rel)), svc.Root.Name, svc.Root.Commit, "scope")
		if count[resolve.Normalize(svc.Name)] == 1 || b.multi {
			b.addAlias(svc.Name, n.id, "scope:dir", model.StrengthExact)
		}
		b.addAlias(svc.Root.Name+"/"+svc.Name, n.id, "scope:repo", model.StrengthExact)
		if svc.Path == svc.Root.Path {
			b.addAlias(svc.Root.Name, n.id, "scope:repo", model.StrengthStrong)
		}
		for _, a := range svc.Aliases {
			b.addAlias(a, n.id, "scope:manifest", model.StrengthStrong)
		}
	}
}

func (b *Builder) ensureService(raw, kind, origin string) (string, string) {
	if id, how := b.lookup(raw, false, kind == model.KindService); id != "" && !distinctVariants(raw, id, how) {
		return id, how
	}
	id := b.newID(raw)
	b.addNode(id, kind, "", b.ctxRepo(), "", origin)
	return id, "created"
}

func (b *Builder) addBatch(batch *model.Batch) {
	pending := batch.Aliases
	applyAliases := func(create bool) {
		var rest []model.Alias
		for _, a := range pending {
			b.ctx = b.repoOf(a.Origin)
			id, _ := b.lookup(a.Service, false, false)
			if id == "" && !create {
				rest = append(rest, a)
				continue
			}
			if id == "" {
				id, _ = b.ensureService(a.Service, model.KindService, a.Origin)
			}
			b.addAlias(a.Alias, id, a.Origin, a.Strength)
		}
		pending = rest
		b.ctx = ""
	}
	applyAliases(false)
	// Facts that name a known node go first, and their aliases with them, so
	// a later fact can reach that node by one of those aliases (a Kubernetes
	// deployment "load" finds the load-gen folder through the compose service
	// "load" that builds it) whatever order the readers ran in.
	facts := batch.Services
	for progress := true; progress && len(facts) > 0; {
		progress = false
		var rest []model.ServiceFact
		for _, f := range facts {
			if id := b.resolveFact(f); id != "" {
				b.applyFact(f, id)
				progress = true
			} else {
				rest = append(rest, f)
			}
		}
		facts = rest
	}
	for _, f := range facts {
		id := b.resolveFact(f)
		if id == "" {
			kind := f.Kind
			if kind == "" {
				kind = model.KindService
			}
			b.ctx = b.factRepo(f)
			var how string
			id, how = b.ensureService(f.Name, kind, f.Origin)
			// Two names declared by the same kind of file are two
			// services: compose "pdf" is not compose "pdf-worker", however
			// alike they look. A guess only bridges kinds of sources (a
			// Kubernetes "cart" and the folder cartservice).
			if (how == "fuzzy" || how == "ambiguous") && b.declaredBy(id, f.Origin, f.Name) {
				id = b.newID(f.Name)
				b.addNode(id, kind, "", b.ctxRepo(), "", f.Origin)
			}
			b.ctx = ""
		}
		b.applyFact(f, id)
	}
	applyAliases(true)
	for _, e := range batch.Evidence {
		b.addEvidence(e)
	}
	b.ctx, b.cross = "", false
	// Resolve traced clients after evidence so callers seen only in traces exist.
	for _, c := range batch.ObservedClients {
		if id, _ := b.lookup(c, false, true); id != "" {
			b.observed[id] = true
		}
	}
	b.warnings = append(b.warnings, batch.Warnings...)
	b.notes = append(b.notes, batch.Notes...)
}

// resolveFact finds the node a service fact names, by its own name or any
// alias that is not a guess. Facts never resolve to another repo's node.
func (b *Builder) resolveFact(f model.ServiceFact) string {
	b.ctx = b.factRepo(f)
	defer func() { b.ctx = "" }()
	id, _ := b.lookup(f.Name, false, false)
	for _, a := range f.Aliases {
		if id != "" {
			break
		}
		if a.Strength != model.StrengthFuzzy {
			id, _ = b.lookup(a.Alias, false, false)
		}
	}
	return id
}

// declaredBy reports that a node already carries a name, other than name,
// given by the same kind of source as origin (compose:, kubernetes:, helm:).
func (b *Builder) declaredBy(id, origin, name string) bool {
	kind, _, ok := strings.Cut(origin, ":")
	if !ok {
		return false
	}
	want := resolve.Normalize(name)
	for alias, m := range b.aliases {
		if row, ok := m[id]; ok && alias != want && strings.HasPrefix(row.origin, kind+":") && row.strength != model.StrengthFuzzy {
			return true
		}
	}
	return false
}

func (b *Builder) deployedElsewhere(id string) bool {
	for _, m := range b.joined {
		if m[id] {
			return true
		}
	}
	return false
}

func (b *Builder) applyFact(f model.ServiceFact, id string) {
	// A deployment file in one repo that points at another repo's service
	// (image getsentry/relay next to a clone of relay) joins the two: the
	// deploying repo then reaches that node by the names it uses for it.
	if from := b.repoOf(f.Origin); b.multi && from != "" && b.nodes[id].repo != "" && b.nodes[id].repo != from && f.Repo == b.nodes[id].repo {
		if b.joined == nil {
			b.joined = map[string]map[string]bool{}
		}
		if b.joined[from] == nil {
			b.joined[from] = map[string]bool{}
		}
		b.joined[from][id] = true
	}
	kind := f.Kind
	if kind == "" {
		kind = model.KindService
	}
	n := b.nodes[id]
	if n.path == "" && f.Path != "" {
		n.path = f.Path
	}
	if n.kind != kind && n.origin != "scope" && kind != model.KindService {
		n.kind = kind
	}
	for _, a := range f.Aliases {
		b.addAlias(a.Alias, id, a.Origin, a.Strength)
	}
}

func (b *Builder) addEvidence(e model.Evidence) {
	b.ctx, b.cross = b.repoOf(e.Source), false
	defer func() { b.ctx, b.cross = "", false }()
	fromID, fromHow := b.ensureService(e.From, model.KindService, e.Reader)
	// A service that another repo's deployment files deploy takes its
	// wiring from there: the compose files of its own repo describe how to
	// run it alone for development (its own test database, a mock store).
	if b.deployedElsewhere(fromID) && (e.Reader == "compose" || e.Reader == "config:env-template" || strings.HasPrefix(e.Reader, "monitoring")) && b.ctx == b.nodes[fromID].repo {
		return
	}
	b.cross = true
	var toID, toHow string
	if e.ToKind == model.KindTopic {
		toID, toHow = b.lookup(e.To, true, false)
		if toID == "" {
			toID = "topic:" + resolve.Normalize(e.To)
			b.addNode(toID, model.KindTopic, "", "", "", e.Reader)
			b.addAlias(e.To, toID, e.Reader, model.StrengthExact)
			toHow = "created"
		}
	} else {
		toID, toHow = b.lookup(e.To, false, true)
		if toID == "" {
			kind := e.ToKind
			if kind == "" {
				kind = model.KindService
			}
			if kind == model.KindService && strings.Contains(e.To, ".") && len(resolve.HostCandidates(e.To)) == 1 {
				kind = model.KindExternal
			}
			toID = b.newID(e.To)
			b.addNode(toID, kind, "", b.ctxRepo(), "", "unresolved")
			toHow = "created"
		} else if n := b.nodes[toID]; n.origin != "scope" && n.kind == model.KindService &&
			(e.ToKind == model.KindDatabase || e.ToKind == model.KindCache || e.ToKind == model.KindBroker) {
			n.kind = e.ToKind
		}
	}
	if fromID == toID {
		return
	}
	conf := e.Confidence
	how := worst(fromHow, toHow)
	switch how {
	case "fuzzy":
		conf *= fuzzyPenalty
	case "ambiguous":
		conf *= ambiguousPenalty
	}
	e.Confidence = math.Round(math.Min(conf, maxConfidence)*1000) / 1000
	b.evidence = append(b.evidence, evRow{Evidence: e, fromID: fromID, toID: toID, resolution: how})
}

func worst(a, b string) string {
	rank := map[string]int{"exact": 0, "created": 1, "cross-repo": 2, "fuzzy": 3, "ambiguous": 4}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// genericEdge kinds say only "there is a link"; they are hidden when a source
// names the protocol (the evidence rows keep them).
var genericEdge = map[string]bool{model.EdgeNetwork: true, model.EdgeDepends: true, model.EdgeMention: true, model.EdgeStartOrder: true}

// Edge is a scored dependency between two nodes.
type Edge struct {
	From          string   `json:"from"`
	To            string   `json:"to"`
	ToKind        string   `json:"to_kind,omitempty"`
	EdgeKinds     []string `json:"edge_kinds"`
	EvidenceKinds []string `json:"evidence_kinds"`
	Confidence    float64  `json:"confidence"`
	EvidenceCount int      `json:"evidence_count"`
	Flags         []string `json:"flags,omitempty"`
}

func (b *Builder) scoreEdges() []Edge {
	type acc struct {
		edgeKinds map[string]bool
		best      map[model.EvidenceKind]float64
		resolv    map[string]bool
		count     int
		networked bool
		retiring  bool
		readers   map[string]bool
	}
	pairs := map[[2]string]*acc{}
	for _, e := range b.evidence {
		k := [2]string{e.fromID, e.toID}
		a := pairs[k]
		if a == nil {
			a = &acc{edgeKinds: map[string]bool{}, best: map[model.EvidenceKind]float64{}, resolv: map[string]bool{}, readers: map[string]bool{}}
			pairs[k] = a
		}
		a.edgeKinds[e.EdgeKind] = true
		if e.Confidence > a.best[e.Kind] {
			a.best[e.Kind] = e.Confidence
		}
		a.resolv[e.resolution] = true
		a.readers[e.Reader] = true
		a.count++
		if e.EdgeKind != model.EdgeCode && e.Kind != model.Mentioned {
			a.networked = true
		}
		if e.Kind == model.Mentioned {
			d := strings.ToLower(e.Detail)
			for _, w := range []string{"retire", "decommission", "deprecat", "sunset", "remove", "shut down", "shutdown"} {
				if strings.Contains(d, w) {
					a.retiring = true
				}
			}
		}
	}
	// Topic producers and consumers, for orphan flags.
	producers, consumers := map[string]int{}, map[string]int{}
	for k, a := range pairs {
		if b.nodes[k[1]].kind != model.KindTopic {
			continue
		}
		if a.edgeKinds[model.EdgePublish] {
			producers[k[1]]++
		}
		if a.edgeKinds[model.EdgeConsume] {
			consumers[k[1]]++
		}
	}
	var edges []Edge
	for k, a := range pairs {
		e := Edge{From: k[0], To: k[1], ToKind: b.nodes[k[1]].kind, EvidenceCount: a.count}
		specific := false
		for ek := range a.edgeKinds {
			if !genericEdge[ek] {
				specific = true
			}
		}
		for ek := range a.edgeKinds {
			if !specific || !genericEdge[ek] {
				e.EdgeKinds = append(e.EdgeKinds, ek)
			}
		}
		sort.Strings(e.EdgeKinds)
		miss := 1.0
		for _, kind := range model.AllEvidenceKinds {
			if c, ok := a.best[kind]; ok {
				e.EvidenceKinds = append(e.EvidenceKinds, string(kind))
				miss *= 1 - c
			}
		}
		e.Confidence = math.Round(math.Min(1-miss, maxConfidence)*1000) / 1000
		_, obs := a.best[model.Observed]
		_, dec := a.best[model.Declared]
		_, inf := a.best[model.Inferred]
		_, men := a.best[model.Mentioned]
		toKind := b.nodes[k[1]].kind
		if obs && !dec && !inf {
			e.Flags = append(e.Flags, "undeclared")
		}
		if !obs && (dec || inf) && a.networked && b.observed[k[0]] && toKind == model.KindService {
			e.Flags = append(e.Flags, "possibly-dead")
		}
		if len(a.edgeKinds) == 1 && a.edgeKinds[model.EdgeStartOrder] {
			e.Flags = append(e.Flags, "start-order")
		}
		if men && !obs && !dec && !inf {
			e.Flags = append(e.Flags, "mentioned-only")
		}
		if a.retiring {
			e.Flags = append(e.Flags, "retiring-mentioned")
		}
		if len(a.readers) == 1 && a.readers[model.ReaderModelClaim] {
			e.Flags = append(e.Flags, "model-only")
		}
		if b.nodes[k[1]].origin == "unresolved" && toKind == model.KindService {
			e.Flags = append(e.Flags, "unresolved-target")
		}
		if a.resolv["ambiguous"] {
			e.Flags = append(e.Flags, "ambiguous-alias")
		} else if a.resolv["fuzzy"] {
			e.Flags = append(e.Flags, "fuzzy-match")
		}
		if a.resolv["cross-repo"] {
			e.Flags = append(e.Flags, "cross-repo")
		}
		if toKind == model.KindTopic {
			if a.edgeKinds[model.EdgeConsume] && producers[k[1]] == 0 {
				e.Flags = append(e.Flags, "no-known-producer")
			}
			if a.edgeKinds[model.EdgePublish] && consumers[k[1]] == 0 {
				e.Flags = append(e.Flags, "no-known-consumer")
			}
		}
		edges = append(edges, e)
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		return edges[i].To < edges[j].To
	})
	return edges
}

// ScanInfo describes a scan for the scans table.
type ScanInfo struct {
	Readers []string
}

// Build resolves and writes one full scan.
func (s *Store) Build(sc *scope.Scope, batch *model.Batch, info ScanInfo) (*Summary, error) {
	b := newBuilder()
	for _, r := range sc.Roots {
		b.roots[r.Name] = true
	}
	b.multi = len(sc.Roots) > 1
	b.addScope(sc)
	b.addBatch(batch)
	b.unqualify()
	edges := b.scoreEdges()
	codeNodes, codeOwners, codeRows := b.codeRows(batch)

	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	type rootJSON struct {
		Path   string `json:"path"`
		Name   string `json:"name"`
		Commit string `json:"commit,omitempty"`
		Dirty  bool   `json:"dirty,omitempty"`
	}
	var roots []rootJSON
	for _, r := range sc.Roots {
		roots = append(roots, rootJSON{r.Path, r.Name, r.Commit, r.Dirty})
	}
	rj, _ := json.Marshal(roots)
	readersJ, _ := json.Marshal(info.Readers)
	warn := b.warnings
	if warn == nil {
		warn = []string{}
	}
	wj, _ := json.Marshal(warn)
	if _, err := tx.Exec(`INSERT INTO scans(started_at,roots,readers,warnings) VALUES(?,?,?,?)`,
		time.Now().UTC().Format(time.RFC3339), string(rj), string(readersJ), string(wj)); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(b.nodes))
	for id := range b.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		n := b.nodes[id]
		if _, err := tx.Exec(`INSERT INTO nodes(id,kind,path,repo,commit_sha,origin) VALUES(?,?,?,?,?,?)`,
			n.id, n.kind, n.path, n.repo, n.commit, n.origin); err != nil {
			return nil, fmt.Errorf("node %s: %w", id, err)
		}
	}
	for _, m := range b.aliases {
		for _, a := range m {
			if _, err := tx.Exec(`INSERT INTO aliases(alias,node_id,origin,strength) VALUES(?,?,?,?)`, a.alias, a.node, a.origin, a.strength); err != nil {
				return nil, err
			}
		}
	}
	for _, e := range b.evidence {
		if _, err := tx.Exec(`INSERT INTO evidence(from_id,to_id,from_raw,to_raw,edge_kind,kind,reader,source,line,commit_sha,window_from,window_to,confidence,resolution,detail)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			e.fromID, e.toID, e.From, e.To, e.EdgeKind, string(e.Kind), e.Reader, e.Source, e.Line, e.Commit,
			e.WindowFrom, e.WindowTo, e.Confidence, e.resolution, e.Detail); err != nil {
			return nil, err
		}
	}
	if err := writeCode(tx, codeNodes, codeOwners, codeRows); err != nil {
		return nil, err
	}
	sum := &Summary{Nodes: len(b.nodes), Evidence: len(b.evidence), Edges: len(edges), Warnings: b.warnings, Notes: b.notes,
		CodeNodes: len(codeNodes), CodeLinks: len(codeRows)}
	for _, e := range edges {
		if _, err := tx.Exec(`INSERT INTO edges(from_id,to_id,edge_kinds,evidence_kinds,confidence,evidence_count,flags) VALUES(?,?,?,?,?,?,?)`,
			e.From, e.To, strings.Join(e.EdgeKinds, ","), strings.Join(e.EvidenceKinds, ","), e.Confidence, e.EvidenceCount, strings.Join(e.Flags, ",")); err != nil {
			return nil, err
		}
		if len(e.Flags) > 0 {
			sum.Flagged++
		}
	}
	for _, n := range b.nodes {
		if n.kind == model.KindService {
			sum.Services++
		}
	}
	return sum, tx.Commit()
}

// Summary is printed after a scan.
type Summary struct {
	Services int `json:"services"`
	Nodes    int `json:"nodes"`
	Evidence int `json:"evidence"`
	Edges    int `json:"edges"`
	Flagged  int `json:"flagged_edges"`
	// Tier 2
	CodeNodes int      `json:"code_nodes"`
	CodeLinks int      `json:"code_links"`
	Warnings  []string `json:"warnings,omitempty"`
	Notes     []string `json:"notes,omitempty"`
}

// distinctVariants stops a fuzzy join between two names that carry different
// suffixes: billing-api and billing-worker are two services, while a bare
// "orders" may still join "orders-service".
func distinctVariants(raw, id, how string) bool {
	if how != "fuzzy" && how != "ambiguous" {
		return false
	}
	r := resolve.Normalize(raw)
	return r != resolve.FuzzyKey(r) && id != resolve.FuzzyKey(id)
}
