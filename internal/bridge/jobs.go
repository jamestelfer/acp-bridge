package bridge

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"unicode/utf8"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// Crush's bash tool can leave its command running as a background job, which
// job_output, job_kill and job_list then read, stop and list. A job's title
// says what its tool call did, never that the job still runs: Crush sends
// nothing when a job ends except, sometimes, the report renderReport shows.
//
// The titles are read from the call's own input and result, which name the
// command as well as the job, so the bridge keeps no list of jobs.

// jobArgs holds the members, of a background job tool's input or of its
// result's metadata, that name the job.
type jobArgs struct {
	ShellID         string `json:"shell_id"`
	Command         string `json:"command"`
	Description     string `json:"description"`
	RunInBackground bool   `json:"run_in_background"`
}

// parseJobArgs decodes raw, or returns the zero jobArgs when it is absent or of
// another shape.
func parseJobArgs(raw jsontext.Value) jobArgs {
	var a jobArgs
	if json.Unmarshal(raw, &a) != nil {
		return jobArgs{}
	}
	return a
}

// jobInputTitle titles a background job tool's call from its input. It returns
// "" for any other call, a bash command run in the foreground included.
func jobInputTitle(name string, input jsontext.Value) string {
	switch name {
	case "bash":
		if a := parseJobArgs(input); a.RunInBackground {
			return withCommand("Start background job", a)
		}
	case "job_output":
		return "Read output of " + jobName(parseJobArgs(input).ShellID)
	case "job_kill":
		return "Stop " + jobName(parseJobArgs(input).ShellID)
	case "job_list":
		return "List background jobs"
	}
	return ""
}

// jobResultTitle titles a background job tool's call again once its result
// names the job and its command. It returns "" when the result names no job:
// a bash command that ended before it became one, or a job Crush did not find.
func jobResultTitle(name string, input, params, metadata jsontext.Value) string {
	switch name {
	case "bash", "job_output", "job_kill":
	default:
		return ""
	}
	job := parseJobArgs(metadata)
	if job.ShellID == "" {
		return ""
	}
	switch name {
	case "job_output":
		return withCommand("Read output of "+jobName(job.ShellID), job)
	case "job_kill":
		return withCommand("Stop "+jobName(job.ShellID), job)
	}
	// bash does not repeat its command in the result.
	call := parseJobArgs(input)
	if call.Command == "" {
		call = parseJobArgs(params)
	}
	job.Command = call.Command
	if call.Command == "" {
		// The input was not seen, as when the editor resumed the session during
		// the call, and the result does not say how the job started.
		return withCommand("Background job "+job.ShellID, job)
	}
	if call.RunInBackground {
		return withCommand("Background job "+job.ShellID+" started", job)
	}
	return withCommand("Moved to "+jobName(job.ShellID), job)
}

func jobName(shellID string) string {
	if shellID == "" {
		return "a background job"
	}
	return "background job " + shellID
}

// withCommand appends the job's command to title, or Crush's description of it
// when the command is not known. The command comes first, unlike in other
// titles, because an editor may hide an execute call's input, as Zed does, and
// then nothing else shows what the job runs.
func withCommand(title string, a jobArgs) string {
	if c := jobCommand(cmp.Or(a.Command, a.Description)); c != "" {
		return title + ": " + c
	}
	return title
}

// maxJobCommand is how many characters of a job's command a title holds.
const maxJobCommand = 80

// jobCommand is a command as a job's titles show it: on one short line, as
// every read of the job repeats it. The call that started the job has the whole
// command in its input.
func jobCommand(command string) string {
	line := strings.Join(strings.Fields(command), " ")
	if utf8.RuneCountInString(line) <= maxJobCommand {
		return line
	}
	return string([]rune(line)[:maxJobCommand-1]) + "…"
}

// showLiveOutput shows what a running shell command has printed so far on its
// tool call. The result, which follows, replaces it.
//
// Crush publishes the whole output up to five times a second while it changes.
// An update the editor has not taken yet is replaced rather than followed by
// the next, so however slow the editor is, at most one waits for each call, and
// it is queued before the result. The caller holds the directory's trMu, as
// stopShowing requires: output that arrives once the prompt is being answered
// would follow the response, so it is not shown. Nor is the output of a call
// the editor has not been shown, such as one another client started before the
// editor resumed the session: the event does not name the tool to announce.
func (a *Agent) showLiveOutput(_ context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	if s.status().Phase == phaseAnswering {
		return
	}
	id := acp.ToolCallId(u.ToolCallID)
	if !s.isAnnounced(id) {
		return
	}
	update, waiting := s.putLiveOutput(id, outputTail(u.Output))
	if waiting {
		return
	}
	tool, _ := a.spans.ctxFor(s, "", u.ToolCallID)
	a.sendBuilt(tool, sid, nil, func() acp.SessionUpdate {
		return acp.UpdateToolCall(id,
			acp.WithUpdateStatus(acp.ToolCallStatusInProgress),
			acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(s.takeLiveOutput(id, update)))}),
		)
	})
}

// liveOutput is the text of one update that shows a running tool call's output.
// The session's liveOutputMu guards it until the update is written.
type liveOutput struct{ text string }

// putLiveOutput records text as the latest output of tool call id. It returns
// the update to carry it, and whether that update is already waiting to be
// written.
func (s *session) putLiveOutput(id acp.ToolCallId, text string) (update *liveOutput, waiting bool) {
	s.liveOutputMu.Lock()
	defer s.liveOutputMu.Unlock()
	if update = s.liveOutput[id]; update != nil {
		update.text = text
		return update, true
	}
	if s.liveOutput == nil {
		s.liveOutput = map[acp.ToolCallId]*liveOutput{}
	}
	update = &liveOutput{text: text}
	s.liveOutput[id] = update
	return update, false
}

// takeLiveOutput returns the text of update, which is being written, so that
// later output of tool call id needs another.
func (s *session) takeLiveOutput(id acp.ToolCallId, update *liveOutput) string {
	s.liveOutputMu.Lock()
	defer s.liveOutputMu.Unlock()
	if s.liveOutput[id] == update {
		delete(s.liveOutput, id)
	}
	return update.text
}

// resetLiveOutput leaves the waiting updates as they are, before a session/load
// replay is queued behind them, so that later output follows the replay.
func (s *session) resetLiveOutput() {
	s.liveOutputMu.Lock()
	defer s.liveOutputMu.Unlock()
	clear(s.liveOutput)
}

// maxLiveOutput bounds, in bytes, the live output one update carries. Crush
// sends up to 64 KiB of it each time.
const maxLiveOutput = 8 << 10

// outputTail returns output, or its last maxLiveOutput bytes from the start of
// a line, or of a character when one line is longer than that, marked as cut.
func outputTail(output string) string {
	if len(output) <= maxLiveOutput {
		return output
	}
	tail := output[len(output)-maxLiveOutput:]
	if _, rest, ok := strings.Cut(tail, "\n"); ok && rest != "" {
		tail = rest
	}
	for tail != "" && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return "…\n" + tail
}
