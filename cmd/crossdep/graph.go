package main

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/store"
)

// graphEdge is one tier 1 edge as drawn.
type graphEdge struct {
	from, to, kinds, evidence string
	conf                      float64
}

// codeHop is code tied to an edge: a caller in one service and the code it
// reaches in the other.
type codeHop struct {
	from, to, caller, callerLabel, callee, calleeLabel string
}

// graphCmd prints the dependency graph as Mermaid (renders on GitHub) or
// Graphviz DOT. With --service it keeps the edges that touch those services;
// with --code it adds the code (tier 2) behind each edge.
func graphCmd(st *store.Store, format string, only []string, minConf float64, withCode bool, out io.Writer) error {
	keep := map[string]bool{}
	for _, s := range only {
		id, err := st.Resolve(s)
		if err != nil {
			return err
		}
		keep[id] = true
	}
	rows, err := st.DB.Query(`SELECT from_id, to_id, edge_kinds, evidence_kinds, confidence FROM edges e WHERE confidence >= ? AND `+st.EdgeFilter("e")+` ORDER BY from_id, to_id`, minConf)
	if err != nil {
		return err
	}
	var edges []graphEdge
	used := map[string]bool{}
	for rows.Next() {
		var e graphEdge
		if err := rows.Scan(&e.from, &e.to, &e.kinds, &e.evidence, &e.conf); err != nil {
			rows.Close()
			return err
		}
		if len(keep) > 0 && !keep[e.from] && !keep[e.to] {
			continue
		}
		edges = append(edges, e)
		used[e.from], used[e.to] = true, true
	}
	rows.Close()
	kinds := map[string]string{}
	krows, err := st.DB.Query(`SELECT id, kind FROM nodes`)
	if err != nil {
		return err
	}
	for krows.Next() {
		var id, k string
		if err := krows.Scan(&id, &k); err == nil {
			kinds[id] = k
		}
	}
	krows.Close()
	var hops []codeHop
	if withCode {
		drawn := map[string]bool{}
		for _, e := range edges {
			drawn[e.from+"\x00"+e.to] = true
		}
		all, err := codeHops(st, used)
		if err != nil {
			return err
		}
		for _, h := range all {
			if drawn[h.from+"\x00"+h.to] {
				hops = append(hops, h)
			}
		}
	}
	nodes := make([]string, 0, len(used))
	for n := range used {
		nodes = append(nodes, n)
	}
	sort.Strings(nodes)
	switch format {
	case "", "mermaid":
		writeMermaid(out, nodes, kinds, edges, hops)
	case "dot":
		writeDot(out, nodes, kinds, edges, hops)
	default:
		return fmt.Errorf("unknown --format %q: use mermaid or dot", format)
	}
	return nil
}

