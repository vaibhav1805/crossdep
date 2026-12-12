package readers

import (
	"context"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/resolve"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

// Kubernetes reads plain manifests (and `helm template` output): workloads,
// Services, ConfigMaps and env vars. Secret objects are skipped unread.
type Kubernetes struct{}

func (Kubernetes) Name() string { return "kubernetes" }

var workloadKinds = map[string]bool{"Deployment": true, "StatefulSet": true, "DaemonSet": true, "Job": true, "CronJob": true, "Rollout": true, "DeploymentConfig": true}
var secretKinds = map[string]bool{"Secret": true, "SealedSecret": true, "ExternalSecret": true, "SecretProviderClass": true}

// DependsAnnotation lets a team declare dependencies on a workload explicitly.
const DependsAnnotation = "crossdep.io/depends-on"

type workload struct {
	name, ns string
	labels   map[string]string
	pod      *yaml.Node
	meta     *yaml.Node
	f        scope.File
}

type k8sObj struct {
	kind, name, ns string
	doc            *yaml.Node
	f              scope.File
}

func (k Kubernetes) Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error) {
	b := &model.Batch{}
	var objs []k8sObj
	for _, f := range sc.Files {
		if ctx.Err() != nil {
			return b, ctx.Err()
		}
		if !hasExt(f.Abs, ".yaml", ".yml") || strings.Contains(f.Rel, "/templates/") {
			continue // chart templates are not YAML until rendered
		}
		data, err := sc.Read(f)
		if err != nil || !strings.Contains(string(data), "apiVersion") || !strings.Contains(string(data), "kind") {
			continue
		}
		for _, doc := range decodeAll(data) {
			kind := str(mapGet(doc, "kind"))
			if kind == "" || str(mapGet(doc, "apiVersion")) == "" || secretKinds[kind] {
				continue
			}
			if kind == "List" {
				for _, item := range seq(mapGet(doc, "items")) {
					objs = append(objs, k8sObj{str(mapGet(item, "kind")), str(path(item, "metadata", "name")), str(path(item, "metadata", "namespace")), item, f})
				}
				continue
			}
			objs = append(objs, k8sObj{kind, str(path(doc, "metadata", "name")), str(path(doc, "metadata", "namespace")), doc, f})
		}
	}
	configMaps := map[string][]k8sObj{}
	perDir := map[string]int{} // workloads per manifest folder
	var workloads []workload
	for _, o := range objs {
		if secretKinds[o.kind] || o.name == "" {
			continue
		}
		switch {
		case o.kind == "ConfigMap":
			configMaps[o.name] = append(configMaps[o.name], o)
		case workloadKinds[o.kind]:
			tmpl := path(o.doc, "spec", "template")
			if o.kind == "CronJob" {
				tmpl = path(o.doc, "spec", "jobTemplate", "spec", "template")
			}
			w := workload{name: o.name, ns: o.ns, labels: map[string]string{}, pod: path(tmpl, "spec"), meta: mapGet(o.doc, "metadata"), f: o.f}
			for _, kv := range mapPairs(path(tmpl, "metadata", "labels")) {
				w.labels[kv[0].Value] = kv[1].Value
			}
			workloads = append(workloads, w)
			perDir[filepath.Dir(o.f.Abs)]++
		}
	}
	for _, w := range workloads {
		origin := "kubernetes:" + relSource(w.f)
		fact := model.ServiceFact{Name: w.name, Kind: model.KindService, Origin: origin}
		// A workload built from a source folder of another name
		// (teastore-auth from tools.descartes.teastore.auth) is that folder's service.
		if sc.ServiceByName(w.f.Root, w.name) == nil {
			if s := folderServiceFor(sc, w.f.Root, w.name, firstImage(w.pod)); s != nil {
				fact = model.ServiceFact{Name: s.Name, Kind: model.KindService, Origin: origin,
					Aliases: []model.Alias{{Alias: w.name, Service: s.Name, Origin: origin, Strength: model.StrengthStrong}}}
			}
		}
		for _, l := range []string{"app.kubernetes.io/name", "app", "service"} {
			if v := w.labels[l]; v != "" && v != w.name && v != fact.Name {
				fact.Aliases = append(fact.Aliases, model.Alias{Alias: v, Service: fact.Name, Origin: origin, Strength: model.StrengthStrong})
			}
		}
		b.Services = append(b.Services, fact)
		// A ConfigMap name defined in several folders (the main manifests
		// and a variant such as a monolith build): the workload uses the
		// one in its own folder, else the one from the folder that holds
		// the most workloads, the system's main set of manifests.
		cms := map[string]k8sObj{}
		for name, list := range configMaps {
			best := list[0]
			rank := func(o k8sObj) (int, int, int) {
				same := 0
				if filepath.Dir(o.f.Abs) == filepath.Dir(w.f.Abs) {
					same = 1
				}
				return same, perDir[filepath.Dir(o.f.Abs)], -strings.Count(o.f.Rel, "/")
			}
			for _, o := range list[1:] {
				a1, a2, a3 := rank(o)
				b1, b2, b3 := rank(best)
				if a1 > b1 || a1 == b1 && (a2 > b2 || a2 == b2 && a3 > b3) {
					best = o
				}
			}
			cms[name] = best
		}
		k.readWorkloadEnv(w, cms, b)
		if v := str(path(w.meta, "annotations", DependsAnnotation)); v != "" {
			for _, t := range strings.Split(v, ",") {
				if t = strings.TrimSpace(t); t != "" {
					b.Evidence = append(b.Evidence, model.Evidence{From: w.name, To: t, ToKind: model.KindService, EdgeKind: model.EdgeDepends,
						Kind: model.Declared, Reader: "kubernetes:annotation", Source: relSource(w.f), Line: w.meta.Line, Commit: w.f.Root.Commit,
						Confidence: confManifest, Detail: DependsAnnotation + " annotation"})
				}
			}
		}
	}
	// Services give workloads their DNS names.
	for _, o := range objs {
		if o.kind != "Service" || o.name == "" {
			continue
		}
		target := o.name
		sel := map[string]string{}
		for _, kv := range mapPairs(path(o.doc, "spec", "selector")) {
			sel[kv[0].Value] = kv[1].Value
		}
		if len(sel) > 0 {
			for _, w := range workloads {
				if matches(sel, w.labels) && (o.ns == "" || w.ns == "" || o.ns == w.ns) {
					target = w.name
					break
				}
			}
		}
		origin := "kubernetes:service:" + relSource(o.f)
		aliases := []string{o.name}
		if o.ns != "" {
			aliases = append(aliases, o.name+"."+o.ns, o.name+"."+o.ns+".svc", o.name+"."+o.ns+".svc.cluster.local")
		}
		for _, a := range aliases {
			b.Aliases = append(b.Aliases, model.Alias{Alias: a, Service: target, Origin: origin, Strength: model.StrengthStrong})
		}
		if str(path(o.doc, "spec", "type")) == "ExternalName" {
			if ext := str(path(o.doc, "spec", "externalName")); ext != "" {
				b.Evidence = append(b.Evidence, model.Evidence{From: o.name, To: ext, ToKind: model.KindExternal, EdgeKind: model.EdgeNetwork,
					Kind: model.Declared, Reader: "kubernetes", Source: relSource(o.f), Line: o.doc.Line, Commit: o.f.Root.Commit, Confidence: confManifest,
					Detail: "ExternalName service"})
			}
		}
	}
	return b, nil
}

