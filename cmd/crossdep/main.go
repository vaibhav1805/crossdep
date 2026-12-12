// Command crossdep discovers dependencies between services from contracts,
// manifests, config, code-graph exports, runtime data and tickets, and answers
// questions about them from the CLI or as an MCP server.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/vaibhav1805/crossdep/internal/embed"
	"github.com/vaibhav1805/crossdep/internal/mcpserver"
	"github.com/vaibhav1805/crossdep/internal/scope"
	"github.com/vaibhav1805/crossdep/internal/store"
)

// version is set at release time by GoReleaser (-ldflags "-X main.version=...").
// Builds without it, such as go install, take it from Go's build info; see
// buildVersion.
var version = "dev"

const usage = `crossdep: cross-service dependency discovery

Usage:
  crossdep docs ROOT... --out DIR      stage 1: a model writes one structure doc per service
                                       (DIR/<repo>/services/<service>.md, with file-and-line evidence)
  crossdep yaml DIR [--check ROOT...]  stage 2: build DIR/<repo>/crossdeps.yaml from the docs;
                                       --check records which rule-based readers back each claim
  crossdep scan [flags] ROOT...        scan repos (read-only) into the database
                                       (--docs DIR adds crossdeps.yaml claims and ingests the docs)
  crossdep ingest --docs DIR           (re)load the structure docs into the database for search
  crossdep find QUERY [--mode M]       services whose docs match QUERY (keyword, semantic or hybrid)
  crossdep owner FILE|CODE_NODE        which service owns a file or code node, and doc passages citing it
  crossdep services [--kind K]         list services and other nodes
  crossdep deps SERVICE [--depth N]    what SERVICE depends on
  crossdep dependents SERVICE [--depth N]  who depends on SERVICE (blast radius)
  crossdep edge FROM TO [--code]       one edge and all its evidence (--code: the code links under it)
  crossdep graph [--format mermaid|dot] [--service S] [--code]
                                       draw the graph (Mermaid renders on GitHub; DOT for Graphviz)
  crossdep conflicts [--flag F]        edges where sources disagree
  crossdep mcp                         serve the queries over MCP (stdio)
  crossdep version

Common flags: --db PATH (default ./crossdep.db or $CROSSDEP_DB), --json, --min-confidence C
Scan flags:   --config crossdep.yaml, --graphify graph.json, --crg graph.db,
              --observed edges.jsonl|metrics.prom, --mentions mentions.jsonl (each repeatable), --docs DIR
Docs flags:   --out DIR, --budget BYTES (default 150000), --service NAME (repeatable), --force, --parallel N,
              --graphify graph.json (ranks code files), --config crossdep.yaml
Find flags:   --mode keyword|semantic|hybrid (default hybrid), --limit N (default 5)

Model (stage 1): CROSSDEP_LLM=anthropic|bedrock|command, CROSSDEP_MODEL (required, no default),
  ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN or ANTHROPIC_PROFILE (ANTHROPIC_BASE_URL points
  at a gateway), AWS credentials and AWS_REGION for bedrock, CROSSDEP_EFFORT,
  CROSSDEP_MAX_TOKENS, or
  CROSSDEP_LLM_COMMAND for any other model (prompt on stdin, answer on stdout).
Embeddings (optional, for meaning-based find): CROSSDEP_EMBED_URL + CROSSDEP_EMBED_MODEL
  (+ CROSSDEP_EMBED_KEY) for an OpenAI-compatible /embeddings endpoint, or CROSSDEP_EMBED=hash
  for an offline lexical embedder. Without one, find uses keyword search.
`

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func defaultDB() string {
	if v := os.Getenv("CROSSDEP_DB"); v != "" {
		return v
	}
	return "crossdep.db"
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "crossdep:", err)
		os.Exit(1)
	}
}

