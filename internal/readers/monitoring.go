package readers

import (
	"context"
	"net"
	"path/filepath"
	"strings"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// Monitoring reads the config that wires monitoring tools to what they
// watch: Grafana datasource provisioning (url: http://prometheus:9090) and
// Prometheus scrape targets (targets: ['vets-service:8083']).
type Monitoring struct{}

func (Monitoring) Name() string { return "monitoring" }

func (Monitoring) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		if !hasExt(f.Abs, ".yml", ".yaml") || isTestConfig(f.Rel) {
			continue
		}
		rel := strings.ToLower(f.Rel)
		switch {
		case strings.Contains(rel, "provisioning/datasources/"):
			readGrafanaDatasources(sc, f, b)
		case strings.Contains(filepath.Base(rel), "prometheus") || strings.Contains(rel, "/prometheus/"):
			readPrometheusTargets(sc, f, b)
		}
	}
	return b, nil
}

// monitorOwner names the tool a config file belongs to: the service folder
// that holds it, or else the folder named for the tool on its path
// (src/grafana/provisioning/... in a repo where compose builds grafana from
// a stock image).
func monitorOwner(sc *scope.Scope, f scope.File, tool string) string {
	if o := ownerName(sc, f); o != "" {
		return o
	}
	for _, part := range strings.Split(f.Rel, "/") {
		if strings.Contains(strings.ToLower(part), tool) {
			return tool
		}
	}
	return tool
}

func readGrafanaDatasources(sc *scope.Scope, f scope.File, b *model.Batch) {
	data, err := sc.Read(f)
	if err != nil {
		return
	}
	owner := monitorOwner(sc, f, "grafana")
	for _, doc := range decodeAll(data) {
		for _, ds := range seq(mapGet(doc, "datasources")) {
			u := mapGet(ds, "url")
			for _, t := range resolve.AnalyzeValue("url", str(u)) {
				b.Evidence = append(b.Evidence, model.Evidence{From: owner, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind,
					Kind: model.Declared, Reader: "monitoring:grafana", Source: relSource(f), Line: u.Line, Commit: f.Root.Commit,
					Confidence: confAppConfig, Detail: "Grafana datasource " + str(mapGet(ds, "name"))})
			}
		}
	}
}

func readPrometheusTargets(sc *scope.Scope, f scope.File, b *model.Batch) {
	data, err := sc.Read(f)
	if err != nil {
		return
	}
	owner := monitorOwner(sc, f, "prometheus")
	for _, doc := range decodeAll(data) {
		for _, job := range seq(mapGet(doc, "scrape_configs")) {
			name := str(mapGet(job, "job_name"))
			for _, stc := range seq(mapGet(job, "static_configs")) {
				for _, t := range seq(mapGet(stc, "targets")) {
					host, _, err := net.SplitHostPort(t.Value)
					if err != nil {
						host = t.Value
					}
					if resolve.IsLocalHost(host) || strings.ContainsAny(host, "${}") || host == "" {
						continue
					}
					b.Evidence = append(b.Evidence, model.Evidence{From: owner, To: strings.ToLower(host), ToKind: model.KindService,
						EdgeKind: model.EdgeHTTP, Kind: model.Declared, Reader: "monitoring:prometheus", Source: relSource(f),
						Line: t.Line, Commit: f.Root.Commit, Confidence: confAppConfig, Detail: "Prometheus scrape target in job " + name})
				}
			}
		}
	}
}
