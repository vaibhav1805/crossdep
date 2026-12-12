// Package crossdeps is stage 2: it builds one crossdeps.yaml per repo from
// the structure docs (never from code), keeps the entries a person wrote,
// and can record which rule-based readers back each model claim.
package crossdeps

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/servicedoc"
)

// Schema names the file layout.
const Schema = "crossdep/repo/v1"

// FileName is the file written next to the repo's services/ folder.
const FileName = "crossdeps.yaml"

// Origins.
const (
	OriginModel  = "model"
	OriginManual = "manual"
)

// Dependency kinds.
const (
	KindCall      = "call"
	KindPublish   = "publish"
	KindConsume   = "consume"
	KindDatastore = "datastore"
)

// Via says how the dependency is reached.
type Via struct {
	Protocol   string   `yaml:"protocol,omitempty"`
	Name       string   `yaml:"name,omitempty"` // contract, topic or store name
	Operations []string `yaml:"operations,omitempty"`
	Broker     string   `yaml:"broker,omitempty"`
	ConfigKey  string   `yaml:"config_key,omitempty"`
}

// Check is written by crossdep, never by the model.
type Check struct {
	BackedBy   []string `yaml:"backed_by"`
	Confidence float64  `yaml:"confidence"`
	Flags      []string `yaml:"flags"`
	Resolved   string   `yaml:"resolved_to,omitempty"` // node the target resolved to
}

// Dependency is one edge from the service.
type Dependency struct {
	To       string                `yaml:"to"`
	Kind     string                `yaml:"kind"`
	Via      Via                   `yaml:"via,omitempty"`
	Purpose  string                `yaml:"purpose,omitempty"`
	Evidence []servicedoc.Evidence `yaml:"evidence,omitempty"`
	Code     *servicedoc.CodeRef   `yaml:"code,omitempty"`
	Origin   string                `yaml:"origin"`
	Check    *Check                `yaml:"check,omitempty"`
}

// Provide is something the service serves.
type Provide struct {
	Name       string              `yaml:"name"`
	Protocol   string              `yaml:"protocol,omitempty"`
	Spec       string              `yaml:"spec,omitempty"`
	Operations []string            `yaml:"operations,omitempty"`
	Handler    *servicedoc.CodeRef `yaml:"handler,omitempty"`
}

// Service is one service in the repo.
type Service struct {
	Name         string       `yaml:"name"`
	Path         string       `yaml:"path"`
	Summary      string       `yaml:"summary,omitempty"`
	Aliases      []string     `yaml:"aliases,omitempty"`
	Doc          string       `yaml:"doc,omitempty"`
	Provides     []Provide    `yaml:"provides,omitempty"`
	Dependencies []Dependency `yaml:"dependencies,omitempty"`
}

// Rejected lists claims the stage 1 check dropped, for review.
type Rejected struct {
	Service string `yaml:"service"`
	Section string `yaml:"section"`
	Claim   string `yaml:"claim"`
	Reason  string `yaml:"reason"`
}

// File is crossdeps.yaml.
type File struct {
	Schema    string `yaml:"schema"`
	Repo      string `yaml:"repo"`
	Commit    string `yaml:"commit,omitempty"`
	Generated struct {
		By      string `yaml:"by"`
		At      string `yaml:"at"`
		From    string `yaml:"from"`
		Checked bool   `yaml:"checked"`
	} `yaml:"generated"`
	Services []Service  `yaml:"services"`
	Rejected []Rejected `yaml:"rejected,omitempty"`
}

// Load reads a crossdeps.yaml.
func Load(p string) (*File, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var f File
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if f.Schema != Schema {
		return nil, fmt.Errorf("%s: schema %q, want %q", p, f.Schema, Schema)
	}
	return &f, nil
}

// Save writes the file.
func (f *File) Save(p string) error {
	b, err := yaml.Marshal(f)
	if err != nil {
		return err
	}
	head := "# Written by `crossdep yaml` from the structure docs in services/.\n" +
		"# Entries with origin: manual are yours and are kept when this file is written again.\n"
	return os.WriteFile(p, append([]byte(head), b...), 0o644)
}

func protocolEdge(p string) string {
	switch strings.ToLower(p) {
	case "http", "https", "rest", "graphql", "websocket":
		return model.EdgeHTTP
	case "grpc":
		return model.EdgeGRPC
	}
	return model.EdgeNetwork
}

// EdgeKind maps a dependency to the store's edge kind and the kind of node
// its target becomes when it resolves to nothing known.
func (d Dependency) EdgeKind() (edge, toKind string) {
	switch d.Kind {
	case KindPublish:
		return model.EdgePublish, model.KindTopic
	case KindConsume:
		return model.EdgeConsume, model.KindTopic
	case KindDatastore:
		if strings.Contains(strings.ToLower(d.Via.Protocol), "cache") || strings.Contains(strings.ToLower(d.Via.Name), "redis") {
			return model.EdgeCache, model.KindCache
		}
		return model.EdgeDatabase, model.KindDatabase
	}
	return protocolEdge(d.Via.Protocol), model.KindService
}