// splitArgs moves flags in front of positional arguments so that
// `crossdep deps orders --depth 2` works like `crossdep deps --depth 2 orders`.
func splitArgs(fs *flag.FlagSet, args []string) error {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") {
				if f := fs.Lookup(name); f != nil {
					if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							flags = append(flags, args[i+1])
							i++
						}
					}
				}
			}
			continue
		}
		pos = append(pos, a)
	}
	if err := fs.Parse(flags); err != nil {
		return err
	}
	return fs.Parse(append(fs.Args(), pos...))
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(out, usage)
		return nil
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard) // errors are returned; usage is printed by `crossdep help`
	db := fs.String("db", defaultDB(), "database path")
	asJSON := fs.Bool("json", false, "print JSON")
	minConf := fs.Float64("min-confidence", 0, "drop edges below this confidence")
	depth := fs.Int("depth", 1, "hops to follow")
	kind := fs.String("kind", "", "node kind filter")
	flagF := fs.String("flag", "", "conflict flag filter")
	config := fs.String("config", "", "crossdep.yaml")
	var graphify, crg, observed, mentions multi
	fs.Var(&graphify, "graphify", "Graphify graph.json (repeatable)")
	fs.Var(&crg, "crg", "code-review-graph graph.db (repeatable)")
	fs.Var(&observed, "observed", "runtime edges file (repeatable)")
	fs.Var(&mentions, "mentions", "mentions JSONL (repeatable)")
	docsDir := fs.String("docs", "", "structure docs folder")
	outDir := fs.String("out", "", "output folder for structure docs")
	budget := fs.Int("budget", 0, "bytes of file text read per service")
	force := fs.Bool("force", false, "regenerate docs even when unchanged or edited")
	parallel := fs.Int("parallel", 2, "services described at once")
	limit := fs.Int("limit", 5, "services to return")
	mode := fs.String("mode", "", "keyword, semantic or hybrid")
	format := fs.String("format", "mermaid", "graph output: mermaid or dot")
	withCode := fs.Bool("code", false, "show code links")
	committedEnv := fs.Bool("committed-env", false, "also read env files that a compose env_file names and git tracks (secret-looking keys are still dropped)")
	startOrder := fs.Bool("start-order", false, "include compose depends_on links that only order startup")
	var services, check multi
	fs.Var(&services, "service", "only this service (repeatable)")
	fs.Var(&check, "check", "repo root to check claims against (repeatable)")

	switch cmd {
	case "help", "-h", "--help":
		fmt.Fprint(out, usage)
		return nil
	case "version":
		fmt.Fprintln(out, "crossdep", currentVersion())
		return nil
	}
	switch cmd {
	case "scan", "docs", "yaml", "ingest", "services", "deps", "dependents", "edge", "conflicts", "graph", "find", "owner", "mcp":
	default:
		return fmt.Errorf("unknown command %q; run crossdep help", cmd)
	}
	if err := splitArgs(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(out, usage)
			return nil
		}
		return err
	}
	scope.ReadCommittedEnv = *committedEnv
	pos := fs.Args()

	in := inputs{config: *config, graphify: graphify, crg: crg, observed: observed, mentions: mentions, docs: *docsDir}
	switch cmd {
	case "scan":
		if len(pos) == 0 {
			return errors.New("scan needs at least one ROOT")
		}
		return scan(pos, *db, in, *asJSON, out)
	case "docs":
		if len(pos) == 0 || *outDir == "" {
			return errors.New("docs needs ROOT... and --out DIR")
		}
		return docsCmd(pos, *outDir, in, docsOpts{budget: *budget, services: services, force: *force, parallel: *parallel}, *asJSON, out)
	case "yaml":
		if len(pos) != 1 {
			return errors.New("yaml needs the docs folder written by `crossdep docs`")
		}
		return yamlCmd(pos[0], check, in, *asJSON, out)
	case "ingest":
		if *docsDir == "" {
			return errors.New("ingest needs --docs DIR")
		}
		return ingestCmd(*db, *docsDir, *asJSON, out)
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	st.StartOrder = *startOrder
	switch cmd {
	case "services":
		nodes, err := st.Nodes(*kind)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(out, nodes)
		}
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "NODE\tKIND\tDEPENDS ON\tDEPENDENTS\tPATH\tALIASES")
		for _, n := range nodes {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\t%s\n", n.ID, n.Kind, n.Depends, n.Dependents, n.Path, trunc(strings.Join(n.Aliases, ", "), 70))
		}
		return tw.Flush()
	case "deps", "dependents":
		if len(pos) != 1 {
			return fmt.Errorf("%s needs one SERVICE", cmd)
		}
		id, hops, err := st.Walk(pos[0], cmd == "deps", *depth, *minConf)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(out, map[string]any{"service": id, cmd: hops})
		}
		if len(hops) == 0 {
			fmt.Fprintf(out, "%s: none found\n", id)
			return nil
		}
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintf(tw, "%s %s\n", id, map[bool]string{true: "depends on:", false: "is depended on by:"}[cmd == "deps"])
		fmt.Fprintln(tw, "DEPTH\tNODE\tKIND\tVIA\tLINK\tEVIDENCE\tCONF\tFLAGS")
		for _, h := range hops {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%.2f\t%s\n", h.Depth, h.Node, h.Kind, h.Via, strings.Join(h.EdgeKinds, ","),
				strings.Join(h.Evidence, ","), h.Confidence, strings.Join(h.Flags, ","))
		}
		return tw.Flush()
	case "edge":
		if len(pos) != 2 {
			return errors.New("edge needs FROM and TO")
		}
		if *withCode {
			return edgeCode(st, pos[0], pos[1], *asJSON, out)
		}
		d, err := st.EdgeEvidence(pos[0], pos[1])
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(out, d)
		}
		e := d.Edge
		fmt.Fprintf(out, "%s -> %s  [%s]  confidence %.2f  evidence: %s", e.From, e.To, strings.Join(e.EdgeKinds, ","), e.Confidence, strings.Join(e.EvidenceKinds, ","))
		if len(e.Flags) > 0 {
			fmt.Fprintf(out, "  flags: %s", strings.Join(e.Flags, ","))
		}
		fmt.Fprintln(out)
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "KIND\tLINK\tREADER\tSOURCE\tCOMMIT/WINDOW\tCONF\tMATCH\tDETAIL")
		for _, r := range d.Evidence {
			src := r.Source
			if r.Line > 0 {
				src = fmt.Sprintf("%s:%d", src, r.Line)
			}
			when := shortSHA(r.Commit)
			if r.WindowFrom != "" || r.WindowTo != "" {
				when = r.WindowFrom + ".." + r.WindowTo
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%.2f\t%s\t%s\n", r.Kind, r.EdgeKind, r.Reader, src, when, r.Confidence, r.Resolution, trunc(r.Detail, 60))
		}
		return tw.Flush()
	case "conflicts":
		c, err := st.Conflicts(*flagF)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(out, c)
		}
		if len(c) == 0 {
			fmt.Fprintln(out, "no conflicts")
			return nil
		}
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "FLAGS\tFROM\tTO\tLINK\tEVIDENCE\tCONF")
		for _, e := range c {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%.2f\n", strings.Join(e.Flags, ","), e.From, e.To, strings.Join(e.EdgeKinds, ","), strings.Join(e.EvidenceKinds, ","), e.Confidence)
		}
		return tw.Flush()
	case "graph":
		return graphCmd(st, *format, services, *minConf, *withCode, out)
	case "find":
		if len(pos) == 0 {
			return errors.New("find needs a QUERY")
		}
		return findCmd(st, strings.Join(pos, " "), *mode, *limit, *asJSON, out)
	case "owner":
		if len(pos) != 1 {
			return errors.New("owner needs one FILE or code node id")
		}
		return ownerCmd(st, pos[0], *asJSON, out)
	case "mcp":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return mcpserver.Run(ctx, st, currentVersion())
	}
	return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
}

