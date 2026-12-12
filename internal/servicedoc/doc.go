// Package servicedoc defines the structure doc crossdep writes for each
// service (stage 1) and reads back to build crossdeps.yaml (stage 2) and to
// fill the search index. A doc is Markdown: YAML front matter holds the
// structured facts, and the body renders the same facts for people to read
// and edit. Stage 2 reads only the front matter; the search index reads the body's "## " sections.
package servicedoc

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Schema names this layout.
const Schema = "crossdep/service-doc/v1"

// Evidence is a quote from a file that backs a claim. Lines is "12" or "12-14".
// From says what kind of text it is: doc, comment, code, config, contract or manifest.
type Evidence struct {
	File  string `yaml:"file" json:"file"`
	Lines string `yaml:"lines" json:"lines"`
	Quote string `yaml:"quote" json:"quote"`
	From  string `yaml:"from,omitempty" json:"from,omitempty"`
}

// CodeRef points at the code that makes a call or handles a request.
type CodeRef struct {
	File   string `yaml:"file" json:"file"`
	Line   int    `yaml:"line" json:"line"`
	Symbol string `yaml:"symbol,omitempty" json:"symbol,omitempty"`
}

// Component is a part of the service: a handler package, a worker, a client wrapper.
type Component struct {
	Name        string     `yaml:"name" json:"name"`
	Kind        string     `yaml:"kind,omitempty" json:"kind,omitempty"`
	Description string     `yaml:"description,omitempty" json:"description,omitempty"`
	Files       []string   `yaml:"files,omitempty" json:"files,omitempty"`
	Evidence    []Evidence `yaml:"evidence" json:"evidence"`
}

// Architecture describes how the service is put together.
type Architecture struct {
	Style       string      `yaml:"style,omitempty" json:"style,omitempty"`
	Entrypoints []string    `yaml:"entrypoints,omitempty" json:"entrypoints,omitempty"`
	Components  []Component `yaml:"components,omitempty" json:"components,omitempty"`
	Notes       string      `yaml:"notes,omitempty" json:"notes,omitempty"`
}

// API is something the service offers to others.
type API struct {
	Name        string     `yaml:"name" json:"name"`
	Protocol    string     `yaml:"protocol,omitempty" json:"protocol,omitempty"`
	Spec        string     `yaml:"spec,omitempty" json:"spec,omitempty"`
	Operations  []string   `yaml:"operations,omitempty" json:"operations,omitempty"`
	Description string     `yaml:"description,omitempty" json:"description,omitempty"`
	Handler     *CodeRef   `yaml:"handler,omitempty" json:"handler,omitempty"`
	Evidence    []Evidence `yaml:"evidence" json:"evidence"`
}

// Call is a dependency on another service or an outside system.
type Call struct {
	To         string     `yaml:"to" json:"to"`
	Protocol   string     `yaml:"protocol,omitempty" json:"protocol,omitempty"`
	Contract   string     `yaml:"contract,omitempty" json:"contract,omitempty"`
	Operations []string   `yaml:"operations,omitempty" json:"operations,omitempty"`
	Purpose    string     `yaml:"purpose,omitempty" json:"purpose,omitempty"`
	ConfigKey  string     `yaml:"config_key,omitempty" json:"config_key,omitempty"`
	Code       *CodeRef   `yaml:"code,omitempty" json:"code,omitempty"`
	Evidence   []Evidence `yaml:"evidence" json:"evidence"`
}

// Topic is a message topic or queue the service publishes to or consumes.
type Topic struct {
	Topic    string     `yaml:"topic" json:"topic"`
	Broker   string     `yaml:"broker,omitempty" json:"broker,omitempty"`
	Purpose  string     `yaml:"purpose,omitempty" json:"purpose,omitempty"`
	Code     *CodeRef   `yaml:"code,omitempty" json:"code,omitempty"`
	Evidence []Evidence `yaml:"evidence" json:"evidence"`
}

// DataStore is a database, cache or bucket the service uses.
type DataStore struct {
	Name     string     `yaml:"name" json:"name"`
	Kind     string     `yaml:"kind,omitempty" json:"kind,omitempty"` // database, cache, object-store, search
	Engine   string     `yaml:"engine,omitempty" json:"engine,omitempty"`
	Access   string     `yaml:"access,omitempty" json:"access,omitempty"` // read, write, read-write
	Purpose  string     `yaml:"purpose,omitempty" json:"purpose,omitempty"`
	Evidence []Evidence `yaml:"evidence" json:"evidence"`
}

