package readers

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// CodeLiterals finds addresses of known services written as string literals
// in a service's source: "http://ts-order-service:12031/...", "cart:7070",
// getServiceUrl("ts-seat-service"). It does not parse code: it matches quoted
// text against the names the other readers found, so it only links services
// the scan already knows about. Evidence is inferred, because a literal can
// sit in dead code or a comment.
type CodeLiterals struct{}

func (CodeLiterals) Name() string { return "code-literals" }

const (
	confLiteralURL  = 0.6  // scheme://name or name:port
	confLiteralName = 0.45 // the bare quoted name of a service
	maxLiteralFile  = 512 << 10
	// the default of an address variable: getenv("CART_HOST", "cart")
	confLiteralEnvDefault = 0.55
)

var codeExts = []string{".go", ".java", ".kt", ".scala", ".py", ".js", ".mjs", ".ts", ".tsx", ".cs", ".rb", ".php",
	".rs", ".cpp", ".cc", ".c", ".h", ".hpp", ".ex", ".exs", ".erl", ".clj", ".swift", ".dart", ".lua"}

// quoted string literals: "..." '...' `...`
var quoted = regexp.MustCompile("\"([^\"\\\\\\n]{2,200})\"|'([^'\\\\\\n]{2,200})'|`([^`\\n]{2,200})`")

var envAddrName = regexp.MustCompile(`[A-Z][A-Z0-9_]*_(HOST|HOSTNAME|ADDR|ADDRESS|URL|URI|ENDPOINT|SERVICE|SVC)\b`)

var urlHost = regexp.MustCompile(`^(?i)([a-z][a-z0-9+.-]*)://(?:[^/@\s]*@)?([a-z0-9][a-z0-9._-]*)(?::(\d{1,5}))?(?:[/?#].*)?$`)
var hostPort = regexp.MustCompile(`^(?i)([a-z][a-z0-9._-]*):(\d{2,5})(?:/.*)?$`)

// isTestPath reports test, mock and example code: a call written there shows
// how to use a service, not that a running service calls it.
func isTestPath(rel string) bool {
	l := "/" + strings.ToLower(rel)
	// Example folders hold demo code, but a Java package can be named
	// samples (org/springframework/samples/petclinic): only folders above
	// src/ count.
	top := l
	if i := strings.Index(top, "/src/"); i >= 0 {
		top = top[:i+1]
	}
	for _, d := range []string{"/example/", "/examples/", "/sample/", "/samples/"} {
		if strings.Contains(top, d) {
			return true
		}
	}
	return strings.Contains(l, "/test/") || strings.Contains(l, "/tests/") || strings.Contains(l, "/__tests__/") ||
		strings.Contains(l, "_test.") || strings.Contains(l, ".test.") || strings.Contains(l, ".spec.") ||
		strings.Contains(l, "/mock") || strings.Contains(l, "/playwright.config.") || strings.Contains(l, "/cypress.config.") || strings.Contains(l, "/testdata/") || strings.Contains(l, "/e2e/")
}