func scan(roots []string, dbPath string, in inputs, asJSON bool, out io.Writer) error {
	absDB, err := filepath.Abs(dbPath)
	if err != nil {
		return err
	}
	if err := outsideRoots(absDB, roots, "database"); err != nil {
		return err
	}
	sc, err := scope.New(roots, in.config)
	if err != nil {
		return err
	}
	ctx := context.Background()
	batch, names, err := collect(ctx, sc, in, true)
	if err != nil {
		return err
	}
	var cache store.VectorCache
	if in.docs != "" {
		cache = store.LoadVectorCache(absDB) // reuse embeddings of unchanged passages
	}
	st, err := store.Create(absDB)
	if err != nil {
		return err
	}
	defer st.Close()
	sum, err := st.Build(sc, batch, store.ScanInfo{Readers: names})
	if err != nil {
		return err
	}
	var ing *store.IngestSummary
	if in.docs != "" {
		emb, err := embed.FromEnv()
		if err != nil {
			return err
		}
		if ing, err = st.IngestDocs(ctx, in.docs, emb, cache); err != nil {
			return err
		}
	}
	if asJSON {
		return printJSON(out, map[string]any{"db": absDB, "summary": sum, "docs": ing, "secret_files_skipped": len(sc.Skipped), "not_services": sc.NotServices})
	}
	fmt.Fprintf(out, "scanned %d root(s): %d services, %d nodes, %d evidence rows, %d edges (%d flagged)\n",
		len(sc.Roots), sum.Services, sum.Nodes, sum.Evidence, sum.Edges, sum.Flagged)
	if sum.CodeNodes > 0 || sum.CodeLinks > 0 {
		fmt.Fprintf(out, "code graph: %d code nodes, %d links from service edges to code\n", sum.CodeNodes, sum.CodeLinks)
	}
	if ing != nil {
		printIngest(out, ing)
	}
	if len(sc.Skipped) > 0 {
		fmt.Fprintf(out, "skipped %d secret-looking file(s) unread\n", len(sc.Skipped))
	}
	if len(sc.NotServices) > 0 {
		fmt.Fprintf(out, "not services: %d folder(s) with build files are libraries, tests, tools or base images:\n", len(sc.NotServices))
		for _, n := range sc.NotServices {
			fmt.Fprintln(out, "  ", n)
		}
	}
	for _, n := range sum.Notes {
		fmt.Fprintln(out, "note:", n)
	}
	for _, w := range sum.Warnings {
		fmt.Fprintln(out, "warning:", w)
	}
	fmt.Fprintln(out, "database:", absDB)
	return nil
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
