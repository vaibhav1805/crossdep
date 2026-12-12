package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/vaibhav1805/crossdep/internal/embed"
	"github.com/vaibhav1805/crossdep/internal/servicedoc"
)

// maxChunk is the longest passage kept as one search unit, in bytes.
const maxChunk = 1800

// IngestSummary reports what an ingest did.
type IngestSummary struct {
	Docs      int      `json:"docs"`
	Added     int      `json:"added"`
	Updated   int      `json:"updated"`
	Unchanged int      `json:"unchanged"`
	Removed   int      `json:"removed"`
	Unmatched []string `json:"unmatched_services,omitempty"` // docs whose service is not in the graph
	Chunks    int      `json:"chunks"`
	Embedded  int      `json:"embedded"`
	Reused    int      `json:"vectors_reused"`
	Embedder  string   `json:"embedder,omitempty"`
}

// VectorCache holds vectors from an earlier database, keyed by embedder and
// passage hash, so a rescan does not embed unchanged passages again.
type VectorCache map[string][]byte

// LoadVectorCache reads the vectors of an existing database. Any error gives
// an empty cache: the cache only saves work.
func LoadVectorCache(path string) VectorCache {
	c := VectorCache{}
	if _, err := os.Stat(path); err != nil || !isCrossdepDB(path) {
		return c
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return c
	}
	defer db.Close()
	rows, err := db.Query(`SELECT v.model, c.text_hash, v.vec FROM chunk_vectors v JOIN chunks c ON c.id=v.chunk_id`)
	if err != nil {
		return c
	}
	defer rows.Close()
	for rows.Next() {
		var m, h string
		var v []byte
		if rows.Scan(&m, &h, &v) == nil {
			c[m+"\x00"+h] = v
		}
	}
	return c
}

// FindDocs lists structure docs under dir: dir/<repo>/services/*.md or dir/services/*.md.
func FindDocs(dir string) ([]string, error) {
	var out []string
	for _, pat := range []string{filepath.Join(dir, "services", "*.md"), filepath.Join(dir, "*", "services", "*.md")} {
		m, err := filepath.Glob(pat)
		if err != nil {
			return nil, err
		}
		out = append(out, m...)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil, fmt.Errorf("no structure docs under %s (looked for <repo>/services/*.md); run `crossdep docs` first", dir)
	}
	return out, nil
}

var refPattern = regexp.MustCompile("`([^`\\s:]+):(\\d+)(?:-\\d+)?`")

