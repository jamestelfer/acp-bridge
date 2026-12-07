# 19. Advertise and run Crush's commands as ACP slash commands

- **Status**: Accepted
- **Date**: 2026-12-07

## Context

The bridge sent no `available_commands_update`, so editors offered none of Crush's commands. Crush's `POST …/agent` parses no slash commands: its TUI resolves them before it sends a prompt. The server exposes what the TUI uses: `POST …/agent/sessions/{sid}/summarize`, the skill catalog (`GET …/skills`, `POST …/skills/read`), and MCP prompts (`GET …/mcp/prompts`, `POST …/mcp/get-prompt`). It publishes `skills_event` and `mcp_event` when they change. The TUI's custom commands in `.crush/commands` are read from disk and have no endpoint.

## Decision

The bridge advertises commands after it answers `session/new`, `session/load` and `session/resume`, and again for every session in a directory when Crush reports a skills or MCP change:

- `compact` compacts the session through `…/summarize`. The prompt ends when the call returns; `session/cancel` cancels it through `…/cancel`. [ADR 18](0018-compaction-as-acp-compaction-updates.md) covers how the summary is shown.
- Each user-invocable skill, under the name Crush's TUI gives it: its label, else `user:<name>`. The bridge reads the skill and sends it as a `text/markdown` attachment with the text the user typed after the command, as the TUI attaches it.
- Each MCP prompt, as `<client_id>:<prompt_id>`. The bridge expands it and sends the result as the prompt. The text after the command fills its arguments: `name=value` pairs, or the whole text for a prompt with one argument. When a required argument is still missing, the bridge asks for the arguments as Crush's TUI does, in one form: an ACP form elicitation when the editor offers one ([ADR 13](0013-questions-via-elicitation-or-chat-fallback.md)), else a reply naming the arguments and how to pass them.

The commands are advertised in Crush's order: `compact`, then skills, then MCP prompts.

The bridge runs a prompt as a command only when its first word names an advertised command. Any other prompt that starts with `/`, such as a path, goes to Crush unchanged.

## Consequences

- Editors list Crush's skills and MCP prompts, refreshed as MCP servers connect.
- An editor without form elicitation runs an MCP prompt with arguments in two steps: the reply lists the arguments, and the user sends the command again with them.
- MCP elicitations, which an MCP server sends while it runs, are not forwarded.
- Custom commands in `.crush/commands` are not offered.
- Four Crush endpoints and two event types join the API the bridge depends on.
