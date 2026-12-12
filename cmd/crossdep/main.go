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

	"github.com/vaibhav1805/crossdep/internal/mcpserver"
	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/readers"
	"github.com/vaibhav1805/crossdep/internal/scope"
	"github.com/vaibhav1805/crossdep/internal/store"
)

const version = "0.1.0"

const usage = `crossdep: cross-service dependency discovery

Usage:
  crossdep scan [flags] ROOT...        scan repos (read-only) into the database
  crossdep services [--kind K]         list services and other nodes
  crossdep deps SERVICE [--depth N]    what SERVICE depends on
  crossdep dependents SERVICE [--depth N]  who depends on SERVICE (blast radius)
  crossdep edge FROM TO                one edge and all its evidence
  crossdep conflicts [--flag F]        edges where sources disagree
  crossdep mcp                         serve the queries over MCP (stdio)
  crossdep version

Common flags: --db PATH (default ./crossdep.db or $CROSSDEP_DB), --json, --min-confidence C
Scan flags:   --config crossdep.yaml, --graphify graph.json, --crg graph.db,
              --observed edges.jsonl|metrics.prom, --mentions mentions.jsonl (each repeatable)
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

	switch cmd {
	case "help", "-h", "--help":
		fmt.Fprint(out, usage)
		return nil
	case "version":
		fmt.Fprintln(out, "crossdep", version)
		return nil
	}
	if err := splitArgs(fs, args); err != nil {
		return err
	}
	pos := fs.Args()

	if cmd == "scan" {
		if len(pos) == 0 {
			return errors.New("scan needs at least one ROOT")
		}
		return scan(pos, *db, *config, graphify, crg, observed, mentions, *asJSON, out)
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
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
	case "mcp":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return mcpserver.Run(ctx, st, version)
	}
	return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
}

func scan(roots []string, dbPath, config string, graphify, crg, observed, mentions []string, asJSON bool, out io.Writer) error {
	absDB, err := filepath.Abs(dbPath)
	if err != nil {
		return err
	}
	for _, r := range roots {
		ar, err := filepath.Abs(r)
		if err != nil {
			return err
		}
		if strings.HasPrefix(absDB, ar+string(filepath.Separator)) {
			return fmt.Errorf("database %s would be written inside scanned root %s; crossdep never writes into scanned repos, pass --db elsewhere", absDB, ar)
		}
	}
	sc, err := scope.New(roots, config)
	if err != nil {
		return err
	}
	rs := readers.Default()
	rs = append(rs, readers.Graphify{Files: graphify}, readers.CodeReviewGraph{Files: crg})
	if len(observed) > 0 {
		rs = append(rs, readers.Observed{Files: observed})
	}
	if len(mentions) > 0 {
		rs = append(rs, readers.Mentions{Files: mentions})
	}
	ctx := context.Background()
	batch := &model.Batch{}
	var names []string
	for _, r := range rs {
		b, err := r.Read(ctx, sc)
		if err != nil {
			return fmt.Errorf("%s: %w", r.Name(), err)
		}
		batch.Merge(b)
		names = append(names, r.Name())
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
	if asJSON {
		return printJSON(out, map[string]any{"db": absDB, "summary": sum, "secret_files_skipped": len(sc.Skipped)})
	}
	fmt.Fprintf(out, "scanned %d root(s): %d services, %d nodes, %d evidence rows, %d edges (%d flagged)\n",
		len(sc.Roots), sum.Services, sum.Nodes, sum.Evidence, sum.Edges, sum.Flagged)
	if len(sc.Skipped) > 0 {
		fmt.Fprintf(out, "skipped %d secret-looking file(s) unread\n", len(sc.Skipped))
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
