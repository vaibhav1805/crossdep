package describe

import (
	"bytes"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// shown is one file as the model saw it: lines are already redacted and are
// what quotes are checked against.
type shown struct {
	rel       string
	lines     []string
	truncated bool
}

// bundle is everything sent to the model for one service.
type bundle struct {
	files   map[string]*shown
	order   []string
	listing []string // every owned file, read or not
	text    string   // the rendered files
	langs   map[string]int
}

const (
	rankReadme = iota
	rankDoc
	rankContract
	rankManifest
	rankConfig
	rankCode
	rankTest
	rankSkip
)

var (
	docExt      = map[string]bool{".md": true, ".markdown": true, ".adoc": true, ".rst": true, ".txt": true}
	configExt   = map[string]bool{".yaml": true, ".yml": true, ".json": true, ".toml": true, ".properties": true, ".ini": true, ".conf": true, ".cfg": true, ".hcl": true, ".tf": true}
	manifestSet = map[string]bool{"dockerfile": true, "go.mod": true, "package.json": true, "pyproject.toml": true, "requirements.txt": true, "pom.xml": true,
		"build.gradle": true, "build.gradle.kts": true, "cargo.toml": true, "gemfile": true, "composer.json": true, "setup.py": true, "makefile": true,
		"chart.yaml": true, "values.yaml": true, "skaffold.yaml": true, "procfile": true, "serverless.yml": true, "serverless.yaml": true, "app.yaml": true}
	codeLang = map[string]string{".go": "go", ".py": "python", ".js": "javascript", ".mjs": "javascript", ".cjs": "javascript", ".ts": "typescript", ".tsx": "typescript",
		".jsx": "javascript", ".java": "java", ".kt": "kotlin", ".scala": "scala", ".rb": "ruby", ".php": "php", ".cs": "csharp", ".rs": "rust", ".swift": "swift",
		".cpp": "cpp", ".cc": "cpp", ".c": "c", ".h": "c", ".hpp": "cpp", ".ex": "elixir", ".exs": "elixir", ".erl": "erlang", ".clj": "clojure", ".dart": "dart",
		".sh": "shell", ".sql": "sql", ".graphql": "graphql", ".gql": "graphql", ".lua": "lua"}
	skipNames = map[string]bool{"package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "go.sum": true, "poetry.lock": true, "cargo.lock": true,
		"gemfile.lock": true, "composer.lock": true, "pipfile.lock": true, "graph.json": true, "graph.db": true}
	skipExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true, ".ico": true, ".webp": true, ".pdf": true, ".zip": true,
		".gz": true, ".tar": true, ".jar": true, ".war": true, ".class": true, ".so": true, ".dll": true, ".exe": true, ".bin": true, ".woff": true, ".woff2": true,
		".ttf": true, ".eot": true, ".mp4": true, ".mp3": true, ".wasm": true, ".pyc": true, ".lock": true, ".map": true, ".db": true, ".sqlite": true}
	contractName = regexp.MustCompile(`(?i)(openapi|swagger|asyncapi)`)
	testName     = regexp.MustCompile(`(?i)(_test\.|\.test\.|\.spec\.|(^|/)tests?/|(^|/)__tests__/|(^|/)test_[^/]*$|(^|/)testdata/|(^|/)fixtures?/|(^|/)mocks?/)`)
	hint         = regexp.MustCompile(`(?i)(https?://|grpc|\bclient\b|newclient|dial|connect|publish|subscribe|consume|producer|\btopic|queue|kafka|rabbit|amqp|nats|pubsub|sqs|sns|redis|memcache|postgres|mysql|mongo|dynamo|database|\bsql\b|getenv|environ|process\.env|\burl\b|endpoint|router|handler|\broute|listen|@app\.|@(get|post|put|delete)mapping|fetch\(|axios|requests\.|httpx)`)
)

func rankOf(rel string) int {
	base := strings.ToLower(path.Base(rel))
	ext := strings.ToLower(path.Ext(base))
	switch {
	case skipNames[base] || skipExt[ext] || strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".pb.go") || strings.Contains(base, "_pb2"):
		return rankSkip
	case strings.HasPrefix(base, "readme"):
		return rankReadme
	case docExt[ext] && base != "requirements.txt":
		if strings.HasPrefix(base, "changelog") || strings.HasPrefix(base, "license") || strings.HasPrefix(base, "notice") {
			return rankSkip
		}
		return rankDoc
	case ext == ".proto" || contractName.MatchString(base):
		return rankContract
	case manifestSet[base] || strings.HasPrefix(base, "dockerfile") || strings.HasPrefix(base, "docker-compose") || strings.HasPrefix(base, "compose."):
		return rankManifest
	case testName.MatchString(rel):
		if codeLang[ext] != "" {
			return rankTest
		}
		return rankSkip
	case configExt[ext] || strings.HasPrefix(base, ".env."):
		return rankConfig
	case codeLang[ext] != "":
		return rankCode
	}
	return rankSkip
}

