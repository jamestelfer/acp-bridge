package bridge

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/coder/acp-go-sdk"
)

// sender writes a directory's updates to the editor in the order they were
// queued, outside trMu: an editor that is slow to read delays the updates that
// follow it, and nothing else. The queue is in memory and unbounded; the
// editor's own pace bounds it, as the directory lock did.
type sender struct {
	mu      sync.Mutex
	queue   []func()
	running bool // a goroutine is draining the queue
	warned  bool // the queue has been reported as deep
}

// deepQueue is the queue length at which a directory's backlog is reported: an
// editor that has stopped reading.
const deepQueue = 1024

// later queues f to run after everything queued before it, and reports whether
// this is the first time the queue has reached deepQueue. The queue's goroutine
// runs while there is work and exits when it is empty.
func (q *sender) later(f func()) (deep bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.queue = append(q.queue, f)
	if !q.running {
		q.running = true
		go q.drain()
	}
	if len(q.queue) >= deepQueue && !q.warned {
		q.warned = true
		return true
	}
	return false
}

func (q *sender) drain() {
	for {
		q.mu.Lock()
		if len(q.queue) == 0 {
			q.queue, q.running = nil, false
			q.mu.Unlock()
			return
		}
		f := q.queue[0]
		q.queue[0] = nil
		q.queue = q.queue[1:]
		q.mu.Unlock()
		f()
	}
}

// flush returns once everything queued before the call has been written, or
// done closes first.
func (q *sender) flush(done <-chan struct{}) {
	reached := make(chan struct{})
	q.later(func() { close(reached) })
	select {
	case <-reached:
	case <-done:
	}
}

// enqueue queues write in the directory the session sid is in, and reports
// whether the bridge tracks the session; deep is as for sender.later. The lookup
// and the queueing are one step under mu, which a drop takes to remove the
// session, so nothing is queued for it afterwards.
func (a *Agent) enqueue(sid string, write func()) (deep, tracked bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[sid]
	if s == nil {
		return false, false
	}
	w := a.workspaces[s.cwd]
	if w == nil {
		return false, false
	}
	return w.out.later(write), true
}

// flush waits, up to ReplyWait, for the updates already queued for cwd to be
// written. A response, or a request to the editor, that must follow them calls
// it. It does not stop when ctx does: a prompt that session/cancel cancelled
// still answers after its last updates.
func (a *Agent) flush(ctx context.Context, cwd string) {
	w := a.dir(cwd)
	if w == nil {
		return
	}
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timing.ReplyWait)
	defer cancel()
	done := make(chan struct{})
	go func() {
		select {
		case <-wait.Done():
		case <-a.editor.conn.Done():
		}
		close(done)
	}()
	w.out.flush(done)
	if wait.Err() != nil {
		a.log.WarnContext(ctx, "editor writes not finished in time", "cwd", cwd, "waited", a.timing.ReplyWait)
	}
}

// send queues a session update for the editor on the span ctx carries, which
// the sender's stamp carries to the diagnostic file. A failure is logged and
// does not stop the updates behind it: later ones may still get through.
func (a *Agent) send(ctx context.Context, sid acp.SessionId, update acp.SessionUpdate) {
	a.sendBuilt(ctx, sid, nil, func() acp.SessionUpdate { return update })
}

// sendBuilt is send for an update that build makes as it is written, so one
// drawn from the session's state carries that state as the editor receives
// it, not as it was when queued. guard, when set, is held from building the
// update until it is written.
//
// An update for a session the bridge does not track is discarded: the session
// was dropped after the caller looked it up, and no more updates are queued for
// it. sendBuilt never writes to the editor itself, so it is safe under trMu.
func (a *Agent) sendBuilt(ctx context.Context, sid acp.SessionId, guard sync.Locker, build func() acp.SessionUpdate) {
	// The write may run after the request that queued it has returned, which
	// ends ctx; the update is still owed to the editor.
	ctx = context.WithoutCancel(ctx)
	write := func() {
		if guard != nil {
			guard.Lock()
			defer guard.Unlock()
		}
		if err := a.editor.SessionUpdate(ctx, acp.SessionNotification{SessionId: sid, Update: build()}); err != nil {
			a.log.WarnContext(ctx, "session update not delivered", "session_id", string(sid), "error", err)
		}
	}
	deep, tracked := a.enqueue(string(sid), write)
	if !tracked {
		a.log.DebugContext(ctx, "session update discarded: the session is no longer tracked", "session_id", string(sid))
		return
	}
	if deep {
		a.log.WarnContext(ctx, "editor writes are queueing up: the editor is not reading", "session_id", string(sid), "queued", deepQueue)
	}
}

// eventHandled runs afterEvent behind the updates the event queued.
func (a *Agent) eventHandled(w *workspace) {
	if a.afterEvent != nil {
		w.out.later(a.afterEvent)
	}
}

// flushAll waits, up to ReplyWait for all of them together, for every
// directory's queued updates to be written before the bridge exits. Unlike
// flush, it waits after the editor's connection has closed too: an editor that
// closed only stdin still reads, and nothing writes the updates once the bridge
// is gone.
func (a *Agent) flushAll(ctx context.Context) {
	a.mu.Lock()
	dirs := slices.Collect(maps.Values(a.workspaces))
	a.mu.Unlock()
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timing.ReplyWait)
	defer cancel()
	for _, w := range dirs {
		w.out.flush(wait.Done())
	}
	if wait.Err() != nil {
		a.log.WarnContext(ctx, "editor writes not finished before the exit", "waited", a.timing.ReplyWait)
	}
}