func (CodeLiterals) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	ix := newDeployIndex(ctx, sc)
	// Names worth matching: each service's name and its aliases. Short plain
	// words ("cart", "ad") count only in URL or host:port form, where they
	// cannot be an ordinary string.
	// A name means the service of the same repo first: robot-shop's "user"
	// in robot-shop code, sock-shop's in sock-shop code.
	global := map[string]string{} // normalized name -> service ("" when shared)
	written := map[string]bool{}  // names as written, lower case
	local := map[*scope.Root]map[string]string{}
	add := func(m map[string]string, k, svc string) {
		if prev, ok := m[k]; ok && prev != svc {
			m[k] = "" // two services share it: skip
			return
		}
		m[k] = svc
	}
	for _, s := range sc.Services {
		if local[s.Root] == nil {
			local[s.Root] = map[string]string{}
		}
		for _, n := range sc.Names(s) {
			k := resolve.Normalize(n)
			if k == "" {
				continue
			}
			written[strings.ToLower(n)] = true
			add(global, k, s.Name)
			add(local[s.Root], k, s.Name)
		}
	}
	deployOnly := map[*scope.Root]map[string]string{}
	for r, m := range ix.names {
		deployOnly[r] = map[string]string{}
		for n := range m {
			if k := resolve.Normalize(n); local[r][k] == "" && global[k] == "" && !ix.off[r][k] {
				deployOnly[r][k] = n
			}
		}
	}
	namesFor := map[*scope.Root]map[string]string{}
	for _, r := range sc.Roots {
		m := map[string]string{}
		for k, v := range global {
			m[k] = v
		}
		for k, v := range local[r] {
			if _, clash := m[k]; !clash || v != "" {
				m[k] = v
			}
		}
		namesFor[r] = m
	}
	// A bare name counts when it is long, hyphenated or underscored, and
	// not written in capitals: "SELF_HOSTED" is a constant, not the host
	// self-hosted.
	distinctive := func(n string) bool {
		return len(n) >= 6 && strings.ContainsAny(n, "-_") && n != strings.ToUpper(n) && !strings.HasPrefix(n, "@") && !strings.HasPrefix(n, "-") // "@acme/dev-proxy" is a package import, "--python" a flag
	}
	type key struct{ from, to, file string }
	seen := map[key]bool{}
	var calls []addrCall
	files, hits := 0, 0
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		proxy := isProxyConf(f.Rel)
		if (!proxy && !hasExt(f.Abs, codeExts...)) || isTestPath(f.Rel) {
			continue
		}
		names := namesFor[f.Root]
		if proxy {
			// A proxy config belongs to the proxy it is mounted into or
			// filed under (templates/nginx/nginx.conf), not to the tool
			// folder that happens to hold it.
			if data, err := sc.Read(f); err == nil {
				for _, o := range ix.owners(sc, f) {
					b.Evidence = append(b.Evidence, proxyTargets(data, o, ix.withCompose(f.Root, names), f)...)
				}
			}
			continue
		}
		owner := sc.Owner(f.Abs)
		if owner == nil {
			continue
		}
		data, err := sc.Read(f)
		if err != nil || len(data) > maxLiteralFile {
			continue
		}
		// Rust keeps unit tests at the foot of the file they test.
		if strings.HasSuffix(f.Abs, ".rs") {
			if i := bytes.Index(data, []byte("#[cfg(test)]")); i >= 0 {
				data = data[:i]
			}
		}
		files++
		lines := splitLines(data)
		for i, text := range lines {
			line := i + 1
			if !strings.ContainsAny(text, "\"'`") {
				continue
			}
			for _, m := range quoted.FindAllStringSubmatch(text, -1) {
				lit := m[1] + m[2] + m[3]
				if strings.HasPrefix(lit, "@") {
					continue // "@plane/constants" is a package import
				}
				to, edge, conf := "", model.EdgeNetwork, 0.0
				if u := urlHost.FindStringSubmatch(lit); u != nil {
					to, conf = u[2], confLiteralURL
					switch strings.ToLower(u[1]) {
					case "http", "https":
						edge = model.EdgeHTTP
					case "grpc", "dns":
						edge = model.EdgeGRPC
					}
				} else if hp := hostPort.FindStringSubmatch(lit); hp != nil {
					to, conf = hp[1], confLiteralURL
				} else if distinctive(lit) {
					to, conf = lit, confLiteralName
				} else if envAddrName.MatchString(text) {
					// getenv('CART_HOST', 'cart'), process.env.CART_HOST || 'cart'
					to, conf = lit, confLiteralEnvDefault
				} else {
					continue
				}
				// A bare name only means a service of the same repo; an
				// address (URL, host:port) may point at another repo's.
				m := names
				if conf != confLiteralURL {
					m = local[f.Root]
				}
				svc := hostService(m, to)
				toKind := model.KindService
				if svc == "" && conf == confLiteralURL {
					// A URL to a service the repo deploys but does not
					// build (http://browser:3000, redis://cache:6379).
					if n := resolve.Normalize(to); len(n) >= 4 && deployOnly[f.Root][n] != "" {
						svc, toKind = deployOnly[f.Root][n], ix.names[f.Root][deployOnly[f.Root][n]]
					}
				}
				if svc == "" || svc == owner.Name {
					continue
				}
				if conf == confLiteralEnvDefault && resolve.Normalize(lit) != resolve.Normalize(svc) {
					continue
				}
				if conf == confLiteralName && !distinctive(to) {
					continue
				}
				// A bare word is a service only as the service is written:
				// "dify_agent" is a node type, not the folder dify-agent.
				if conf == confLiteralName && !written[strings.ToLower(to)] {
					continue
				}
				if conf == confLiteralName && !addressContext.MatchString(text) {
					continue
				}
				if conf == confLiteralEnvDefault {
					// CART = os.getenv('CART_HOST', 'cart'): the calls that use
					// CART are the code behind this edge.
					if v := assignedVar(text); v != "" {
						calls = append(calls, varCalls(lines, i, v, owner.Name, svc, f)...)
					}
				}
				k := key{owner.Name, svc, f.Rel}
				if seen[k] {
					continue
				}
				seen[k] = true
				hits++
				b.Evidence = append(b.Evidence, model.Evidence{From: owner.Name, To: svc, ToKind: toKind, EdgeKind: edge,
					Kind: model.Inferred, Reader: "code-literals", Source: relSource(f), Line: line, Commit: f.Root.Commit,
					Confidence: conf, Detail: fmt.Sprintf("literal %q", trimLit(lit))})
			}
		}
	}
	sort.SliceStable(b.Evidence, func(i, j int) bool { return b.Evidence[i].Source < b.Evidence[j].Source })
	b.Notes = append(b.Notes, fmt.Sprintf("code-literals: %d source files, %d service addresses found in string literals", files, hits))
	if len(calls) > 0 {
		refs := linkCalls(ctx, sc, calls)
		b.CodeRefs = append(b.CodeRefs, refs...)
		b.Notes = append(b.Notes, fmt.Sprintf("code-literals: %d calls through address variables, %d code links", len(calls), len(refs)))
	}
	return b, nil
}

