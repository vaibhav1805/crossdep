package readers

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// Aspire reads a .NET Aspire AppHost (the C# file that calls
// DistributedApplication.CreateBuilder). The AppHost is where an Aspire
// solution declares its services, their backing resources and who talks to
// whom, so it is read like a compose file:
//
//	var redis = builder.AddRedis("redis");
//	var basketApi = builder.AddProject("basket-api", "../Basket.API")
//	    .WithReference(redis)
//	    .WithEnvironment("Identity__Url", identityEndpoint);
//
// AddProject ties the resource name to its project folder. WithReference and
// endpoints passed to WithEnvironment are calls; WaitFor is start order and
// WithParentRelationship is only for the dashboard, so neither is an edge.
// Callback URLs given to an identity server (keys with callback, redirect or
// ending in "Client") point back at the caller and are not calls either.
// Resources passed to other methods on a resource (a YARP gateway's
// ConfigureRoutes(catalogApi, orderingApi)) are calls from that resource.
type Aspire struct{}

func (Aspire) Name() string { return "aspire" }

const confAspire = 0.8

var (
	aspireAssign   = regexp.MustCompile(`^(?:var|IResourceBuilder<[^>]*>)\s+([A-Za-z_]\w*)\s*=\s*`)
	aspireAdd      = regexp.MustCompile(`^([A-Za-z_]\w*)\s*\.\s*(Add\w+)\s*(?:<\s*([\w.]+)\s*>)?\s*\(\s*"([^"]+)"(?:\s*,\s*"([^"]+)")?`)
	aspireReceiver = regexp.MustCompile(`^([A-Za-z_]\w*)\s*\.`)
	aspireEndpoint = regexp.MustCompile(`^([A-Za-z_]\w*)\s*\.\s*Get\w*Endpoint\s*\(`)
	aspireCall     = regexp.MustCompile(`\.\s*([A-Za-z_]\w*)\s*(?:<[^>()]*>)?\s*\(`)
	aspireIdent    = regexp.MustCompile(`\b([A-Za-z_]\w*)\b`)
	aspireComment  = regexp.MustCompile(`(^|[\s;{}()])//.*$`)
	aspireKey      = regexp.MustCompile(`^\s*"([^"]*)"`)
	aspireCallback = regexp.MustCompile(`(?i)(call[-_.]?back|redirect|return[-_.]?ur[il]|post[-_.]?logout)`)
)

// Calls that take resources but are not dependencies.
var aspireNotCalls = map[string]bool{
	"WaitFor": true, "WaitForCompletion": true, "WaitForStart": true,
	"WithParentRelationship": true, "WithChildRelationship": true, "WithRelationship": true,
	"WithReferenceRelationship": true, "PublishAsConnectionString": true,
}

// aspireNotResource reports builder calls that name no running resource:
// deployment targets (AddAzureContainerAppEnvironment), parameters and
// connection strings (values, often secret, not services).
func aspireNotResource(method string) bool {
	m := strings.ToLower(method)
	return strings.HasSuffix(m, "environment") || strings.HasPrefix(m, "addparameter") ||
		m == "addconnectionstring"
}

func aspireKind(method string) string {
	m := strings.ToLower(strings.TrimPrefix(method, "Add"))
	m = strings.TrimPrefix(m, "azure")
	switch {
	case strings.HasPrefix(m, "redis"), strings.HasPrefix(m, "garnet"), strings.HasPrefix(m, "valkey"), strings.HasPrefix(m, "memcached"):
		return model.KindCache
	case strings.HasPrefix(m, "rabbitmq"), strings.HasPrefix(m, "kafka"), strings.HasPrefix(m, "nats"),
		strings.HasPrefix(m, "servicebus"), strings.HasPrefix(m, "eventhubs"), strings.HasPrefix(m, "storagequeue"):
		return model.KindBroker
	case strings.HasPrefix(m, "postgres"), strings.HasPrefix(m, "sqlserver"), strings.HasPrefix(m, "mysql"),
		strings.HasPrefix(m, "mongodb"), strings.HasPrefix(m, "oracle"), strings.HasPrefix(m, "cosmosdb"),
		strings.HasPrefix(m, "milvus"), strings.HasPrefix(m, "qdrant"), strings.HasPrefix(m, "elasticsearch"):
		return model.KindDatabase
	}
	return model.KindService
}

