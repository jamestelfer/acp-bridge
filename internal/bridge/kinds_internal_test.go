package bridge

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// A kind added to translate without its entry in updateKinds fails here,
// rather than being dropped in silence.
func TestEveryUpdateKindHasABridgeEntry(t *testing.T) {
	t.Parallel()
	for _, k := range translate.Kinds() {
		entry, ok := updateKinds[k]
		if !assert.True(t, ok, "kind %s has no entry", k) || k.Scope() == translate.WorkspaceScope {
			continue
		}
		assert.NotNil(t, entry.live, "kind %s is not shown", k)
		assert.NotZero(t, entry.child, "kind %s does not say what becomes of a subagent's", k)
	}
	assert.Len(t, updateKinds, len(translate.Kinds()), "every entry is for a kind")
}
