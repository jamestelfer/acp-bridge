package live_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOutsideRootsConfinesWritesToTheProject(t *testing.T) {
	project := t.TempDir()
	other := t.TempDir()
	outside := t.TempDir()
	symlinked := os.Symlink(outside, filepath.Join(project, "escape")) == nil // not on Windows without Developer Mode
	roots := []string{project, other}

	tests := map[string]struct {
		path string
		want bool
	}{
		"a new file in the project":      {filepath.Join(project, "memo.txt"), false},
		"a file in a new subdirectory":   {filepath.Join(project, "a", "b", "c.txt"), false},
		"the project itself":             {project, false},
		"a second registered project":    {filepath.Join(other, "x.txt"), false},
		"a relative path":                {"notes.txt", false},
		"a relative path that climbs":    {"../notes.txt", true},
		"a sibling with the same prefix": {project + "-evil/x.txt", true},
		"the temp directory above":       {filepath.Join(filepath.Dir(project), "x.txt"), true},
		"a symlink out of the project":   {filepath.Join(project, "escape", "x.txt"), true},
		"another absolute directory":     {filepath.Join(outside, ".trash", "1", "memo.txt"), true},
		"a dot-dot that returns":         {filepath.Join(project, "a", "..", "b.txt"), false},
		"a dot-dot that leaves":          {filepath.Join(project, "..", "b.txt"), true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(tc.path, "escape") && !symlinked {
				t.Skip("cannot create a symlink here")
			}
			assert.Equal(t, tc.want, outsideRoots(roots, tc.path))
		})
	}
	assert.True(t, outsideRoots(nil, filepath.Join(project, "x.txt")), "no registered project: nothing is inside")
}