func edgeFor(kind string) string {
	switch kind {
	case model.KindCache:
		return model.EdgeCache
	case model.KindBroker:
		return model.EdgeBroker
	case model.KindDatabase:
		return model.EdgeDatabase
	}
	return model.EdgeHTTP
}

type aspireRes struct {
	name string // node name: the project folder service or the resource name
	kind string
}

func (Aspire) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		if !strings.EqualFold(filepath.Ext(f.Rel), ".cs") || isTestPath(f.Rel) {
			continue
		}
		data, err := sc.Read(f)
		if err != nil || len(data) > maxLiteralFile || !strings.Contains(string(data), "DistributedApplication.CreateBuilder") {
			continue
		}
		readAppHost(sc, f, string(data), b)
	}
	return b, nil
}

type stmt struct {
	text string
	line int // line of the statement's first character
	// lineAt maps an offset in text to a file line
	starts []int
}

func (s stmt) lineAt(off int) int {
	n := 0
	for _, st := range s.starts {
		if st > off {
			break
		}
		n++
	}
	return s.line + n - 1
}

// statements splits C# source into ;-terminated statements with comments
// removed, keeping line numbers.
func statements(src string) []stmt {
	var out []stmt
	cur := stmt{line: 1}
	var sb strings.Builder
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		l = aspireComment.ReplaceAllString(l, "$1")
		for len(l) > 0 {
			if sb.Len() == 0 {
				t := strings.TrimLeft(l, " \t\r\uFEFF")
				if t == "" {
					break
				}
				cur = stmt{line: i + 1}
				l = t
			}
			cur.starts = append(cur.starts, sb.Len())
			j := strings.IndexByte(l, ';')
			if j < 0 {
				sb.WriteString(l)
				sb.WriteByte(' ')
				break
			}
			sb.WriteString(l[:j])
			cur.text = strings.TrimSpace(sb.String())
			out = append(out, cur)
			sb.Reset()
			l = l[j+1:]
		}
	}
	return out
}

// args returns the argument text of the call whose "(" is at open.
func args(s string, open int) (string, int) {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[open+1 : i], i
			}
		case '"':
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' {
					i++
				}
			}
		}
	}
	return s[open+1:], len(s)
}

