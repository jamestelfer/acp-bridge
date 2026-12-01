package main

import (
	"bytes"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/crush-acp-bridge/internal/buildinfo"
)

// setBuildVars replaces the ldflags-injected variables for one test.
func setBuildVars(t *testing.T, v, r, c, d string) {
	t.Helper()
	ov, or, oc, od := version, release, commit, date
	t.Cleanup(func() { version, release, commit, date = ov, or, oc, od })
	version, release, commit, date = v, r, c, d
}

func runVersion(t *testing.T) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run([]string{"crush-acp-bridge", "--version"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, exitOK, code, "stderr: %s", stderr.String())
	return stdout.String()
}

// A plain `go build` applies no ldflags but must still report a version, and
// is never a release.
func TestFallbackBuildIsAnUnreleasedBuildWithAVersion(t *testing.T) {
	setBuildVars(t, "", "", "", "")

	b := build()

	assert.NotEmpty(t, b.Version)
	assert.False(t, b.Release)
	assert.Equal(t, "crush-acp-bridge version "+b.Version+"\n", runVersion(t))
}

func TestUnreleasedBuildReportsTheCommittedVersionWithItsSuffix(t *testing.T) {
	setBuildVars(t, "0.1.0+dev.abc1234", "", "abc1234", "2026-08-30T00:00:00Z")

	assert.Equal(t, buildinfo.Info{Version: "0.1.0+dev.abc1234"}, build())
	assert.Equal(t, "crush-acp-bridge version 0.1.0+dev.abc1234 (abc1234, 2026-08-30T00:00:00Z)\n", runVersion(t))
}

func TestReleaseBuildReportsTheTagVersion(t *testing.T) {
	setBuildVars(t, "0.1.0", "true", "abc1234", "2026-08-30T00:00:00Z")

	assert.Equal(t, buildinfo.Info{Version: "0.1.0", Release: true}, build())
	assert.Equal(t, "crush-acp-bridge version 0.1.0 (abc1234, 2026-08-30T00:00:00Z)\n", runVersion(t))
}

func TestOnlyReleaseTrueMarksARelease(t *testing.T) {
	setBuildVars(t, "0.1.0+dev.abc1234", "false", "", "")

	assert.False(t, build().Release)
}

func TestFallbackBuildTreatsAReleaseTagModuleVersionAsARelease(t *testing.T) {
	cases := map[string]buildinfo.Info{
		"v0.1.0":                               {Version: "0.1.0", Release: true},
		"v1.12.30":                             {Version: "1.12.30", Release: true},
		"v0.2.0-rc.1":                          {Version: "0.2.0-rc.1"},
		"v0.0.0-20261201000000-3a54b2e1fcb8":   {Version: "0.0.0-20261201000000-3a54b2e1fcb8"},
		"v0.1.1-0.20261201000000-3a54b2e1fcb8": {Version: "0.1.1-0.20261201000000-3a54b2e1fcb8"},
		"v0.1.0+dirty":                         {Version: "0.1.0+dirty"},
		"v01.0.0":                              {Version: "01.0.0"},
	}
	for mod, want := range cases {
		t.Run(mod, func(t *testing.T) {
			info := &debug.BuildInfo{Main: debug.Module{Version: mod}}

			assert.Equal(t, want, fallbackBuild(info, true))
		})
	}
}

func TestFallbackBuildWithoutAModuleVersionIsUnreleased(t *testing.T) {
	devel := &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}, Settings: []debug.BuildSetting{
		{Key: "vcs.revision", Value: "3a54b2e1fcb860146d859533a0c7f051235cf620"},
		{Key: "vcs.modified", Value: "true"},
	}}

	assert.Equal(t, buildinfo.Info{Version: "3a54b2e1fcb8-dirty"}, fallbackBuild(devel, true))
	assert.Equal(t, buildinfo.Info{Version: "(devel)"}, fallbackBuild(&debug.BuildInfo{}, true))
	assert.Equal(t, buildinfo.Info{Version: "(devel)"}, fallbackBuild(nil, false))
}

func TestSkillURLPointsAtTheRefOfTheBuild(t *testing.T) {
	const base = "https://github.com/jamestelfer/crush-acp-bridge/blob/"
	const path = "/.agents/skills/diagnose-crush-acp-bridge/SKILL.md"
	tests := map[string]struct {
		build buildinfo.Info
		want  string
	}{
		"release":    {buildinfo.Info{Version: "0.4.2", Release: true}, base + "v0.4.2" + path},
		"unreleased": {buildinfo.Info{Version: "0.5.0+dev.3a54b2e"}, base + "main" + path},
		"go build":   {buildinfo.Info{Version: "(devel)"}, base + "main" + path},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, skillURL(tc.build))
		})
	}
}

func TestHelpLinksTheSkillAtTheBuildsRef(t *testing.T) {
	t.Run("unreleased", func(t *testing.T) {
		var stdout, stderr bytes.Buffer

		code := run([]string{"crush-acp-bridge", "--help"}, strings.NewReader(""), &stdout, &stderr)

		require.Equal(t, exitOK, code)
		assert.Contains(t, stdout.String(), "/blob/main/.agents/skills/diagnose-crush-acp-bridge/SKILL.md")
	})
	t.Run("release", func(t *testing.T) {
		oldVersion, oldRelease := version, release
		version, release = "1.2.3", "true"
		t.Cleanup(func() { version, release = oldVersion, oldRelease })
		var stdout, stderr bytes.Buffer

		code := run([]string{"crush-acp-bridge", "--help"}, strings.NewReader(""), &stdout, &stderr)

		require.Equal(t, exitOK, code)
		assert.Contains(t, stdout.String(), "/blob/v1.2.3/.agents/skills/diagnose-crush-acp-bridge/SKILL.md")
	})
}
