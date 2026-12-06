package bridge

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSenderReportsADeepQueueOnce(t *testing.T) {
	var q sender
	release := make(chan struct{})
	block := func() { <-release }
	defer close(release)

	var deep []int
	for i := 1; i <= deepQueue+10; i++ {
		if q.later(block) {
			deep = append(deep, i)
		}
	}

	assert.Len(t, deep, 1, "reported once")
}