func readAppHost(sc *scope.Scope, f scope.File, src string, b *model.Batch) {
	origin := "aspire:" + relSource(f)
	vars := map[string]*aspireRes{} // variable -> resource
	type key struct{ from, to string }
	seen := map[key]bool{}
	resources := 0
	project := func(method, typeArg, name, dir string) string {
		var s *scope.Service
		if dir != "" && !strings.Contains(dir, "://") {
			d := filepath.Clean(filepath.Join(filepath.Dir(f.Abs), filepath.FromSlash(strings.ReplaceAll(dir, `\`, "/"))))
			if strings.HasSuffix(strings.ToLower(d), "proj") {
				d = filepath.Dir(d)
			}
			s = sc.ServiceByDir(d)
		}
		if s == nil && typeArg != "" {
			// AddProject<Projects.Identity_API>("identity-api"): the
			// generated type names the project, dots turned to _.
			t := typeArg[strings.LastIndexByte(typeArg, '.')+1:]
			want := resolve.Normalize(strings.ReplaceAll(t, "_", "."))
			for _, c := range sc.Services {
				if c.Root == f.Root && resolve.Normalize(c.Name) == want {
					if s != nil {
						s = nil
						break
					}
					s = c
				}
			}
		}
		if s == nil {
			return name
		}
		if resolve.Normalize(s.Name) != resolve.Normalize(name) {
			b.Services = append(b.Services, model.ServiceFact{Name: s.Name, Kind: model.KindService, Origin: origin,
				Aliases: []model.Alias{{Alias: name, Service: s.Name, Origin: origin, Strength: model.StrengthStrong}}})
		}
		return s.Name // the folder's own name, so every reader agrees
	}
	for _, st := range statements(src) {
		text := st.text
		assigned := ""
		if m := aspireAssign.FindStringSubmatch(text); m != nil {
			assigned = m[1]
			text = text[len(m[0]):]
		}
		var subject *aspireRes
		rest := text
		if m := aspireAdd.FindStringSubmatchIndex(text); m != nil {
			recv, method := text[m[2]:m[3]], text[m[4]:m[5]]
			typeArg, name, dir := "", text[m[8]:m[9]], ""
			if m[6] >= 0 {
				typeArg = text[m[6]:m[7]]
			}
			if m[10] >= 0 {
				dir = text[m[10]:m[11]]
			}
			_, endArgs := args(text, strings.IndexByte(text[m[4]:], '(')+m[4])
			rest = text[endArgs+1:]
			if parent := vars[recv]; parent != nil {
				// postgres.AddDatabase("catalogdb"): a database on that server.
				subject = parent
			} else if aspireNotResource(method) {
				continue
			} else if recv == "builder" || strings.HasSuffix(recv, "Builder") || strings.HasSuffix(recv, "builder") {
				kind := aspireKind(method)
				node := name
				if kind == model.KindService {
					node = project(method, typeArg, name, dir)
				}
				subject = &aspireRes{name: node, kind: kind}
				resources++
				fact := model.ServiceFact{Name: node, Kind: kind, Origin: origin}
				if node != name {
					fact.Aliases = []model.Alias{{Alias: name, Service: node, Origin: origin, Strength: model.StrengthStrong}}
				}
				b.Services = append(b.Services, fact)
			}
		} else if m := aspireEndpoint.FindStringSubmatch(text); m != nil && vars[m[1]] != nil {
			// var identityEndpoint = identityApi.GetEndpoint("http")
			if assigned != "" {
				vars[assigned] = vars[m[1]]
			}
			continue
		} else if m := aspireReceiver.FindStringSubmatch(text); m != nil && vars[m[1]] != nil {
			subject = vars[m[1]]
			rest = text[len(m[0])-1:]
		}
		if subject == nil {
			continue
		}
		if assigned != "" {
			vars[assigned] = subject
		}
		if subject.kind != model.KindService {
			continue
		}
		restOff := len(st.text) - len(rest)
		for _, cm := range aspireCall.FindAllStringSubmatchIndex(rest, -1) {
			method := rest[cm[2]:cm[3]]
			a, _ := args(rest, cm[1]-1)
			if aspireNotCalls[method] || strings.HasPrefix(method, "Get") {
				continue
			}
			detail := method + "(%s)"
			if method == "WithEnvironment" {
				k := aspireKey.FindStringSubmatch(a)
				if k == nil {
					continue
				}
				lk := strings.ToLower(k[1])
				if aspireCallback.MatchString(k[1]) || strings.HasSuffix(lk, "client") {
					continue
				}
				a = a[len(k[0]):]
				detail = fmt.Sprintf("WithEnvironment(%q, %%s)", k[1])
			}
			for _, id := range aspireIdent.FindAllString(a, -1) {
				to := vars[id]
				if to == nil || to.name == subject.name {
					continue
				}
				k := key{subject.name, to.name}
				if seen[k] {
					continue
				}
				seen[k] = true
				b.Evidence = append(b.Evidence, model.Evidence{From: subject.name, To: to.name, ToKind: to.kind,
					EdgeKind: edgeFor(to.kind), Kind: model.Declared, Reader: "aspire", Source: relSource(f),
					Line: st.lineAt(restOff + cm[0]), Commit: f.Root.Commit, Confidence: confAspire,
					Detail: "Aspire AppHost " + fmt.Sprintf(detail, id)})
			}
		}
	}
	sort.SliceStable(b.Evidence, func(i, j int) bool { return b.Evidence[i].Line < b.Evidence[j].Line })
	b.Notes = append(b.Notes, fmt.Sprintf("aspire: %s declares %d resources", relSource(f), resources))
}
