// Package describe is stage 1: a model reads one service's docs, comments,
// config and code and writes a structure doc. Every claim must carry a quote
// with a file and line; quotes are checked against the text the model was
// shown and claims whose quotes cannot be found are moved to "rejected".
package describe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vaibhav1805/crossdep/internal/llm"
	"github.com/vaibhav1805/crossdep/internal/scope"
	"github.com/vaibhav1805/crossdep/internal/servicedoc"
)

// DefaultBudget is how many bytes of file text one service may send.
const DefaultBudget = 150_000

// Options control a describe run.
type Options struct {
	Client   llm.Client
	Out      string   // output folder; docs go to Out/<repo>/services/<service>.md
	Budget   int      // bytes of file text per service
	Services []string // only these services, when set
	Force    bool     // regenerate even when inputs are unchanged or the doc was edited
	Parallel int
	// GraphFiles are Graphify graph.json files; code files with many graph
	// nodes are read first.
	GraphFiles []string
	Now        func() time.Time
	Log        func(format string, a ...any)
}

// Result reports what a run did.
type Result struct {
	Written   []string // doc paths written
	Unchanged []string // services skipped because nothing they read changed
	Kept      []string // services skipped because a person edited the doc
	Failed    map[string]string
	Claims    int // claims kept across all docs
	Rejected  int // claims dropped by the quote check
	Relocated int // quotes found on other lines than cited, and moved
}

