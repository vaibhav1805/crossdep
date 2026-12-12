package main

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestBuildVersion(t *testing.T) {
	mod := func(v string, settings ...debug.BuildSetting) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Path: "github.com/vaibhav1805/crossdep", Version: v}, Settings: settings}
	}
	rev := debug.BuildSetting{Key: "vcs.revision", Value: "267cfb50144035619df890fcec26e6bfe6f1be9e"}
	clean := debug.BuildSetting{Key: "vcs.modified", Value: "false"}
	dirty := debug.BuildSetting{Key: "vcs.modified", Value: "true"}

	cases := []struct {
		name   string
		ldflag string
		info   *debug.BuildInfo
		ok     bool
		want   string
	}{
		{"release build", "0.2.1", mod("(devel)"), true, "0.2.1"},
		{"release build with v", "v0.2.1", mod("(devel)"), true, "0.2.1"},
		{"release flag wins over module", "0.2.1", mod("v0.1.0"), true, "0.2.1"},
		{"go install at a tag", "dev", mod("v0.2.1"), true, "0.2.1"},
		{"local checkout with edits, tagged", "dev", mod("v0.2.1+dirty"), true, "0.2.1+dirty"},
		{"go install at main", "dev", mod("v0.2.2-0.20261212071617-267cfb501440"), true, "0.2.2-0.20261212071617-267cfb501440"},
		{"local checkout", "dev", mod("(devel)", rev, clean), true, "dev+267cfb501440"},
		{"local checkout with edits", "dev", mod("(devel)", rev, dirty), true, "dev+267cfb501440.dirty"},
		{"no vcs info", "dev", mod("(devel)"), true, "dev"},
		{"empty module version", "dev", mod(""), true, "dev"},
		{"no build info", "dev", nil, false, "dev"},
		{"empty ldflag", "", mod("v0.2.1"), true, "0.2.1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := buildVersion(c.ldflag, c.info, c.ok); got != c.want {
				t.Fatalf("buildVersion(%q) = %q, want %q", c.ldflag, got, c.want)
			}
		})
	}
}

// The test binary is built from a checkout, so it must never print the
// release placeholder with a stray "v" or an empty version.
func TestCurrentVersionIsNeverEmpty(t *testing.T) {
	v := currentVersion()
	if v == "" || strings.HasPrefix(v, "v") {
		t.Fatalf("currentVersion() = %q", v)
	}
}
