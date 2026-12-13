# Diagnose a turn

This guide helps you capture and inspect diagnostic traces when a prompt hangs, fails, or behaves unexpectedly.

## Prerequisites

- Access to your editor's `acp-bridge` configuration.
- [`jq`][jq] installed to query JSON Lines files.

## Locate the diagnostic file

Every `acp-bridge` process writes one JSON Lines file named `acp-bridge-<UTC start time>-<pid>.jsonl`. The bridge never deletes old files.

| OS | Default directory |
| --- | --- |
| macOS | `~/Library/Caches/acp-bridge/diagnostics` |
| Linux | `${XDG_CACHE_HOME:-~/.cache}/acp-bridge/diagnostics` |
| Windows | `%LocalAppData%\acp-bridge\diagnostics` |

1. Run `acp-bridge --help` to confirm the resolved default `--log-dir` on your machine.
2. List the most recent diagnostic files:

   ```sh
   ls -t ~/Library/Caches/acp-bridge/diagnostics/*.jsonl | head -5
   ```

## Capture full payloads

At the default `info` level, the diagnostic file records span boundaries, durations, outcomes, and errors without message bodies. To capture full ACP JSON-RPC messages, Crush HTTP payloads, and SSE events:

1. Add `--log-level debug` to the bridge arguments (or set `CRUSH_ACP_LOG_LEVEL=debug` in its `env`).
2. Restart the agent in your editor and reproduce the issue.
3. Revert `--log-level` back to `info` once you finish capturing.

> [!WARNING]
> Diagnostic files at `debug` level contain **unredacted** prompts, file contents, tool output, and forwarded environment variables. Keep them private and delete them when done.

## Inspect with `jq`

Set `F` to the diagnostic file for the run you want to inspect.

1. List sessions seen in the file:

   ```sh
   jq -rs 'map(select((.msg=="span.start" or .msg=="span.end") and .session_id!=null))
     | unique_by(.session_id) | sort_by(.time)[]
     | [.time, .session_id, .op, (.["rpc.method"] // "-")] | @tsv' "$F"
   ```

   Copy the session ID you want to investigate. **Save as `SID`**.

2. List every trace for that session (including linked event-stream and reconnect traces):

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

   Copy the `trace_id` for the `session/prompt` turn. **Save as `T`**.

3. Print the span tree with durations and outcomes:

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

   Spans marked `OPEN` never finished; spans with `error` or `abandoned` show where the turn stopped. Copy the span ID from the final column. **Save as `SPAN`**.

4. Inspect wire payloads for that span (requires `--log-level debug`):

   ```sh
   jq -c --arg s "$SPAN" 'select(.span_id==$s and .msg=="wire")
     | {time, protocol, direction, bytes,
        "http.method": .["http.method"], "http.path": .["http.path"], "http.status": .["http.status"],
        unattributed, payload: (.payload | tojson | .[0:1500])}
     | with_entries(select(.value != null))' "$F"
   ```

## Recognise a slow hook

Crush sends no event while a `TurnEnd` or `PreCompact` hook runs and reports the session idle. After a stream reconnect with a prompt waiting, inspect the lost-run records for trace `T`:

```sh
jq -c --arg t "$T" 'select(.trace_id==$t and (.msg | startswith("lost run") or startswith("crush reports session idle") or startswith("session active again") or .=="prompt ended from stored result"))
  | {time, level, msg, idle_for, reason, prompt_stored}
  | with_entries(select(.value != null))' "$F"
```

1. Look for `lost run check started` followed by `crush reports session idle; prompt will fail at limit`.
2. If a hook finishes before the 2-minute limit, `session active again; lost run check reset` follows with `idle_for` and `reason` (`crush busy` or `session event`), and the prompt continues.
3. If the idle period reaches the limit, the bridge logs `lost run check gave up; session cancelled (run may be lost or a hook ran longer than the limit)` at `WARN` level, and `span.end` records `lost_run_outcome: "gave_up"`. Check your Crush `TurnEnd` and `PreCompact` hook timeouts when the bridge gives up after a reconnect, or when an earlier `session active again` record shows a long `idle_for`.

## Diagnose with an agent

This repository ships an agent skill at [`.agents/skills/diagnose-acp-bridge/SKILL.md`](../../.agents/skills/diagnose-acp-bridge/SKILL.md) with `jq` and PowerShell recipes for reading diagnostic files. Point your coding agent at that skill (its raw GitHub URL is also printed by `acp-bridge --help`) and tell it which session or symptom to investigate.

## Trace raw stdio traffic

When debugging editor framing issues or stderr output outside the bridge's own diagnostics, wrap `acp-bridge` in a small script that tees stdin, stdout, and stderr:

1. Create an executable wrapper script, such as `~/bin/acp-bridge-trace`:

   ```sh
   #!/usr/bin/env bash
   set -euo pipefail
   dir="${TMPDIR:-/tmp}/acp-bridge-trace"
   mkdir -p "${dir}"
   stamp="$(date +%Y%m%dT%H%M%S)-$$"
   tee "${dir}/${stamp}.in.jsonl" \
     | /path/to/acp-bridge "$@" 2>"${dir}/${stamp}.stderr" \
     | tee "${dir}/${stamp}.out.jsonl"
   ```

2. Point your editor's `command` at `~/bin/acp-bridge-trace`, keeping all existing arguments.
3. Reproduce the issue, then inspect the methods and errors in `.in.jsonl` (editor to bridge) and `.out.jsonl` (bridge to editor):

   ```sh
   jq -r 'select(.method) | .method' "${TMPDIR:-/tmp}"/acp-bridge-trace/*.in.jsonl | sort | uniq -c
   jq -c 'select(.error)' "${TMPDIR:-/tmp}"/acp-bridge-trace/*.jsonl
   ```

4. Restore your editor configuration and delete the trace directory when finished.

See [Diagnostics reference](../reference/diagnostics.md) for the complete schema of record kinds, operations, and fields.

[jq]: https://jqlang.org/
