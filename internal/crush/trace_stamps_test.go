package crush_test

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

var releaseStamp = regexp.MustCompile(`^: crush-version (v\d+\.\d+\.\d+)$`)

// Every recorded trace says which Crush recorded it, and that Crush is a
// release the bridge supports: a trace from an older Crush describes events the
// bridge no longer has to read.
func TestEveryTraceIsStampedWithASupportedCrushRelease(t *testing.T) {
	root := filepath.Join("..", "..", "testdata")
	var paths []string
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".sse") {
			paths = append(paths, path)
		}
		return err
	}), "a trace in a new subdirectory is checked too")
	require.NotEmpty(t, paths)

	for _, path := range paths {
		t.Run(filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator))), func(t *testing.T) {
			f, err := os.Open(path)
			require.NoError(t, err)
			defer func() { _ = f.Close() }()
			sc := bufio.NewScanner(f)
			require.True(t, sc.Scan(), "empty trace")

			m := releaseStamp.FindStringSubmatch(sc.Text())

			require.NotNil(t, m, "line 1 is not a release stamp (': crush-version vX.Y.Z'): %.60q", sc.Text())
			assert.NoError(t, crush.CheckVersion(m[1]), "recorded on a Crush older than the minimum %s", crush.MinVersion)
		})
	}
}
