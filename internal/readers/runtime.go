package readers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// --- Observed (runtime) evidence ------------------------------------------------

// TraceSource is the interface for live runtime backends (Tempo, Jaeger,
// Prometheus holding OpenTelemetry service-graph metrics, a mesh's telemetry).
// Only file input is implemented today; see Observed.
type TraceSource interface {
	// Edges returns client->server calls seen between from and to (RFC 3339).
	Edges(ctx context.Context, from, to string) ([]ObservedEdge, error)
}

// ObservedEdge is one client->server pair seen at runtime.
type ObservedEdge struct {
	Client      string `json:"client"`
	Server      string `json:"server"`
	Protocol    string `json:"protocol,omitempty"`
	Calls       int64  `json:"calls,omitempty"`
	WindowStart string `json:"window_start,omitempty"`
	WindowEnd   string `json:"window_end,omitempty"`
	Source      string `json:"source,omitempty"`
}

// ErrNotImplemented marks stubbed live sources.
var ErrNotImplemented = errors.New("not implemented yet: export to a file and pass --observed")

// PrometheusServiceGraph is a stub for querying traces_service_graph_request_total live.
type PrometheusServiceGraph struct{ URL string }

func (PrometheusServiceGraph) Edges(context.Context, string, string) ([]ObservedEdge, error) {
	return nil, ErrNotImplemented
}

// Observed reads runtime edges from files: JSON Lines of ObservedEdge, or
// Prometheus text exposition of the OpenTelemetry Collector service graph
// connector metric traces_service_graph_request_total{client,server}.
type Observed struct{ Files []string }

func (Observed) Name() string { return "observed" }

var promLine = regexp.MustCompile(`^traces_service_graph_request_total\{([^}]*)\}\s+([0-9.eE+]+)`)
var promLabel = regexp.MustCompile(`(\w+)="((?:[^"\\]|\\.)*)"`)

func (o Observed) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	for _, p := range o.Files {
		data, err := scope.ReadExternal(p, 256<<20)
		if err != nil {
			b.Warnings = append(b.Warnings, "observed: "+err.Error())
			continue
		}
		edges, err := parseObserved(data)
		if err != nil {
			b.Warnings = append(b.Warnings, fmt.Sprintf("observed %s: %v", p, err))
		}
		clients := map[string]bool{}
		for _, e := range edges {
			if e.Client == "" || e.Server == "" || (e.Calls == 0 && e.Source == "prometheus") {
				continue
			}
			clients[e.Client] = true
			edge := model.EdgeNetwork
			switch strings.ToLower(e.Protocol) {
			case "http", "https":
				edge = model.EdgeHTTP
			case "grpc":
				edge = model.EdgeGRPC
			case "database", "db", "sql":
				edge = model.EdgeDatabase
			case "messaging", "kafka":
				edge = model.EdgeBroker
			}
			src := e.Source
			if src == "" {
				src = p
			}
			b.Evidence = append(b.Evidence, model.Evidence{From: e.Client, To: e.Server, ToKind: model.KindService, EdgeKind: edge,
				Kind: model.Observed, Reader: "observed", Source: src, WindowFrom: e.WindowStart, WindowTo: e.WindowEnd,
				Confidence: confObserved, Detail: fmt.Sprintf("%d calls", e.Calls)})
		}
		for c := range clients {
			b.ObservedClients = append(b.ObservedClients, c)
		}
	}
	return b, nil
}

func parseObserved(data []byte) ([]ObservedEdge, error) {
	var out []ObservedEdge
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	var bad int
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if strings.HasPrefix(l, "{") {
			var e ObservedEdge
			if err := json.Unmarshal([]byte(l), &e); err != nil {
				bad++
				continue
			}
			out = append(out, e)
			continue
		}
		if m := promLine.FindStringSubmatch(l); m != nil {
			e := ObservedEdge{Source: "prometheus"}
			for _, lm := range promLabel.FindAllStringSubmatch(m[1], -1) {
				switch lm[1] {
				case "client":
					e.Client = lm[2]
				case "server":
					e.Server = lm[2]
				case "connection_type":
					if lm[2] == "database" || lm[2] == "messaging_system" {
						e.Protocol = strings.TrimSuffix(lm[2], "_system")
					}
				}
			}
			f, _ := strconv.ParseFloat(m[2], 64)
			e.Calls = int64(f)
			out = append(out, e)
		}
	}
	if bad > 0 {
		return out, fmt.Errorf("%d lines were not valid JSON", bad)
	}
	return out, sc.Err()
}

// --- Mentioned (tickets, wiki) evidence ------------------------------------------

// TicketSource is the interface for live Jira, Confluence or GitHub issue
// search. Stubbed: export mentions to a file and pass --mentions.
type TicketSource interface {
	Mentions(ctx context.Context, services []string) ([]Mention, error)
}

// Jira is a stub; the commander reaches Jira through mcp-atlassian.
type Jira struct{ BaseURL string }

func (Jira) Mentions(context.Context, []string) ([]Mention, error) { return nil, ErrNotImplemented }

// Mention links two services in a ticket, page or PR. Text is kept short and
// is treated as data only.
type Mention struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Source string `json:"source"` // e.g. PAY-12 or a page title
	Text   string `json:"text,omitempty"`
}

// Mentions reads JSON Lines of Mention.
type Mentions struct{ Files []string }

func (Mentions) Name() string { return "mentions" }

func (m Mentions) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	for _, p := range m.Files {
		data, err := scope.ReadExternal(p, 64<<20)
		if err != nil {
			b.Warnings = append(b.Warnings, "mentions: "+err.Error())
			continue
		}
		s := bufio.NewScanner(bytes.NewReader(data))
		s.Buffer(make([]byte, 1024*1024), 1024*1024)
		for s.Scan() {
			l := strings.TrimSpace(s.Text())
			if l == "" || strings.HasPrefix(l, "#") {
				continue
			}
			var mm Mention
			if json.Unmarshal([]byte(l), &mm) != nil || mm.From == "" || mm.To == "" {
				continue
			}
			text := mm.Text
			if len(text) > 200 {
				text = text[:200]
			}
			b.Evidence = append(b.Evidence, model.Evidence{From: mm.From, To: mm.To, ToKind: model.KindService, EdgeKind: model.EdgeMention,
				Kind: model.Mentioned, Reader: "mentions", Source: mm.Source, Confidence: confMentioned, Detail: text})
		}
	}
	return b, nil
}
