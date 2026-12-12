package readers

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/scope"
)

func setup(t *testing.T, files map[string]string) *scope.Scope {
	t.Helper()
	root := t.TempDir()
	for p, s := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sc, err := scope.New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

func find(b *model.Batch, from, to, edge string) *model.Evidence {
	for i, e := range b.Evidence {
		if e.From == from && e.To == to && (edge == "" || e.EdgeKind == edge) {
			return &b.Evidence[i]
		}
	}
	return nil
}

func TestAsyncAPIv2IsInverted(t *testing.T) {
	sc := setup(t, map[string]string{
		"pay/go.mod":        "module pay\n",
		"pay/asyncapi.yaml": "asyncapi: 2.6.0\ninfo: {title: x, version: '1'}\nchannels:\n  in.topic:\n    publish: {message: {name: A}}\n  out.topic:\n    subscribe: {message: {name: B}}\n",
	})
	b, err := Contracts{}.Read(context.Background(), sc)
	if err != nil {
		t.Fatal(err)
	}
	if find(b, "pay", "in.topic", model.EdgeConsume) == nil || find(b, "pay", "out.topic", model.EdgePublish) == nil {
		t.Fatalf("asyncapi 2 publish means the app receives: %+v", b.Evidence)
	}
}

func TestKubernetesSkipsSecretsAndReadsConfigMaps(t *testing.T) {
	sc := setup(t, map[string]string{"k8s/all.yaml": `apiVersion: apps/v1
kind: Deployment
metadata: {name: api}
spec:
  template:
    metadata: {labels: {app: api}}
    spec:
      containers:
        - name: api
          envFrom: [{configMapRef: {name: api-cfg}}]
          env:
            - {name: TOKEN, valueFrom: {secretKeyRef: {name: s, key: t}}}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: api-cfg}
data: {USERS_URL: "http://users:80"}
---
apiVersion: v1
kind: Secret
metadata: {name: s}
stringData: {OTHER_URL: "http://hidden:80"}
`})
	b, err := Kubernetes{}.Read(context.Background(), sc)
	if err != nil {
		t.Fatal(err)
	}
	if find(b, "api", "users", model.EdgeHTTP) == nil {
		t.Fatalf("ConfigMap env not read: %+v", b.Evidence)
	}
	for _, e := range b.Evidence {
		if e.To == "hidden" {
			t.Fatal("Secret object was read")
		}
	}
}

func TestPrometheusServiceGraph(t *testing.T) {
	edges, err := parseObserved([]byte(`# HELP x
traces_service_graph_request_total{client="a",server="b",connection_type="database"} 12
{"client":"c","server":"d","protocol":"grpc","calls":3}
`))
	if err != nil || len(edges) != 2 || edges[0].Client != "a" || edges[0].Calls != 12 || edges[0].Protocol != "database" || edges[1].Protocol != "grpc" {
		t.Fatalf("%v %+v", err, edges)
	}
}

func TestCodeReviewGraph(t *testing.T) {
	sc := setup(t, map[string]string{
		"a/go.mod":    "module a\n",
		"a/main.go":   "package main\n",
		"b/go.mod":    "module b\n",
		"b/client.go": "package b\n",
	})
	root := sc.Roots[0].Path
	dbPath := filepath.Join(t.TempDir(), "graph.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE nodes (id INTEGER PRIMARY KEY, kind TEXT, name TEXT, qualified_name TEXT UNIQUE, file_path TEXT)`,
		`CREATE TABLE edges (id INTEGER PRIMARY KEY, kind TEXT, source_qualified TEXT, target_qualified TEXT, file_path TEXT, line INTEGER, confidence REAL)`,
		`INSERT INTO nodes(kind,name,qualified_name,file_path) VALUES ('Function','main','a/main.go::main','` + filepath.Join(root, "a/main.go") + `'),
		  ('Function','Get','b/client.go::Get','` + filepath.Join(root, "b/client.go") + `')`,
		`INSERT INTO edges(kind,source_qualified,target_qualified,file_path,line,confidence) VALUES
		  ('CALLS','a/main.go::main','b/client.go::Get','` + filepath.Join(root, "a/main.go") + `',7,1.0),
		  ('TESTED_BY','a/main.go::main','b/client.go::Get','` + filepath.Join(root, "a/main.go") + `',1,1.0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	b, err := CodeReviewGraph{Files: []string{dbPath}}.Read(context.Background(), sc)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Evidence) != 1 || b.Evidence[0].From != "a" || b.Evidence[0].To != "b" || b.Evidence[0].Kind != model.Inferred || b.Evidence[0].Line != 7 {
		t.Fatalf("%+v %v", b.Evidence, b.Warnings)
	}
}
