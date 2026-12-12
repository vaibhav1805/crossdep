package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
)

// codeIndex finds the code node that encloses a line: the node in the same
// file with the greatest start line at or before it.
type codeIndex map[string][]model.CodeNode // repo + "\x00" + file -> nodes by line

func newCodeIndex(nodes []model.CodeNode) codeIndex {
	ix := codeIndex{}
	for _, n := range nodes {
		k := n.Repo + "\x00" + n.File
		ix[k] = append(ix[k], n)
	}
	for _, ns := range ix {
		sort.Slice(ns, func(i, j int) bool { return ns[i].Line < ns[j].Line })
	}
	return ix
}

func (ix codeIndex) enclosing(repo, file string, line int) (model.CodeNode, bool) {
	ns := ix[repo+"\x00"+strings.TrimPrefix(filepath.ToSlash(file), "./")]
	var best model.CodeNode
	found := false
	for _, n := range ns {
		if n.Line <= line && n.Line > 0 {
			best, found = n, true
		}
	}
	return best, found
}

type codeRow struct {
	fromID, toID, role, caller, callee, repo, file, symbol, reader, detail string
	line                                                                   int
}

func (b *Builder) codeRows(batch *model.Batch) ([]model.CodeNode, []string, []codeRow) {
	ix := newCodeIndex(batch.CodeNodes)
	owners := make([]string, len(batch.CodeNodes))
	// Code attaches to nodes that already exist; the repo it was read in
	// picks between same-named services.
	b.cross = true
	defer func() { b.ctx, b.cross = "", false }()
	for i, n := range batch.CodeNodes {
		b.ctx = b.repoOf(n.Repo)
		if id, _ := b.lookup(n.Service, false, false); id != "" {
			owners[i] = id
		}
	}
	var rows []codeRow
	for _, l := range batch.CodeLinks {
		b.ctx = b.repoOf(l.Source)
		f, _ := b.lookup(l.From, false, false)
		t, _ := b.lookup(l.To, false, false)
		if f == "" || t == "" || f == t {
			continue
		}
		rows = append(rows, codeRow{fromID: f, toID: t, role: model.RoleCodeLink, caller: l.Caller, callee: l.Callee,
			file: l.Source, line: l.Line, reader: l.Reader, detail: l.Relation})
	}
	for _, r := range batch.CodeRefs {
		b.ctx = b.repoOf(r.Repo)
		f, _ := b.lookup(r.From, false, false)
		t, _ := b.lookup(r.To, r.Role == "", true)
		if f == "" || t == "" || f == t {
			continue
		}
		row := codeRow{fromID: f, toID: t, role: r.Role, repo: r.Repo, file: r.File, line: r.Line, symbol: r.Symbol, reader: r.Reader}
		if n, ok := ix.enclosing(r.Repo, r.File, r.Line); ok && namesHandler(r, n.Label) {
			if r.Role == model.RoleHandler {
				row.callee = n.ID
			} else {
				row.caller = n.ID
			}
		}
		rows = append(rows, row)
	}
	return batch.CodeNodes, owners, rows
}

