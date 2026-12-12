package readers

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// RegistryEnums finds calls made through a service registry client that
// names its targets with an enum, as TeaStore does:
//
//	public enum Service { PERSISTENCE("tools.descartes.teastore.persistence"), ... }
//	LoadBalancedCRUDOperations.getEntity(Service.PERSISTENCE, "products", ...)
//
// An enum counts as a registry when at least two of its constants hold the
// name of a known service. The enum may live in a shared library folder; a
// use of Enum.CONSTANT in another service's code is an edge from that
// service to the constant's service. Uses inside the target service itself
// (registering, tracing its own name) are skipped.
type RegistryEnums struct{}

func (RegistryEnums) Name() string { return "registry-enums" }

const confRegistryEnum = 0.6

var (
	enumDecl     = regexp.MustCompile(`\benum\s+(?:class\s+)?([A-Z][A-Za-z0-9_]*)\b`)
	enumConstant = regexp.MustCompile(`\b([A-Z][A-Z0-9_]*)\s*\(\s*"([^"\n]{2,200})"`)
)

type enumConst struct {
	service string
	root    *scope.Root
	source  string
	line    int
}

func (RegistryEnums) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	names := map[string]string{}
	for _, s := range sc.Services {
		for _, n := range sc.Names(s) {
			k := resolve.Normalize(n)
			if prev, ok := names[k]; ok && prev != s.Name {
				names[k] = ""
				continue
			}
			names[k] = s.Name
		}
	}
	lookup := func(v string) string {
		if svc := names[resolve.Normalize(v)]; svc != "" {
			return svc
		}
		if u := urlHost.FindStringSubmatch(v); u != nil {
			return names[resolve.Normalize(u[2])]
		}
		return ""
	}

	// Pass 1: registry enums, wherever they are declared (often a library).
	enums := map[string]map[string]enumConst{} // enum name -> constant -> target
	type codeFile struct {
		f     scope.File
		lines []string
	}
	var files []codeFile
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		if !hasExt(f.Abs, codeExts...) || isTestPath(f.Rel) {
			continue
		}
		data, err := sc.Read(f)
		if err != nil || len(data) > maxLiteralFile {
			continue
		}
		lines := splitLines(data)
		files = append(files, codeFile{f, lines})
		for i, text := range lines {
			if !strings.Contains(text, "enum") {
				continue // the pattern needs the word; skipping the regexp keeps big repos fast
			}
			m := enumDecl.FindStringSubmatch(text)
			if m == nil {
				continue
			}
			consts := map[string]enumConst{}
			// The constants come first in the enum body; stop at the first
			// line that ends them (";") or after a screenful.
			for j := i; j < len(lines) && j < i+60; j++ {
				for _, c := range enumConstant.FindAllStringSubmatch(lines[j], -1) {
					if svc := lookup(c[2]); svc != "" {
						consts[c[1]] = enumConst{service: svc, root: f.Root, source: relSource(f), line: j + 1}
					}
				}
				if j > i && strings.Contains(lines[j], ";") {
					break
				}
			}
			distinct := map[string]bool{}
			for _, c := range consts {
				distinct[c.service] = true
			}
			if len(distinct) >= 2 {
				if enums[m[1]] == nil {
					enums[m[1]] = map[string]enumConst{}
				}
				for k, v := range consts {
					enums[m[1]][k] = v
				}
			}
		}
	}
	if len(enums) == 0 {
		return b, nil
	}
	var alts []string
	for e := range enums {
		alts = append(alts, regexp.QuoteMeta(e))
	}
	use := regexp.MustCompile(`\b(` + strings.Join(alts, "|") + `)\.([A-Z][A-Z0-9_]*)\b`)

	// Pass 2: uses in service code.
	type key struct{ from, to, file string }
	seen := map[key]bool{}
	for _, cf := range files {
		owner := sc.Owner(cf.f.Abs)
		if owner == nil {
			continue
		}
		for i, text := range cf.lines {
			for _, m := range use.FindAllStringSubmatch(text, -1) {
				c, ok := enums[m[1]][m[2]]
				if !ok || c.root != cf.f.Root || c.service == owner.Name {
					continue
				}
				k := key{owner.Name, c.service, cf.f.Rel}
				if seen[k] {
					continue
				}
				seen[k] = true
				b.Evidence = append(b.Evidence, model.Evidence{From: owner.Name, To: c.service, ToKind: model.KindService,
					EdgeKind: model.EdgeNetwork, Kind: model.Inferred, Reader: "registry-enums", Source: relSource(cf.f),
					Line: i + 1, Commit: cf.f.Root.Commit, Confidence: confRegistryEnum,
					Detail: fmt.Sprintf("registry enum %s.%s (declared at %s:%d)", m[1], m[2], c.source, c.line)})
			}
		}
	}
	b.Notes = append(b.Notes, fmt.Sprintf("registry-enums: %d registry enum(s), %d uses in service code", len(enums), len(b.Evidence)))
	return b, nil
}