// Deployment says how the service runs.
type Deployment struct {
	Kind      string     `yaml:"kind" json:"kind"` // kubernetes, helm, compose, serverless, vm, unknown
	Manifests []string   `yaml:"manifests,omitempty" json:"manifests,omitempty"`
	Image     string     `yaml:"image,omitempty" json:"image,omitempty"`
	Ports     []string   `yaml:"ports,omitempty" json:"ports,omitempty"`
	Notes     string     `yaml:"notes,omitempty" json:"notes,omitempty"`
	Evidence  []Evidence `yaml:"evidence" json:"evidence"`
}

// ConfigItem is a setting the service reads. Values are never recorded.
type ConfigItem struct {
	Key      string     `yaml:"key" json:"key"`
	Purpose  string     `yaml:"purpose,omitempty" json:"purpose,omitempty"`
	PointsTo string     `yaml:"points_to,omitempty" json:"points_to,omitempty"`
	Evidence []Evidence `yaml:"evidence" json:"evidence"`
}

// Owner is a team or person named as responsible, where the repo says so.
type Owner struct {
	Name     string     `yaml:"name" json:"name"`
	Role     string     `yaml:"role,omitempty" json:"role,omitempty"`
	Evidence []Evidence `yaml:"evidence" json:"evidence"`
}

// Rejected records a claim the checker dropped, so a reviewer can see it.
type Rejected struct {
	Section string `yaml:"section" json:"section"`
	Claim   string `yaml:"claim" json:"claim"`
	Reason  string `yaml:"reason" json:"reason"`
}

// Generated is provenance.
type Generated struct {
	At        string `yaml:"at" json:"at"`
	By        string `yaml:"by" json:"by"`
	InputHash string `yaml:"input_hash" json:"input_hash"`
	Budget    int    `yaml:"budget_bytes" json:"budget_bytes"`
	Edited    bool   `yaml:"edited,omitempty" json:"edited,omitempty"` // set by a person to keep the doc on regeneration
}

// Doc is one service's structure doc.
type Doc struct {
	Schema           string       `yaml:"schema" json:"schema,omitempty"`
	Service          string       `yaml:"service" json:"service,omitempty"`
	Repo             string       `yaml:"repo" json:"repo,omitempty"`
	Path             string       `yaml:"path" json:"path,omitempty"`
	Commit           string       `yaml:"commit,omitempty" json:"commit,omitempty"`
	Language         string       `yaml:"language,omitempty" json:"language,omitempty"`
	Generated        Generated    `yaml:"generated" json:"-"`
	SourcesRead      []string     `yaml:"sources_read" json:"-"`
	Summary          string       `yaml:"summary" json:"summary"`
	Responsibilities []string     `yaml:"responsibilities,omitempty" json:"responsibilities,omitempty"`
	Architecture     Architecture `yaml:"architecture" json:"architecture"`
	Provides         []API        `yaml:"provides,omitempty" json:"provides,omitempty"`
	Calls            []Call       `yaml:"calls,omitempty" json:"calls,omitempty"`
	Publishes        []Topic      `yaml:"publishes,omitempty" json:"publishes,omitempty"`
	Consumes         []Topic      `yaml:"consumes,omitempty" json:"consumes,omitempty"`
	DataStores       []DataStore  `yaml:"datastores,omitempty" json:"datastores,omitempty"`
	Deployment       []Deployment `yaml:"deployment,omitempty" json:"deployment,omitempty"`
	Config           []ConfigItem `yaml:"config,omitempty" json:"config,omitempty"`
	Owners           []Owner      `yaml:"owners,omitempty" json:"owners,omitempty"`
	Unknowns         []string     `yaml:"unknowns,omitempty" json:"unknowns,omitempty"`
	Rejected         []Rejected   `yaml:"rejected,omitempty" json:"-"`
}

// Marshal renders the doc as Markdown with YAML front matter.
func (d *Doc) Marshal() ([]byte, error) {
	fm, err := yaml.Marshal(d)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteString("---\n")
	b.Write(fm)
	b.WriteString("---\n\n")
	b.WriteString(d.Body())
	return b.Bytes(), nil
}

