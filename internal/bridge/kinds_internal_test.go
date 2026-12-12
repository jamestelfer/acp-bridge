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
		entry := updateKinds[k]
		switch k.Scope() {
		case translate.WorkspaceScope:
			assert.NotNil(t, entry.workspace, "kind %s is not handled", k)
			assert.Nil(t, entry.live, "kind %s names no session to show it in", k)
		default:
			assert.NotNil(t, entry.live, "kind %s is not shown", k)
			assert.NotZero(t, entry.child, "kind %s does not say what becomes of a subagent's", k)
			assert.Nil(t, entry.workspace, "kind %s names a session", k)
		}
	}
}

// A turn another Crush client runs is seen to start when it asks the user, even
// when the events before the request were missed.
func TestAskingTheUserShowsATurnUnderWay(t *testing.T) {
	t.Parallel()
	assert.True(t, isTurnWork(translate.Update{Kind: translate.PermissionRequested}))
	assert.True(t, isTurnWork(translate.Update{Kind: translate.QuestionAsked}))
	assert.False(t, isTurnWork(translate.Update{Kind: translate.PermissionResolved}))
	assert.False(t, isTurnWork(translate.Update{Kind: translate.TurnEnded}))
}
