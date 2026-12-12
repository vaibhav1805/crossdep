// Package readers holds the small, pluggable sources of evidence. Each reader
// reads files the scope lists (or a file the user names) and returns raw
// facts; none of them parse program source code. Code-literals only matches
// quoted service addresses in source text; function-level code facts come
// from Graphify or code-review-graph output.
package readers

import (
	"context"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// Reader is one source of evidence.
type Reader interface {
	Name() string
	Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error)
}

// Base confidence per reader. Declared sources that describe deployment
// (manifests, compose) rank above contracts read from a service's own folder,
// which rank above app config. See docs/concepts.md.
const (
	confManifest   = 0.8
	confContract   = 0.85
	confCompose    = 0.75
	confAppConfig  = 0.65
	confEnvExample = 0.6
	confObserved   = 0.9
	confMentioned  = 0.3
)

// ownerName gives the canonical raw name of the service owning a file.
func ownerName(sc *scope.Scope, f scope.File) string {
	if o := sc.Owner(f.Abs); o != nil {
		return o.Name
	}
	return ""
}

func relSource(f scope.File) string { return f.Root.Name + "/" + f.Rel }

func hasExt(p string, exts ...string) bool {
	e := strings.ToLower(filepath.Ext(p))
	for _, x := range exts {
		if e == x {
			return true
		}
	}
	return false
}

// --- small yaml.Node helpers so readers can report line numbers ---

func mapGet(n *yaml.Node, key string) *yaml.Node {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		n = n.Content[0]
	}
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func path(n *yaml.Node, keys ...string) *yaml.Node {
	for _, k := range keys {
		n = mapGet(n, k)
		if n == nil {
			return nil
		}
	}
	return n
}

func str(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

func seq(n *yaml.Node) []*yaml.Node {
	if n == nil || n.Kind != yaml.SequenceNode {
		return nil
	}
	return n.Content
}

// mapPairs returns key/value pairs of a mapping node.
func mapPairs(n *yaml.Node) [][2]*yaml.Node {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		n = n.Content[0]
	}
	if n.Kind != yaml.MappingNode {
		return nil
	}
	var out [][2]*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		out = append(out, [2]*yaml.Node{n.Content[i], n.Content[i+1]})
	}
	return out
}

// leaves walks every scalar under n and reports its dotted key path. A list
// item shaped {name: X, value: Y} (Kubernetes and Helm env style) is reported
// as key X with value Y.
func leaves(n *yaml.Node, prefix string, fn func(key string, val *yaml.Node)) {
	if n == nil {
		return
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			leaves(c, prefix, fn)
		}
	case yaml.MappingNode:
		if nm, v := str(mapGet(n, "name")), mapGet(n, "value"); nm != "" && v != nil && v.Kind == yaml.ScalarNode {
			fn(join(prefix, nm), v)
			return
		}
		for _, kv := range mapPairs(n) {
			leaves(kv[1], join(prefix, kv[0].Value), fn)
		}
	case yaml.SequenceNode:
		for _, c := range n.Content {
			leaves(c, prefix, fn)
		}
	case yaml.ScalarNode:
		fn(prefix, n)
	case yaml.AliasNode:
		leaves(n.Alias, prefix, fn)
	}
}

func join(a, b string) string {
	if a == "" {
		return b
	}
	return a + "." + b
}

// decodeAll splits a multi-document YAML (or JSON) file into nodes.
func decodeAll(b []byte) []*yaml.Node {
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	var out []*yaml.Node
	for {
		var n yaml.Node
		if err := dec.Decode(&n); err != nil {
			break
		}
		flattenYAML(&n, map[*yaml.Node]bool{}, 0)
		out = append(out, &n)
	}
	return out
}

// flattenYAML resolves aliases (*name) and merge keys (<<: *name, <<: [*a, *b])
// in place, so readers see the mapping a YAML loader would build. Compose
// files keep shared depends_on and environment blocks in x-... anchors
// (getsentry/self-hosted); without this those services look unconnected.
// Keys written on the mapping itself win over merged ones, and earlier merge
// sources win over later ones, as in the YAML merge key spec. Merged values
// keep the line of the anchor they came from.
func flattenYAML(n *yaml.Node, done map[*yaml.Node]bool, depth int) *yaml.Node {
	if n == nil || depth > 64 {
		return n
	}
	if n.Kind == yaml.AliasNode {
		if n.Alias == nil {
			return n
		}
		return flattenYAML(n.Alias, done, depth+1)
	}
	if done[n] {
		return n
	}
	done[n] = true
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for i, c := range n.Content {
			n.Content[i] = flattenYAML(c, done, depth+1)
		}
	case yaml.MappingNode:
		var own, merged []*yaml.Node
		have := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], flattenYAML(n.Content[i+1], done, depth+1)
			if k.Kind == yaml.ScalarNode && k.Value == "<<" && k.Tag != "!!str" {
				srcs := []*yaml.Node{v}
				if v != nil && v.Kind == yaml.SequenceNode {
					srcs = v.Content
				}
				for _, src := range srcs {
					if src == nil || src.Kind != yaml.MappingNode {
						continue
					}
					merged = append(merged, src.Content...)
				}
				continue
			}
			own = append(own, k, v)
			if k.Kind == yaml.ScalarNode {
				have[k.Value] = true
			}
		}
		for i := 0; i+1 < len(merged); i += 2 {
			k := merged[i]
			if k.Kind == yaml.ScalarNode {
				if have[k.Value] {
					continue
				}
				have[k.Value] = true
			}
			own = append(own, k, merged[i+1])
		}
		n.Content = own
	}
	return n
}

// Default returns the readers that work on scanned files alone.
func Default() []Reader {
	return []Reader{Contracts{}, Kubernetes{}, Helm{}, Compose{}, Aspire{}, Config{}, SpringCloud{}, Monitoring{}, CodeLiterals{}, RegistryEnums{}, GRPCStubs{}}
}