func matches(sel, labels map[string]string) bool {
	for k, v := range sel {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func (Kubernetes) readWorkloadEnv(w workload, cms map[string]k8sObj, b *model.Batch) {
	emit := func(key string, val *yaml.Node, f scope.File, via string) {
		for _, t := range resolve.AnalyzeValue(key, val.Value) {
			b.Evidence = append(b.Evidence, model.Evidence{From: w.name, To: t.Name, ToKind: t.ToKind, EdgeKind: t.EdgeKind,
				Kind: model.Declared, Reader: "kubernetes", Source: relSource(f), Line: val.Line, Commit: f.Root.Commit,
				Confidence: confManifest, Detail: t.Detail + via})
		}
	}
	usedCM := map[string]bool{}
	containers := append(seq(mapGet(w.pod, "containers")), seq(mapGet(w.pod, "initContainers"))...)
	for _, c := range containers {
		for _, e := range seq(mapGet(c, "env")) {
			name := str(mapGet(e, "name"))
			if v := mapGet(e, "value"); v != nil {
				emit(name, v, w.f, "")
			}
			if ref := path(e, "valueFrom", "configMapKeyRef"); ref != nil {
				cm, key := str(mapGet(ref, "name")), str(mapGet(ref, "key"))
				if o, ok := cms[cm]; ok {
					if v := path(o.doc, "data", key); v != nil {
						emit(name, v, o.f, " (ConfigMap "+cm+")")
					}
				}
			}
			// secretKeyRef values are never looked up.
		}
		for _, ef := range seq(mapGet(c, "envFrom")) {
			if cm := str(path(ef, "configMapRef", "name")); cm != "" && !usedCM[cm] {
				usedCM[cm] = true
				if o, ok := cms[cm]; ok {
					for _, kv := range mapPairs(path(o.doc, "data")) {
						emit(kv[0].Value, kv[1], o.f, " (ConfigMap "+cm+")")
					}
				}
			}
		}
	}
}

// firstImage returns the image of a pod spec's first container.
func firstImage(pod *yaml.Node) string {
	for _, c := range seq(mapGet(pod, "containers")) {
		if img := str(mapGet(c, "image")); img != "" {
			return img
		}
	}
	return ""
}
