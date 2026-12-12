package readers

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/vaibhav1805/crossdep/internal/scope"
)

// TestMonitoring reads Grafana datasources and Prometheus scrape targets (issue 7).
func TestMonitoring(t *testing.T) {
	root := t.TempDir()
	put(t, filepath.Join(root, "src", "grafana", "provisioning", "datasources", "default.yaml"),
		"apiVersion: 1\ndatasources:\n  - name: Prometheus\n    url: http://prometheus:9090\n  - name: Jaeger\n    url: http://jaeger:16686/jaeger/ui\n  - name: Local\n    url: http://localhost:3000\n")
	put(t, filepath.Join(root, "docker", "prometheus", "Dockerfile"), "FROM prom/prometheus\n")
	put(t, filepath.Join(root, "docker", "prometheus", "prometheus.yml"),
		"scrape_configs:\n- job_name: self\n  static_configs:\n  - targets: ['localhost:9090']\n- job_name: vets\n  static_configs:\n  - targets: ['vets-service:8083', 'visits-service:8082']\n")
	sc, err := scope.New([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Monitoring{}.Read(context.Background(), sc)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range b.Evidence {
		got[e.From+"->"+e.To] = true
	}
	for _, want := range []string{"grafana->prometheus", "grafana->jaeger", "prometheus->vets-service", "prometheus->visits-service"} {
		if !got[want] {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	if len(got) != 4 {
		t.Errorf("want 4 links, got %v", got)
	}
}

func put(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