func codeHops(st *store.Store, used map[string]bool) ([]codeHop, error) {
	rows, err := st.DB.Query(`SELECT ec.from_id, ec.to_id, ec.role, COALESCE(ec.caller,''), COALESCE(a.label,''), COALESCE(ec.callee,''), COALESCE(b.label,''), COALESCE(ec.symbol,''), ec.file, ec.line
	  FROM edge_code ec LEFT JOIN code_nodes a ON a.id = ec.caller LEFT JOIN code_nodes b ON b.id = ec.callee ORDER BY ec.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type end struct{ id, label string }
	// A caller row and a handler row with the same symbol are two ends of one
	// call: pair them so the drawing shows caller -> handler.
	callers, handlers := map[string]end{}, map[string]end{}
	var order []string
	var out []codeHop
	seen := map[string]bool{}
	for rows.Next() {
		var from, to, role, caller, callerLabel, callee, calleeLabel, symbol, file string
		var line int
		if err := rows.Scan(&from, &to, &role, &caller, &callerLabel, &callee, &calleeLabel, &symbol, &file, &line); err != nil {
			return nil, err
		}
		if !used[from] || !used[to] {
			continue
		}
		short := file
		if i := strings.LastIndexByte(short, '/'); i >= 0 {
			short = short[i+1:]
		}
		switch role {
		case "caller", "handler":
			k := from + "\x00" + to + "\x00" + symbol
			if _, ok := callers[k]; !ok {
				if _, ok := handlers[k]; !ok {
					order = append(order, k)
				}
			}
			if role == "caller" {
				if caller == "" {
					caller, callerLabel = "ref:"+file+":"+fmt.Sprint(line), fmt.Sprintf("%s:%d", short, line)
				}
				callers[k] = end{caller, firstNonEmpty(callerLabel, caller)}
			} else {
				// the enclosing code node can be a wrapper around the handler;
				// name the rpc itself when the node's label does not
				rpc := symbol[strings.LastIndexByte(symbol, '.')+1:]
				if callee == "" || (rpc != "" && !strings.Contains(strings.ToLower(calleeLabel), strings.ToLower(rpc))) {
					callee, calleeLabel = "ref:"+file+":"+fmt.Sprint(line), firstNonEmpty(symbol, short)
				}
				handlers[k] = end{callee, firstNonEmpty(calleeLabel, callee)}
			}
		default:
			k := from + to + caller + callee
			if seen[k] || caller == "" || callee == "" {
				continue
			}
			seen[k] = true
			out = append(out, codeHop{from: from, to: to, caller: caller, callerLabel: callerLabel, callee: callee, calleeLabel: calleeLabel})
		}
	}
	for _, k := range order {
		parts := strings.SplitN(k, "\x00", 3)
		h := codeHop{from: parts[0], to: parts[1]}
		if c, ok := callers[k]; ok {
			h.caller, h.callerLabel = c.id, c.label
		}
		if c, ok := handlers[k]; ok {
			h.callee, h.calleeLabel = c.id, c.label
		}
		dk := h.from + h.to + h.caller + h.callee
		if seen[dk] {
			continue
		}
		seen[dk] = true
		out = append(out, h)
	}
	return out, rows.Err()
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

var unsafeID = regexp.MustCompile(`[^A-Za-z0-9_]`)

func gid(prefix, s string) string { return prefix + unsafeID.ReplaceAllString(s, "_") }

func label(s string) string {
	s = strings.NewReplacer(`"`, `'`, "\n", " ", "<", "(", ">", ")").Replace(s)
	if len(s) > 48 {
		s = s[:45] + "..."
	}
	return s
}

// strongest returns the first evidence kind (the list is strongest first).
func strongest(e graphEdge) string {
	k, _, _ := strings.Cut(e.evidence, ",")
	return k
}

func writeMermaid(out io.Writer, nodes []string, kinds map[string]string, edges []graphEdge, hops []codeHop) {
	fmt.Fprintln(out, "flowchart LR")
	shape := map[string][2]string{"database": {"[(", ")]"}, "cache": {"[(", ")]"}, "broker": {"{{", "}}"}, "topic": {">", "]"}, "external": {"([", "])"}}
	for _, n := range nodes {
		s, ok := shape[kinds[n]]
		if !ok {
			s = [2]string{"[", "]"}
		}
		fmt.Fprintf(out, "  %s%s\"%s\"%s:::%s\n", gid("n_", n), s[0], label(n), s[1], firstNonEmpty(kinds[n], "service"))
	}
	for _, e := range edges {
		arrow := "-->"
		switch strongest(e) {
		case "observed":
			arrow = "==>"
		case "inferred", "mentioned":
			arrow = "-.->"
		}
		fmt.Fprintf(out, "  %s %s|%s| %s\n", gid("n_", e.from), arrow, label(e.kinds), gid("n_", e.to))
	}
	if len(hops) > 0 {
		byService := map[string][][2]string{}
		for _, h := range hops {
			if h.caller != "" {
				byService[h.from] = append(byService[h.from], [2]string{h.caller, firstNonEmpty(h.callerLabel, h.caller)})
			}
			if h.callee != "" {
				byService[h.to] = append(byService[h.to], [2]string{h.callee, firstNonEmpty(h.calleeLabel, h.callee)})
			}
		}
		for _, s := range sortedServices(byService) {
			fmt.Fprintf(out, "  subgraph %s[\"%s code\"]\n", gid("c_", s), label(s))
			seen := map[string]bool{}
			for _, c := range byService[s] {
				if !seen[c[0]] {
					seen[c[0]] = true
					fmt.Fprintf(out, "    %s[\"%s\"]:::code\n", gid("k_", c[0]), label(c[1]))
				}
			}
			fmt.Fprintln(out, "  end")
			fmt.Fprintf(out, "  %s --- %s\n", gid("n_", s), gid("c_", s))
		}
		for _, h := range hops {
			if h.caller != "" && h.callee != "" {
				fmt.Fprintf(out, "  %s -. calls .-> %s\n", gid("k_", h.caller), gid("k_", h.callee))
			}
		}
	}
	fmt.Fprintln(out, "  classDef service fill:#e8f0fe,stroke:#3367d6,color:#1a1a1a")
	fmt.Fprintln(out, "  classDef database fill:#fef7e0,stroke:#b06000,color:#1a1a1a")
	fmt.Fprintln(out, "  classDef cache fill:#fce8e6,stroke:#c5221f,color:#1a1a1a")
	fmt.Fprintln(out, "  classDef broker fill:#e6f4ea,stroke:#137333,color:#1a1a1a")
	fmt.Fprintln(out, "  classDef topic fill:#e6f4ea,stroke:#137333,color:#1a1a1a")
	fmt.Fprintln(out, "  classDef external fill:#f1f3f4,stroke:#5f6368,color:#1a1a1a")
	fmt.Fprintln(out, "  classDef code fill:#ffffff,stroke:#9aa0a6,color:#3c4043,font-size:11px")
}

func sortedServices(m map[string][][2]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func writeDot(out io.Writer, nodes []string, kinds map[string]string, edges []graphEdge, hops []codeHop) {
	fmt.Fprintln(out, "digraph crossdep {")
	fmt.Fprintln(out, `  graph [rankdir=LR, fontname="Helvetica", bgcolor="white", pad=0.3, nodesep=0.35, ranksep=0.8];`)
	fmt.Fprintln(out, `  node [fontname="Helvetica", fontsize=11, style="filled,rounded", shape=box, color="#3367d6", fillcolor="#e8f0fe"];`)
	fmt.Fprintln(out, `  edge [fontname="Helvetica", fontsize=9, color="#5f6368", fontcolor="#5f6368", arrowsize=0.7];`)
	style := map[string]string{
		"database": `shape=cylinder, style=filled, color="#b06000", fillcolor="#fef7e0"`,
		"cache":    `shape=cylinder, style=filled, color="#c5221f", fillcolor="#fce8e6"`,
		"broker":   `shape=hexagon, style=filled, color="#137333", fillcolor="#e6f4ea"`,
		"topic":    `shape=cds, style=filled, color="#137333", fillcolor="#e6f4ea"`,
		"external": `shape=ellipse, style=filled, color="#5f6368", fillcolor="#f1f3f4"`,
	}
	byService := map[string][][2]string{}
	for _, h := range hops {
		if h.caller != "" {
			byService[h.from] = append(byService[h.from], [2]string{h.caller, firstNonEmpty(h.callerLabel, h.caller)})
		}
		if h.callee != "" {
			byService[h.to] = append(byService[h.to], [2]string{h.callee, firstNonEmpty(h.calleeLabel, h.callee)})
		}
	}
	for _, n := range nodes {
		attrs := style[kinds[n]]
		if code, ok := byService[n]; ok {
			fmt.Fprintf(out, "  subgraph %q {\n    label=%q; style=\"rounded,dashed\"; color=\"#9aa0a6\"; fontname=\"Helvetica\"; fontsize=10;\n", "cluster_"+gid("", n), n)
			fmt.Fprintf(out, "    %q [label=%q%s];\n", n, n, prefixComma(attrs))
			seen := map[string]bool{}
			for _, c := range code {
				if !seen[c[0]] {
					seen[c[0]] = true
					fmt.Fprintf(out, "    %q [label=%q, shape=note, style=filled, fillcolor=white, color=\"#9aa0a6\", fontsize=9];\n", c[0], label(c[1]))
				}
			}
			fmt.Fprintln(out, "  }")
			continue
		}
		fmt.Fprintf(out, "  %q [label=%q%s];\n", n, n, prefixComma(attrs))
	}
	for _, e := range edges {
		st := "solid"
		pen := 1.2
		switch strongest(e) {
		case "observed":
			pen = 2.4
		case "inferred":
			st = "dashed"
		case "mentioned":
			st = "dotted"
		}
		fmt.Fprintf(out, "  %q -> %q [label=%q, style=%s, penwidth=%.1f];\n", e.from, e.to, e.kinds, st, pen)
	}
	for _, h := range hops {
		if h.caller != "" && h.callee != "" {
			fmt.Fprintf(out, "  %q -> %q [style=dashed, color=\"#9aa0a6\", constraint=false];\n", h.caller, h.callee)
		}
	}
	fmt.Fprintln(out, "}")
}

func prefixComma(s string) string {
	if s == "" {
		return ""
	}
	return ", " + s
}
