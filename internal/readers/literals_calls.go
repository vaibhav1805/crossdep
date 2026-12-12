package readers

import (
	"bytes"
	"context"
	"regexp"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// addrCall is a call made through a variable that holds another service's
// address, as in
//
//	USER = os.getenv('USER_HOST', 'user')
//	requests.get('http://{user}:8080/check/{id}'.format(user=USER, id=id))
type addrCall struct {
	from, to string // services
	file     scope.File
	line     int
	method   string // get, post, ... when the call names it
	path     string // URL path prefix up to the first parameter, e.g. /check/
}

// maxCallLines bounds how far after the assignment we look for uses.
const maxCallLines = 2000

var (
	// CART = ..., const cart = ..., cart := ..., private static final String CART = ...
	assignLHS = regexp.MustCompile(`^\s*(?:(?:export|const|let|var|val|final|private|public|protected|static|readonly|String|string)\s+)*([A-Za-z_][A-Za-z0-9_]*)\s*(?::=|=[^=])`)
	callish   = regexp.MustCompile(`(?i)(requests\.|httpx\.|urlopen|fetch\(|axios|\bhttp\.|https?://|\.(get|post|put|delete|patch|request|exchange|send)\s*\(|NewRequest|RestTemplate|WebClient|HttpClient)`)
	callVerb  = regexp.MustCompile(`(?i)\.(get|post|put|delete|patch)\s*\(`)
	urlPath   = regexp.MustCompile(`:\d{2,5}(/[A-Za-z0-9_./-]*)`)
	routeLine = regexp.MustCompile(`(?i)(?:\.|@|\b)(get|post|put|delete|patch|route|all|handlefunc|handle|(?:get|post|put|delete|patch|request)mapping)\s*\(`)
)

func splitLines(data []byte) []string {
	return strings.Split(string(bytes.TrimRight(data, "\n")), "\n")
}

// assignedVar returns the name assigned on an address line, or "".
func assignedVar(text string) string {
	m := assignLHS.FindStringSubmatch(text)
	if m == nil || len(m[1]) < 2 {
		return ""
	}
	return m[1]
}

// varCalls finds the lines after assignAt that use v in something that looks
// like a network call.
func varCalls(lines []string, assignAt int, v, from, to string, f scope.File) []addrCall {
	word := regexp.MustCompile(`\b` + regexp.QuoteMeta(v) + `\b`)
	var out []addrCall
	end := assignAt + maxCallLines
	if end > len(lines) {
		end = len(lines)
	}
	for i := assignAt + 1; i < end; i++ {
		text := lines[i]
		if !word.MatchString(text) || !callish.MatchString(text) {
			continue
		}
		c := addrCall{from: from, to: to, file: f, line: i + 1}
		if m := callVerb.FindStringSubmatch(text); m != nil {
			c.method = strings.ToLower(m[1])
		}
		if m := urlPath.FindStringSubmatch(text); m != nil {
			c.path = routePrefix(m[1])
		}
		out = append(out, c)
	}
	return out
}

// routePrefix keeps a path up to its first parameter: /check/{id} -> /check/.
func routePrefix(p string) string {
	if i := strings.IndexAny(p, "{:<$"); i >= 0 {
		p = p[:i]
	}
	if len(strings.Trim(p, "/")) == 0 {
		return ""
	}
	return p
}

// linkCalls turns calls into caller code refs and, where the target service
// declares a route with the same path (and method, when both are known),
// handler code refs.
func linkCalls(ctx context.Context, sc *scope.Scope, calls []addrCall) []model.CodeRef {
	type route struct {
		file   scope.File
		line   int
		method string
		path   string
	}
	routes := map[string][]route{} // service -> routes, read on demand
	routesOf := func(svc string) []route {
		if r, ok := routes[svc]; ok {
			return r
		}
		var out []route
		for _, f := range sc.Files {
			if ctx.Err() != nil || !hasExt(f.Abs, codeExts...) || isTestPath(f.Rel) {
				continue
			}
			if o := sc.Owner(f.Abs); o == nil || o.Name != svc {
				continue
			}
			data, err := sc.Read(f)
			if err != nil || len(data) > maxLiteralFile {
				continue
			}
			for i, text := range splitLines(data) {
				m := routeLine.FindStringSubmatch(text)
				if m == nil {
					continue
				}
				for _, q := range quoted.FindAllStringSubmatch(text, -1) {
					lit := q[1] + q[2] + q[3]
					if strings.HasPrefix(lit, "/") {
						meth := strings.ToLower(strings.TrimSuffix(strings.ToLower(m[1]), "mapping"))
						out = append(out, route{file: f, line: i + 1, method: meth, path: lit})
						break
					}
				}
			}
		}
		routes[svc] = out
		return out
	}
	var refs []model.CodeRef
	for _, c := range calls {
		refs = append(refs, model.CodeRef{From: c.from, To: c.to, Role: model.RoleCaller, Repo: c.file.Root.Name,
			File: c.file.Rel, Line: c.line, Reader: "code-literals"})
		if c.path == "" {
			continue
		}
		var best *route
		for _, r := range routesOf(c.to) {
			r := r
			if !strings.HasPrefix(r.path+"/", c.path) && !strings.HasPrefix(r.path, c.path) {
				continue
			}
			if c.method != "" && r.method == c.method {
				best = &r
				break
			}
			if best == nil {
				best = &r
			}
		}
		if best != nil {
			refs = append(refs, model.CodeRef{From: c.from, To: c.to, Role: model.RoleHandler, Repo: best.file.Root.Name,
				File: best.file.Rel, Line: best.line, Reader: "code-literals"})
		}
	}
	return refs
}
