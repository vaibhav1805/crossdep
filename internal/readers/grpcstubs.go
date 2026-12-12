package readers

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// GRPCStubs links the two tiers through gRPC. It reads the service and rpc
// names from .proto files, then looks in each service's source for the names
// that protoc generates: a client stub (NewCartServiceClient, CartServiceStub,
// CartServiceGrpc.newBlockingStub, new CartService.CartServiceClient) or a
// server base (RegisterCartServiceServer, CartServiceServicer,
// CartServiceImplBase, CartService.CartServiceBase, CartService.service).
//
// A service holding the client stub depends on the service holding the
// server base. Inside those files it pairs each rpc call (.GetCart( or
// .getCart() with the method that handles it, so the edge carries code on
// both ends: the caller line and the handler line. It matches generated
// names in source text and does not parse code.
type GRPCStubs struct{}

func (GRPCStubs) Name() string { return "grpc-stubs" }

const confGRPCStub = 0.7

var protoRPC = regexp.MustCompile(`^\s*rpc\s+(\w+)\s*\(`)

type protoService struct {
	name string
	rpcs []string
}

// stubHit is one file that holds a client or server stub for a proto service.
type stubHit struct {
	file  scope.File
	owner string
	line  int
	lines []string
}

func (GRPCStubs) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	protos := readProtoServices(sc)
	if len(protos) == 0 {
		return b, nil
	}
	names := make([]string, 0, len(protos))
	for n := range protos {
		names = append(names, regexp.QuoteMeta(n))
	}
	sort.Strings(names)
	alt := "(" + strings.Join(names, "|") + ")"
	client := []*regexp.Regexp{
		regexp.MustCompile(`New` + alt + `Client\(`),             // Go
		regexp.MustCompile(`\b` + alt + `Grpc\.new\w*Stub\(`),    // Java, Kotlin
		regexp.MustCompile(`\b` + alt + `Stub\(`),                // Python
		regexp.MustCompile(`\b` + alt + `\.` + alt + `Client\(`), // C#
		regexp.MustCompile(`new\s+(?:\w+\.)+` + alt + `\(`),      // Node grpc-js
		regexp.MustCompile(`\bnew\s+` + alt + `Client\(`),        // C#, TS
	}
	server := []*regexp.Regexp{
		regexp.MustCompile(`Register` + alt + `Server\(`),      // Go
		regexp.MustCompile(`\b` + alt + `Servicer\b`),          // Python
		regexp.MustCompile(`\b` + alt + `ImplBase\b`),          // Java, Kotlin
		regexp.MustCompile(`\b` + alt + `\.` + alt + `Base\b`), // C#
		regexp.MustCompile(`\.` + alt + `\.service\b`),         // Node grpc-js
		regexp.MustCompile(`\b` + alt + `::Service\b`),         // C++
		regexp.MustCompile(`\b` + alt + `Server::new\(`),       // Rust tonic
	}
	clients := map[string][]stubHit{}
	servers := map[string][]stubHit{}
	// Stubs pair with servers of the same repo only, so a repo with no
	// .proto file has nothing to find: scanning getsentry/sentry for
	// another repo's service names took most of a multi-repo scan.
	hasProto := map[*scope.Root]bool{}
	for _, f := range sc.Files {
		if hasExt(f.Abs, ".proto") {
			hasProto[f.Root] = true
		}
	}
	anyName := regexp.MustCompile(alt)
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		if !hasProto[f.Root] || !hasExt(f.Abs, codeExts...) || isTestPath(f.Rel) || isGeneratedStub(f.Rel) {
			continue
		}
		owner := sc.Owner(f.Abs)
		if owner == nil {
			continue
		}
		data, err := sc.Read(f)
		if err != nil || len(data) > maxLiteralFile || generatedHeader(data) || !anyName.Match(data) {
			continue // most files name no proto service at all
		}
		lines := scope.Lines(data)
		cl, sv := map[string]int{}, map[string]int{}
		for i, l := range lines {
			if !anyName.MatchString(l) {
				continue
			}
			for _, re := range client {
				for _, m := range re.FindAllStringSubmatch(l, -1) {
					if n := firstGroup(m); n != "" && cl[n] == 0 {
						cl[n] = i + 1
					}
				}
			}
			for _, re := range server {
				for _, m := range re.FindAllStringSubmatch(l, -1) {
					if n := firstGroup(m); n != "" && sv[n] == 0 {
						sv[n] = i + 1
					}
				}
			}
		}
		for n, ln := range cl {
			clients[n] = append(clients[n], stubHit{f, owner.Name, ln, lines})
		}
		for n, ln := range sv {
			servers[n] = append(servers[n], stubHit{f, owner.Name, ln, lines})
		}
	}
	pairs, rpcLinks := 0, 0
	// A stub pairs with a server in the same repo only: two repos that both
	// carry demo.proto are usually two copies of one app, not one system.
	inRoot := func(hits []stubHit, root *scope.Root) []stubHit {
		var out []stubHit
		for _, h := range hits {
			if h.file.Root == root {
				out = append(out, h)
			}
		}
		return out
	}
	for _, svc := range protoNames(protos) {
		for _, root := range sc.Roots {
			pairs, rpcLinks = stubPairs(sc, b, protos, svc, root, inRoot(servers[svc], root), inRoot(clients[svc], root), pairs, rpcLinks)
		}
	}
	if pairs > 0 {
		b.Notes = append(b.Notes, fmt.Sprintf("grpc-stubs: %d client stubs across services, %d rpc calls matched to their handlers", pairs, rpcLinks))
	}
	return b, nil
}