// ErrNoFrontMatter means the file is not a crossdep service doc.
var ErrNoFrontMatter = errors.New("no YAML front matter")

// Parse reads a doc. It returns the structured doc and the Markdown body.
func Parse(data []byte) (*Doc, string, error) {
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return nil, "", ErrNoFrontMatter
	}
	end := strings.Index(s[4:], "\n---\n")
	if end < 0 {
		return nil, "", ErrNoFrontMatter
	}
	fm, body := s[4:4+end+1], s[4+end+5:]
	var d Doc
	if err := yaml.Unmarshal([]byte(fm), &d); err != nil {
		return nil, "", fmt.Errorf("front matter: %w", err)
	}
	if d.Schema != Schema {
		return nil, "", fmt.Errorf("schema %q, want %q", d.Schema, Schema)
	}
	if d.Service == "" {
		return nil, "", errors.New("front matter has no service")
	}
	return &d, strings.TrimLeft(body, "\n"), nil
}

// Load reads a doc from disk.
func Load(p string) (*Doc, string, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, "", err
	}
	d, body, err := Parse(b)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", p, err)
	}
	return d, body, nil
}

func refs(ev []Evidence) string {
	var r []string
	for _, e := range ev {
		r = append(r, "`"+e.File+":"+e.Lines+"`")
	}
	if len(r) == 0 {
		return ""
	}
	return " (" + strings.Join(r, ", ") + ")"
}

func line(b *strings.Builder, format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }

// Body renders the facts as readable Markdown. Each section starts with "## "
// so the search index can split the doc into passages.
func (d *Doc) Body() string {
	var b strings.Builder
	line(&b, "# %s", d.Service)
	line(&b, "")
	line(&b, "Repo `%s`, path `%s`%s.", d.Repo, d.Path, map[bool]string{true: ", " + d.Language, false: ""}[d.Language != ""])
	line(&b, "")
	line(&b, "## Summary")
	line(&b, "")
	line(&b, "%s", strings.TrimSpace(d.Summary))
	for _, r := range d.Responsibilities {
		line(&b, "- %s", r)
	}
	line(&b, "")
	a := d.Architecture
	if a.Style != "" || len(a.Components) > 0 || len(a.Entrypoints) > 0 || a.Notes != "" {
		line(&b, "## Architecture")
		line(&b, "")
		if a.Style != "" {
			line(&b, "Style: %s.", a.Style)
		}
		if len(a.Entrypoints) > 0 {
			line(&b, "Entry points: %s.", strings.Join(a.Entrypoints, ", "))
		}
		if a.Notes != "" {
			line(&b, "%s", a.Notes)
		}
		for _, c := range a.Components {
			line(&b, "- **%s**%s: %s%s", c.Name, kindSuffix(c.Kind), c.Description, refs(c.Evidence))
		}
		line(&b, "")
	}
	if len(d.Provides) > 0 {
		line(&b, "## Provides")
		line(&b, "")
		for _, p := range d.Provides {
			ops := ""
			if len(p.Operations) > 0 {
				ops = " (" + strings.Join(p.Operations, ", ") + ")"
			}
			line(&b, "- **%s** over %s%s: %s%s", p.Name, or(p.Protocol, "an unknown protocol"), ops, p.Description, refs(p.Evidence))
		}
		line(&b, "")
	}
	if len(d.Calls) > 0 {
		line(&b, "## Dependencies")
		line(&b, "")
		for _, c := range d.Calls {
			via := or(c.Protocol, "unknown protocol")
			if c.Contract != "" {
				via += " " + c.Contract
			}
			if len(c.Operations) > 0 {
				via += " (" + strings.Join(c.Operations, ", ") + ")"
			}
			extra := ""
			if c.ConfigKey != "" {
				extra = ", address from `" + c.ConfigKey + "`"
			}
			line(&b, "- **%s** via %s%s: %s%s", c.To, via, extra, c.Purpose, refs(c.Evidence))
		}
		line(&b, "")
	}
	if len(d.Publishes)+len(d.Consumes) > 0 {
		line(&b, "## Messaging")
		line(&b, "")
		for _, t := range d.Publishes {
			line(&b, "- publishes **%s**%s: %s%s", t.Topic, onBroker(t.Broker), t.Purpose, refs(t.Evidence))
		}
		for _, t := range d.Consumes {
			line(&b, "- consumes **%s**%s: %s%s", t.Topic, onBroker(t.Broker), t.Purpose, refs(t.Evidence))
		}
		line(&b, "")
	}
	if len(d.DataStores) > 0 {
		line(&b, "## Data stores")
		line(&b, "")
		for _, s := range d.DataStores {
			line(&b, "- **%s** (%s%s, %s): %s%s", s.Name, or(s.Kind, "store"), prefixed(" ", s.Engine), or(s.Access, "access unknown"), s.Purpose, refs(s.Evidence))
		}
		line(&b, "")
	}
	if len(d.Deployment) > 0 {
		line(&b, "## Deployment")
		line(&b, "")
		for _, dp := range d.Deployment {
			parts := []string{dp.Kind}
			if dp.Image != "" {
				parts = append(parts, "image "+dp.Image)
			}
			if len(dp.Ports) > 0 {
				parts = append(parts, "ports "+strings.Join(dp.Ports, ", "))
			}
			line(&b, "- %s. %s%s", strings.Join(parts, ", "), dp.Notes, refs(dp.Evidence))
		}
		line(&b, "")
	}
	if len(d.Config) > 0 {
		line(&b, "## Configuration")
		line(&b, "")
		for _, c := range d.Config {
			pt := ""
			if c.PointsTo != "" {
				pt = " (points to " + c.PointsTo + ")"
			}
			line(&b, "- `%s`%s: %s%s", c.Key, pt, c.Purpose, refs(c.Evidence))
		}
		line(&b, "")
	}
	if len(d.Owners) > 0 {
		line(&b, "## Owners")
		line(&b, "")
		for _, o := range d.Owners {
			line(&b, "- %s%s%s", o.Name, prefixed(", ", o.Role), refs(o.Evidence))
		}
		line(&b, "")
	}
	if len(d.Unknowns) > 0 {
		line(&b, "## Open questions")
		line(&b, "")
		for _, u := range d.Unknowns {
			line(&b, "- %s", u)
		}
		line(&b, "")
	}
	if len(d.Rejected) > 0 {
		line(&b, "## Dropped claims")
		line(&b, "")
		line(&b, "The checker dropped these because their quotes were not found in the files read.")
		line(&b, "")
		for _, r := range d.Rejected {
			line(&b, "- %s: %s (%s)", r.Section, r.Claim, r.Reason)
		}
		line(&b, "")
	}
	return b.String()
}