// IngestDocs loads the structure docs under dir into the search tables. Docs
// whose content is unchanged are left alone; changed docs are replaced; docs
// whose file is gone are removed. With an embedder, passages without a vector
// get one.
func (s *Store) IngestDocs(ctx context.Context, dir string, emb embed.Embedder, cache VectorCache) (*IngestSummary, error) {
	paths, err := FindDocs(dir)
	if err != nil {
		return nil, err
	}
	sum := &IngestSummary{}
	if emb != nil {
		sum.Embedder = emb.Name()
	}
	now := time.Now().UTC().Format(time.RFC3339)
	resolved := s.resolveServices(paths)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	found := map[string]bool{}
	for _, p := range paths {
		abs, _ := filepath.Abs(p)
		data, err := os.ReadFile(abs)
		if err != nil {
			return nil, err
		}
		d, body, err := servicedoc.Parse(data)
		if err != nil {
			continue // not a crossdep doc
		}
		found[abs] = true
		sum.Docs++
		h := sha256.Sum256(data)
		hash := hex.EncodeToString(h[:])
		var id int64
		var old string
		switch err := tx.QueryRow(`SELECT id, content_hash FROM docs WHERE path=?`, abs).Scan(&id, &old); {
		case err == nil && old == hash:
			sum.Unchanged++
			continue
		case err == nil:
			if _, err := tx.Exec(`DELETE FROM chunks WHERE doc_id=?`, id); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(`DELETE FROM docs WHERE id=?`, id); err != nil {
				return nil, err
			}
			sum.Updated++
		case err == sql.ErrNoRows:
			sum.Added++
		default:
			return nil, err
		}
		nodeID := resolved[d.Service]
		if nodeID == nil {
			sum.Unmatched = append(sum.Unmatched, d.Repo+"/"+d.Service)
		}
		res, err := tx.Exec(`INSERT INTO docs(path,repo,service,node_id,content_hash,generated_at,ingested_at) VALUES(?,?,?,?,?,?,?)`,
			abs, d.Repo, d.Service, nodeID, hash, d.Generated.At, now)
		if err != nil {
			return nil, err
		}
		docID, _ := res.LastInsertId()
		for _, ch := range chunk(d, body) {
			refs, _ := json.Marshal(ch.refs)
			th := sha256.Sum256([]byte(ch.heading + "\n" + ch.text))
			r, err := tx.Exec(`INSERT INTO chunks(doc_id,node_id,heading,text,refs,text_hash) VALUES(?,?,?,?,?,?)`,
				docID, nodeID, ch.heading, ch.text, string(refs), hex.EncodeToString(th[:8]))
			if err != nil {
				return nil, err
			}
			cid, _ := r.LastInsertId()
			for _, ref := range ch.refs {
				file, line := splitRef(ref)
				var code string
				if tx.QueryRow(`SELECT id FROM code_nodes WHERE repo=? AND file=? AND line<=? AND line>0 ORDER BY line DESC LIMIT 1`,
					d.Repo, file, line).Scan(&code) == nil {
					if _, err := tx.Exec(`INSERT OR IGNORE INTO chunk_code(chunk_id,code_id) VALUES(?,?)`, cid, code); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	// Remove docs that are gone: under this folder and not found, or missing on disk.
	absDir, _ := filepath.Abs(dir)
	rows, err := tx.Query(`SELECT id, path FROM docs`)
	if err != nil {
		return nil, err
	}
	var gone []int64
	for rows.Next() {
		var id int64
		var p string
		if err := rows.Scan(&id, &p); err != nil {
			rows.Close()
			return nil, err
		}
		_, statErr := os.Stat(p)
		if statErr != nil || (strings.HasPrefix(p, absDir+string(filepath.Separator)) && !found[p]) {
			gone = append(gone, id)
		}
	}
	rows.Close()
	for _, id := range gone {
		if _, err := tx.Exec(`DELETE FROM chunks WHERE doc_id=?`, id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM docs WHERE id=?`, id); err != nil {
			return nil, err
		}
		sum.Removed++
	}
	if err := tx.QueryRow(`SELECT count(*) FROM chunks`).Scan(&sum.Chunks); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if emb != nil {
		if err := s.embedMissing(ctx, emb, cache, sum); err != nil {
			return sum, fmt.Errorf("embedding passages: %w (keyword search still works)", err)
		}
	}
	return sum, nil
}

// resolveServices maps each doc's service name to its graph node, before
// the ingest transaction starts.
func (s *Store) resolveServices(paths []string) map[string]any {
	out := map[string]any{}
	for _, p := range paths {
		d, _, err := servicedoc.Load(p)
		if err != nil {
			continue
		}
		if _, done := out[d.Service]; done {
			continue
		}
		out[d.Service] = nil
		if id, err := s.Resolve(d.Service); err == nil {
			out[d.Service] = id
		}
	}
	return out
}

func splitRef(ref string) (string, int) {
	i := strings.LastIndex(ref, ":")
	if i < 0 {
		return ref, 0
	}
	var n int
	fmt.Sscanf(ref[i+1:], "%d", &n)
	return ref[:i], n
}

type piece struct {
	heading, text string
	refs          []string
}

// chunk splits a doc body into passages: one per "## " section, long
// sections cut on line breaks. Headings carry the service name so keyword
// and vector search both see it.
func chunk(d *servicedoc.Doc, body string) []piece {
	var out []piece
	for _, sec := range servicedoc.Sections(body) {
		head := d.Service + " · " + sec[0]
		if sec[0] == "Overview" {
			continue // the title line only
		}
		var cur strings.Builder
		flush := func() {
			t := strings.TrimSpace(cur.String())
			if t == "" {
				return
			}
			var refs []string
			seen := map[string]bool{}
			for _, m := range refPattern.FindAllStringSubmatch(t, -1) {
				r := m[1] + ":" + m[2]
				if !seen[r] {
					seen[r] = true
					refs = append(refs, r)
				}
			}
			out = append(out, piece{heading: head, text: t, refs: refs})
			cur.Reset()
		}
		for _, line := range strings.Split(sec[1], "\n") {
			if cur.Len()+len(line) > maxChunk {
				flush()
			}
			cur.WriteString(line)
			cur.WriteByte('\n')
		}
		flush()
	}
	return out
}

func encodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return b
}

func decodeVec(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

func (s *Store) embedMissing(ctx context.Context, emb embed.Embedder, cache VectorCache, sum *IngestSummary) error {
	name := emb.Name()
	rows, err := s.DB.QueryContext(ctx, `SELECT c.id, c.heading, c.text, c.text_hash FROM chunks c
	  WHERE NOT EXISTS (SELECT 1 FROM chunk_vectors v WHERE v.chunk_id=c.id AND v.model=?) ORDER BY c.id`, name)
	if err != nil {
		return err
	}
	type todo struct {
		id         int64
		text, hash string
	}
	var need []todo
	for rows.Next() {
		var t todo
		var h, txt string
		if err := rows.Scan(&t.id, &h, &txt, &t.hash); err != nil {
			rows.Close()
			return err
		}
		t.text = h + "\n" + txt
		need = append(need, t)
	}
	rows.Close()
	insert := func(id int64, vec []byte, dim int) error {
		_, err := s.DB.ExecContext(ctx, `INSERT OR REPLACE INTO chunk_vectors(chunk_id,model,dim,vec) VALUES(?,?,?,?)`, id, name, dim, vec)
		return err
	}
	var rest []todo
	for _, t := range need {
		if v, ok := cache[name+"\x00"+t.hash]; ok {
			if err := insert(t.id, v, len(v)/4); err != nil {
				return err
			}
			sum.Reused++
			continue
		}
		rest = append(rest, t)
	}
	for i := 0; i < len(rest); i += 64 {
		j := i + 64
		if j > len(rest) {
			j = len(rest)
		}
		texts := make([]string, 0, j-i)
		for _, t := range rest[i:j] {
			texts = append(texts, t.text)
		}
		vecs, err := emb.Embed(ctx, texts)
		if err != nil {
			return err
		}
		for k, t := range rest[i:j] {
			if err := insert(t.id, encodeVec(vecs[k]), len(vecs[k])); err != nil {
				return err
			}
			sum.Embedded++
		}
	}
	return nil
}

// --- search -------------------------------------------------------------------

// Passage is one piece of a structure doc that matched a search.
type Passage struct {
	Service string   `json:"service"`
	Repo    string   `json:"repo"`
	Doc     string   `json:"doc"`
	Heading string   `json:"heading"`
	Text    string   `json:"text"`
	Refs    []string `json:"evidence,omitempty"` // file:line cited in the passage
	Code    []string `json:"code_nodes,omitempty"`
	Score   float64  `json:"score"`
}

// ServiceHit groups matching passages by service.
type ServiceHit struct {
	Service  string    `json:"service"`
	InGraph  bool      `json:"in_graph"`
	Score    float64   `json:"score"`
	Passages []Passage `json:"passages"`
}

// FindResult is the answer to a find query.
type FindResult struct {
	Query string       `json:"query"`
	Mode  string       `json:"mode"`
	Note  string       `json:"note,omitempty"`
	Hits  []ServiceHit `json:"services"`
}

// Search modes.
const (
	ModeKeyword  = "keyword"
	ModeSemantic = "semantic"
	ModeHybrid   = "hybrid"
)

var queryWord = regexp.MustCompile(`[\p{L}\p{N}_]+`)

func ftsQuery(q string) string {
	var terms []string
	seen := map[string]bool{}
	for _, w := range queryWord.FindAllString(strings.ToLower(q), -1) {
		if len(w) < 2 || ftsStop[w] || seen[w] {
			continue
		}
		seen[w] = true
		terms = append(terms, `"`+w+`"`)
	}
	return strings.Join(terms, " OR ")
}

var ftsStop = map[string]bool{"the": true, "and": true, "for": true, "with": true, "that": true, "this": true, "from": true, "are": true, "which": true,
	"what": true, "who": true, "does": true, "do": true, "of": true, "to": true, "in": true, "on": true, "by": true, "or": true, "an": true, "is": true,
	"it": true, "services": true, "service": true, "find": true, "any": true, "all": true}

type scored struct {
	id    int64
	score float64
}

// Find searches the structure docs and groups the passages by service.
func (s *Store) Find(ctx context.Context, q, mode string, limit int, emb embed.Embedder) (*FindResult, error) {
	if limit <= 0 {
		limit = 5
	}
	res := &FindResult{Query: q, Mode: mode}
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM chunks`).Scan(&n); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("no structure docs in this database; run `crossdep ingest --docs DIR` or scan with --docs")
	}
	haveVecs := false
	if emb != nil {
		var c int
		_ = s.DB.QueryRow(`SELECT count(*) FROM chunk_vectors WHERE model=?`, emb.Name()).Scan(&c)
		haveVecs = c > 0
	}
	if mode == "" {
		mode = ModeHybrid
	}
	if mode != ModeKeyword && !haveVecs {
		if mode == ModeSemantic {
			if emb == nil {
				return nil, fmt.Errorf("meaning-based search needs an embedder (CROSSDEP_EMBED_URL and CROSSDEP_EMBED_MODEL, or CROSSDEP_EMBED=hash)")
			}
			return nil, fmt.Errorf("no passages were embedded with %s; run `crossdep ingest --docs DIR` with this embedder", emb.Name())
		}
		mode = ModeKeyword
		res.Note = "keyword search only: no embedder configured or no vectors for it"
	}
	res.Mode = mode
	var kw, sem []scored
	var err error
	if mode != ModeSemantic {
		if kw, err = s.keyword(ctx, q); err != nil {
			return nil, err
		}
	}
	if mode != ModeKeyword {
		if sem, err = s.semantic(ctx, q, emb); err != nil {
			return nil, err
		}
	}
	var ranked []scored
	switch mode {
	case ModeKeyword:
		ranked = kw
	case ModeSemantic:
		ranked = sem
	default:
		ranked = fuse(kw, sem)
	}
	return res, s.group(ctx, res, ranked, limit)
}

func (s *Store) keyword(ctx context.Context, q string) ([]scored, error) {
	fq := ftsQuery(q)
	if fq == "" {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT rowid, bm25(chunks_fts, 2.0, 1.0) FROM chunks_fts WHERE chunks_fts MATCH ? ORDER BY 2 LIMIT 100`, fq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scored
	for rows.Next() {
		var sc scored
		if err := rows.Scan(&sc.id, &sc.score); err != nil {
			return nil, err
		}
		sc.score = -sc.score // bm25 is lower for better matches
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *Store) semantic(ctx context.Context, q string, emb embed.Embedder) ([]scored, error) {
	qv, err := emb.Embed(ctx, []string{q})
	if err != nil {
		return nil, fmt.Errorf("embedding the query: %w", err)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT chunk_id, vec FROM chunk_vectors WHERE model=?`, emb.Name())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scored
	for rows.Next() {
		var id int64
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			return nil, err
		}
		if c := embed.Cosine(qv[0], decodeVec(b)); c > 0.05 {
			out = append(out, scored{id, c})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].score > out[j].score })
	if len(out) > 100 {
		out = out[:100]
	}
	return out, rows.Err()
}

// fuse combines two rankings with reciprocal rank fusion.
func fuse(lists ...[]scored) []scored {
	acc := map[int64]float64{}
	for _, l := range lists {
		for rank, sc := range l {
			acc[sc.id] += 1 / float64(60+rank+1)
		}
	}
	out := make([]scored, 0, len(acc))
	for id, v := range acc {
		out = append(out, scored{id, v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].id < out[j].id
	})
	return out
}

func (s *Store) passage(ctx context.Context, id int64) (Passage, string, error) {
	var p Passage
	var refs, node string
	err := s.DB.QueryRowContext(ctx, `SELECT d.service, d.repo, d.path, c.heading, c.text, c.refs, COALESCE(c.node_id,'')
	  FROM chunks c JOIN docs d ON d.id=c.doc_id WHERE c.id=?`, id).Scan(&p.Service, &p.Repo, &p.Doc, &p.Heading, &p.Text, &refs, &node)
	if err != nil {
		return p, "", err
	}
	_ = json.Unmarshal([]byte(refs), &p.Refs)
	if len(p.Text) > 600 {
		p.Text = p.Text[:600] + " …"
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT code_id FROM chunk_code WHERE chunk_id=? ORDER BY code_id LIMIT 10`, id)
	if err == nil {
		for rows.Next() {
			var c string
			if rows.Scan(&c) == nil {
				p.Code = append(p.Code, c)
			}
		}
		rows.Close()
	}
	return p, node, nil
}

func (s *Store) group(ctx context.Context, res *FindResult, ranked []scored, limit int) error {
	byKey := map[string]*ServiceHit{}
	var order []string
	for _, sc := range ranked {
		p, node, err := s.passage(ctx, sc.id)
		if err != nil {
			return err
		}
		p.Score = math.Round(sc.score*10000) / 10000
		key := node
		if key == "" {
			key = p.Repo + "/" + p.Service
		}
		h := byKey[key]
		if h == nil {
			h = &ServiceHit{Service: key, InGraph: node != ""}
			byKey[key] = h
			order = append(order, key)
		}
		if len(h.Passages) < 3 {
			h.Passages = append(h.Passages, p)
		}
		if len(h.Passages) == 1 {
			h.Score = sc.score
		} else {
			h.Score += 0.1 * sc.score
		}
	}
	for _, k := range order {
		h := byKey[k]
		h.Score = math.Round(h.Score*10000) / 10000
		res.Hits = append(res.Hits, *h)
	}
	sort.SliceStable(res.Hits, func(i, j int) bool { return res.Hits[i].Score > res.Hits[j].Score })
	if len(res.Hits) > limit {
		res.Hits = res.Hits[:limit]
	}
	return nil
}

// passagesCiting returns passages whose evidence cites the file.
func (s *Store) passagesCiting(file string, n int) ([]Passage, error) {
	rows, err := s.DB.Query(`SELECT id FROM chunks WHERE refs LIKE ? ORDER BY id LIMIT ?`, `%"`+file+`:%`, n)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	var out []Passage
	for _, id := range ids {
		if p, _, err := s.passage(context.Background(), id); err == nil {
			out = append(out, p)
		}
	}
	return out, nil
}
