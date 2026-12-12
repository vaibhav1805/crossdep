package store

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
)

// NodeInfo describes one node for listings.
type NodeInfo struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Path       string   `json:"path,omitempty"`
	Repo       string   `json:"repo,omitempty"`
	Commit     string   `json:"commit,omitempty"`
	Origin     string   `json:"origin"`
	Aliases    []string `json:"aliases,omitempty"`
	Dependents int      `json:"dependents"`
	Depends    int      `json:"dependencies"`
}

// Resolve finds a node id for a user-typed name: exact alias, host forms, then fuzzy.
func (s *Store) Resolve(name string) (string, error) {
	// A node id wins outright: "robot-shop/user" names one node even where
	// the bare "user" would match several.
	var exact string
	if err := s.DB.QueryRow(`SELECT id FROM nodes WHERE id=?`, resolve.Normalize(name)).Scan(&exact); err == nil {
		return exact, nil
	}
	for _, c := range append(resolve.HostCandidates(name), "topic:"+name) {
		rows, err := s.DB.Query(`SELECT node_id, strength FROM aliases WHERE alias=?`, resolve.Normalize(c))
		if err != nil {
			return "", err
		}
		best, rank := "", 0
		var tied []string
		for rows.Next() {
			var id, st string
			if err := rows.Scan(&id, &st); err != nil {
				rows.Close()
				return "", err
			}
			switch r := strengthRank[st]; {
			case r > rank:
				best, rank, tied = id, r, []string{id}
			case r == rank && id != best:
				tied = append(tied, id)
			}
		}
		rows.Close()
		if len(tied) > 1 {
			sort.Strings(tied)
			return "", fmt.Errorf("%q matches several nodes: %s; name one of them", name, strings.Join(tied, ", "))
		}
		if best != "" {
			return best, nil
		}
	}
	rows, err := s.DB.Query(`SELECT alias, node_id FROM aliases`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	key := resolve.FuzzyKey(name)
	matches := map[string]bool{}
	for rows.Next() {
		var a, id string
		if err := rows.Scan(&a, &id); err != nil {
			return "", err
		}
		if resolve.FuzzyKey(a) == key {
			matches[id] = true
		}
	}
	if len(matches) == 1 {
		for id := range matches {
			return id, nil
		}
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("%q matches several nodes: %s", name, strings.Join(sortedKeys(matches), ", "))
	}
	return "", fmt.Errorf("no service or node matches %q", name)
}

// Nodes lists nodes, optionally filtered by kind.
func (s *Store) Nodes(kind string) ([]NodeInfo, error) {
	q := `SELECT n.id, n.kind, COALESCE(n.path,''), COALESCE(n.repo,''), COALESCE(n.commit_sha,''), n.origin,
	  (SELECT COUNT(*) FROM edges e WHERE e.to_id=n.id AND ` + s.edgeFilter("e") + `),
	  (SELECT COUNT(*) FROM edges e WHERE e.from_id=n.id AND ` + s.edgeFilter("e") + `)
	  FROM nodes n`
	var args []any
	if kind != "" {
		q += ` WHERE n.kind=?`
		args = append(args, kind)
	}
	q += ` ORDER BY n.kind, n.id`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeInfo
	for rows.Next() {
		var n NodeInfo
		if err := rows.Scan(&n.ID, &n.Kind, &n.Path, &n.Repo, &n.Commit, &n.Origin, &n.Dependents, &n.Depends); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	for i := range out {
		ar, err := s.DB.Query(`SELECT alias FROM aliases WHERE node_id=? AND alias<>? ORDER BY alias`, out[i].ID, out[i].ID)
		if err != nil {
			return nil, err
		}
		for ar.Next() {
			var a string
			_ = ar.Scan(&a)
			out[i].Aliases = append(out[i].Aliases, a)
		}
		ar.Close()
	}
	return out, rows.Err()
}

func scanEdges(rows *sql.Rows) ([]Edge, error) {
	defer rows.Close()
	var out []Edge
	for rows.Next() {
		var e Edge
		var ek, evk, flags string
		if err := rows.Scan(&e.From, &e.To, &e.ToKind, &ek, &evk, &e.Confidence, &e.EvidenceCount, &flags); err != nil {
			return nil, err
		}
		e.EdgeKinds = splitList(ek)
		e.EvidenceKinds = splitList(evk)
		e.Flags = splitList(flags)
		out = append(out, e)
	}
	return out, rows.Err()
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

const edgeCols = `e.from_id, e.to_id, n.kind, e.edge_kinds, e.evidence_kinds, e.confidence, e.evidence_count, e.flags`

func (s *Store) outgoing(id string) ([]Edge, error) {
	rows, err := s.DB.Query(`SELECT `+edgeCols+` FROM edges e JOIN nodes n ON n.id=e.to_id WHERE e.from_id=? AND `+s.edgeFilter("e"), id)
	if err != nil {
		return nil, err
	}
	return scanEdges(rows)
}

func (s *Store) incoming(id string) ([]Edge, error) {
	rows, err := s.DB.Query(`SELECT `+edgeCols+` FROM edges e JOIN nodes n ON n.id=e.to_id WHERE e.to_id=? AND `+s.edgeFilter("e"), id)
	if err != nil {
		return nil, err
	}
	return scanEdges(rows)
}

// Hop is one answer row for dependency queries.
type Hop struct {
	Node       string   `json:"node"`
	Kind       string   `json:"kind"`
	Depth      int      `json:"depth"`
	Via        string   `json:"via,omitempty"` // topic for async links, or the parent hop at depth > 1
	EdgeKinds  []string `json:"edge_kinds"`
	Evidence   []string `json:"evidence_kinds"`
	Confidence float64  `json:"confidence"`
	Flags      []string `json:"flags,omitempty"`
}

func (s *Store) nodeKind(id string) string {
	var k string
	_ = s.DB.QueryRow(`SELECT kind FROM nodes WHERE id=?`, id).Scan(&k)
	return k
}

// neighbours returns the direct links of id. Downstream (dependencies) follows
// outgoing edges and, through topics it consumes, the producers of those
// topics. Upstream (dependents) is the mirror image.
func (s *Store) neighbours(id string, downstream bool) ([]Hop, error) {
	var hops []Hop
	var direct []Edge
	var err error
	if downstream {
		direct, err = s.outgoing(id)
	} else {
		direct, err = s.incoming(id)
	}
	if err != nil {
		return nil, err
	}
	for _, e := range direct {
		other := e.To
		if !downstream {
			other = e.From
		}
		hops = append(hops, Hop{Node: other, Kind: s.nodeKind(other), EdgeKinds: e.EdgeKinds, Evidence: e.EvidenceKinds, Confidence: e.Confidence, Flags: e.Flags})
	}
	// Async links through topics.
	topicEdges := direct
	if !downstream {
		topicEdges, err = s.outgoing(id)
		if err != nil {
			return nil, err
		}
	}
	for _, e := range topicEdges {
		if e.ToKind != model.KindTopic {
			continue
		}
		wantSelf, wantOther := model.EdgeConsume, model.EdgePublish
		if !downstream {
			wantSelf, wantOther = model.EdgePublish, model.EdgeConsume
		}
		if !contains(e.EdgeKinds, wantSelf) {
			continue
		}
		peers, err := s.incoming(e.To)
		if err != nil {
			return nil, err
		}
		for _, p := range peers {
			if p.From == id || !contains(p.EdgeKinds, wantOther) {
				continue
			}
			c := e.Confidence
			if p.Confidence < c {
				c = p.Confidence
			}
			hops = append(hops, Hop{Node: p.From, Kind: s.nodeKind(p.From), Via: e.To, EdgeKinds: []string{"async"},
				Evidence: union(e.EvidenceKinds, p.EvidenceKinds), Confidence: c, Flags: union(e.Flags, p.Flags)})
		}
	}
	return hops, nil
}

// Walk returns dependencies (downstream) or dependents (upstream) of the named
// node, up to depth hops, keeping edges at or above minConf.
func (s *Store) Walk(name string, downstream bool, depth int, minConf float64) (string, []Hop, error) {
	id, err := s.Resolve(name)
	if err != nil {
		return "", nil, err
	}
	if depth <= 0 {
		depth = 1
	}
	seen := map[string]bool{id: true}
	frontier := []string{id}
	var out []Hop
	for d := 1; d <= depth && len(frontier) > 0; d++ {
		var next []string
		for _, cur := range frontier {
			hops, err := s.neighbours(cur, downstream)
			if err != nil {
				return "", nil, err
			}
			for _, h := range hops {
				if h.Confidence < minConf {
					continue
				}
				key := h.Node + "|" + h.Via
				if h.Node == id || seen[key] || (seen[h.Node] && h.Via == "") {
					continue
				}
				seen[key] = true
				seen[h.Node] = true
				h.Depth = d
				if d > 1 && h.Via == "" {
					h.Via = cur
				}
				out = append(out, h)
				if h.Kind != model.KindTopic {
					next = append(next, h.Node)
				}
			}
		}
		frontier = next
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Depth != out[j].Depth {
			return out[i].Depth < out[j].Depth
		}
		return out[i].Confidence > out[j].Confidence
	})
	return id, out, nil
}

// EvidenceRow is one stored piece of evidence.
type EvidenceRow struct {
	Kind       string  `json:"kind"`
	EdgeKind   string  `json:"edge_kind"`
	Reader     string  `json:"reader"`
	Source     string  `json:"source"`
	Line       int     `json:"line,omitempty"`
	Commit     string  `json:"commit,omitempty"`
	WindowFrom string  `json:"window_from,omitempty"`
	WindowTo   string  `json:"window_to,omitempty"`
	Confidence float64 `json:"confidence"`
	Resolution string  `json:"resolution"`
	FromRaw    string  `json:"from_raw"`
	ToRaw      string  `json:"to_raw"`
	Detail     string  `json:"detail,omitempty"`
}

// EdgeDetail is an edge with all its evidence.
type EdgeDetail struct {
	Edge     Edge          `json:"edge"`
	Evidence []EvidenceRow `json:"evidence"`
}

// EdgeEvidence returns the edge between two names and its evidence.
func (s *Store) EdgeEvidence(from, to string) (*EdgeDetail, error) {
	fid, err := s.Resolve(from)
	if err != nil {
		return nil, err
	}
	tid, err := s.Resolve(to)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`SELECT `+edgeCols+` FROM edges e JOIN nodes n ON n.id=e.to_id WHERE e.from_id=? AND e.to_id=?`, fid, tid)
	if err != nil {
		return nil, err
	}
	edges, err := scanEdges(rows)
	if err != nil {
		return nil, err
	}
	if len(edges) == 0 {
		return nil, fmt.Errorf("no edge from %s to %s", fid, tid)
	}
	er, err := s.DB.Query(`SELECT kind, edge_kind, reader, source, line, COALESCE(commit_sha,''), COALESCE(window_from,''), COALESCE(window_to,''),
	  confidence, resolution, from_raw, to_raw, COALESCE(detail,'') FROM evidence WHERE from_id=? AND to_id=? ORDER BY confidence DESC, id`, fid, tid)
	if err != nil {
		return nil, err
	}
	defer er.Close()
	d := &EdgeDetail{Edge: edges[0]}
	for er.Next() {
		var r EvidenceRow
		if err := er.Scan(&r.Kind, &r.EdgeKind, &r.Reader, &r.Source, &r.Line, &r.Commit, &r.WindowFrom, &r.WindowTo,
			&r.Confidence, &r.Resolution, &r.FromRaw, &r.ToRaw, &r.Detail); err != nil {
			return nil, err
		}
		d.Evidence = append(d.Evidence, r)
	}
	return d, er.Err()
}

// flagOrder ranks flags by how much a reader should care.
var flagOrder = map[string]int{"undeclared": 0, "possibly-dead": 1, "retiring-mentioned": 2, "no-known-producer": 3, "no-known-consumer": 4,
	"ambiguous-alias": 5, "unresolved-target": 6, "model-only": 7, "mentioned-only": 8, "fuzzy-match": 9, "cross-repo": 10, "start-order": 11}

// Conflicts returns flagged edges, most important first. flag filters to one flag.
func (s *Store) Conflicts(flag string) ([]Edge, error) {
	rows, err := s.DB.Query(`SELECT ` + edgeCols + ` FROM edges e JOIN nodes n ON n.id=e.to_id WHERE e.flags<>''`)
	if err != nil {
		return nil, err
	}
	all, err := scanEdges(rows)
	if err != nil {
		return nil, err
	}
	var out []Edge
	for _, e := range all {
		if flag == "" && !s.StartOrder && len(e.Flags) == 1 && e.Flags[0] == "start-order" {
			continue // start order is not a conflict; ask for it with --flag start-order
		}
		if flag == "" || contains(e.Flags, flag) {
			out = append(out, e)
		}
	}
	rank := func(e Edge) int {
		r := 99
		for _, f := range e.Flags {
			if v, ok := flagOrder[f]; ok && v < r {
				r = v
			}
		}
		return r
	}
	sort.SliceStable(out, func(i, j int) bool {
		if rank(out[i]) != rank(out[j]) {
			return rank(out[i]) < rank(out[j])
		}
		if out[i].From != out[j].From {
			return out[i].From < out[j].From
		}
		return out[i].To < out[j].To
	})
	return out, nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func union(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range append(append([]string{}, a...), b...) {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