func or(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func prefixed(p, s string) string {
	if s == "" {
		return ""
	}
	return p + s
}

func kindSuffix(k string) string {
	if k == "" {
		return ""
	}
	return " (" + k + ")"
}

func onBroker(b string) string {
	if b == "" {
		return ""
	}
	return " on " + b
}

// Sections splits a body into (heading, text) pairs on "## " headings. Text
// before the first heading is returned under the heading "Overview".
func Sections(body string) [][2]string {
	var out [][2]string
	head, cur := "Overview", []string{}
	flush := func() {
		t := strings.TrimSpace(strings.Join(cur, "\n"))
		if t != "" {
			out = append(out, [2]string{head, t})
		}
	}
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(l, "## ") {
			flush()
			head, cur = strings.TrimSpace(l[3:]), nil
			continue
		}
		cur = append(cur, l)
	}
	flush()
	return out
}

// Normalize sorts list fields so regenerated docs diff cleanly.
func (d *Doc) Normalize() {
	sort.SliceStable(d.Calls, func(i, j int) bool { return d.Calls[i].To < d.Calls[j].To })
	sort.SliceStable(d.Provides, func(i, j int) bool { return d.Provides[i].Name < d.Provides[j].Name })
	sort.SliceStable(d.DataStores, func(i, j int) bool { return d.DataStores[i].Name < d.DataStores[j].Name })
	sort.SliceStable(d.Publishes, func(i, j int) bool { return d.Publishes[i].Topic < d.Publishes[j].Topic })
	sort.SliceStable(d.Consumes, func(i, j int) bool { return d.Consumes[i].Topic < d.Consumes[j].Topic })
	sort.SliceStable(d.Config, func(i, j int) bool { return d.Config[i].Key < d.Config[j].Key })
	sort.Strings(d.SourcesRead)
}