// Secret handling. Secret files never reach here (the scope refuses them).
// Inside other files, values of secret-looking keys and well-known token
// shapes are replaced before the model sees the text.
var (
	assign      = regexp.MustCompile(`^(\s*[-"']?\s*(?:export\s+)?)([A-Za-z_][A-Za-z0-9_.\-]*)(["']?\s*(?::=|=|:)\s*)(.+)$`)
	tokenShapes = regexp.MustCompile(`(AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}|xox[abprs]-[A-Za-z0-9-]{10,}|sk-[A-Za-z0-9_-]{20,}|AIza[0-9A-Za-z_-]{35}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}|-----BEGIN [A-Z ]*PRIVATE KEY-----)`)
	inlineCreds = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s:@]+):([^/\s@]+)@`)
	placeholder = regexp.MustCompile(`^["']?(\$\{?[A-Za-z0-9_]+\}?|<[^>]*>|\{\{.*\}\}|changeme|xxx+|\*+|""|'')?["']?,?$`)
)

// redact returns the line with secret values replaced by <redacted>.
func redact(line string) string {
	line = tokenShapes.ReplaceAllString(line, "<redacted>")
	line = inlineCreds.ReplaceAllString(line, "$1<redacted>@")
	if m := assign.FindStringSubmatch(line); m != nil && resolve.IsSecretKey(m[2]) {
		v := strings.TrimSpace(m[4])
		if !placeholder.MatchString(v) && !strings.HasPrefix(v, "<redacted>") {
			return m[1] + m[2] + m[3] + "<redacted>"
		}
	}
	return line
}

func isBinary(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	return bytes.IndexByte(b[:n], 0) >= 0
}

type candidate struct {
	f     scope.File
	rank  int
	score float64
	data  []byte
}

// gather picks and renders the files for one service within the byte budget.
// graphWeight boosts code files that hold many code-graph nodes.
func gather(sc *scope.Scope, svc *scope.Service, budget int, graphWeight map[string]int) *bundle {
	bd := &bundle{files: map[string]*shown{}, langs: map[string]int{}}
	var cands []candidate
	for _, f := range sc.Files {
		if sc.Owner(f.Abs) != svc {
			continue
		}
		bd.listing = append(bd.listing, f.Rel)
		r := rankOf(f.Rel)
		if l := codeLang[strings.ToLower(filepath.Ext(f.Rel))]; l != "" && r == rankCode {
			bd.langs[l]++
		}
		if r == rankSkip {
			continue
		}
		cands = append(cands, candidate{f: f, rank: r})
	}
	sort.Strings(bd.listing)
	for i := range cands {
		c := &cands[i]
		if c.rank != rankCode && c.rank != rankTest {
			continue
		}
		data, err := sc.Read(c.f)
		if err != nil || isBinary(data) {
			c.rank = rankSkip
			continue
		}
		c.data = data
		hits := len(hint.FindAllIndex(data, 400))
		c.score = float64(hits)/math.Sqrt(float64(len(data))/1000+1) + 0.5*float64(graphWeight[c.f.Rel])
		if strings.Contains(strings.ToLower(c.f.Rel), "main.") || strings.Contains(strings.ToLower(c.f.Rel), "server.") || strings.Contains(strings.ToLower(c.f.Rel), "app.") {
			c.score += 3
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].rank != cands[j].rank {
			return cands[i].rank < cands[j].rank
		}
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		// shallower files first, then by name
		di, dj := strings.Count(cands[i].f.Rel, "/"), strings.Count(cands[j].f.Rel, "/")
		if di != dj {
			return di < dj
		}
		return cands[i].f.Rel < cands[j].f.Rel
	})
	var sb strings.Builder
	used := 0
	for _, c := range cands {
		if c.rank == rankSkip || used >= budget {
			continue
		}
		data := c.data
		if data == nil {
			var err error
			if data, err = sc.Read(c.f); err != nil || isBinary(data) {
				continue
			}
		}
		lines := scope.Lines(data)
		maxLines, maxBytes := 600, 40000
		if c.rank == rankReadme || c.rank == rankDoc {
			maxLines = 800
		}
		if left := budget - used; left < maxBytes {
			maxBytes = left
		}
		var body strings.Builder
		kept := []string{}
		for i, l := range lines {
			if i >= maxLines {
				break
			}
			if len(l) > 400 {
				l = l[:400] + " …"
			}
			l = redact(l)
			row := fmt.Sprintf("%5d| %s\n", i+1, l)
			if body.Len()+len(row) > maxBytes {
				break
			}
			body.WriteString(row)
			kept = append(kept, l)
		}
		if len(kept) == 0 {
			continue
		}
		s := &shown{rel: c.f.Rel, lines: kept, truncated: len(kept) < len(lines)}
		bd.files[c.f.Rel] = s
		bd.order = append(bd.order, c.f.Rel)
		head := fmt.Sprintf("=== FILE %s (lines 1-%d of %d) ===\n", c.f.Rel, len(kept), len(lines))
		sb.WriteString(head)
		sb.WriteString(body.String())
		sb.WriteString("\n")
		used += len(head) + body.Len()
	}
	bd.text = sb.String()
	return bd
}

// language is the most common code language among the service's files.
func (bd *bundle) language() string {
	best, n := "", 0
	for l, c := range bd.langs {
		if c > n || c == n && l < best {
			best, n = l, c
		}
	}
	return best
}
