// Package mcpserver exposes the dependency queries as MCP tools over stdio.
// Every tool is read-only.
package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vaibhav1805/crossdep/internal/store"
)

type nameArgs struct {
	Service       string  `json:"service" jsonschema:"service name or any alias (repo name, Kubernetes Service DNS name, host, topic)"`
	Depth         int     `json:"depth,omitempty" jsonschema:"hops to follow (default 1)"`
	MinConfidence float64 `json:"min_confidence,omitempty" jsonschema:"drop edges below this confidence (0 to 1)"`
}

type edgeArgs struct {
	From string `json:"from" jsonschema:"depending service"`
	To   string `json:"to" jsonschema:"service, topic, database or host depended on"`
}

type listArgs struct {
	Kind string `json:"kind,omitempty" jsonschema:"service, database, cache, broker, topic or external; empty for all"`
}

type conflictArgs struct {
	Flag string `json:"flag,omitempty" jsonschema:"only this flag, e.g. undeclared or possibly-dead"`
}

func result(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
}

func failure(err error) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
}

// New builds the server over an open store.
func New(st *store.Store, version string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "crossdep", Version: version}, nil)
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(s, &mcp.Tool{Name: "list_services", Annotations: ro,
		Description: "List known services and other nodes (databases, topics, external hosts) with their aliases and edge counts."},
		func(ctx context.Context, _ *mcp.CallToolRequest, a listArgs) (*mcp.CallToolResult, any, error) {
			n, err := st.Nodes(a.Kind)
			if err != nil {
				return failure(err)
			}
			return result(n)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "get_dependencies", Annotations: ro,
		Description: "What a service depends on: direct edges, plus producers of topics it consumes (via). Each hop has confidence, evidence kinds and flags."},
		func(ctx context.Context, _ *mcp.CallToolRequest, a nameArgs) (*mcp.CallToolResult, any, error) {
			id, hops, err := st.Walk(a.Service, true, a.Depth, a.MinConfidence)
			if err != nil {
				return failure(err)
			}
			return result(map[string]any{"service": id, "dependencies": hops})
		})
	mcp.AddTool(s, &mcp.Tool{Name: "get_dependents", Annotations: ro,
		Description: "Who depends on a service (its blast radius): direct callers, plus consumers of topics it publishes. Use depth > 1 for transitive impact."},
		func(ctx context.Context, _ *mcp.CallToolRequest, a nameArgs) (*mcp.CallToolResult, any, error) {
			id, hops, err := st.Walk(a.Service, false, a.Depth, a.MinConfidence)
			if err != nil {
				return failure(err)
			}
			return result(map[string]any{"service": id, "dependents": hops})
		})
	mcp.AddTool(s, &mcp.Tool{Name: "get_edge_evidence", Annotations: ro,
		Description: "One edge with every piece of evidence behind it: kind, reader, file and line or ticket, commit, time window, confidence."},
		func(ctx context.Context, _ *mcp.CallToolRequest, a edgeArgs) (*mcp.CallToolResult, any, error) {
			d, err := st.EdgeEvidence(a.From, a.To)
			if err != nil {
				return failure(err)
			}
			return result(d)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "list_conflicts", Annotations: ro,
		Description: "Edges where sources disagree or identity is unsure: undeclared (seen at runtime only), possibly-dead (declared or in code, never seen while the caller was traced), retiring-mentioned, topics with no producer or consumer, ambiguous or fuzzy aliases."},
		func(ctx context.Context, _ *mcp.CallToolRequest, a conflictArgs) (*mcp.CallToolResult, any, error) {
			c, err := st.Conflicts(a.Flag)
			if err != nil {
				return failure(err)
			}
			return result(c)
		})
	return s
}

// Run serves on stdio until the client disconnects.
func Run(ctx context.Context, st *store.Store, version string) error {
	return New(st, version).Run(ctx, &mcp.StdioTransport{})
}
