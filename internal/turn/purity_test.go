package turn_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// internal/turn is a pure, single-threaded leaf package: no goroutines, no
// channels, and no imports of other packages in this module.
func TestTurnPurity(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)

		for _, imp := range f.Imports {
			assert.NotContains(t, imp.Path.Value, "github.com/jamestelfer/acp-bridge/", "%s imports %s", name, imp.Path.Value)
		}

		ast.Inspect(f, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.GoStmt:
				pos := fset.Position(node.Pos())
				assert.Fail(t, "goroutine forbidden in internal/turn", "%s:%d", pos.Filename, pos.Line)
			case *ast.ChanType:
				pos := fset.Position(node.Pos())
				assert.Fail(t, "channel forbidden in internal/turn", "%s:%d", pos.Filename, pos.Line)
			}
			return true
		})
	}
}