// Run writes one structure doc per service in the scope.
func Run(ctx context.Context, sc *scope.Scope, opt Options) (*Result, error) {
	if opt.Client == nil {
		return nil, llm.ErrNotConfigured
	}
	if opt.Out == "" {
		return nil, errors.New("describe: no output folder")
	}
	for _, r := range sc.Roots {
		if within(opt.Out, r.Path) {
			return nil, fmt.Errorf("output folder %s is inside the scanned repo %s; crossdep never writes into the repos it reads", opt.Out, r.Path)
		}
	}
	if opt.Budget <= 0 {
		opt.Budget = DefaultBudget
	}
	if opt.Parallel <= 0 {
		opt.Parallel = 2
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Log == nil {
		opt.Log = func(string, ...any) {}
	}
	want := map[string]bool{}
	for _, s := range opt.Services {
		want[s] = true
	}
	weights := graphWeights(sc, opt.GraphFiles)
	var known []string
	for _, s := range sc.Services {
		known = append(known, s.Name)
	}
	sort.Strings(known)

	res := &Result{Failed: map[string]string{}}
	var mu sync.Mutex
	sem := make(chan struct{}, opt.Parallel)
	var wg sync.WaitGroup
	for _, svc := range sc.Services {
		if len(want) > 0 && !want[svc.Name] {
			continue
		}
		svc := svc
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out, status, st, err := describeOne(ctx, sc, svc, known, weights, opt)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				res.Failed[svc.Name] = err.Error()
				opt.Log("%s: %v", svc.Name, err)
			case status == "unchanged":
				res.Unchanged = append(res.Unchanged, svc.Name)
			case status == "kept":
				res.Kept = append(res.Kept, svc.Name)
			default:
				res.Written = append(res.Written, out)
				res.Claims += st.claims
				res.Rejected += st.rejected
				res.Relocated += st.relocated
				opt.Log("%s: %d claims, %d dropped", svc.Name, st.claims, st.rejected)
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	for _, r := range sc.Roots {
		if err := WriteIndex(filepath.Join(opt.Out, r.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
	}
	sort.Strings(res.Written)
	sort.Strings(res.Unchanged)
	sort.Strings(res.Kept)
	return res, nil
}

func within(p, dir string) bool {
	ap, err1 := filepath.Abs(p)
	ad, err2 := filepath.Abs(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(ad, ap)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// DocPath is where a service's doc lives.
func DocPath(out, repo, service string) string {
	return filepath.Join(out, unsafeName.ReplaceAllString(repo, "_"), "services", unsafeName.ReplaceAllString(service, "_")+".md")
}

type stats struct{ claims, rejected, relocated int }

func describeOne(ctx context.Context, sc *scope.Scope, svc *scope.Service, known []string, weights map[string]int, opt Options) (string, string, stats, error) {
	var st stats
	bd := gather(sc, svc, opt.Budget, weights)
	if len(bd.order) == 0 {
		return "", "", st, errors.New("no readable files")
	}
	rel, _ := filepath.Rel(svc.Root.Path, svc.Path)
	rel = filepath.ToSlash(rel)
	var others []string
	for _, k := range known {
		if k != svc.Name {
			others = append(others, k)
		}
	}
	listing := bd.listing
	if len(listing) > 400 {
		listing = append(append([]string{}, listing[:400]...), fmt.Sprintf("... and %d more", len(bd.listing)-400))
	}
	user := fmt.Sprintf("Service: %s\nRepository: %s\nPath in repository: %s\nOther known services: %s\n\nAll files of this service (%d):\n%s\n\nFiles shown (%d):\n\n%s",
		svc.Name, svc.Root.Name, rel, strings.Join(others, ", "), len(bd.listing), strings.Join(listing, "\n"), len(bd.order), bd.text)
	sum := sha256.Sum256([]byte(promptVersion + "\n" + opt.Client.Name() + "\n" + user))
	hash := hex.EncodeToString(sum[:8])

	out := DocPath(opt.Out, svc.Root.Name, svc.Name)
	if old, _, err := servicedoc.Load(out); err == nil && !opt.Force {
		if old.Generated.Edited {
			return out, "kept", st, nil
		}
		if old.Generated.InputHash == hash {
			return out, "unchanged", st, nil
		}
	}

	raw, err := opt.Client.Complete(ctx, systemPrompt, user)
	if err != nil {
		return "", "", st, err
	}
	d, perr := parseAnswer(raw)
	if perr != nil {
		raw, err = opt.Client.Complete(ctx, systemPrompt, user+"\n\nYour previous answer could not be read ("+perr.Error()+"). Answer again with only the JSON object.")
		if err != nil {
			return "", "", st, err
		}
		if d, perr = parseAnswer(raw); perr != nil {
			return "", "", st, fmt.Errorf("model answer is not the JSON asked for: %v", perr)
		}
	}
	d.Schema = servicedoc.Schema
	d.Service, d.Repo, d.Path, d.Commit, d.Language = svc.Name, svc.Root.Name, rel, svc.Root.Commit, bd.language()
	d.Generated = servicedoc.Generated{At: opt.Now().UTC().Format(time.RFC3339), By: opt.Client.Name(), InputHash: hash, Budget: opt.Budget}
	d.SourcesRead = bd.order
	st = check(d, bd, svc.Name)
	d.Normalize()
	data, err := d.Marshal()
	if err != nil {
		return "", "", st, err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return "", "", st, err
	}
	return out, "written", st, os.WriteFile(out, data, 0o644)
}

// parseAnswer pulls the JSON object out of the model's answer.
func parseAnswer(raw string) (*servicedoc.Doc, error) {
	s := strings.TrimSpace(raw)
	if i := strings.Index(s, "{"); i >= 0 {
		if j := strings.LastIndex(s, "}"); j > i {
			s = s[i : j+1]
		}
	}
	var d servicedoc.Doc
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(&d); err != nil {
		return nil, err
	}
	if strings.TrimSpace(d.Summary) == "" {
		return nil, errors.New("summary is empty")
	}
	return &d, nil
}

// --- the quote check ---------------------------------------------------------

var spaces = regexp.MustCompile(`\s+`)

func norm(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(strings.TrimSuffix(s, "..."), "…")
	s = strings.Trim(s, "`\"' ")
	return strings.ToLower(spaces.ReplaceAllString(s, " "))
}

func parseLines(s string) (int, int, bool) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(s)), "L"))
	s = strings.NewReplacer("–", "-", "—", "-", " ", "", "L", "").Replace(s)
	a, b, found := strings.Cut(s, "-")
	x, err := strconv.Atoi(a)
	if err != nil {
		return 0, 0, false
	}
	y := x
	if found {
		if y, err = strconv.Atoi(b); err != nil || y < x {
			y = x
		}
	}
	return x, y, true
}

func (bd *bundle) find(file string) *shown {
	file = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(file)), "./")
	if s := bd.files[file]; s != nil {
		return s
	}
	for rel, s := range bd.files { // the model may prefix the repo name
		if strings.HasSuffix(file, "/"+rel) {
			return s
		}
	}
	return nil
}

