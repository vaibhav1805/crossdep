package main

import (
	"runtime/debug"
	"strings"
)

// currentVersion is the version that `crossdep version` prints and the MCP
// server reports.
func currentVersion() string {
	info, ok := debug.ReadBuildInfo()
	return buildVersion(version, info, ok)
}

// buildVersion picks the version to report.
//
//   - A release build sets ldflag to the tag without its leading "v"
//     (GoReleaser's {{ .Version }}), and that wins.
//   - `go install .../cmd/crossdep@v0.2.1` leaves ldflag at "dev" but records
//     the module version (v0.2.1, or a pseudo-version for @main) in the build
//     info; that is reported without the leading "v", so both kinds of
//     binary print the same thing for the same tag.
//   - A build from a local git checkout gets a version Go works out from the
//     tags (v0.2.1, a pseudo-version, "+dirty" for edited files), handled as
//     above. Without git, or with a toolchain that doesn't stamp it, the
//     version is "(devel)"; that is reported as "dev", plus the short commit
//     and ".dirty" when the build info carries them.
func buildVersion(ldflag string, info *debug.BuildInfo, ok bool) string {
	if ldflag != "" && ldflag != "dev" {
		return strings.TrimPrefix(ldflag, "v")
	}
	if !ok || info == nil {
		return "dev"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return strings.TrimPrefix(v, "v")
	}
	var rev string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	out := "dev+" + rev
	if dirty {
		out += ".dirty"
	}
	return out
}
