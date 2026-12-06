package live_test

import (
	"path/filepath"
	"strings"
)

// outsideRoots reports whether path lies outside every root. Both are resolved
// through symlinks as far as they exist (macOS's /tmp is /private/tmp), and a
// relative path is taken to be inside the first root, which is where Crush runs
// a tool.
func outsideRoots(roots []string, path string) bool {
	if len(roots) == 0 {
		return true
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(roots[0], path)
	}
	path = resolveExisting(filepath.Clean(path))
	for _, root := range roots {
		rel, err := filepath.Rel(resolveExisting(root), path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
	}
	return true
}

// resolveExisting resolves symlinks in the longest existing prefix of path and
// keeps the rest as given, so a file that does not exist yet still resolves.
func resolveExisting(path string) string {
	rest := ""
	for p := path; ; p = filepath.Dir(p) {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		if filepath.Dir(p) == p {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}