func writeCode(tx *sql.Tx, nodes []model.CodeNode, owners []string, rows []codeRow) error {
	for i, n := range nodes {
		var owner any
		if owners[i] != "" {
			owner = owners[i]
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO code_nodes(id,node_id,repo,label,file,line) VALUES(?,?,?,?,?,?)`,
			n.ID, owner, n.Repo, n.Label, n.File, n.Line); err != nil {
			return fmt.Errorf("code node %s: %w", n.ID, err)
		}
	}
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT INTO edge_code(from_id,to_id,role,caller,callee,repo,file,line,symbol,reader,detail) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			r.fromID, r.toID, r.role, nullable(r.caller), nullable(r.callee), r.repo, r.file, r.line, r.symbol, r.reader, r.detail); err != nil {
			return err
		}
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// CodeNode is a tier 2 node for query output.
type CodeNode struct {
	ID      string `json:"id"`
	Service string `json:"service,omitempty"`
	Repo    string `json:"repo"`
	Label   string `json:"label"`
	File    string `json:"file"`
	Line    int    `json:"line"`
}

// CodeLink is code tied to a tier 1 edge.
type CodeLink struct {
	Role   string    `json:"role"`
	Caller *CodeNode `json:"caller,omitempty"`
	Callee *CodeNode `json:"callee,omitempty"`
	File   string    `json:"file,omitempty"` // where the link was seen
	Line   int       `json:"line,omitempty"`
	Symbol string    `json:"symbol,omitempty"`
	Reader string    `json:"reader"`
	Detail string    `json:"detail,omitempty"`
}

func (s *Store) codeNode(id string) *CodeNode {
	if id == "" {
		return nil
	}
	n := &CodeNode{ID: id}
	err := s.DB.QueryRow(`SELECT COALESCE(node_id,''), repo, label, file, line FROM code_nodes WHERE id=?`, id).
		Scan(&n.Service, &n.Repo, &n.Label, &n.File, &n.Line)
	if err != nil {
		// a link endpoint that is not in code_nodes (code-review-graph ids)
		n.Label = id
		if i := strings.LastIndex(id, ":"); i >= 0 {
			n.Label = id[i+1:]
		}
	}
	return n
}

// EdgeCode returns the code on both sides of the edge between two names.
func (s *Store) EdgeCode(from, to string) (string, string, []CodeLink, error) {
	fid, err := s.Resolve(from)
	if err != nil {
		return "", "", nil, err
	}
	tid, err := s.Resolve(to)
	if err != nil {
		return "", "", nil, err
	}
	rows, err := s.DB.Query(`SELECT role, COALESCE(caller,''), COALESCE(callee,''), COALESCE(file,''), line, COALESCE(symbol,''), reader, COALESCE(detail,'')
	  FROM edge_code WHERE from_id=? AND to_id=? ORDER BY CASE role WHEN 'caller' THEN 0 WHEN 'handler' THEN 1 ELSE 2 END, id`, fid, tid)
	if err != nil {
		return fid, tid, nil, err
	}
	type raw struct {
		role, caller, callee, file, symbol, reader, detail string
		line                                               int
	}
	var rs []raw
	for rows.Next() {
		var r raw
		if err := rows.Scan(&r.role, &r.caller, &r.callee, &r.file, &r.line, &r.symbol, &r.reader, &r.detail); err != nil {
			rows.Close()
			return fid, tid, nil, err
		}
		rs = append(rs, r)
	}
	rows.Close()
	var out []CodeLink
	for _, r := range rs {
		out = append(out, CodeLink{Role: r.role, Caller: s.codeNode(r.caller), Callee: s.codeNode(r.callee), File: r.file, Line: r.line,
			Symbol: r.symbol, Reader: r.reader, Detail: r.detail})
	}
	return fid, tid, out, nil
}

// Ownership answers which service owns a file or a code node.
type Ownership struct {
	Query    string     `json:"query"`
	Service  string     `json:"service,omitempty"`
	Repo     string     `json:"repo,omitempty"`
	File     string     `json:"file,omitempty"`
	Node     *CodeNode  `json:"node,omitempty"`
	InFile   []CodeNode `json:"code_nodes,omitempty"` // other code nodes in the same file
	Passages []Passage  `json:"passages,omitempty"`   // doc passages that cite the file
	How      string     `json:"how"`
}

// Owner finds the service that owns a code node id or a file path (absolute,
// "repo/path" or repo-relative).
func (s *Store) Owner(q string) (*Ownership, error) {
	o := &Ownership{Query: q}
	if n := s.codeNodeExact(q); n != nil {
		o.Node, o.Service, o.Repo, o.File, o.How = n, n.Service, n.Repo, n.File, "code node"
	} else {
		p := filepath.ToSlash(strings.TrimPrefix(q, "./"))
		var repo, file string
		err := s.DB.QueryRow(`SELECT repo, file FROM code_nodes WHERE file=? OR repo||'/'||file=? OR ? LIKE '%/'||repo||'/'||file
		  ORDER BY length(file) DESC LIMIT 1`, p, p, p).Scan(&repo, &file)
		if err == nil {
			o.Repo, o.File = repo, file
			_ = s.DB.QueryRow(`SELECT COALESCE(node_id,'') FROM code_nodes WHERE repo=? AND file=? AND node_id IS NOT NULL LIMIT 1`, repo, file).Scan(&o.Service)
			o.How = "code graph"
		}
		if o.Service == "" { // fall back to the longest service path that prefixes the file
			rows, err := s.DB.Query(`SELECT id, COALESCE(path,''), COALESCE(repo,'') FROM nodes WHERE kind='service' AND path<>''`)
			if err != nil {
				return nil, err
			}
			best := -1
			for rows.Next() {
				var id, path, repo string
				if err := rows.Scan(&id, &path, &repo); err != nil {
					rows.Close()
					return nil, err
				}
				path = strings.TrimSuffix(path, "/.")
				for _, cand := range []string{p, repo + "/" + p} {
					if cand == path || strings.HasPrefix(cand, path+"/") || strings.Contains(cand, "/"+path+"/") {
						if len(path) > best {
							best, o.Service, o.Repo = len(path), id, repo
							o.File = strings.TrimPrefix(cand, repo+"/")
						}
					}
				}
			}
			rows.Close()
			if o.Service != "" && o.How == "" {
				o.How = "service path"
			}
		}
	}
	if o.Service == "" && o.Node == nil {
		return nil, fmt.Errorf("no service or code node owns %q", q)
	}
	if o.File != "" {
		rows, err := s.DB.Query(`SELECT id, COALESCE(node_id,''), repo, label, file, line FROM code_nodes WHERE repo=? AND file=? ORDER BY line LIMIT 50`, o.Repo, o.File)
		if err == nil {
			for rows.Next() {
				var n CodeNode
				if rows.Scan(&n.ID, &n.Service, &n.Repo, &n.Label, &n.File, &n.Line) == nil && (o.Node == nil || n.ID != o.Node.ID) {
					o.InFile = append(o.InFile, n)
				}
			}
			rows.Close()
		}
		o.Passages, _ = s.passagesCiting(o.File, 5)
	}
	return o, nil
}

func (s *Store) codeNodeExact(id string) *CodeNode {
	n := &CodeNode{ID: id}
	if err := s.DB.QueryRow(`SELECT COALESCE(node_id,''), repo, label, file, line FROM code_nodes WHERE id=?`, id).
		Scan(&n.Service, &n.Repo, &n.Label, &n.File, &n.Line); err != nil {
		return nil
	}
	return n
}

// namesHandler reports whether the enclosing code node can stand for the
// cited code. A handler cited as Service.Method only maps to a node whose
// label names that method: the nearest node above the line can be a wrapper
// (a JS file's setup function around the handler it registers).
func namesHandler(r model.CodeRef, label string) bool {
	if r.Role != model.RoleHandler {
		return true
	}
	i := strings.LastIndexByte(r.Symbol, '.')
	if i < 0 || i == len(r.Symbol)-1 {
		return true
	}
	return strings.Contains(strings.ToLower(label), strings.ToLower(r.Symbol[i+1:]))
}