func window(lines []string, a, b int) string {
	if a < 1 {
		a = 1
	}
	if b > len(lines) {
		b = len(lines)
	}
	if a > b {
		return ""
	}
	return norm(strings.Join(lines[a-1:b], " "))
}

// verify checks one evidence item. It returns the item (possibly with its
// lines moved to where the quote really is) and whether it holds.
func (bd *bundle) verify(e servicedoc.Evidence, st *stats) (servicedoc.Evidence, bool) {
	s := bd.find(e.File)
	q := norm(e.Quote)
	if s == nil || len(q) < 4 {
		return e, false
	}
	e.File = s.rel
	if len(e.Quote) > 200 {
		e.Quote = e.Quote[:200]
	}
	if a, b, ok := parseLines(e.Lines); ok && strings.Contains(window(s.lines, a-3, b+3), q) {
		return e, true
	}
	for i := 1; i <= len(s.lines); i++ {
		for span := 0; span < 5 && i+span <= len(s.lines); span++ {
			if strings.Contains(window(s.lines, i, i+span), q) {
				if span == 0 {
					e.Lines = strconv.Itoa(i)
				} else {
					e.Lines = fmt.Sprintf("%d-%d", i, i+span)
				}
				st.relocated++
				return e, true
			}
		}
	}
	return e, false
}

func (bd *bundle) verifyAll(ev []servicedoc.Evidence, st *stats) []servicedoc.Evidence {
	var out []servicedoc.Evidence
	seen := map[string]bool{}
	for _, e := range ev {
		if e2, ok := bd.verify(e, st); ok {
			k := e2.File + ":" + e2.Lines
			if !seen[k] {
				seen[k] = true
				out = append(out, e2)
			}
		}
	}
	return out
}

func (bd *bundle) code(c *servicedoc.CodeRef) *servicedoc.CodeRef {
	if c == nil {
		return nil
	}
	s := bd.find(c.File)
	if s == nil || c.Line < 1 || c.Line > len(s.lines) {
		return nil
	}
	c.File = s.rel
	return c
}

const reason = "no cited quote was found in the files read"

// check verifies every claim and moves unsupported ones to Rejected.
func check(d *servicedoc.Doc, bd *bundle, self string) stats {
	var st stats
	reject := func(section, claim string) {
		st.rejected++
		d.Rejected = append(d.Rejected, servicedoc.Rejected{Section: section, Claim: claim, Reason: reason})
	}
	keep := func(ev []servicedoc.Evidence) ([]servicedoc.Evidence, bool) {
		v := bd.verifyAll(ev, &st)
		if len(v) > 0 {
			st.claims++
		}
		return v, len(v) > 0
	}
	var comps []servicedoc.Component
	for _, c := range d.Architecture.Components {
		if ev, ok := keep(c.Evidence); ok {
			c.Evidence = ev
			comps = append(comps, c)
		} else {
			reject("architecture", c.Name)
		}
	}
	d.Architecture.Components = comps
	var provides []servicedoc.API
	for _, p := range d.Provides {
		if ev, ok := keep(p.Evidence); ok {
			p.Evidence, p.Handler = ev, bd.code(p.Handler)
			provides = append(provides, p)
		} else {
			reject("provides", p.Name)
		}
	}
	d.Provides = provides
	var calls []servicedoc.Call
	for _, c := range d.Calls {
		c.To = strings.TrimSpace(c.To)
		c.Protocol = strings.ToLower(strings.TrimSpace(c.Protocol))
		if c.To == "" || strings.EqualFold(c.To, self) {
			continue
		}
		if ev, ok := keep(c.Evidence); ok {
			c.Evidence, c.Code = ev, bd.code(c.Code)
			calls = append(calls, c)
		} else {
			reject("calls", c.To)
		}
	}
	d.Calls = calls
	topics := func(section string, in []servicedoc.Topic) []servicedoc.Topic {
		var out []servicedoc.Topic
		for _, t := range in {
			if strings.TrimSpace(t.Topic) == "" {
				continue
			}
			if ev, ok := keep(t.Evidence); ok {
				t.Evidence, t.Code = ev, bd.code(t.Code)
				out = append(out, t)
			} else {
				reject(section, t.Topic)
			}
		}
		return out
	}
	d.Publishes = topics("publishes", d.Publishes)
	d.Consumes = topics("consumes", d.Consumes)
	var stores []servicedoc.DataStore
	for _, s := range d.DataStores {
		if ev, ok := keep(s.Evidence); ok {
			s.Evidence = ev
			stores = append(stores, s)
		} else {
			reject("datastores", s.Name)
		}
	}
	d.DataStores = stores
	var deps []servicedoc.Deployment
	for _, dp := range d.Deployment {
		if ev, ok := keep(dp.Evidence); ok {
			dp.Evidence = ev
			deps = append(deps, dp)
		} else {
			reject("deployment", dp.Kind)
		}
	}
	d.Deployment = deps
	var cfg []servicedoc.ConfigItem
	for _, c := range d.Config {
		if ev, ok := keep(c.Evidence); ok {
			c.Evidence = ev
			cfg = append(cfg, c)
		} else {
			reject("config", c.Key)
		}
	}
	d.Config = cfg
	var owners []servicedoc.Owner
	for _, o := range d.Owners {
		if ev, ok := keep(o.Evidence); ok {
			o.Evidence = ev
			owners = append(owners, o)
		} else {
			reject("owners", o.Name)
		}
	}
	d.Owners = owners
	return st
}

