package readers

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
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
		"a/go.mod":    "module example.com/a\n",
		"a/main.go":   "package main\n\nimport \"example.com/b\"\n",
		"b/go.mod":    "module example.com/b\n",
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

// Code graphs that resolve calls by name link classes that only share a
// name, and every service links into a shared library. Neither is a service
// dependency.
func TestCodeLinkCheck(t *testing.T) {
	sc := setup(t, map[string]string{
		"common/pom.xml": `<project><parent><artifactId>root</artifactId></parent><artifactId>common</artifactId></project>`,
		"common/src/main/java/org/common/Seat.java": "package org.common;\nclass Seat {}\n",
		"travel/pom.xml":    `<project><artifactId>travel</artifactId><dependencies><dependency><artifactId>common</artifactId></dependency></dependencies></project>`,
		"travel/Dockerfile": "FROM x\n",
		"travel/src/main/java/travel/TravelController.java":      "package travel;\nimport org.common.Seat;\nimport travel.service.TravelService;\nclass TravelController {}\n",
		"travel/src/main/java/travel/service/TravelService.java": "package travel.service;\ninterface TravelService {}\n",
		"travel2/pom.xml":    `<project><artifactId>travel2</artifactId></project>`,
		"travel2/Dockerfile": "FROM x\n",
		"travel2/src/main/java/travel2/service/TravelService.java": "package travel2.service;\ninterface TravelService {}\n",
		"orders/pom.xml":    `<project><artifactId>orders</artifactId></project>`,
		"orders/Dockerfile": "FROM x\n",
		"orders/src/main/java/orders/OrderClient.java": "package orders;\nclass OrderClient {}\n",
		"travel/README.md": "see ../orders/README.md\n",
		"orders/README.md": "orders\n",
	})
	root := sc.Roots[0].Path
	p := func(rel string) string { return filepath.Join(root, rel) }
	lc := newLinkCheck(sc)
	if _, ok := lc.libs["common"]; !ok {
		t.Fatalf("common should be a library: %v", lc.libs)
	}
	if _, ok := lc.libs["travel2"]; ok {
		t.Fatal("travel2 ships an image and nobody builds against it")
	}
	svc := func(n string) *scope.Service { return serviceNamed(sc, n) }
	caller := p("travel/src/main/java/travel/TravelController.java")
	if lc.accept(svc("travel"), svc("common"), caller, p("common/src/main/java/org/common/Seat.java")) {
		t.Error("a link into a shared library must not be a service edge")
	}
	if lc.accept(svc("travel"), svc("travel2"), caller, p("travel2/src/main/java/travel2/service/TravelService.java")) {
		t.Error("TravelService in travel2 is not imported by travel: a name-only match")
	}
	if lc.accept(svc("travel"), svc("orders"), p("travel/README.md"), p("orders/README.md")) {
		t.Error("README to README is not a call")
	}
	// The caller imports the callee's class: a real link.
	if err := os.WriteFile(caller, []byte("package travel;\nimport travel2.service.TravelService;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lc2 := newLinkCheck(sc)
	if !lc2.accept(svc("travel"), svc("travel2"), caller, p("travel2/src/main/java/travel2/service/TravelService.java")) {
		t.Error("an imported class is a real link")
	}
	if s := lc.summary(); !strings.Contains(s, "shared libraries (common)") || !strings.Contains(s, "only by name") || !strings.Contains(s, "non-code") {
		t.Errorf("summary: %s", s)
	}
}

func TestImportChecksPerLanguage(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	lc := &linkCheck{text: map[string]string{}, pkg: map[string]string{}}
	cases := []struct {
		name           string
		caller, callee string
		want           bool
	}{
		{"go import", write("a/main.go", "import (\n\t\"example.com/b/store\"\n)\n"), write("b/store/db.go", "package store\n"), true},
		{"go no import", write("a/other.go", "package main\n"), write("b/store/db2.go", "package store\n"), false},
		{"python from", write("p/app.py", "from shared.tools import get_cart\n"), write("s/shared/tools.py", "def get_cart(): pass\n"), true},
		{"python none", write("p/app2.py", "import os\n"), write("s/shared/tools2.py", "x=1\n"), false},
		{"js require", write("j/index.js", "const c = require('../lib/client')\n"), write("k/lib/client.js", "module.exports={}\n"), true},
		{"ts none", write("j/app.ts", "import x from 'react'\n"), write("k/lib/client2.ts", "export {}\n"), false},
		{"cs using", write("c/A.cs", "using Shop.Cart;\n"), write("d/Cart.cs", "namespace Shop.Cart\n{}\n"), true},
		{"cs framework namespace", write("c/G.cs", "global using Microsoft.Extensions.Hosting;\n"), write("d/HostExt.cs", "namespace Microsoft.Extensions.Hosting;\n"), false},
		{"java wildcard", write("j/A.java", "import org.x.*;\n"), write("k/B.java", "package org.x;\n"), true},
		{"rust unchecked", write("r/a.rs", "fn main(){}\n"), write("r2/b.rs", "fn b(){}\n"), true},
	}
	for _, c := range cases {
		if got := lc.imports(c.caller, c.callee); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
