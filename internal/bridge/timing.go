package bridge

import "time"

// timing holds every duration the bridge waits for. The defaults are what
// production runs with; tests shorten them through the Agent's timing field.
type timing struct {
	// CleanupWait bounds how long Serve spends deleting empty sessions.
	CleanupWait time.Duration
	// ReplyWait bounds how long Serve waits, after the editor closes stdin,
	// for the requests it already sent to be answered. It also bounds each wait
	// for queued updates to be written, the last one before the exit included.
	ReplyWait time.Duration
	// CancelGrace bounds how long a held prompt waits, after session/cancel,
	// for Crush to end the cancelled runs before answering the editor anyway.
	// ACP expects a normal response with the cancelled stop reason, sent after
	// the updates Crush still has in flight.
	CancelGrace time.Duration
	// HoldQuiet is how long held work must look finished before the REST
	// check. A child's report follows its run_complete within 8–27 ms when it
	// starts a turn at once (08 Q1).
	HoldQuiet time.Duration
	// HoldLimit bounds a hold, or is zero for none.
	HoldLimit time.Duration
	// RestCheckWait bounds the REST check of a held prompt's sessions.
	RestCheckWait time.Duration
	// HandOffWait bounds how long a prompt waits for the held prompt it
	// replaces to answer.
	HandOffWait time.Duration
	// ResubscribeWait bounds the health check and catch-up of a resubscribe.
	ResubscribeWait time.Duration
	// ReconnectWait bounds how long a prompt waits for its directory to
	// reconnect.
	ReconnectWait time.Duration
	// ReconnectMin and ReconnectMax bound the backoff between attempts to
	// reopen a lost stream: the first retry is quick, as a dropped stream is
	// the common case; later ones wait up to ReconnectMax while the server
	// restarts.
	ReconnectMin, ReconnectMax time.Duration
	// RefreshWait bounds the re-read of the sessions' model options before a
	// mode change is shown to the directory; past it, the cached options are
	// shown.
	RefreshWait time.Duration
	// LearnTreeWait bounds the REST walk up from a child the bridge meets
	// before any event named its parent.
	LearnTreeWait time.Duration
	// FinishGrace bounds how long a prompt waits, after its run's
	// run_complete, for the finish of the message the run_complete names.
	// Crush flushes a run's messages before it publishes run_complete, but its
	// event fan-in does not keep the two in order, so the final message update
	// can arrive just after.
	FinishGrace time.Duration
	// LostRunQuiet is how long Crush must report a prompt's session idle, after
	// the event stream dropped and resumed, before the bridge takes the prompt's
	// run for one that ended in the gap. Crush also reports a session idle, with
	// the next prompt still queued, while the hooks that end a turn or precede a
	// compaction run. With Crush's default timeouts that is 62 s at most, when a
	// hook blocks a compaction and another ends the turn, or 92 s when the turn
	// also replies to an MCP channel. LostRunCheck is the time between the checks.
	LostRunQuiet, LostRunCheck time.Duration
	// GrantWait bounds how long the answer to a permission request may take to
	// reach Crush, counted from the moment the editor answers. The editor's own
	// time to decide is not bounded.
	GrantWait time.Duration
	// CatchUpWait bounds the work after a reconnect that reports the directory's
	// sessions to Crush and catches them up. The new event stream waits for it,
	// so a Crush that accepts the connection and then stalls cannot hold it for
	// ever; a prompt already waiting for the reconnect is released when it ends.
	CatchUpWait time.Duration
	// ModeTurnWait bounds how long a mode change, or a steer, whose turn has come
	// holds up the later ones of its directory or session while its handler has not started. A handler
	// starts at once unless the one for an earlier session/cancel still runs.
	ModeTurnWait time.Duration
	// ModeReadWait bounds a read of Crush's main agent, from waiting behind the
	// directory's mode changes to Crush's answer. Past it, the mode last recorded
	// stands. session/new, session/load and session/resume wait for the read.
	ModeReadWait time.Duration
	// SteerWait bounds the call that sends a steered message to Crush, and how
	// long a cancel, or the end of the prompt, waits for one on its way. It is
	// shorter than ReplyWait, so a disconnect still has time to cancel the run.
	SteerWait time.Duration
	// DeleteWait bounds how long session/delete waits for Crush to stop what the
	// session runs, and DeletePoll is the time between its checks. It covers
	// SteerWait, CancelGrace and the flush before the cancelled prompt answers.
	DeleteWait, DeletePoll time.Duration
}

func defaultTiming() timing {
	return timing{
		CleanupWait:     5 * time.Second,
		ReplyWait:       5 * time.Second,
		CancelGrace:     2 * time.Second,
		HoldQuiet:       400 * time.Millisecond,
		RestCheckWait:   5 * time.Second,
		HandOffWait:     5 * time.Second,
		ResubscribeWait: 5 * time.Second,
		ReconnectWait:   30 * time.Second,
		ReconnectMin:    100 * time.Millisecond,
		ReconnectMax:    5 * time.Second,
		RefreshWait:     5 * time.Second,
		LearnTreeWait:   5 * time.Second,
		FinishGrace:     time.Second,
		LostRunQuiet:    2 * time.Minute,
		LostRunCheck:    5 * time.Second,
		GrantWait:       10 * time.Second,
		CatchUpWait:     5 * time.Second,
		ModeTurnWait:    5 * time.Second,
		ModeReadWait:    2 * time.Second,
		SteerWait:       3 * time.Second,
		DeleteWait:      15 * time.Second,
		DeletePoll:      100 * time.Millisecond,
	}
}
