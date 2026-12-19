package bridge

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

// TestTurnMachineStepBoundary enforces ADR 28's single coordinator entry point:
// production files in internal/bridge must not call .Step(...) directly outside
// turn_coord.go (which owns stepTurn and session.stepLocked) and turn_runner.go
// (which calls turnCoordinator.Step).
func TestTurnMachineStepBoundary(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	allowed := map[string]bool{
		"turn_coord.go":  true,
		"turn_runner.go": true,
	}

	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || allowed[name] {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)

		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Step" {
				return true
			}
			pos := fset.Position(call.Pos())
			assert.Fail(t, "direct .Step() call outside turn_coord.go; route through stepTurn or session.stepLocked",
				"%s:%d", pos.Filename, pos.Line)
			return true
		})
	}
}
