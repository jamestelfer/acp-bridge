package bridge

import (
	"context"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// showFunc shows an update in s, the session sid that the update names. ctx is
// the span the update belongs to; a tool call has a span of its own.
type showFunc func(a *Agent, ctx context.Context, s *session, sid acp.SessionId, u *translate.Update)

// updateKind is what the bridge does with one kind of update.
type updateKind struct {
	// live handles an update of the event stream, or one that catches up on a
	// lost stream or attaches to a stored session.
	live showFunc
	// replay shows an update of a loaded session's history. It neither reads
	// nor changes turn state. It is nil for a kind that a history does not
	// show: the turn it belonged to is over.
	replay showFunc
	// turnWork is set when the update shows that a turn is under way.
	turnWork bool
}

// updateKinds has an entry for every translate.Kind. translate's own table
// says how each is read from Crush.
var updateKinds = map[translate.Kind]updateKind{
	translate.MessageChunk: {live: showMessage, replay: showMessage, turnWork: true},
	translate.ThoughtChunk: {live: showThought, replay: showThought, turnWork: true},
	translate.UserChunk:    {live: (*Agent).showUserChunk, replay: showUserText, turnWork: true},

	translate.ToolCallStarted:  {live: (*Agent).startToolCall, replay: (*Agent).showToolStart, turnWork: true},
	translate.ToolCallInput:    {live: (*Agent).toolCallInput, replay: (*Agent).replayToolInput, turnWork: true},
	translate.ToolCallFinished: {live: (*Agent).finishToolCall, replay: (*Agent).replayToolResult, turnWork: true},
	translate.SubagentReported: {live: (*Agent).showReport, replay: (*Agent).renderReport},

	translate.PermissionRequested: {live: askForPermission, turnWork: true},
	translate.PermissionResolved:  {live: (*Agent).permissionResolved},
	translate.QuestionAsked:       {live: (*Agent).askQuestions, turnWork: true},
	translate.QuestionResolved:    {live: withdrawBatch},

	translate.TurnEnded:    {live: (*Agent).endRootTurn},
	translate.RunCompleted: {live: completeRun},

	translate.CompactionStarted: {live: (*Agent).showCompaction, replay: (*Agent).showCompaction},
	translate.CompactionChunk:   {live: (*Agent).showCompaction, replay: (*Agent).showCompaction},
	translate.CompactionEnded:   {live: (*Agent).showCompaction, replay: (*Agent).showCompaction},

	translate.SessionInfoChanged: {live: showTitle},
	translate.UsageUpdated:       {live: showUsage},
	translate.PlanUpdated:        {live: (*Agent).showPlan},

	translate.CommandsChanged: {}, // dispatch refreshes the directory's commands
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

func completeRun(_ *Agent, _ context.Context, s *session, _ acp.SessionId, u *translate.Update) {
	s.runCompleted(u)
}
