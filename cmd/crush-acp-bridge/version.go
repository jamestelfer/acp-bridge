package main

import (
	"regexp"
	"runtime/debug"
	"strings"

	"github.com/jamestelfer/crush-acp-bridge/internal/buildinfo"
)

// Build metadata, injected with
// -ldflags "-X main.version=… -X main.release=… -X main.commit=… -X main.date=…".
// `just build` and the GoReleaser snapshot build set version to the contents
// of version.txt plus "+dev.<short commit>"; a GoReleaser release build sets it
// to the tag's version and release to "true". For plain `go build`/`go install`
// these stay empty and build() derives a value from the embedded build info.
var (
	version = ""
	release = ""
	commit  = ""
	date    = ""
)

// build describes this binary. Its Version is never empty.
func build() buildinfo.Info {
	if version != "" {
		return buildinfo.Info{Version: version, Release: release == "true"}
	}
	return fallbackBuild(debug.ReadBuildInfo())
}

// skillPath is where the diagnosis skill lives in the repository.
const skillPath = ".agents/skills/diagnose-crush-acp-bridge/SKILL.md"

// skillURL links to the diagnosis skill as it was at this build: a release at
// its own tag, anything else on main, where the skill for unreleased code is.
func skillURL(b buildinfo.Info) string {
	ref := "main"
	if b.Release {
		ref = "v" + b.Version
	}
	return "https://github.com/jamestelfer/crush-acp-bridge/blob/" + ref + "/" + skillPath
}

// versionText is the `--version` output: the version, then the commit and
// build date when they were injected. It is never empty, because urfave/cli
// only wires the built-in --version flag when Command.Version is set.
func versionText(b buildinfo.Info) string {
	v := b.Version
	if commit != "" {
		v += " (" + commit
		if date != "" {
			v += ", " + date
		}
		v += ")"
	}
	return v
}

// releaseTag matches a release module version: vX.Y.Z with no prerelease or
// build metadata. Go pseudo-versions and "+dirty" builds carry one or the
// other, so they never match.
var releaseTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// fallbackBuild derives the build from the build info Go embeds when no
// ldflags were applied. `go install …@vX.Y.Z` records the tag as the main
// module's version, which makes it a release.
func fallbackBuild(info *debug.BuildInfo, ok bool) buildinfo.Info {
	if !ok {
		return buildinfo.Info{Version: "(devel)"}
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return buildinfo.Info{Version: strings.TrimPrefix(v, "v"), Release: releaseTag.MatchString(v)}
	}
	var rev string
	var modified bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if rev == "" {
		return buildinfo.Info{Version: "(devel)"}
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if modified {
		rev += "-dirty"
	}
	return buildinfo.Info{Version: rev}
}
