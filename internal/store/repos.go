package store

import (
	"sort"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
)

// Several repos in one scan.
//
// Each repo may run its own copy of a service with a common name (user,
// redis, web). A name found in a repo's files therefore means that repo's
// node first: facts and the caller side of evidence resolve and create nodes
// inside their own repo, and only the target of evidence or code may reach a
// service in another repo, flagged cross-repo. After resolution, nodes whose
// name is unique across the workspace drop the repo prefix again, so a
// workspace without clashes gets the same ids as scanning each repo alone.

// lookup finds the node for a raw name. With one repo, or when the name's
// repo is unknown, it searches every node; otherwise it searches the name's
// own repo, then nodes that belong to no repo, then (when b.cross is set)
// services of other repos.
func (b *Builder) lookup(raw string, wantTopic, allowFuzzy bool) (string, string) {
	if !b.multi || b.ctx == "" || wantTopic {
		return b.lookupWhere(raw, wantTopic, allowFuzzy, nil)
	}
	ctx := b.ctx
	tiers := []func(*node) bool{
		func(n *node) bool { return n.repo == ctx || b.joined[ctx][n.id] },
		func(n *node) bool { return n.repo == "" },
	}
	if b.cross {
		tiers = append(tiers, func(n *node) bool {
			return n.repo != ctx && n.repo != "" && n.kind == model.KindService
		})
	}
	// Own repo first, a guess there included, before any other repo: a
	// stub for EmailService in a repo with an "email" service means that
	// service, not another repo's "emailservice".
	for i, keep := range tiers {
		passes := []bool{false}
		if allowFuzzy && i < 2 {
			passes = append(passes, true)
		}
		for _, fuzzy := range passes {
			id, how := b.lookupWhere(raw, false, fuzzy, keep)
			if id == "" {
				continue
			}
			if i == 2 && how == "exact" {
				how = "cross-repo"
			}
			return id, how
		}
	}
	return "", ""
}

// newID is the id for a node created from a raw name: qualified with the
// current repo when several repos are scanned.
func (b *Builder) newID(raw string) string {
	id := resolve.Normalize(raw)
	if r := b.ctxRepo(); r != "" {
		return resolve.Normalize(r) + "/" + id
	}
	return id
}

// ctxRepo is the repo a created node belongs to ("" with one repo).
func (b *Builder) ctxRepo() string {
	if !b.multi {
		return ""
	}
	return b.ctx
}

// repoOf reads the repo from a source or origin such as
// "compose:robot-shop/docker-compose.yaml" or "robot-shop/K8s/web.yaml".
func (b *Builder) repoOf(s string) string {
	if !b.multi || s == "" {
		return ""
	}
	if i := strings.LastIndex(s, ":"); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimPrefix(s, "./")
	if i := strings.Index(s, "/"); i >= 0 {
		s = s[:i]
	}
	if b.roots[s] {
		return s
	}
	return ""
}

func (b *Builder) factRepo(f model.ServiceFact) string {
	if b.multi && b.roots[f.Repo] {
		return f.Repo
	}
	return b.repoOf(f.Origin)
}

// unqualify drops the repo prefix from nodes whose name no other node shares.
func (b *Builder) unqualify() {
	if !b.multi {
		return
	}
	count := map[string]int{}
	for _, n := range b.nodes {
		count[n.name]++
	}
	rename := map[string]string{}
	ids := make([]string, 0, len(b.nodes))
	for id := range b.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		n := b.nodes[id]
		if n.name == id || count[n.name] != 1 {
			continue
		}
		if _, taken := b.nodes[n.name]; taken {
			continue
		}
		rename[id] = n.name
	}
	if len(rename) == 0 {
		return
	}
	for old, nu := range rename {
		n := b.nodes[old]
		delete(b.nodes, old)
		n.id = nu
		b.nodes[nu] = n
	}
	for a, m := range b.aliases {
		for id, row := range m {
			if nu, ok := rename[id]; ok {
				delete(m, id)
				row.node = nu
				m[nu] = row
			}
		}
		b.aliases[a] = m
	}
	for _, nu := range rename {
		b.addAlias(nu, nu, b.nodes[nu].origin, model.StrengthExact)
	}
	for i := range b.evidence {
		if nu, ok := rename[b.evidence[i].fromID]; ok {
			b.evidence[i].fromID = nu
		}
		if nu, ok := rename[b.evidence[i].toID]; ok {
			b.evidence[i].toID = nu
		}
	}
	for old := range b.observed {
		if nu, ok := rename[old]; ok {
			delete(b.observed, old)
			b.observed[nu] = true
		}
	}
}