// graphWeights counts Graphify nodes per repo-relative file so busy code
// files are read first.
func graphWeights(sc *scope.Scope, files []string) map[string]int {
	w := map[string]int{}
	paths := append([]string{}, files...)
	for _, f := range sc.Files {
		if filepath.Base(f.Abs) == "graph.json" && filepath.Base(filepath.Dir(f.Abs)) == "graphify-out" {
			paths = append(paths, f.Abs)
		}
	}
	for _, p := range paths {
		data, err := scope.ReadExternal(p, 512<<20)
		if err != nil {
			continue
		}
		var g struct {
			Nodes []struct {
				SourceFile string `json:"source_file"`
			} `json:"nodes"`
		}
		if json.Unmarshal(data, &g) != nil {
			continue
		}
		for _, n := range g.Nodes {
			if n.SourceFile == "" {
				continue
			}
			abs := n.SourceFile
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(filepath.Dir(filepath.Dir(p)), abs)
			}
			if r := sc.RootOf(abs); r != nil {
				if rel, err := filepath.Rel(r.Path, abs); err == nil {
					w[filepath.ToSlash(rel)]++
				}
			} else {
				w[filepath.ToSlash(n.SourceFile)]++
			}
		}
	}
	return w
}

// WriteIndex writes index.md for one repo's docs folder.
func WriteIndex(repoDir string) error {
	entries, err := os.ReadDir(filepath.Join(repoDir, "services"))
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# Service structure docs\n\nWritten by `crossdep docs`. Edit a doc and set `generated.edited: true` in its front matter to keep your changes when docs are written again.\n\n")
	b.WriteString("| Service | What it does | Calls | Provides |\n|---|---|---|---|\n")
	n := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		d, _, err := servicedoc.Load(filepath.Join(repoDir, "services", e.Name()))
		if err != nil {
			continue
		}
		var calls, provides []string
		for _, c := range d.Calls {
			calls = append(calls, c.To)
		}
		for _, p := range d.Provides {
			provides = append(provides, p.Name)
		}
		summary := strings.ReplaceAll(strings.TrimSpace(d.Summary), "\n", " ")
		if len(summary) > 140 {
			summary = summary[:140] + "…"
		}
		fmt.Fprintf(&b, "| [%s](services/%s) | %s | %s | %s |\n", d.Service, e.Name(), strings.ReplaceAll(summary, "|", "/"),
			strings.Join(calls, ", "), strings.Join(provides, ", "))
		n++
	}
	if n == 0 {
		return nil
	}
	return os.WriteFile(filepath.Join(repoDir, "index.md"), []byte(b.String()), 0o644)
}
