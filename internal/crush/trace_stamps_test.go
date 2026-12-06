package crush_test

import (
	"bufio"
	"encoding/json/v2"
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

// A trace whose root session never names a run it ended cannot test run matching.
// The two traces of another client's prompt carry none by design; report turns
// and a subagent's own runs carry none either, so one named run is the rule.
var withoutRunIDs = map[string]bool{
	"subagents/collide-report-fold.sse": true,
	"subagents/collide-report-turn.sse": true,
}

func TestEveryTraceNamesARunThatEnded(t *testing.T) {
	root := filepath.Join("..", "..", "testdata")
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".sse") {
			return err
		}
		name := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		t.Run(name, func(t *testing.T) {
			f, err := os.Open(path)
			require.NoError(t, err)
			defer func() { _ = f.Close() }()
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
			ended, named := 0, 0
			for sc.Scan() {
				data, ok := strings.CutPrefix(sc.Text(), "data: ")
				if !ok {
					continue
				}
				var ev struct {
					Type    string `json:"type"`
					Payload struct {
						Payload struct {
							SessionID string `json:"session_id"`
							RunID     string `json:"run_id"`
						} `json:"payload"`
					} `json:"payload"`
				}
				if json.Unmarshal([]byte(data), &ev) != nil || ev.Type != "run_complete" {
					continue
				}
				if strings.Contains(ev.Payload.Payload.SessionID, "$$") {
					continue // a subagent's run: Crush gives those no run_id
				}
				ended++
				if ev.Payload.Payload.RunID != "" {
					named++
				}
			}
			require.NoError(t, sc.Err())
			if withoutRunIDs[name] {
				assert.Zero(t, named, "an exception that now carries run_id: remove it from the list")
				return
			}
			require.NotZero(t, ended, "no run_complete in the root session")
			assert.NotZero(t, named, "no root run_complete names its run")
		})
		return nil
	}), "a trace in a new subdirectory is checked too")
}
