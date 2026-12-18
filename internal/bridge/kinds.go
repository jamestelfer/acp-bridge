package bridge

import (
	"context"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// showFunc shows an update in s, the session sid that the update names. ctx is
// the span the update belongs to; a tool call has a span of its own.
type showFunc func(a *Agent, ctx context.Context, s *session, sid acp.SessionId, u *translate.Update)

// updateKind is what the bridge does with one kind of update. An update that
// concerns the workspace has workspace alone; the rest is for one session's.
type updateKind struct {
	// live handles an update of the event stream, or one that catches up on a
	// lost stream or attaches to a stored session.
	live showFunc
	// replay shows an update of a loaded session's history. It neither reads
	// nor changes turn state. It is nil for a kind that asks or ends something
	// in a turn now over, and for one read from the session's record, which
	// attachRecord sends.
	replay showFunc
	// settle is the part of live that changes the turn, for an update that a
	// session/load in progress is to show (loadWindow), or that one has shown
	// already (translate.Update.Replayed). It reports whether the
	// editor is to be shown the update. It is nil when live changes nothing.
	// Only a kind with a replay has one: the others stay live during a load.
	settle func(a *Agent, s *session, u *translate.Update) (show bool)
	// child says what becomes of a subagent's update.
	child childPolicy
	// turnWork is set when the update shows that a turn is under way.
	turnWork bool
	// workspace handles an update that names no session, for the directory of
	// w. ctx is the span of its event. The caller holds w.trMu, so it starts
	// any Crush call in a goroutine.
	workspace func(a *Agent, ctx context.Context, w *workspace, u *translate.Update)
}

// updateKinds has an entry for every translate.Kind. translate's own table
// says how each is read from Crush.
var updateKinds = map[translate.Kind]updateKind{
	// A subagent's report carries its result, so its text is not shown.
	translate.MessageChunk: {live: showMessage, replay: showMessage, child: drop, turnWork: true},
	translate.ThoughtChunk: {live: showThought, replay: showThought, child: drop, turnWork: true},
	translate.UserChunk:    {live: (*Agent).showUserChunk, replay: showUserText, settle: settleUserChunk, child: drop, turnWork: true},

	translate.ToolCallStarted: {live: (*Agent).startToolCall, replay: (*Agent).showToolStart, settle: settleToolStart, child: relayWhenShown, turnWork: true},
	translate.ToolCallInput:   {live: (*Agent).toolCallInput, replay: (*Agent).replayToolInput, child: relayWhenShown, turnWork: true},
	// Crush stores no progress, so there is none to replay.
	translate.ToolCallProgress: {live: (*Agent).showLiveOutput, child: updateShownCall, turnWork: true},
	translate.ToolCallFinished: {live: (*Agent).finishToolCall, replay: (*Agent).replayToolResult, settle: settleToolResult, child: finishShownCall, turnWork: true},
	translate.SubagentReported: {live: (*Agent).showReport, replay: (*Agent).renderReport, settle: settleReport, child: relayWhenShown},

	translate.PermissionRequested: {live: askForPermission, child: askInRoot, turnWork: true},
	translate.PermissionResolved:  {live: (*Agent).permissionResolved, child: settleInRoot},
	translate.QuestionAsked:       {live: (*Agent).askQuestions, child: drop, turnWork: true},
	translate.QuestionResolved:    {live: withdrawBatch, child: drop},

	translate.TurnEnded:    {live: (*Agent).endRootTurn, child: drop},
	translate.RunCompleted: {live: completeRun, child: drop},

	translate.CompactionStarted: {live: (*Agent).followCompaction, replay: (*Agent).showCompaction, settle: settleCompaction, child: drop},
	translate.CompactionChunk:   {live: (*Agent).followCompaction, replay: (*Agent).showCompaction, settle: settleCompaction, child: drop},
	translate.CompactionEnded:   {live: (*Agent).followCompaction, replay: (*Agent).showCompaction, settle: settleCompaction, child: drop},

	// A subagent's title and plan are not the root's, and Crush rolls a
	// subagent's cost up into its parent's.
	translate.SessionInfoChanged: {live: showTitle, child: drop},
	translate.UsageUpdated:       {live: showUsage, child: drop},
	translate.PlanUpdated:        {live: (*Agent).showPlan, child: drop},

	translate.CommandsChanged: {workspace: reloadCommands},
}

func showMessage(a *Agent, ctx context.Context, _ *session, sid acp.SessionId, u *translate.Update) {
	a.send(ctx, sid, acp.UpdateAgentMessageText(u.Text))
}

func showThought(a *Agent, ctx context.Context, _ *session, sid acp.SessionId, u *translate.Update) {
	a.send(ctx, sid, acp.UpdateAgentThoughtText(u.Text))
}

func showUserText(a *Agent, ctx context.Context, _ *session, sid acp.SessionId, u *translate.Update) {
	a.send(ctx, sid, acp.UpdateUserMessageText(u.Text))
}

func showTitle(a *Agent, ctx context.Context, _ *session, sid acp.SessionId, u *translate.Update) {
	a.send(ctx, sid, sessionInfo(u))
}

func showUsage(a *Agent, ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	a.sendUsage(ctx, s, sid, usage{u.Used, u.Cost})
}

func askForPermission(a *Agent, _ context.Context, s *session, _ acp.SessionId, u *translate.Update) {
	a.requestPermission(s, u)
}

func withdrawBatch(_ *Agent, _ context.Context, s *session, _ acp.SessionId, u *translate.Update) {
	s.withdrawQuestions(func(k *ask) bool { return k.id == u.BatchID })
}

func completeRun(a *Agent, ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	a.runCompleted(ctx, s, string(sid), u)
}

func reloadCommands(a *Agent, ctx context.Context, w *workspace, _ *translate.Update) {
	go a.config.refreshCommands(ctx, w.cwd) //nolint:contextcheck // detached on the event's span
}
