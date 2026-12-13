---
name: diagnose-acp-bridge
description: Diagnose a stuck, failed or wrong turn that went through acp-bridge (an editor talking to Crush over ACP) by reading the diagnostic file the bridge wrote. Use when the user says a prompt hung, errored, answered wrongly, or asks what the bridge sent to Crush or to the editor.
---

# Diagnose acp-bridge from its diagnostic file

Every bridge run writes one file of JSON lines recording what it did. Read the file; do not guess and do not try to reproduce the problem first. You need `jq` (a PowerShell equivalent is given where `jq` is absent).

## Quick start: three tool calls

1. Pick the newest file and list its sessions (section 1 has the directory per OS; `DIR` is that directory):
   ```sh
   F=$(ls -t "$DIR"/*.jsonl | head -1); echo "$F"; jq -rs 'map(select((.msg=="span.start" or .msg=="span.end") and .session_id!=null)) | unique_by(.session_id) | sort_by(.time)[] | [.time, .session_id, .op, (.["rpc.method"] // "-")] | @tsv' "$F"
   ```
2. Recipe A in section 3 with that `SID`: every trace for the session.
3. Recipe B (and C, D if needed) on the trace you want. Recipes A to F only read the file, so they can share one shell call once you have `SID`, `T` and `SPAN`.

## 1. Find the file

One file per bridge process, named `acp-bridge-<UTC start time>-<pid>.jsonl`. Files are never deleted.

| OS | Default directory |
|---|---|
| macOS | `~/Library/Caches/acp-bridge/diagnostics` |
| Linux | `${XDG_CACHE_HOME:-~/.cache}/acp-bridge/diagnostics` |
| Windows | `%LocalAppData%\acp-bridge\diagnostics` |

`--log-dir` (or `CRUSH_ACP_LOG_DIR`) overrides the directory, and `acp-bridge --help` prints the resolved default. Choose the file by its start time, or by the bridge's PID: the newest file is the most recent run, and an editor that starts one bridge per agent leaves one file each.

```sh
ls -t "$DIR"/*.jsonl | head -3        # newest first
```

The file for the run you want has the session in it: if the newest one does not, check the next (`grep -l "$SID" "$DIR"/*.jsonl`).

**Payloads (what was said) exist only at level `debug`.** At the default `info` you get spans: what happened, in what order, how long it took, and what failed. To get payloads, run the bridge with `--log-level debug` or the environment variable `CRUSH_ACP_LOG_LEVEL=debug`. Most editors let you set arguments and environment variables for an agent server; add one of the two to the Crush agent's configuration, restart the agent, and reproduce. The file can hold the user's environment and prompts: do not paste it anywhere.

## 2. How the records fit together

Each line is a JSON object. Always present: `time`, `level`, `msg`, `trace_id`, `span_id`.

