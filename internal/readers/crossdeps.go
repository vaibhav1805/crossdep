package readers

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/crossdeps"
	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
	"github.com/vaibhav1805/crossdep/internal/servicedoc"
)

// Reader names for crossdeps.yaml entries. A claim only the model made
// scores as inferred; an entry a person wrote scores as declared.
const (
	ReaderCrossdepsModel  = model.ReaderModelClaim
	ReaderCrossdepsManual = model.ReaderManualEntry
	confModelClaim        = 0.5
	confManualEntry       = 0.8
)

// CrossdepsYAML reads crossdeps.yaml files written by `crossdep yaml` (one
// per repo folder under Dir). It never reads the repos themselves.
type CrossdepsYAML struct{ Dir string }

func (CrossdepsYAML) Name() string { return "crossdeps" }

func (c CrossdepsYAML) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	files, paths, err := crossdeps.LoadAll(c.Dir)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		b.Warnings = append(b.Warnings, fmt.Sprintf("crossdeps: no %s under %s; run `crossdep yaml` first", crossdeps.FileName, c.Dir))
		return b, nil
	}
	// Contract names glue repos together: a dependency whose target matches no
	// service is matched to the service that provides the named contract.
	services := map[string]bool{}
	provider := map[string]string{}
	handler := map[string]*servicedoc.CodeRef{}
	handlerRepo := map[string]string{}
	for _, s := range sc.Services {
		services[resolve.Normalize(s.Name)] = true
	}
	for _, f := range files {
		for _, s := range f.Services {
			services[resolve.Normalize(s.Name)] = true
			for _, a := range s.Aliases {
				services[resolve.Normalize(a)] = true
			}
			for _, p := range s.Provides {
				k := resolve.Normalize(p.Name)
				if k == "" {
					continue
				}
				if prev, ok := provider[k]; ok && prev != s.Name {
					provider[k] = "" // two providers: do not guess
					continue
				}
				provider[k] = s.Name
				if p.Handler != nil {
					handler[k], handlerRepo[k] = p.Handler, f.Repo
				}
			}
		}
	}
	for i, f := range files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		for _, s := range f.Services {
			fact := model.ServiceFact{Name: s.Name, Kind: model.KindService, Repo: f.Repo, Commit: f.Commit, Origin: "crossdeps"}
			for _, a := range s.Aliases {
				fact.Aliases = append(fact.Aliases, model.Alias{Alias: a, Service: s.Name, Origin: "crossdeps:alias", Strength: model.StrengthStrong})
			}
			for _, p := range s.Provides {
				if p.Name != "" && provider[resolve.Normalize(p.Name)] == s.Name {
					fact.Aliases = append(fact.Aliases, model.Alias{Alias: p.Name, Service: s.Name, Origin: "crossdeps:provides", Strength: model.StrengthStrong})
				}
			}
			b.Services = append(b.Services, fact)
			for _, d := range s.Dependencies {
				to := d.To
				if d.Kind == crossdeps.KindCall && d.Via.Name != "" && !services[resolve.Normalize(to)] {
					if p := provider[resolve.Normalize(d.Via.Name)]; p != "" {
						to = p
					}
				}
				if strings.TrimSpace(to) == "" {
					continue
				}
				edge, toKind := d.EdgeKind()
				ev := model.Evidence{From: s.Name, To: to, ToKind: toKind, EdgeKind: edge, Commit: f.Commit, Detail: detail(d)}
				if d.Origin == crossdeps.OriginManual {
					ev.Kind, ev.Reader, ev.Confidence = model.Declared, ReaderCrossdepsManual, confManualEntry
					ev.Source = f.Repo + "/" + crossdeps.FileName
				} else {
					ev.Kind, ev.Reader, ev.Confidence = model.Inferred, ReaderCrossdepsModel, confModelClaim
					ev.Source = filepath.ToSlash(filepath.Join(f.Repo, crossdeps.FileName))
				}
				if len(d.Evidence) > 0 {
					e := d.Evidence[0]
					ev.Source = f.Repo + "/" + e.File
					fmt.Sscanf(e.Lines, "%d", &ev.Line)
				}
				b.Evidence = append(b.Evidence, ev)
				if d.Code != nil {
					b.CodeRefs = append(b.CodeRefs, model.CodeRef{From: s.Name, To: to, Role: model.RoleCaller, Repo: f.Repo,
						File: d.Code.File, Line: d.Code.Line, Symbol: d.Code.Symbol, Reader: ev.Reader})
				}
				if h := handler[resolve.Normalize(d.Via.Name)]; h != nil && d.Kind == crossdeps.KindCall {
					b.CodeRefs = append(b.CodeRefs, model.CodeRef{From: s.Name, To: to, Role: model.RoleHandler, Repo: handlerRepo[resolve.Normalize(d.Via.Name)],
						File: h.File, Line: h.Line, Symbol: h.Symbol, Reader: ev.Reader})
				}
			}
		}
		b.Notes = append(b.Notes, fmt.Sprintf("crossdeps %s: %d services", paths[i], len(f.Services)))
	}
	return b, nil
}

func detail(d crossdeps.Dependency) string {
	var parts []string
	if d.Via.Protocol != "" {
		parts = append(parts, d.Via.Protocol)
	}
	if d.Via.Name != "" && d.Via.Name != d.To {
		parts = append(parts, d.Via.Name)
	}
	if len(d.Via.Operations) > 0 {
		parts = append(parts, "("+strings.Join(d.Via.Operations, ", ")+")")
	}
	s := strings.Join(parts, " ")
	if d.Purpose != "" {
		if s != "" {
			s += ": "
		}
		s += d.Purpose
	}
	if len(d.Evidence) > 0 {
		q := d.Evidence[0].Quote
		if len(q) > 120 {
			q = q[:120] + "…"
		}
		s += ` [quote: "` + q + `"]`
	}
	return s
}
