package diag_test

import (
	"bytes"
	"context"
	"log/slog"
	"sync"

	"github.com/jamestelfer/crush-acp-bridge/internal/diag"
	"github.com/jamestelfer/crush-acp-bridge/internal/diag/diagtest"
)

// loggerOf returns a logger that writes to the capture, for ordinary log calls.
func loggerOf(_ context.Context, rec *diagtest.Capture) *slog.Logger {
	return diag.NewLogger(rec, slog.LevelDebug)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