// FromDocs builds the file for one repo's docs folder (DIR/<repo>). Manual
// entries from an existing crossdeps.yaml there are kept.
func FromDocs(repoDir string, now time.Time) (*File, error) {
	entries, err := os.ReadDir(filepath.Join(repoDir, "services"))
	if err != nil {
		return nil, err
	}
	f := &File{Schema: Schema}
	f.Generated.By, f.Generated.At, f.Generated.From = "crossdep yaml", now.UTC().Format(time.RFC3339), "services/*.md"
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		d, _, err := servicedoc.Load(filepath.Join(repoDir, "services", e.Name()))
		if err != nil {
			if errors.Is(err, servicedoc.ErrNoFrontMatter) {
				continue
			}
			return nil, err
		}
		if f.Repo == "" {
			f.Repo, f.Commit = d.Repo, d.Commit
		}
		f.Services = append(f.Services, fromDoc(d, "services/"+e.Name()))
		for _, r := range d.Rejected {
			f.Rejected = append(f.Rejected, Rejected{Service: d.Service, Section: r.Section, Claim: r.Claim, Reason: r.Reason})
		}
	}
	if len(f.Services) == 0 {
		return nil, fmt.Errorf("%s: no structure docs in services/; run `crossdep docs` first", repoDir)
	}
	if f.Repo == "" {
		f.Repo = filepath.Base(repoDir)
	}
	if old, err := Load(filepath.Join(repoDir, FileName)); err == nil {
		f.keepManual(old)
	}
	sort.Slice(f.Services, func(i, j int) bool { return f.Services[i].Name < f.Services[j].Name })
	return f, nil
}

func fromDoc(d *servicedoc.Doc, docRel string) Service {
	s := Service{Name: d.Service, Path: d.Path, Summary: strings.TrimSpace(d.Summary), Doc: docRel}
	for _, p := range d.Provides {
		s.Provides = append(s.Provides, Provide{Name: p.Name, Protocol: p.Protocol, Spec: p.Spec, Operations: p.Operations, Handler: p.Handler})
	}
	for _, c := range d.Calls {
		s.Dependencies = append(s.Dependencies, Dependency{To: c.To, Kind: KindCall, Origin: OriginModel, Purpose: c.Purpose,
			Via:      Via{Protocol: c.Protocol, Name: c.Contract, Operations: c.Operations, ConfigKey: c.ConfigKey},
			Evidence: c.Evidence, Code: c.Code})
	}
	for _, t := range d.Publishes {
		s.Dependencies = append(s.Dependencies, Dependency{To: TopicKey(t.Topic), Kind: KindPublish, Origin: OriginModel, Purpose: t.Purpose,
			Via: Via{Broker: t.Broker, Name: t.Topic}, Evidence: t.Evidence, Code: t.Code})
	}
	for _, t := range d.Consumes {
		s.Dependencies = append(s.Dependencies, Dependency{To: TopicKey(t.Topic), Kind: KindConsume, Origin: OriginModel, Purpose: t.Purpose,
			Via: Via{Broker: t.Broker, Name: t.Topic}, Evidence: t.Evidence, Code: t.Code})
	}
	for _, ds := range d.DataStores {
		proto := ds.Engine
		if ds.Kind == "cache" {
			proto = strings.TrimSpace(ds.Engine + " cache")
		}
		s.Dependencies = append(s.Dependencies, Dependency{To: ds.Name, Kind: KindDatastore, Origin: OriginModel, Purpose: ds.Purpose,
			Via: Via{Protocol: proto, Name: ds.Name}, Evidence: ds.Evidence})
	}
	return s
}

// keepManual carries over services and dependencies marked manual, and
// aliases a person added.
func (f *File) keepManual(old *File) {
	idx := map[string]int{}
	for i, s := range f.Services {
		idx[s.Name] = i
	}
	for _, os := range old.Services {
		var manual []Dependency
		for _, d := range os.Dependencies {
			if d.Origin == OriginManual {
				d.Check = nil
				manual = append(manual, d)
			}
		}
		i, ok := idx[os.Name]
		if !ok {
			if len(manual) > 0 || len(os.Aliases) > 0 {
				f.Services = append(f.Services, Service{Name: os.Name, Path: os.Path, Summary: os.Summary, Aliases: os.Aliases, Dependencies: manual})
			}
			continue
		}
		s := &f.Services[i]
		s.Aliases = mergeStrings(s.Aliases, os.Aliases)
		// a manual entry wins over a model entry for the same target and kind
		for _, m := range manual {
			replaced := false
			for j, d := range s.Dependencies {
				if d.Origin == OriginModel && strings.EqualFold(d.To, m.To) && d.Kind == m.Kind {
					s.Dependencies[j] = m
					replaced = true
					break
				}
			}
			if !replaced {
				s.Dependencies = append(s.Dependencies, m)
			}
		}
	}
}

func mergeStrings(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string{}, a...), b...) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// LoadAll finds every crossdeps.yaml under dir (one level of repo folders, or
// dir itself).
func LoadAll(dir string) ([]*File, []string, error) {
	var paths []string
	if _, err := os.Stat(filepath.Join(dir, FileName)); err == nil {
		paths = append(paths, filepath.Join(dir, FileName))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if p := filepath.Join(dir, e.Name(), FileName); e.IsDir() {
			if _, err := os.Stat(p); err == nil {
				paths = append(paths, p)
			}
		}
	}
	var files []*File
	for _, p := range paths {
		f, err := Load(p)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, f)
	}
	return files, paths, nil
}