// isProxyConf reports nginx/openresty style config: *.conf, *.conf.template,
// nginx*.
func isProxyConf(rel string) bool {
	l := strings.ToLower(rel)
	base := l[strings.LastIndexByte(l, '/')+1:]
	return strings.HasSuffix(base, ".conf") || strings.HasSuffix(base, ".conf.template") || strings.HasPrefix(base, "nginx") || strings.HasPrefix(base, "caddyfile")
}

var proxyPass = regexp.MustCompile(`^\s*(proxy_pass|grpc_pass|fastcgi_pass|uwsgi_pass)\s+(?:[a-z]+://)?([A-Za-z0-9._-]+)(?::(\d+))?`)
var nginxSet = regexp.MustCompile(`^\s*set\s+\$\w*(?:upstream|backend|target|host|server|proxy)\w*\s+"?(?:[a-z]+://)?([A-Za-z][A-Za-z0-9._-]*)(?::(\d+))?"?;`)
var caddyProxy = regexp.MustCompile(`^\s*reverse_proxy\s+(?:[/*]\S*\s+)?(?:[a-z]+://)?([A-Za-z][A-Za-z0-9._-]*)(?::(\d+))?`)
var upstreamServer = regexp.MustCompile(`^\s*server\s+([A-Za-z][A-Za-z0-9._-]*):(\d+)`)

// proxyTargets reads proxy_pass and upstream server lines. A gateway's
// routing table is deployment config, so it counts as declared.
func proxyTargets(data []byte, owner string, names map[string]string, f scope.File) []model.Evidence {
	var out []model.Evidence
	seen := map[string]bool{}
	for i, line := range strings.Split(string(data), "\n") {
		host, edge := "", model.EdgeHTTP
		if m := proxyPass.FindStringSubmatch(line); m != nil {
			host = m[2]
			if m[1] == "grpc_pass" {
				edge = model.EdgeGRPC
			}
		} else if m := upstreamServer.FindStringSubmatch(line); m != nil {
			host = m[1]
		} else if m := caddyProxy.FindStringSubmatch(line); m != nil {
			host = m[1]
		} else if m := nginxSet.FindStringSubmatch(line); m != nil {
			host = m[1] // set $api_upstream api:5001; proxy_pass http://$api_upstream;
		}
		if host == "" {
			continue
		}
		svc := hostService(names, host)
		if svc == "" || svc == owner || seen[svc] {
			continue
		}
		seen[svc] = true
		out = append(out, model.Evidence{From: owner, To: svc, ToKind: model.KindService, EdgeKind: edge, Kind: model.Declared,
			Reader: "proxy-config", Source: relSource(f), Line: i + 1, Commit: f.Root.Commit, Confidence: confCompose,
			Detail: strings.TrimSpace(line)})
	}
	return out
}

func trimLit(s string) string {
	if len(s) > 80 {
		return s[:80] + "…"
	}
	return s
}

// hostService finds the service a host names. A dotted host only falls back
// to its first label when it is an in-cluster name (orders.shop.svc.cluster.local,
// orders.shop): https://static.example.com and https://sentry.io are public
// sites, not the services called static and sentry.
func hostService(names map[string]string, host string) string {
	if strings.Contains(host, ".") && strings.Contains(host, "_") {
		return "" // python.init_env is an identifier, not a host
	}
	if i := strings.LastIndexByte(host, '.'); i > 0 && publicTLD[strings.ToLower(host[i+1:])] {
		return "" // plane.so is the vendor's site, not the service "plane"
	}
	for _, c := range resolve.HostCandidates(host) {
		if svc := names[resolve.Normalize(c)]; svc != "" {
			return svc
		}
	}
	return ""
}

var publicTLD = map[string]bool{"com": true, "org": true, "net": true, "io": true, "dev": true, "so": true, "app": true, "ai": true, "co": true,
	"cloud": true, "sh": true, "tech": true, "xyz": true, "me": true, "us": true, "uk": true, "de": true, "fr": true, "eu": true, "info": true,
	"in": true, "jp": true, "cn": true, "ru": true, "br": true, "au": true, "ca": true, "ch": true, "nl": true, "gg": true, "tv": true, "edu": true, "gov": true}

// addressContext is what a line must also hold for a bare service name on
// it to be an address: a word that says host, url, endpoint and the like,
// or a call that connects. A name in a table of labels is not one.
var addressContext = regexp.MustCompile(`(?i)(host|url|uri|addr|endpoint|upstream|server|service|target|dial|connect|client|grpc|http|fetch|request|proxy|broker|dns)`)
