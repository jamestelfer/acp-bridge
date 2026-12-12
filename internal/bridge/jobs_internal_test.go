package bridge

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
)

func TestBackgroundShellToolsAreTitledByTheirInput(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ tool, input, title string }{
		"started in the background": {
			"bash", `{"command":"make dev","description":"Run the dev server","run_in_background":true}`,
			"Start background job: make dev",
		},
		"no command yet":           {"bash", `{"run_in_background":true}`, "Start background job"},
		"foreground":               {"bash", `{"command":"make","description":"Build","run_in_background":false}`, "Build"},
		"flag of another type":     {"bash", `{"command":"make","description":"Build","run_in_background":"true"}`, "Build"},
		"read":                     {"job_output", `{"shell_id":"01A","wait":true}`, "Read output of background job 01A"},
		"read of an unnamed shell": {"job_output", `{}`, "Read output of a background job"},
		"stop":                     {"job_kill", `{"shell_id":"01A"}`, "Stop background job 01A"},
		"list":                     {"job_list", `{}`, "List background jobs"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			title, _ := describeTool(c.tool, parseToolInput([]byte(c.input)))
			assert.Equal(t, c.title, title)
		})
	}
}

func TestResultsNameTheShellAndItsCommand(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ tool, input, params, metadata, title string }{
		"started in the background": {
			"bash", `{"command":"make dev","run_in_background":true}`, "",
			`{"background":true,"shell_id":"002","description":"Run the dev server"}`,
			"Background job 002 started: make dev",
		},
		"moved to the background": {
			"bash", `{"command":"make test","run_in_background":false}`, "",
			`{"background":true,"shell_id":"003"}`,
			"Moved to background job 003: make test",
		},
		"input not seen, command in the permission request": {
			"bash", "", `{"command":"make dev","run_in_background":true}`,
			`{"background":true,"shell_id":"002"}`,
			"Background job 002 started: make dev",
		},
		"command not seen": {
			"bash", "", "", `{"background":true,"shell_id":"002","description":"Run the dev server"}`,
			"Moved to background job 002: Run the dev server",
		},
		"ended before it became a job": {
			"bash", `{"command":"false","run_in_background":true}`, "", `{"background":true,"output":""}`, "",
		},
		"foreground": {"bash", `{"command":"make"}`, "", `{"output":"ok"}`, ""},
		"read": {
			"job_output", `{"shell_id":"002"}`, "",
			`{"shell_id":"002","command":"make dev","description":"Run the dev server","done":false}`,
			"Read output of background job 002: make dev",
		},
		"stop": {
			"job_kill", `{"shell_id":"002"}`, "", `{"shell_id":"002","command":"make dev"}`,
			"Stop background job 002: make dev",
		},
		"stop of a shell that is not there": {"job_kill", `{"shell_id":"009"}`, "", "", ""},
		"metadata of another shape":         {"job_output", `{"shell_id":"002"}`, "", `{"shell_id":2}`, ""},
		"another tool":                      {"mcp_shell", `{}`, "", `{"shell_id":"002","command":"make"}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := jobResultTitle(c.tool, jsontext.Value(c.input), jsontext.Value(c.params), jsontext.Value(c.metadata))
			assert.Equal(t, c.title, got)
		})
	}
}

// A title is one short line, however long the command: the same command is in
// the title of every read of the shell.
func TestJobCommandIsOneShortLine(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "for i in 1 2; do echo $i; done", jobCommand("for i in 1 2; do\n\techo $i;\ndone\n"))
	long := jobCommand(strings.Repeat("é", 200))
	assert.Equal(t, strings.Repeat("é", maxJobCommand-1)+"…", long)
	assert.Equal(t, strings.Repeat("é", maxJobCommand), jobCommand(strings.Repeat("é", maxJobCommand)))
}

func TestBackgroundShellToolsAreExecuteCalls(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"bash", "job_output", "job_kill", "job_list"} {
		assert.Equal(t, acp.ToolKindExecute, toolKind(tool), tool)
	}
}

func TestLiveOutputTailKeepsWholeLastLines(t *testing.T) {
	t.Parallel()
	short := "1\n2\n3"
	assert.Equal(t, short, outputTail(short))

	lines := outputTail(strings.Repeat("0123456789\n", 10_000) + "last")
	assert.LessOrEqual(t, len(lines), maxLiveOutput+len("…\n"))
	assert.True(t, strings.HasPrefix(lines, "…\n0123456789\n"), "starts on a line")
	assert.True(t, strings.HasSuffix(lines, "\nlast"))

	one := outputTail(strings.Repeat("é", maxLiveOutput))
	assert.True(t, strings.HasPrefix(one, "…\né"), "a line longer than the bound is cut between characters")
	assert.LessOrEqual(t, len(one), maxLiveOutput+len("…\n"))
}