// isGeneratedStub reports files protoc writes. They hold both the client and
// the server names for every service, so they say nothing about who calls whom.
func isGeneratedStub(rel string) bool {
	l := strings.ToLower(rel)
	for _, s := range []string{"_pb2.py", "_pb2_grpc.py", ".pb.go", "_grpc.pb.go", "_pb.js", "_grpc_pb.js", "_pb.ts", "_grpc_pb.ts",
		".pb.cc", ".pb.h", "grpc.java", "grpc.kt", "grpc.cs", ".g.cs"} {
		if strings.HasSuffix(l, s) {
			return true
		}
	}
	return strings.Contains("/"+l, "/genproto/") || strings.Contains("/"+l, "/generated/") || strings.Contains("/"+l, "/gen/")
}

func generatedHeader(data []byte) bool {
	head := data
	if len(head) > 600 {
		head = head[:600]
	}
	h := strings.ToLower(string(head))
	return strings.Contains(h, "generated by the protocol buffer compiler") || strings.Contains(h, "code generated by protoc") ||
		strings.Contains(h, "generated by protoc") || strings.Contains(h, "grpc_tools.protoc") || strings.Contains(h, "do not edit") && strings.Contains(h, "grpc")
}

func firstGroup(m []string) string {
	for _, g := range m[1:] {
		if g != "" {
			return g
		}
	}
	return ""
}

func protoNames(m map[string]protoService) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// readProtoServices returns proto services by name with their rpcs. A name
// declared with different rpc lists keeps the union.
func readProtoServices(sc *scope.Scope) map[string]protoService {
	out := map[string]protoService{}
	for _, f := range sc.Files {
		if !hasExt(f.Abs, ".proto") {
			continue
		}
		data, err := sc.Read(f)
		if err != nil {
			continue
		}
		pkg, cur := "", ""
		for _, l := range scope.Lines(data) {
			if m := protoPkg.FindStringSubmatch(l); m != nil {
				pkg = m[1]
			}
			if strings.HasPrefix(pkg, "grpc.") || strings.HasPrefix(pkg, "google.") {
				break
			}
			if m := protoSvc.FindStringSubmatch(l); m != nil {
				cur = m[1]
				if _, ok := out[cur]; !ok {
					out[cur] = protoService{name: cur}
				}
				continue
			}
			if m := protoRPC.FindStringSubmatch(l); m != nil && cur != "" {
				ps := out[cur]
				if !contains(ps.rpcs, m[1]) {
					ps.rpcs = append(ps.rpcs, m[1])
				}
				out[cur] = ps
			}
		}
	}
	return out
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToLower(r[0])
	return string(r)
}

// findHandler finds the line that defines the method handling rpc: Go
// "func (s *x) GetCart(", Python "def GetCart(", Java "public void getCart(",
// C# "override ... GetCart(", Node "function getCart(" or "getCart: ".
func findHandler(lines []string, rpc string) int {
	low := regexp.QuoteMeta(lowerFirst(rpc))
	up := regexp.QuoteMeta(rpc)
	res := []*regexp.Regexp{
		regexp.MustCompile(`^\s*func\s+\([^)]*\)\s+` + up + `\(`),
		regexp.MustCompile(`^\s*(?:async\s+)?def\s+` + up + `\(`),
		regexp.MustCompile(`^\s*(?:@Override\s+)?(?:public|protected)\s+[\w<>\[\], .]+\s+(?:` + low + `|` + up + `)\(`),
		regexp.MustCompile(`^\s*(?:async\s+)?function\s*\*?\s*(?:` + low + `|` + up + `)\s*\(`),
		regexp.MustCompile(`^\s*(?:grpc::|::grpc::)?Status\s+` + up + `\(`),
		regexp.MustCompile(`^\s*(?:pub\s+)?async\s+fn\s+` + regexp.QuoteMeta(snake(rpc)) + `\s*\(`),
		regexp.MustCompile(`^\s*(?:` + low + `|` + up + `)\s*[:(]`),
	}
	for _, re := range res {
		for i, l := range lines {
			if re.MatchString(l) {
				return i + 1
			}
		}
	}
	return 0
}

