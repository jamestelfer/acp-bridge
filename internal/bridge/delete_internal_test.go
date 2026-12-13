package bridge

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Only a listing begun after the deletion shows that the session is there again.
// One begun before it may have been read first, and would bring late events back.
func TestDeletedSessionCountsAgainOnlyOnceALaterListingShowsIt(t *testing.T) {
	t.Parallel()
	var d deletedSessions
	before := d.seq
	d.add("root", "root", "child")

	assert.False(t, d.restore("root", before))
	assert.True(t, d.adopt("grandchild", "child"), "a subagent that starts after the deletion")

	assert.True(t, d.restore("root", d.seq))
	for _, id := range []string{"root", "child", "grandchild"} {
		assert.False(t, d.has(id), id)
	}
	assert.Empty(t, d.order)
}
