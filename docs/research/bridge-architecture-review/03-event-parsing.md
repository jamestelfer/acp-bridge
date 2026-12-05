# Event parsing: how often each Crush event is decoded, now and after the proposed changes

Status: findings for the owner, 2026-12-05, against `origin/main` at PR [#176](https://github.com/jamestelfer/acp-bridge/pull/176). Go 1.27.4 on an Apple M5 Pro. No production code changed. The benchmark file `internal/translate/zz_parse_bench_test.go` was written, run and deleted, and `git status --short` afterwards showed only `docs/research/bridge-architecture-review/`.

Marks, as in [`../acp-subagents-background/`](../acp-subagents-background/00-index.md): **Confirmed** means read in source at the cited line, seen in a recorded trace, or measured by the benchmark below. **Inferred** means it follows from confirmed facts, but nothing ran it. **Unverified** means nobody checked it.

## Answer

- **Today.** At the default log level, every `message` snapshot is tokenised 6 times in full: an envelope pass and a payload pass in each of `KeysOf`, `Feed` and `Observe`. On top of that, `KeysOf` and `Feed` decode the part data. Each byte of an assistant's text is therefore read 7 times, and each byte of a `tool_call` part 8 times. Other events take 4–6 passes. At debug level, `diag.Wire` adds 2 more passes to every event. **Confirmed.**
- **Recommended changes 1, 2, 5 and 6 leave the count unchanged. Change 3 (kind table) changes it only if each table entry reads an already-decoded event. Change 4 ("parse each update once") is the one that cuts it.** **Inferred**, from the code paths below.
- **After change 4,** every event is decoded in 1 pass, with no separate part passes. The one exception is the `metadata` string inside a tool result, which is a JSON document stored in a string. Measured over the whole live decode (`KeysOf` + `Feed` + `Observe`): 4.1–4.4× less CPU on recorded traces and 6.5× on one 80 KB snapshot, 3.7–6.1× fewer bytes allocated, and 3.1–5.6× fewer allocations. **Confirmed** (prototype benchmark, §4).
- **What stays.** Crush sends whole-message snapshots, so total parse work still grows with the square of answer length. In the recorded long answer, a 9,249-byte message arrived as 34 snapshots totalling 207,929 bytes, 22.5× its size. Change 4 shrinks the constant, not the exponent. **Confirmed** (trace), §5.

## 1. Count today: the live path

`follow` handles every SSE event under the workspace's `trMu`, in this order (`internal/bridge/bridge.go:752-776`):

1. `translate.KeysOf(data)`
2. `learnTree(keys)`
3. `w.tr.Feed(data)`
4. `routeEvent(keys, updates)`
5. `diag.Wire(data)`
6. `a.work.Observe(data)`
7. `forward` for each update

A "pass" below is one `json.Unmarshal` call, or one jsontext validation or re-encode, that tokenises a byte range. "Env" is a pass over the whole SSE `data` field. It decodes the outer and inner `type` and copies the inner payload into a `jsontext.Value`. "Payload" is a pass over that inner payload.

### What each step decodes

| Step | Decodes | Evidence |
|---|---|---|
| `crush` `pump` | Nothing. `bufio.Scanner` splits lines, then `bytes.Clone(bytes.TrimSpace(data))`: one copy, no JSON. | `internal/crush/client.go:477-498` **Confirmed** |
| `KeysOf` | Env. Then, by type: message (with `parts[].data` kept raw), or `{id,session_id,tool_call_id}` for `permission_request`/`question_batch_request`, `{batch_id,session_id}`, `sessionPayload` (todos included), or `{session_id}` for every other type, `run_complete` included. Plus one pass per `tool_call`/`tool_result` part (`toolCallID`). | `internal/translate/keys.go:31-92`, `:95-109` **Confirmed** |
| `learnTree` | Nothing; it reads `Keys`. For an unknown child session it makes up to 4 `GET session` calls, whose responses are separate payloads. | `internal/bridge/child.go:53-89` **Confirmed** |
| `Feed` | Env, then the payload by type. For messages, then one pass per part it reads. | `internal/translate/translate.go:262-284` and below |
| `Feed` message parts | Assistant: `text`, `reasoning`, `tool_call`, `tool_result` each time, and `finish` until the message has ended. User: `text`, and `sub_agent_report` until reported. Other roles (`tool`): `tool_call` and `tool_result`. `tool_result` is decoded *before* the `doneTool` check, so on every snapshot. On first sight its `metadata` gets one more `IsValid` scan. | `translate.go:292-350`, `:354-372`, `:376-393`, `:395-419`, `:421-449` (decode at 429, check at 432, `IsValid` at 445), `:451-473` (check at 452 before decode) **Confirmed** |
| `Feed` other types | `permission`, `question`, `questionResolved` and `runComplete` each decode their payload once. `session` decodes `sessionPayload`, also for `deleted`. Every other type: env only. | `translate.go:486-553`, `internal/translate/session.go:26-40` **Confirmed** |
| `routeEvent` | Nothing; it reads `Keys` and the updates. | `internal/bridge/turns.go:108-148` **Confirmed** |
| `diag.Wire` | At info level, nothing (returns at `Enabled`). At debug: `jsontext.Value.IsValid` (1 pass) and `Clone` (1 copy). Then slog's JSON handler encodes the value through `encoding/json`, which in Go 1.27 runs on v2 (`JSONv2: true`, `$GOROOT/src/internal/buildcfg/exp.go:87`). That ends in `jsontext` `WriteValue` → `reformatValue`, a second validating pass and copy. The output is compact; nothing indents. | `internal/diag/wire.go:41-64`; `$GOROOT/src/log/slog/json_handler.go:159-178`; `$GOROOT/src/encoding/json/jsontext/encode.go` `WriteValue`, `reformatValue` **Confirmed** |
| `Observe` | Env, then: `session` → `{id,parent_session_id}`; `message` → a message whose part data decodes straight into one typed struct (no extra part pass); `run_complete` → `{session_id}`; every other type → nothing more. For each `tool_result` with non-empty `metadata`, one more pass over the metadata string, on every snapshot. | `internal/subagent/work.go:183-251`, `:367-371` **Confirmed** |

### Passes per event type

| SSE event | `KeysOf` | `Feed` | `Observe` | Whole-event passes | Part / field passes | Debug (`Wire`) |
|---|---|---|---|---|---|---|
| `message`, assistant | env + payload | env + payload | env + payload | **6** | `KeysOf` 1 per `tool_call`; `Feed` 1 per `text`, `reasoning` and `tool_call`, plus `finish` until ended | +2 |
| `message`, user | env + payload | env + payload | env + payload | **6** | `Feed` 1 per `text`; `sub_agent_report` until reported | +2 |
| `message`, tool results | env + payload | env + payload | env + payload | **6** | `KeysOf` 1 and `Feed` 1 per `tool_result`; `Observe` 1 per non-empty `metadata` string | +2 |
| `permission_request` | env + payload | env + payload | env | **5** | – | +2 |
| `question_batch_request` | env + payload | env + payload | env | **5** | – | +2 |
| `question_batch_notification` | env + payload | env + payload | env | **5** | – | +2 |
| `run_complete` | env + payload (`{session_id}`, default branch) | env + payload | env + payload | **6** | – | +2 |
| `session` created / updated / deleted | env + `sessionPayload` | env + `sessionPayload` | env + `{id,parent}` | **6** | – | +2 |
| any other type (`client_session`, `agent_event`, `mcp_event`, `file`, `permission_notification`, `update_available`; later `skills_event`, `permission_mode_changed`) | env + `{session_id}` | env | env | **4** | – | +2 |

All **Confirmed** from the code above. Summing per byte of a snapshot (**Inferred** arithmetic): an assistant text or reasoning byte is tokenised 7 times (6 + `Feed`'s part pass), a `tool_call` byte 8 times, and a `tool_result` byte 8 times. At debug, add 2 to each.

In the recorded traces (`testdata/*.sse`, `testdata/subagents/*.sse`, 1,859 events), `message` is 1,070 events (58%), `session` 313, `run_complete` 83, `permission_request` 40 and questions 2. The 4-pass group is 351 events (19%). **Confirmed.**

### Decodes after translation (once per update, not per snapshot)

`Feed` deduplicates before these run, so they scale with tool calls, not snapshots. **Confirmed**:

- `ToolCallInput`: the tool's `input` is decoded twice, by `describeTool` and `inputDiffs` (`bridge.go:1212`, `:1218` → `tool.go:53`, `diff.go:61`).
- `ToolCallFinished` that is not an error: `resultDiffs` decodes `input` a third time, plus `params` and `metadata` (`bridge.go:1234` → `diff.go:102-104`). `Observe` has already decoded the same metadata on every snapshot.
- `PermissionRequested`: `params` is decoded by `permissionDiffs`, and again by `permissionSummary` when there is no diff (`bridge.go:1308`, `:1359` → `diff.go:86`, `tool.go:111`).
- `Grant` re-encodes `RawPermission` into its request body, which validates it once more (`crush/client.go:195`, `:400-404`).
- Outside the Crush count: every ACP line the bridge writes is decoded again by `acpTap.outbound` (`acptap.go:215`) and scanned by `stripTraceparent` (`acpjson.go:144`). Those lines carry deltas, so this cost grows linearly.

## 2. Count today: replay paths

`crush.Workspace.Messages` decodes the whole list body into `[]jsontext.Value`: 1 pass, plus one copy per message (`internal/crush/sessions.go:101-107` → `client.go:245`). At debug, `client.go:218` adds `Wire`'s 2 passes over the whole body. **Confirmed.**

| Path | Per stored message | Evidence |
|---|---|---|
| `session/load` → `replay` | list 1 + `full.FeedMessage` 1 + `w.tr.FeedMessage` 1 = **3**, and each part twice. No `KeysOf`, no `Observe`. | `internal/bridge/sessions.go:21-71` **Confirmed** |
| `catchUp` → `catchUpTurn`, prompt's own message | list 1 + `ownTurn` `{id}` 1 + `storedMessages` `{id,role}` 1 + `ObserveStored` 1 + `FeedMessage` 1 = **5**, plus parts once and metadata once | `bridge.go:880-927`, `:971-1031`; `run.go:165-176`; `work.go:256-262` **Confirmed** |
| `catchUpTurn`, later messages in the turn | **4** with the own ID (`ownTurn` stops at it). Without it, `currentTurn` `{role}` decodes each turn message from the end, and `userText` decodes `turn[0]` again. | same |
| `catchUp`, messages before the turn | 2 with the own ID (`ownTurn` scans from the front), 1 without | `bridge.go:973-981` **Confirmed** |
| `rebuildHold`, each held child's message | list 1 + `ObserveStored` 1 + `FeedMessage` 1 = **3**, plus parts and metadata | `bridge.go:936-955` **Confirmed** |

## 3. Effect of each recommended change

From [01 §7](01-review-findings.md#7-recommended-changes):

| # | Change | Changes the count? | Why |
|---|---|---|---|
| 1 | One owner per session; turn state; `Forget(session)` | **No** | Changes who keeps state, not what is decoded. [04](04-design-session-ownership.md) keys Translator state by session from `msg.SessionID`, which `Feed` already decodes. **Inferred** |
| 2 | Retained client capabilities; directory-wide route | **No** (net zero) | The route reads `Keys` (`SessionID == ""`). [05](05-design-capabilities-and-directory-routing.md) §6 adds one `Feed` decode for each workspace type it translates and removes the `KeysOf` default-branch decode for those types: 4 passes stay 4. If the route decoded those payloads itself, it would be 5. **Inferred** |
| 3 | One table entry per update kind | **Only if** each entry receives a decoded event | An entry that decodes raw bytes keeps today's count. Keyed per `Update` kind, it could raise it: one `message` snapshot yields up to 5 kinds (`UserChunk`, `MessageChunk`, `ThoughtChunk`, `ToolCall*`, `TurnEnded`). The table is the natural home for the typed part structs below, so 3 and 4 should share them. **Inferred** |
| 4 | Network calls and editor writes out of `trMu`; ordered sender; **parse each update once**; queue unknown-parent events | **Yes** | The shared decode below. Moving work out of `trMu` does not change the count, but parsing needs no shared state, so it can also run before `trMu` is taken. **Inferred** |
| 5 | Reliability: supervise child, HTTP deadlines, SSE idle watchdog, permanent version errors | **No** | A watchdog reads `pump`'s line timing, not JSON. **Inferred** |
| 6 | Tests: injectable timing, fake errors, contract test, traces stamped with the Crush version | **No** | Tests only. Change 4 changes `Feed`'s signature, so translator tests need a helper that parses first. **Inferred** |

## 4. Parse-once design

### Placement

A new leaf package, `internal/crushevent`. **Confirmed**: neither `translate` nor `subagent` imports any internal package today. Putting `Event` in `translate` would make `subagent` depend on the translator. A separate leaf keeps both independent, and the bridge's `follow`, `replay`, `catchUpTurn` and `rebuildHold` all use it.

### Shape

```go
package crushevent

// Event is one Crush SSE event, decoded once.
type Event struct {
	Type   string // outer type: "message", "session", "permission_request", …
	Change string // inner type: "created", "updated" or "deleted"
	Data   []byte // the SSE data field as received, for diag.Wire

	Message     *Message          // Type "message"
	Session     *Session          // Type "session": id, parent, title, updated_at, usage, todos
	Permission  *Permission       // Type "permission_request"
	Questions   *QuestionBatch    // Type "question_batch_request"
	Resolved    *QuestionResolved // Type "question_batch_notification"
	RunComplete *RunComplete      // Type "run_complete"
	SessionID   string            // any other type: its payload's session_id, or ""
}

// Keys replaces translate.KeysOf: no decode, it reads the fields above.
func (e *Event) Keys() Keys

type Message struct {
	ID, SessionID, Role, Provider, Model string
	Parts                                []Part
}

// Part is one message part. Its data is decoded by Type in the same pass as
// the message; a type the bridge does not read is skipped.
type Part struct {
	Type       string
	Text       *Text       // "text": text, hidden
	Reasoning  *Reasoning  // "reasoning": thinking
	ToolCall   *ToolCall   // "tool_call": id, name, input, finished
	ToolResult *ToolResult // "tool_result": tool_call_id, name, content, metadata, is_error
	Finish     *Finish     // "finish": reason, message, details
	Report     *Report     // "sub_agent_report": label, output, failed, job
	Err        error       // the data did not decode as Type's shape
}

type Permission struct {
	ID, SessionID, ToolCallID, ToolName, Description string
	Params jsontext.Value
	Raw    jsontext.Value // the payload as received, for Grant: a sub-slice of Event.Data
}

// Parser decodes a stream's events with one reusable decoder.
type Parser struct{ dec jsontext.Decoder }

func (p *Parser) Parse(data []byte) (Event, error)
func ParseMessage(raw []byte) (*Message, error) // a stored message
```

Consumers:

- `follow`: `ev, err := w.parser.Parse(data)` before `trMu`. Then `learnTree(ev.Keys())`, `w.tr.Feed(&ev)`, `routeEvent`, `diag.Wire(ev.Data)` and `a.work.Observe(&ev)`. A parse error is routed as `unparseable event` and skips `Feed` and `Observe`. Today an envelope or message-payload error already fails `KeysOf` (`keys.go:33-44`) and `Feed`.
- `Translator.Feed(*crushevent.Event)`, `FeedMessage(*crushevent.Message)`; `Tracker.Observe(*crushevent.Event)`, `ObserveStored(*crushevent.Message)`.
- `replay`: parse each stored message once and hand the same `*Message` to both translators. `catchUp` and `rebuildHold`: parse each message once, and let `ownTurn`, `currentTurn`, `userText` and `storedMessages` read its `ID`, `Role` and parts.
- `Update` keeps `RawInput`, `RawParams` and `Metadata`. The per-tool-call re-decodes in `diff.go` and `tool.go` are a separate question (open question 3).

### Decoding

- **Stream the envelope.** Use a `jsontext.Decoder` over `bytes.NewBuffer(data)`, which "parses directly from the buffer without first copying" (`$GOROOT/src/encoding/json/jsontext/decode.go:117-121`). Read `type`. When `payload` comes, recurse into the inner envelope. There, call `json.UnmarshalDecode` straight into the struct the outer type selects. If `payload` precedes `type`, `ReadValue` + `Clone` and decode afterwards (2 passes). All 1,859 recorded events put `type` first at both levels. **Confirmed** (traces). Crush encodes Go structs in field order, but JSON object order is not a contract (**Inferred**), hence the fallback.
- **Keep the permission's raw payload without a second pass.** Note `dec.InputOffset()` before and after `UnmarshalDecode`, and slice `data` between them, trimming `:` and whitespace. Zero copy. `pump` already gives each event its own buffer (`client.go:489`).
- **Decode part data into a typed union, eagerly.** `Part` implements `UnmarshalJSONFrom`: read `type`, decode `data` into that type's struct, and `SkipValue` for unknown types. A lazily decoded `jsontext.Value` per part costs a copy plus a second pass the first time the part is read, and `Feed` reads every known part on every snapshot. The only parts it skips are a `finish` after the message ended and a `sub_agent_report` already reported, both a few dozen bytes. So laziness saves nothing. All 1,616 recorded parts put `type` before `data`. **Confirmed** (traces).
- **Isolate a bad part.** `Part.Err` records data that does not fit its type's shape. `Feed` returns an error for a message whose read parts carry one, as it does today (`translate.go:299-303`). `Keys` and `Observe` skip only that part. Today `Observe` drops the whole message on any type mismatch in its typed part struct (`work.go:237-239`), so this is more tolerant, not less. **Inferred**
- **Reuse the decoder.** `follow` runs serially per workspace, so one `Parser` per workspace stream is enough. Without reuse, the prototype allocated 2.1× more objects than today on `two-children` (3,528 vs 1,690 per pass): a fresh `jsontext.Decoder` per event costs more than it saves on small events. **Confirmed** (benchmark). Reuse is part of the design.

### Count after change 4

| SSE event | Whole-event passes | Part / field passes | Debug (`Wire`) |
|---|---|---|---|
| `message` (any role) | **1** | 0, except `Observe`'s 1 per non-empty tool-result `metadata` string (it could be parsed once into `ToolResult` and shared with `resultDiffs`) | +2 (+1 if `Wire` accepts a value already known to be valid; see [02](02-telemetry-abstraction.md)) |
| `permission_request`, `question_batch_request`, `question_batch_notification` | **1** | – | +2 |
| `run_complete` | **1** | – | +2 |
| `session` created / updated / deleted | **1** | – | +2 |
| any other type | **1** | – | +2 |
| fallback: `payload` before `type` | 2 | – | +2 |

| Replay path | Today, per stored message | After |
|---|---|---|
| `session/load` | 3 + parts twice | 2 (list + one `ParseMessage`); 1 if `Backend.Messages` returns parsed messages (open question 1) |
| `catchUpTurn` | 4–5 + parts + metadata | 2, or 1 as above |
| `rebuildHold` | 3 + parts + metadata | 2, or 1 as above |

All **Inferred** from the design. The live rows are backed by the prototype's measured equality of keys (below).

## 5. Measurements

**Method.** One throwaway file, `internal/translate/zz_parse_bench_test.go` (package `translate_test`, which imports `subagent`), deleted afterwards. It holds:

- `BenchmarkCurrentKeysFeedObserve`: `KeysOf`, `Feed` and `Observe` per event, with a fresh `Translator` and `Tracker` each pass, as `follow` does.
- `BenchmarkCurrentKeysOf`, `BenchmarkCurrentFeed`, `BenchmarkCurrentObserve`: each step alone.
- `BenchmarkCurrentDecodesOnly`: the same `json.Unmarshal` calls with the same struct shapes, without translation or tracking logic.
- `BenchmarkProtoTwoStep`: an envelope with a raw payload, then the typed payload on a reused decoder (2 passes).
- `BenchmarkProtoStream`: the streaming single pass, with a new decoder per event.
- `BenchmarkProtoStreamReuse`: the streaming single pass on one reused decoder (the design above).
- `BenchmarkWireDebug`: `IsValid`, `Clone` and `slog.NewJSONHandler(io.Discard)` at debug, as `diag.Wire` does.
- `TestProtoAgrees`: every prototype variant yields the same `Type`, `SessionID` and `ToolCallIDs` as `KeysOf` for every event of the four inputs, and a valid `Raw` for asks. It passed.

The prototype's part union was one flat struct holding all 18 fields `Feed` and `Observe` read. The per-type pointers above are expected to cost about the same (**Inferred**). Whether its `Update` output matches `Feed`'s was not checked (**Unverified**).

```sh
go test ./internal/translate -run TestProtoAgrees -count=1
go test ./internal/translate -run '^$' -bench . -benchmem -count=5
```

Inputs: `testdata/long-text-cancel.sse` (64 events, 249,904 bytes of `data`), `testdata/subagents/two-children.sse` (90 events, 48,534 bytes), `testdata/subagents/grandchild-fetch.sse` (101 events, 58,723 bytes), and one synthetic 82,360-byte assistant snapshot (20 KB reasoning, 60 KB text, a finish). Medians of 5 runs. Time is per event; bytes and allocations are per pass over the whole input.

| Benchmark | long-text-cancel | two-children | grandchild-fetch | 80 KB snapshot |
|---|---|---|---|---|
| Current `KeysOf`+`Feed`+`Observe` | 18.06 µs · 1,843 KB · 1,470 allocs | 4.62 µs · 326 KB · 1,690 | 5.09 µs · 401 KB · 2,067 | 191.4 µs · 540 KB · 50 |
| `KeysOf` alone | 4.72 µs · 519 KB · 439 | 1.42 µs · 86 KB · 541 | 1.50 µs · 106 KB · 673 | 56.1 µs · 178 KB · 12 |
| `Feed` alone | 9.17 µs · 1,033 KB · 686 | 1.74 µs · 162 KB · 715 | 1.89 µs · 197 KB · 883 | 86.0 µs · 270 KB · 20 |
| `Observe` alone | 4.45 µs · 291 KB · 343 | 1.53 µs · 79 KB · 442 | 1.57 µs · 98 KB · 530 | 50.5 µs · 92 KB · 17 |
| Current decodes only (no logic) | 18.57 µs · 1,798 KB · 1,215 | 4.53 µs · 285 KB · 1,430 | 4.92 µs · 351 KB · 1,733 | 195.7 µs · 534 KB · 30 |
| Prototype, two-step, decoder reused | 6.60 µs · 770 KB · 496 | 1.57 µs · 122 KB · 553 | 1.65 µs · 151 KB · 649 | 58.7 µs · 179 KB · 10 |
| Prototype, stream, new decoder per event | 5.57 µs · 920 KB · 2,776 | 1.98 µs · 643 KB · 3,528 | 2.08 µs · 740 KB · 4,101 | 30.4 µs · 95 KB · 48 |
| **Prototype, stream, decoder reused** | **4.36 µs · 498 KB · 481** | **1.09 µs · 72 KB · 551** | **1.15 µs · 90 KB · 647** | **29.2 µs · 88 KB · 9** |
| `diag.Wire` at debug (extra) | 5.85 µs · 311 KB · 208 | 1.25 µs · 56 KB · 271 | 1.30 µs · 67 KB · 304 | 68.8 µs · 283 KB · 15 |

What this shows (**Confirmed** unless marked):

- **Decoding is essentially all of today's cost.** The decodes alone are within 3% of the real three calls on every input. The delta and dedup logic in `Feed` and the bookkeeping in `Observe` are noise, so comparing the prototype against the real calls is fair.
- **The design (stream, reused decoder) against today:** CPU falls 4.1× (long-text-cancel), 4.3× (two-children), 4.4× (grandchild-fetch) and 6.5× (80 KB). Bytes allocated fall 3.7×, 4.5×, 4.5× and 6.1×; allocations 3.1×, 3.1×, 3.2× and 5.6×. Allocation per input byte goes from 7.4× to 2.0× (long-text-cancel), 6.7× to 1.5× (two-children) and 6.6× to 1.07× (80 KB). The 2.0× on long-text-cancel is the `text` and `thinking` strings `Feed` needs anyway.
- **The two-step variant** gets 2.7× (long-text-cancel), 2.9×, 3.1× and 3.3×: most of the gain, without the streaming envelope code.
- **At debug, `diag.Wire` costs more than the proposed parse** (5.85 µs vs 4.36 µs per event on long-text-cancel; 68.8 µs vs 29.2 µs on 80 KB). After change 4, debug logging becomes the largest JSON cost per event.
- **End to end** (**Inferred** arithmetic): the 01 §5 run that streamed an 80 KB answer as 2,000 snapshots averaged 43 KB per snapshot and 186 µs per event end to end. At the measured 2.3 µs/KB today versus 0.36 µs/KB after, decoding drops from about 100 µs to about 15 µs of that, leaving about 100 µs per event. For the 6,000-snapshot extreme (260 MB of SSE), parse CPU goes from about 0.6 s to about 0.09 s.

## 6. What no bridge change removes: snapshots grow with the answer

Crush publishes the whole message on every change, debounced to one update every 33 ms (`message/message.go` `defaultUpdateDebounce`, read in Crush v0.103.0 for [01 §5](01-review-findings.md#5-performance)). For a final size *S* delivered in *k* snapshots of roughly linear growth, the bridge receives about *kS*/2 bytes. At a fixed token rate, *k* grows with *S*, so bytes received, and every pass over them, grow as *S*². **Inferred.**

In `long-text-cancel.sse`, assistant message `13020c87` ends at 9,249 bytes after 34 snapshots totalling 207,929 bytes, 22.5×. Message `104fbfb3` ends at 3,752 bytes after 14 snapshots totalling 33,894 bytes, 9.0×. **Confirmed** (trace). Today's 7 passes over a text byte make that about 1.46 MB tokenised for the 9 KB message; parse-once makes it 208 KB (**Inferred** arithmetic). The editor already receives only deltas (`delta`, `translate.go:571-578`, O(1) in the snapshot apart from the decoded string). Crush merges pending snapshots per subscriber only when the bridge falls behind (01 §5). Removing the square needs Crush to send part deltas, or the bridge to stop reading snapshots. Both change the Crush API the bridge depends on: open question 5.

## Open questions

1. **Should `Backend.Messages` return parsed messages?** Moved to [#186](https://github.com/jamestelfer/acp-bridge/issues/186), which keeps `Backend.Messages` unchanged and parses each stored message once with `ParseMessage`. Returning `[]crushevent.Message` would save the list pass on replay (2 → 1 per stored message), and changes `Backend`, `crush.Workspace` and the bridge's `fakeCrush`, but no Crush endpoint.
2. **Parse in `follow` or in `pump`?** Moved to [#186](https://github.com/jamestelfer/acp-bridge/issues/186), which parses in `follow` before `trMu` and keeps `Backend.Events` as `<-chan []byte`. Parsing in `pump` pipelines it onto the stream goroutine, but changes `Backend.Events` and every fake.
3. **Typed tool `input`, permission `params` and result `metadata`.** Implementer's choice in #186: decoding them once in `translate` removes up to 3 decodes of `input` and 2 of `params` per tool call in `diff.go` and `tool.go`. These scale with tool calls, not snapshots.
4. **A pre-validated `diag.Wire` payload.** Implementer's choice in #186: skipping `IsValid` gives 1 debug pass instead of 2 ([02](02-telemetry-abstraction.md)'s area).
5. **Removing the *S*² growth needs a Crush-side change** (part deltas, or the bridge subscribing to finished messages only). Decided 2026-12-06: not now. The cost is under 1% of a core at recorded rates and shows only in debug diagnostic files and remote `--crush-url` bandwidth; revisit if either becomes a reported problem. Nothing above depends on it.
6. **Field order.** Implementer's choice in #186: the single pass relies on `type` preceding `payload` and `data`, which holds in all recorded traces, and the fallback is correct but slower. A trace check in `recorded_test.go` could flag a Crush release that reorders them.

## References

- Code: `internal/bridge/bridge.go:752-776` (`follow`), `:880-1031` (catch-up), `:1209-1246`, `:1301-1368` (downstream decodes); `internal/bridge/sessions.go:21-71`; `internal/bridge/child.go:53-89`; `internal/bridge/turns.go:108-148`; `internal/bridge/run.go:165-176`; `internal/bridge/diff.go:59-104`; `internal/bridge/tool.go:51-53`, `:109-111`; `internal/bridge/acptap.go:213-247`; `internal/translate/keys.go:31-109`; `internal/translate/translate.go:237-553`, `:571-578`; `internal/translate/session.go:12-40`; `internal/subagent/work.go:183-262`, `:367-371`; `internal/diag/wire.go:41-64`; `internal/crush/client.go:181-246`, `:477-498`; `internal/crush/sessions.go:101-107`.
- Go 1.27.4 standard library: `internal/buildcfg/exp.go:87`, `log/slog/json_handler.go:159-178`, `encoding/json/jsontext/decode.go:117-121`, `encoding/json/jsontext/encode.go` (`WriteValue`, `reformatValue`), `encoding/json/jsontext/value.go:96-103`, `:234-240`.
- Traces: `testdata/long-text-cancel.sse`, `testdata/subagents/two-children.sse`, `testdata/subagents/grandchild-fetch.sse`; event mix over all 33 `.sse` files under `testdata/` and `testdata/subagents/`.
- Issues and PRs: [#177](https://github.com/jamestelfer/acp-bridge/issues/177), [#157](https://github.com/jamestelfer/acp-bridge/issues/157), [#161](https://github.com/jamestelfer/acp-bridge/issues/161); PRs [#169](https://github.com/jamestelfer/acp-bridge/pull/169), [#170](https://github.com/jamestelfer/acp-bridge/pull/170), [#171](https://github.com/jamestelfer/acp-bridge/pull/171) (one update kind each); [#176](https://github.com/jamestelfer/acp-bridge/pull/176).
- Sibling documents: [01](01-review-findings.md) (§5 performance, §7 recommendations), [02](02-telemetry-abstraction.md), [04](04-design-session-ownership.md), [05](05-design-capabilities-and-directory-routing.md).
