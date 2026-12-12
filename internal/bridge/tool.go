package bridge

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coder/acp-go-sdk"
)

// toolKind maps a Crush tool name to the ACP tool kind editors use for icons
// and grouping.
func toolKind(name string) acp.ToolKind {
	switch name {
	case "bash", "job_output", "job_kill", "job_list":
		return acp.ToolKindExecute
	case "edit", "multiedit", "write", "lsp_replace_symbol":
		return acp.ToolKindEdit
	case "view", "ls", "glob":
		return acp.ToolKindRead
	case "grep", "sourcegraph":
		return acp.ToolKindSearch
	case "fetch", "agentic_fetch", "download":
		return acp.ToolKindFetch
	default:
		return acp.ToolKindOther
	}
}

// toolArgs holds the arguments common to Crush's tools that are worth showing.
type toolArgs struct {
	Description string `json:"description"`
	Command     string `json:"command"`
	FilePath    string `json:"file_path"`
	Path        string `json:"path"`
	Pattern     string `json:"pattern"`
	URL         string `json:"url"`
	Query       string `json:"query"`
	// Label and Access are the subagent tools' (agent_dispatch, agent_send,
	// agent_status, agent_stop).
	Label  string `json:"label"`
	Access string `json:"access"`
}

// toolInput is the input of a Crush tool call: the arguments worth showing,
// and the input itself, which inputDiffs reads for the tools that replace file
// content, and jobInputTitle for those that run background jobs. Each decodes
// its own members, so one that has another type in the input, such as a content
// that is not a string, never costs the others.
type toolInput struct {
	toolArgs
	// shown is false when the arguments did not decode: the title is then the
	// tool's name.
	shown bool
	raw   jsontext.Value
}

// parseToolInput decodes the arguments of a tool call's input worth showing,
// and keeps the input for inputDiffs and jobInputTitle.
func parseToolInput(input jsontext.Value) *toolInput {
	in := &toolInput{raw: input}
	in.shown = json.Unmarshal(input, &in.toolArgs) == nil
	return in
}

// describeTool returns a one-line title and the file locations for a tool
// call. Background jobs and subagent tools have titles of their own. For any
// other, Crush's own description wins; otherwise the title is the tool name
// followed by its main argument. Input that did not decode (a nil in) yields
// the tool name.
func describeTool(name string, in *toolInput) (string, []acp.ToolCallLocation) {
	if !in.shown {
		return capitalise(name), nil
	}
	a := in.toolArgs
	if title, ok := subagentToolTitle(name, a); ok {
		return title, nil
	}
	if title := jobInputTitle(name, in.raw); title != "" {
		return title, nil
	}
	var locs []acp.ToolCallLocation
	if a.FilePath != "" {
		locs = []acp.ToolCallLocation{{Path: a.FilePath}}
	}

	if a.Description != "" {
		return a.Description, locs
	}
	for _, target := range []string{a.Command, a.FilePath, a.Path, a.Pattern, a.URL, a.Query} {
		if target != "" {
			return capitalise(name) + " " + target, locs
		}
	}
	return capitalise(name), locs
}

// subagentToolTitle titles Crush's subagent tools from their input, such as
// "Dispatch create-notes (write)", and reports false for any other tool.
func subagentToolTitle(name string, a toolArgs) (string, bool) {
	switch name {
	case "agent_dispatch":
		title := "Dispatch " + cmp.Or(a.Label, "a subagent")
		if a.Access != "" {
			title += " (" + a.Access + ")"
		}
		return title, true
	case "agent_send":
		return "Send to " + cmp.Or(a.Label, "a subagent"), true
	case "agent_status":
		if a.Label == "" {
			return "Subagent status", true
		}
		return "Status of " + a.Label, true
	case "agent_stop":
		return "Stop " + cmp.Or(a.Label, "a subagent"), true
	}
	return "", false
}

func capitalise(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + strings.ToLower(s[n:])
}

// permissionSummary is the text shown beside a permission prompt: the command
// or the main argument of the tool call, else the fallback.
func permissionSummary(params jsontext.Value, fallback string) string {
	var a toolArgs
	if json.Unmarshal(params, &a) == nil {
		for _, v := range []string{a.Command, a.FilePath, a.Path, a.URL, a.Pattern, a.Query, a.Description} {
			if v != "" {
				return v
			}
		}
	}
	return fallback
}

// rawPatch sets a raw-JSON patch field. The SDK types these with the v1
// json.RawMessage, which this repository may not import, so the type is
// inferred from the field passed in.
func rawPatch[T ~[]byte](_ acp.Patch[T], raw []byte) acp.Patch[T] {
	return acp.PatchSet(T(raw))
}