func snake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// findCall finds the first call of rpc on a stub: .GetCart( .getCart( .GetCartAsync(
func findCall(lines []string, rpc string) int {
	name := `(?:` + regexp.QuoteMeta(rpc) + `|` + regexp.QuoteMeta(lowerFirst(rpc)) + `)(?:Async)?\(`
	re := regexp.MustCompile(`\.` + name)
	// a chained call split over lines: "client.\n    GetCart(ctx, ...)"
	cont := regexp.MustCompile(`^\s*` + name)
	for i, l := range lines {
		if re.MatchString(l) || (i > 0 && cont.MatchString(l) && strings.HasSuffix(strings.TrimSpace(lines[i-1]), ".")) {
			return i + 1
		}
	}
	return 0
}

// stubPairs links the clients of one proto service in one repo to the one
// service there that serves it.
func stubPairs(sc *scope.Scope, b *model.Batch, protos map[string]protoService, svc string, root *scope.Root,
	servers, clients []stubHit, pairs, rpcLinks int) (int, int) {
	providers := map[string]bool{}
	for _, s := range servers {
		providers[s.owner] = true
	}
	if len(providers) != 1 {
		return pairs, rpcLinks // nobody, or several services, serve it: the provider is unclear
	}
	var provider string
	for p := range providers {
		provider = p
	}
	handlers := map[string][2]any{} // rpc -> {file, line}
	for _, s := range servers {
		for _, rpc := range protos[svc].rpcs {
			if _, ok := handlers[rpc]; ok {
				continue
			}
			if ln := findHandler(s.lines, rpc); ln > 0 {
				handlers[rpc] = [2]any{s.file, ln}
			}
		}
	}
	if len(handlers) < len(protos[svc].rpcs) {
		// handlers can sit beside the registration, in another file of the provider
		for _, f := range sc.Files {
			if !hasExt(f.Abs, codeExts...) || isTestPath(f.Rel) || isGeneratedStub(f.Rel) {
				continue
			}
			if o := sc.Owner(f.Abs); o == nil || o.Name != provider || f.Root != root {
				continue
			}
			data, err := sc.Read(f)
			if err != nil || len(data) > maxLiteralFile || generatedHeader(data) {
				continue
			}
			lines := scope.Lines(data)
			for _, rpc := range protos[svc].rpcs {
				if _, ok := handlers[rpc]; ok {
					continue
				}
				if ln := findHandler(lines, rpc); ln > 0 {
					handlers[rpc] = [2]any{f, ln}
				}
			}
		}
	}
	for _, c := range clients {
		if c.owner == provider {
			continue
		}
		pairs++
		b.Evidence = append(b.Evidence, model.Evidence{
			From: c.owner, To: provider, EdgeKind: model.EdgeGRPC, Kind: model.Inferred, Reader: "grpc-stubs",
			Source: relSource(c.file), Line: c.line, Commit: c.file.Root.Commit, Confidence: confGRPCStub,
			Detail: "client stub for gRPC service " + svc,
		})
		linked := false
		for _, rpc := range protos[svc].rpcs {
			h, ok := handlers[rpc]
			if !ok {
				continue
			}
			ln := findCall(c.lines, rpc)
			if ln == 0 {
				continue
			}
			hf := h[0].(scope.File)
			sym := svc + "." + rpc
			b.CodeRefs = append(b.CodeRefs,
				model.CodeRef{From: c.owner, To: provider, Role: model.RoleCaller, Repo: c.file.Root.Name, File: c.file.Rel, Line: ln, Symbol: sym, Reader: "grpc-stubs"},
				model.CodeRef{From: c.owner, To: provider, Role: model.RoleHandler, Repo: hf.Root.Name, File: hf.Rel, Line: h[1].(int), Symbol: sym, Reader: "grpc-stubs"},
			)
			rpcLinks++
			linked = true
		}
		if !linked {
			b.CodeRefs = append(b.CodeRefs, model.CodeRef{From: c.owner, To: provider, Role: model.RoleCaller,
				Repo: c.file.Root.Name, File: c.file.Rel, Line: c.line, Symbol: svc + " client", Reader: "grpc-stubs"})
		}
	}
	return pairs, rpcLinks
}
