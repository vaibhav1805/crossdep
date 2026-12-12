// Package model holds the facts readers emit and the store keeps.
//
// Readers never decide final identities. They report raw names (a host, a
// Kubernetes Service, a topic) and the store resolves them through the alias
// table once every reader has run, so reader order never matters.
package model

// EvidenceKind says how a dependency was learned. It decides base confidence.
type EvidenceKind string

const (
	Observed  EvidenceKind = "observed"  // seen at runtime: traces, mesh telemetry
	Declared  EvidenceKind = "declared"  // contracts, manifests, compose, config
	Inferred  EvidenceKind = "inferred"  // code facts from Graphify / code-review-graph
	Mentioned EvidenceKind = "mentioned" // tickets, wiki pages, PR text
)

// Readers of crossdeps.yaml entries. A claim only the model made scores as
// inferred and, with no other reader behind it, is flagged model-only.
const (
	ReaderModelClaim  = "crossdeps-model"
	ReaderManualEntry = "crossdeps-manual"
)

// AllEvidenceKinds lists kinds from strongest to weakest.
var AllEvidenceKinds = []EvidenceKind{Observed, Declared, Inferred, Mentioned}

// Edge kinds describe the wire, when known.
const (
	EdgeHTTP     = "http"
	EdgeGRPC     = "grpc"
	EdgePublish  = "publish"
	EdgeConsume  = "consume"
	EdgeTopic    = "topic" // uses a topic, direction unknown
	EdgeDatabase = "database"
	EdgeCache    = "cache"
	EdgeBroker   = "broker"
	EdgeCode     = "code"    // a code-level link (call, import) across services
	EdgeDepends  = "depends" // explicit "depends on" with no protocol (compose, annotation)
	// EdgeStartOrder is compose depends_on with nothing else saying the
	// service calls the target: it only orders startup. Edges with no other
	// kind are flagged start-order and left out of queries by default.
	EdgeStartOrder = "start-order"
	EdgeNetwork    = "network" // a host reference with no protocol
	EdgeMention    = "mention" // named together in a ticket or page
)

// Node kinds.
const (
	KindService  = "service"
	KindDatabase = "database"
	KindCache    = "cache"
	KindBroker   = "broker"
	KindTopic    = "topic"
	KindExternal = "external"
)

// Alias strengths, strongest first.
const (
	StrengthExact  = "exact"
	StrengthStrong = "strong"
	StrengthFuzzy  = "fuzzy"
)

// Alias binds another name to a service, for example a Kubernetes Service DNS
// name or a package name.
type Alias struct {
	Alias    string
	Service  string // raw name of the service it belongs to
	Origin   string // reader and source that taught us the alias
	Strength string
}

// ServiceFact reports that a service (or a database, topic...) exists.
// If Name already resolves to a known node, the fact only adds aliases.
type ServiceFact struct {
	Name    string
	Kind    string
	Path    string
	Repo    string
	Commit  string
	Origin  string
	Aliases []Alias
}

// Evidence is one piece of proof that From depends on To.
type Evidence struct {
	From       string // raw name of the depending side
	To         string // raw name of the side depended on
	ToKind     string // kind to give To if it resolves to nothing known
	EdgeKind   string
	Kind       EvidenceKind
	Reader     string
	Source     string // file path, ticket key or telemetry source
	Line       int
	Commit     string
	WindowFrom string // for observed evidence
	WindowTo   string
	Confidence float64
	Detail     string
}

// Batch is what one reader returns.
type Batch struct {
	Services []ServiceFact
	Aliases  []Alias
	Evidence []Evidence
	// ObservedClients lists services the runtime data covers as callers. It
	// lets the store flag static edges that were never seen as possibly dead.
	ObservedClients []string
	Warnings        []string
	// Notes are short facts about what a reader saw, shown after a scan.
	Notes []string
	// Tier 2: code nodes from a code graph, code-level links that cross a
	// service boundary, and code a structure doc cites for an edge.
	CodeNodes []CodeNode
	CodeLinks []CodeLink
	CodeRefs  []CodeRef
}

// CodeNode is a function, class or file from a code graph. ID is
// "<repo>:<graph id>" because graph ids are only unique inside a repo.
type CodeNode struct {
	ID      string
	Repo    string
	Label   string
	File    string // relative to the repo root
	Line    int
	Service string // raw name of the owning service
}

// CodeLink is one code-level link between two services, such as a call from
// a function in one service to a function in another.
type CodeLink struct {
	From, To       string // raw service names
	Caller, Callee string // code node ids
	Relation       string
	Source         string
	Line           int
	Reader         string
}

// CodeRef is code that a structure doc cites for an edge: the caller on the
// depending side or the handler on the side depended on. The store maps it
// to the nearest code node at or above the line.
type CodeRef struct {
	From, To string // raw names of the edge ends
	Role     string // caller or handler
	Repo     string
	File     string // relative to the repo root
	Line     int
	Symbol   string
	Reader   string
}

// Code link roles.
const (
	RoleCaller   = "caller"
	RoleHandler  = "handler"
	RoleCodeLink = "code-link"
)

// Merge appends other into b.
func (b *Batch) Merge(other *Batch) {
	if other == nil {
		return
	}
	b.Services = append(b.Services, other.Services...)
	b.Aliases = append(b.Aliases, other.Aliases...)
	b.Evidence = append(b.Evidence, other.Evidence...)
	b.ObservedClients = append(b.ObservedClients, other.ObservedClients...)
	b.Warnings = append(b.Warnings, other.Warnings...)
	b.Notes = append(b.Notes, other.Notes...)
	b.CodeNodes = append(b.CodeNodes, other.CodeNodes...)
	b.CodeLinks = append(b.CodeLinks, other.CodeLinks...)
	b.CodeRefs = append(b.CodeRefs, other.CodeRefs...)
}