- A **span** is one operation. `msg:"span.start"` opens it (with `op`, and its identifiers such as `rpc.method`, `session_id`, `tool_name`, `http.path`, once) and `msg:"span.end"` closes it with `status` (`ok`, `error` or `abandoned`), `duration_ms`, and `error` or `reason`. A span with a start and no end never finished: the bridge stopped, crashed, or is still running it.
- A **trace** is every span with the same `trace_id`: one request-like unit of work. **A trace is never a session.** A `session/prompt` is one trace; the Crush event stream is another; another client's turn is another. `parent_span_id` gives the tree inside a trace.
- A **wire** record (`msg:"wire"`, debug only) is one payload, with `protocol` (`acp`, `crush_http`, `crush_sse`), `direction` (`in` or `out`, from the bridge's side), `bytes` and `payload` (JSON, embedded). Each payload is recorded once, on the span it belongs to.
- A **link** says that a span is related to a span in another trace: `links` on a `span.start`, or a later `span.link` record.
- Anything else (`workspace opened`, `command failed`, SDK or Crush-server output) is an ordinary log record; one with `one_record_trace:true` belongs to no operation and is a trace of its own.

The ops: `bridge.start` (start-up), `acp.in` (one inbound ACP request; a prompt turn is the `session/prompt` one), `acp.out` (a request the bridge sent the editor), `tool_call`, `permission`, `question`, `crush.http` (one HTTP call to Crush), `crush.subscribe` and `crush.reconnect` (opening the event stream; its child `crush.stream` lives as long as the stream), `crush.turn` (a turn another Crush client ran), `cleanup` (exit).

Keys are flat strings. A dot joins a group to a name only where several keys share the group, and underscores join the words of one name: `rpc.method`, `rpc.id`, `rpc.error_code`; `http.method`, `http.path`, `http.status`; `crush.version`, `crush.url`, `crush.mode`; `client.info`, `client.capabilities`. Keys outside a group are one segment: `session_id`, `tool_name`, `tool_call_id`, `permission_id`, `batch_id`, `elicitation_form`, `protocol`, `protocol_version`, `duration_ms`. Each flag is a flat `flags.<name>` key (hyphens as underscores, e.g. `flags.log_level`), not an object. The dot is part of the key, not a path into an object, so jq reads `.["rpc.method"]` (not `.rpc.method`) and PowerShell reads `$_.'rpc.method'`.

## 3. Recipes

Set `F` to the file. Each recipe prints one short line per span or record and leaves payloads out unless you ask.

**A. Every trace for a session.** The session ID (`session_id`) is on the start of each root span that names it, and on the end of `session/new`. This prints those traces and the traces they link to or from (the event stream, other clients' turns). Get the session ID first from the user's report, or list them (a session created in this run, or loaded or resumed into it, shows once; the columns are first time seen, session ID, op, ACP method; `-` means the ID was first learned on the end record of `session/new`):

```sh
jq -rs 'map(select((.msg=="span.start" or .msg=="span.end") and .session_id!=null)) | unique_by(.session_id) | sort_by(.time)[] | [.time, .session_id, .op, (.["rpc.method"] // "-")] | @tsv' "$F"
```

```sh
jq -rs --arg sid "$SID" '
  map(select(.msg=="span.start" or .msg=="span.link" or .msg=="span.end")) as $spans
  | ($spans | map(select(.session_id==$sid) | .trace_id) | unique) as $own
  | ($spans | map(select(.links != null and any(.links[]; .trace_id as $x | $own | index($x))) | .trace_id) | unique) as $toOwn
  | ($spans | map(select(.trace_id as $t | $own | index($t)) | .links // [] | .[].trace_id) | unique) as $fromOwn
  | ($own + $toOwn + $fromOwn | unique) as $all
  | $spans | map(select(.msg=="span.start" and (.trace_id as $t | $all | index($t)))) | sort_by(.time)[]
  | select(.parent_span_id == null or .remote_parent == true)
  | [.trace_id, .time, .op, (.["rpc.method"] // "-")] | @tsv' "$F"
```

Columns: trace ID, start time, op, ACP method (`-` when there is none). Take the trace you care about as `T` (the `session/prompt` for a stuck prompt). The list holds the session's own traces and the traces linked to or from them, so a root can be something other than an ACP request: a `crush.subscribe` (the event stream), a `crush.reconnect`, or a `crush.turn` another client ran. Those belong to the session because they link to or from it.

**B. Outline a trace** (one line per span, indented, with outcome and time):

```sh
jq -rs --arg t "$T" '
  map(select(.trace_id==$t)) as $r
  | ($r | map(select(.msg=="span.start") | {key:.span_id, value:.}) | from_entries) as $s
  | ($r | map(select(.msg=="span.end") | {key:.span_id, value:.}) | from_entries) as $e
  | def depth($id): ($s[$id].parent_span_id // "") as $p | if ($s | has($p)) then 1 + depth($p) else 0 end;
  $r | map(select(.msg=="span.start")) | .[]
  | .span_id as $id
  | (" " * (2 * depth($id))) + .op + "  "
    + (.["rpc.method"] // .tool_name // ((.["http.method"] // "") + " " + (.["http.path"] // "")) // "")
    + "  " + ($e[$id].status // "OPEN")
    + "  " + (($e[$id].duration_ms // 0) | floor | tostring) + "ms"
    + (if $e[$id].error then "  error=" + $e[$id].error else "" end)
    + (if $e[$id].reason then "  reason=" + $e[$id].reason else "" end)
    + "  " + $id' "$F"
```

**C. Where did it stop?** Spans in the trace that never ended, ended in error, or were abandoned:

```sh
jq -rs --arg t "$T" '
  map(select(.trace_id==$t)) as $r
  | ($r | map(select(.msg=="span.end") | .span_id)) as $ended
  | ($r[] | select(.msg=="span.start" and (.span_id as $i | $ended | index($i) | not))
      | "NEVER ENDED  " + .op + "  " + .span_id),
    ($r[] | select(.msg=="span.end" and .status != "ok")
      | .status + "  " + .op + "  " + (.error // .reason // "") + "  " + .span_id)' "$F"
```

An abandoned `tool_call` with reason `turn ended` means the turn finished while the tool still ran. A `crush.http` that failed with `409` (Crush busy) or `404` is Crush's normal answer in some situations and is not necessarily the fault. A trace that ends `ok` yet has a `crush.stream` that is still open is normal: the stream outlives the request that opened it.

**D. The wire records of one span** (take `SPAN` from the last column of recipe B, the full span ID; payloads are cut to 1500 characters, which shows a permission request's options and a `session/update`'s kind; raise or drop the `.[0:1500]` for all of it):

```sh
jq -c --arg s "$SPAN" 'select(.span_id==$s and .msg=="wire")
  | {time, protocol, direction, bytes, "http.method": .["http.method"], "http.path": .["http.path"], "http.status": .["http.status"], unattributed, payload: (.payload | tojson | .[0:1500])}
  | with_entries(select(.value != null))' "$F"
```

Which span holds what: the `acp.in` span holds the editor's request, the `session/update` messages the bridge sent for it, and the Crush events that arrived for the turn (`crush_sse`, `in`); a `crush.http` span holds that call's request and response; a `tool_call` holds that tool's events.

**E. Records that belong to no span** (`unattributed` says why; the file may have none):

```sh
jq -c 'select(.unattributed!=null) | {time, trace_id, span_id, protocol, direction, unattributed}' "$F"
```

The reasons: `event for an untracked session`, `unparseable event: …`, `event names no session`, `session metadata outside a turn` (a `session` or `client_session` event while no turn was under way; it names the turn it follows when there was one), `no turn in progress for the session`, and for ACP lines the bridge could not attribute (malformed JSON, an update sent with no context).

**F. Configuration and versions** (start-up record, negotiated editor capabilities, provider and model):

```sh
jq -c 'select((.msg=="span.start" and .op=="bridge.start") or (.msg=="span.end" and (.op=="bridge.start" or .["client.capabilities"]!=null or .provider!=null)) or .msg=="workspace opened")
  | del(.time,.trace_id,.span_id,.msg,.level,.duration_ms)' "$F"
```

Four kinds of line come out: the start-up record (`flags.<name>` for every flag, with hyphens as underscores, e.g. `flags.log_level`; `crush.mode`; `version`; `release`), its end (Crush URL, Crush version), the `initialize` end (what the editor offered: `client.capabilities`, the four gates `elicitation_form`, `session_compaction`, `config_boolean` and `subagents`, `client.info`; a repeated initialize has `initialize_repeated`), and the turn's end (`provider`, `model`, `stop_reason`). The line with `cwd` and `crush.version` is the `workspace opened` record: the Crush version.

## 4. Answering the usual questions about one prompt turn

Take `T` from recipe A, then B for the shape and D for what was said.

- **Did the editor's request arrive, and what was in it?** The `acp.in` span with `rpc.method:"session/prompt"`: its first `acp`/`in` wire record is the request as received.
- **What did the bridge send Crush, and what came back, in what order?** The `crush.http` children (the turn starts with `POST …/agent`, then calls such as `…/permissions/grant`) and their wire records; Crush's events for the turn are `crush_sse`/`in` records on the turn span and its tool-call, permission and question children, in file order.
- **What did the bridge send the editor?** `acp`/`out` wire records on the turn span (`session/update`) and the `acp.out` children (permission and elicitation requests); the last one on the `acp.in` span is the response.
- **Where did it stop, stall or diverge, and what error?** Recipe C. Then recipe D on the failing span.
- **How long did each stage take?** `duration_ms` in recipe B; compare the turn's `acp.in` against its `crush.http` and `tool_call` children.
- **Which versions and settings were in effect?** Recipe F. The Crush version is `unknown` on `bridge.start` (the health check carries none); the real value is `crush.version` on the `workspace opened` record. `provider` and `model` are on the turn's `span.end`.

## 5. Things that look odd and are not

- A late record with `after_turn_end:true` and `ms_since_turn_end` trails a turn that already finished; it is not part of the turn. Session metadata after a turn is unattributed, with a reason that names the turn it follows.
- A prompt ends on the `run_complete` event whose `run_id` matches the `run_id` on the turn's `span.end` (also in the `POST …/agent` body), not on the first `finish`. A prompt sent while a subagent's report turn runs sees that turn's `finish` and `agent_finished` first, with no `run_complete`, and keeps waiting; its own run follows. A stuck prompt whose matching `run_complete` never arrived is waiting on Crush. When the stream dropped during the turn, the bridge logs `lost run check started`, reads `GET …/agent/sessions/{id}` every 5 seconds, logs `crush reports session idle; prompt will fail at limit` when idle starts, logs `session active again; lost run check reset` (`idle_for`, `reason`) if activity resumes, and after 2 minutes of `is_busy: false` either settles on stored messages (`prompt ended from stored result`, with `lost_run_outcome: "stored"` on `span.end`) or cancels the session and logs a WARN `lost run check gave up; session cancelled (run may be lost or a hook ran longer than the limit)` (`idle_for`, `limit`, `prompt_stored`, with `lost_run_outcome: "gave_up"` on `span.end`).
- A prompt that dispatched subagents stays open after its own `run_complete`: it is **held** until the work it started has finished (ADR 15), so the subagents' events, their `sub_agent_report` messages and the root turns those reports start are all on the prompt's span. It ends with an INFO `held prompt settled` record (`held_children`, `rest_checks_busy`: how often Crush's `GET …/agent/sessions/{id}` still said busy), or `held prompt handed off to a new prompt`, or a WARN `held prompt reached its limit` (`waiting_on` says what was still running). A prompt held for minutes is usually a subagent still working, or waiting on a permission request the editor has not answered: look for an open `permission` span with `child_session_id`. Every prompt waits 400 ms of quiet after its work looks finished, and then one `GET …/agent/sessions/{id}` per held session.
- A prompt sent while another client's turn runs ends that `crush.turn` (`ended_by: "a prompt started"`); that other turn's later events start a fresh `crush.turn`.
- `span.link` records add links after a span started. Links run from a served turn to the event stream that delivers it, and from a subscribe or reconnect to the stream it replaces. A prompt gets a second link when the stream was resubscribed during the turn.
- `crush.http` spans for `409` and `404` appear failed at WARN; both are ordinary Crush answers.
- An `acp.out` span can end abandoned with reason `withdrawn by the bridge`: the bridge cancelled its request to the editor (the turn ended or was cancelled). If the editor answers afterwards, the answer is a wire record on that span; it does not change how the span ended.
- Many failed `crush.http` `GET /health` spans under `bridge.start` (a `dial … no such file` or `connection refused` error) are the bridge waiting for a Crush server it started to become ready; only the last one matters, and the trace's own status says whether start-up succeeded.
- A failed `tool_call` says only that it failed; the reason is in the tool's result, which is a `crush_sse` wire record on that span (recipe D).
- A file written at `warn` or `error` has no span starts and no successful ends: only failing `span.end` records (and warnings), enough to see that something failed but not the tree.

## 6. Limits

- If the editor sent its own `traceparent`, the `acp.in` root continues the editor's trace (`remote_parent:true`); the editor's span is the `parent_span_id` and **is not in this file**.
- The Crush version may be `unknown`.
- Nothing is redacted: the file holds the prompts, tool output and, at debug, the environment sent to Crush. Never share it.
- The bridge never deletes diagnostic files.
- If the file ends mid-line or mid-trace the bridge was killed; spans with no end are what it was doing.

## Windows without `jq`

PowerShell reads the same file; filter on the same fields:

```powershell
# Traces and ops for a session, newest first
Get-Content $F | ForEach-Object { $_ | ConvertFrom-Json } |
  Where-Object { $_.msg -eq 'span.start' -and $_.session_id -eq $SID } |
  Select-Object trace_id, time, op, 'rpc.method'

# Outline of one trace (starts and ends together)
Get-Content $F | ForEach-Object { $_ | ConvertFrom-Json } |
  Where-Object { $_.trace_id -eq $T -and $_.msg -like 'span.*' } |
  Select-Object msg, op, status, duration_ms, error, reason, span_id, parent_span_id

# Spans that failed or were abandoned
Get-Content $F | ForEach-Object { $_ | ConvertFrom-Json } |
  Where-Object { $_.msg -eq 'span.end' -and $_.status -ne 'ok' } |
  Select-Object time, op, status, error, reason, trace_id

# Wire records of one span, payload cut short
Get-Content $F | ForEach-Object { $_ | ConvertFrom-Json } |
  Where-Object { $_.span_id -eq $SPAN -and $_.msg -eq 'wire' } |
  Select-Object time, protocol, direction, bytes, @{n='payload';e={($_.payload | ConvertTo-Json -Compress).Substring(0,[Math]::Min(600,($_.payload | ConvertTo-Json -Compress).Length))}}

# Records that belong to no span
Get-Content $F | ForEach-Object { $_ | ConvertFrom-Json } | Where-Object { $_.unattributed } |
  Select-Object time, protocol, direction, unattributed
```

The PowerShell version of recipe A does not follow links; to find the stream and other clients' turns, filter `links` for the trace IDs it printed.
