package readers

import (
	"strings"
	"testing"
)

func TestTestComposeFiles(t *testing.T) {
	for name, want := range map[string]bool{
		"docker-compose.test.yml":        true,
		"docker-compose-e2e.yaml":        true,
		"compose.ci.yml":                 true,
		"docker-compose.integration.yml": true,
		"docker-compose.yml":             false,
		"docker-compose.override.yml":    false,
		"docker-compose-load.yaml":       false,
		"docker-compose.logging.yml":     false,
		"compose.circleci.yml":           false,
	} {
		base := strings.TrimSuffix(strings.TrimSuffix(name, ".yml"), ".yaml")
		if got := testCompose.MatchString(base); got != want {
			t.Errorf("%s: test compose = %v, want %v", name, got, want)
		}
	}
}

func TestExampleCodeIsNotACall(t *testing.T) {
	for rel, want := range map[string]bool{
		"examples/demo.py":           true,
		"docs/example/client.go":     true,
		"samples/basic/main.go":      true,
		"src/checkout/main.go":       false,
		"src/exampleservice/main.go": false,
	} {
		if got := isTestPath(rel); got != want {
			t.Errorf("%s: skipped = %v, want %v", rel, got, want)
		}
	}
}
