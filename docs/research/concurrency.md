# Concurrency in acp-bridge

An editor sends a prompt, cancels it, and sends a second prompt. The ACP library can start the cancellation handler before the first prompt registers. If that handler cancels whichever prompt happens to be running, it can miss the first prompt or stop the second. Every access to the session could hold the correct mutex and the editor would still see the wrong result.

The bridge needs to remember **which prompt the editor meant**. The last place that knows for certain is the reader of the editor's input. The bridge records the order there and carries that information into the handlers.

That distinction explains much of the concurrency design. A mutex controls who can change a value at a given moment. The protocol determines which changes are still valid, which must happen first, and how long another operation can wait.

This review covers the session deletion branch on 17 December 2026. The bridge requires Crush v0.105.0 or later. The [Crush server reference](../reference/crush-server.md) records the server behaviour behind the analysis. The recommendations below are proposals.

## Where order matters

The bridge combines three sources of information. The editor sends requests over one input stream. Each workspace receives server-sent events (SSE) from Crush. HTTP calls return snapshots and the results of operations. Each source tells the bridge something different about order.

### Editor requests

The input reader records a prompt as soon as it arrives. A cancellation marks the earlier prompts in that session. A handler that registers late can then discover that its prompt was cancelled. Registration waits for validation, so a malformed prompt cannot displace a valid one. This bookkeeping lives in [conn.go](../../internal/bridge/conn.go).

Mode changes need a different rule. Two sessions in the same workspace share one mode. If both change it, the last HTTP response to arrive can describe the first change Crush applied. The bridge gives each request a place in a queue when it reads the line. It holds that place through the HTTP call and the local update. Reads and reconnect restores use the same queue.

[turnLines](../../internal/bridge/turn_lines.go) also orders steers, the messages an editor adds to a running turn. Each session gets its own queue. A steer in one session therefore leaves other sessions free to proceed.

The queue trades strict ordering for progress when a handler never starts. Once a request reaches the front, its handler normally has five seconds to claim its place. A late mode change rejoins at the back. A late steer is refused. Even timely steers have a [server-side limit](../adr/0024-steer-a-running-turn.md): Crush can acknowledge a steer before queuing it. The bridge controls submission order only.

### Crush events

One goroutine reads each workspace's event stream. The stream preserves the order in which Crush sent the events. Crush combines several event sources, so a run can appear to end before its final message arrives.

The bridge [matches the two events](../../internal/bridge/run.go) by identity. The run ID identifies the prompt, and the completion event names the final message. The bridge keeps finishes by message ID, so either event can arrive first. If the named finish never arrives, the bridge proceeds after a one-second grace period. A completion without a message ID needs no partner.

A local sequence number could describe the order of receipt. It could never recover the order in which Crush produced the events. This is the practical distinction in Leslie Lamport's *Time, Clocks, and the Ordering of Events in a Distributed System*. A bridge cannot reconstruct a missing causal relationship by numbering observations after the fact.

A [session load](../../internal/bridge/load_window.go) presents a different problem. Stored history can be ahead of the stream when the read starts and behind it when the response arrives. The bridge continues to update the live turn while holding back conversation updates. It combines the stored messages with the snapshots received during the read. If the load fails, it releases the updates it held back. Replaying history must never settle a live question merely because an old turn ended.

### Editor output

The workspace lock `trMu` covers translation and placing updates on the [sender queue](../../internal/bridge/sender.go). This scope matters. If two goroutines translated under the lock but queued after releasing it, the second could publish first. The translator would then remember a conversation different from the one the editor saw.

A single goroutine drains each workspace queue outside `trMu`. A slow editor can delay output without stopping translation. The cost is memory: the queue has no size limit and warns once at 1,024 pending writes. All workspaces ultimately share the editor connection, so separate queues cannot make a blocked output stream writable.

Before answering a prompt, the bridge normally waits for a marker placed behind the preceding updates. Reaching the marker means the sender finished attempting those writes. A write can fail, the connection can close, or the wait can expire. None of these mechanisms confirms that the editor displayed an update.

## Who owns state

The bridge mixes shared state with single-consumer queues. `Agent.mu` protects the session and workspace registries. `trMu` protects each workspace's translator, replay windows, and directory-wide publications. `session.mu` protects the turn, its prompt, and pending questions and permissions. Atomic pointers let readers see individual snapshots, such as client capabilities, without acquiring another lock. Reading several pointers separately gives no guarantee that the values belong to the same revision.

The [lock hierarchy](../architecture.md#lock-order) describes which locks can nest. The more important review question is often what can block while a lock is held. The bridge keeps Crush calls and editor writes outside `trMu`. It deliberately holds `selMu` across model selection calls and `configMu` across certain editor writes. These choices preserve consistency at the cost of delaying another selection change.

### Prompt lifetimes

A session can outlive many prompts. A prompt can also outlive its right to change the session. When a newer prompt takes over, it waits up to five seconds for the previous handler to return. After that, both handlers can still be running.

Each [prompt](../../internal/bridge/turn.go) owns its run, generation number, and completion channels. The old handler can finish its own work. Before it clears the session's current prompt, it checks that the session still points to it. This identity check protects the replacement even when the old handler runs last.

The channels serve different purposes. `changed` and `resumed` can combine repeated notifications because the receiver checks state again. Closing `handOff`, `cancel`, or `done` records a lasting fact that later receivers can observe. `ended` carries a result. Its non-blocking send can discard a result while another is pending. That deserves a separate test whenever two outcomes can compete, especially a normal run end and a stream failure.

### Finishing a turn

A prompt's own run can finish while a subagent still owes a report. That report can start another run in the parent. An editor that stops listening when the prompt returns would miss the answer. [ADR 15](../adr/0015-hold-prompt-until-dispatched-subagents-report.md) explains why the bridge keeps the prompt open.

The [tracker](../../internal/subagent/work.go) records running children and outstanding reports. A child can finish its run while its report is still in transit. This resembles Dijkstra and Scholten's [termination detection algorithm](https://www.cs.utexas.edu/~EWD/transcriptions/EWD06xx/EWD684.html): deciding that work has ended requires accounting for messages that can start more work. The bridge observes only part of that exchange, so it cannot prove that every such message has arrived.

An event whose parent is unknown waits in a [per-session queue](../../internal/bridge/parking.go) while a worker looks up its ancestors. Other sessions continue, so a parent's report can appear before its child's tool calls. Until the lookup establishes which root owns the event, every held prompt in the workspace waits. One slow lookup can therefore delay unrelated answers.

On the normal completion path, the bridge waits for 400 ms of apparent inactivity before [checking with Crush](../../internal/bridge/hold.go). A busy response restarts the wait. A failed read generally leaves the stream's account standing, with extra retries for an outstanding steer. The checks run one session at a time. Even successful replies describe different instants.

The distinction matters after a disconnect. Stored history lacks `run_complete`, and Crush can report idle while a hook runs with another prompt queued. The [lost-run policy](../adr/0025-fail-a-prompt-whose-run-was-lost.md) therefore uses a separate two-minute quiet period. Neither interval proves that the server has finished. By default, the overall subagent hold has no time limit.

## Design alternatives

### A single owner

An actor is a goroutine that processes messages one at a time and owns the state they change. The bridge already uses this idea for output. The workspace as a whole still has several writers: the event reader, replay handlers, and parent lookup workers all enter the same critical section.

A session actor could handle prompt replacement, cancellation, timer expiry, and completion in one place. This would make competing transitions easier to inspect. It would also introduce a queue whose capacity, shutdown behaviour, and handling of late results need explicit rules. Concurrent senders can reach a mailbox in a different order from the editor's requests. The input reader would still need to preserve their order.

A workspace actor would simplify the coordination between replay, child events, and publication. A long replay could also delay cancellation for every session in the workspace. Either design needs workers for blocking calls. A worker must return enough information for the owner to reject an obsolete result.

The lowest-cost experiment is to separate turn decisions from their effects while keeping the current mutex. A transition takes the current state and an event, checks ownership, and returns the work to perform after unlocking. This makes the decision testable before choosing whether a mailbox would improve it. A state machine library such as `qmuntal/stateless` can describe legal transitions, but the bridge still has to decide which prompt owns each event.

### Scoped workers

[Structured concurrency](https://vorpus.org/blog/notes-on-structured-concurrency-or-go-statement-considered-harmful/) gives each concurrent task an owner responsible for its lifetime. The natural owner of a parent lookup is the workspace. A queued editor update can outlive the request that produced it. Cancelling both when the request ends would lose output.

For a finite set of related reads, [errgroup](https://pkg.go.dev/golang.org/x/sync/errgroup) can limit concurrency and wait for workers. Cancelling siblings on the first error suits operations that need every result. It fits poorly when one failed read should leave the other sessions usable. [singleflight](https://pkg.go.dev/golang.org/x/sync/singleflight) can share duplicate lookups, but it cannot preserve the order of events waiting behind them.

At process level, [oklog/run](https://pkg.go.dev/github.com/oklog/run) pairs each long-running task with a way to interrupt it. The bridge needs a more specific shutdown sequence. An editor can close stdin and keep reading replies. [Serve](../../internal/bridge/bridge.go) allows time for those replies, drops sessions, then drains output alongside cleanup. Some goroutines can still run after it returns. Waiting for every worker would require a reliable way to interrupt every blocking operation.

## Choosing a flow

**Keep the prompt handler sequential. Give one small state machine the decision to finish.** This is the cleanest fit for the existing bridge. A reader should be able to follow the normal request from submission to response in one function. A reviewer should be able to find every reason to reject a late result in one place.

The top level of [runPrompt](../../internal/bridge/bridge.go) already reads well: hand over the session, post the prompt, wait for the run, finish showing its work, and answer. The difficult part lies between the last few steps. The tracker decides whether work looks idle. `confirmIdle` checks Crush and closes steering. `stopShowing` later changes the phase and collects unfinished child calls. A reviewer has to work out what can change between those decisions.

### A worked example

Suppose prompt 7 has no outstanding work. Its quiet period expires and the bridge starts a busy check. While the HTTP request is in flight, the stream reports a new child. Crush then returns the earlier idle result. The prompt is still number 7, so checking the prompt generation alone cannot reject the stale result.

Give the check a pair of numbers: prompt 7, work revision 12. The new child advances the revision to 13. When the result arrives, the decision has three possible outcomes. A superseded prompt finishes only its own cleanup. A current prompt whose work changed waits again. A current prompt with unchanged, eligible work can begin answering, subject to the existing policy for failed reads.

For that last outcome, close admission to new steers, enter `answering`, and claim the child calls belonging to this prompt as one decision. Reserve the resulting updates in order before another event can overtake them. The sender performs the writes, and the prompt handler waits for the flush outside the critical section. Cancellation and hand-off keep their separate completion rules.

The hard part is defining what advances the revision. It must cover changes to the held children, reports owed, relevant run activity, steering, and unresolved parent lookups. An unrelated stream event should leave it alone, or a busy workspace could keep an idle prompt open indefinitely. Activity that starts and finishes during the check must still invalidate the quiet period.

A counter alone cannot supply this guarantee. Today the tracker, parking queues, and session have distinct locks. The [lock rules](../architecture.md#lock-order) forbid holding `park.mu` and `trMu` together. Reading each counter, releasing its lock, and then changing phase would leave another gap. Put admissions and the final decision under one owner, with a consistent rule for which arrives first. For example, register a pending lookup with that owner before launching the worker and retire it after draining its events. Keep the actual parked payloads outside the turn state.

### Alternative designs

The [etcd Raft core](https://github.com/etcd-io/raft/blob/main/README.md) provides a useful example of separating decisions from I/O. It accepts messages and timer ticks and produces state changes and instructions for its caller. Its [integration contract](https://github.com/etcd-io/raft/blob/main/doc.go) specifies which actions must precede others. The bridge could borrow that contract for completion alone. An idle check can run asynchronously, but final updates must enter the ordered queue before the response barrier. Turning every ordinary HTTP call into an event would make the common path harder to follow.

A **workspace event loop** is the best alternative if the completion rules cannot share a small owner. Go's [HTTP/2 server](https://go.googlesource.com/net/%2B/master/http2/server.go) illustrates the division: one loop schedules frames and receives completion reports from potentially blocking writes. In the bridge, a workspace loop could order lookup admission, child routing, replay, and the decision to answer. A per-session loop would need another protocol to decide which session owns a child whose parent is still unknown. The workspace loop costs more to introduce, and it must process large replays in a way that keeps cancellation responsive.

A **serial callback queue** offers a smaller change. The internal [gRPC Go serializer](https://github.com/grpc/grpc-go/blob/v1.86.0/internal/grpcsync/callback_serializer.go) runs callbacks in submission order and exposes a signal when draining finishes. This pattern fits the existing sender. For turn decisions, closures can capture obsolete state and hide which events are legal. Typed inputs make the competing outcomes easier to review. The gRPC implementation is internal and serves only as an example.

A **reconciliation queue** works well when only the latest value matters. The [Kubernetes workqueue](https://pkg.go.dev/github.com/kubernetes/client-go/util/workqueue) combines repeated requests for a key and schedules another pass if the key changes during processing. A burst of command refreshes could become one read followed by a second if needed. Combining text chunks, permission decisions, or tool lifecycle events this way would lose information. A single queue policy cannot serve both kinds of traffic.

### Decision criteria

Use a mutex-backed transition while every operation that can invalidate completion can register with the same owner in a short, non-blocking step. Keep the existing input sequencers, message-ID matching, and output queue. Each solves an ordering problem outside that transition.

Move to a workspace loop if maintaining that rule requires nested locks across independent owners or repeated checks after unlocking. A useful test for the design is whether a reviewer can point to the exact step where a new child either delays the answer or arrives too late to belong to it. If that answer still depends on goroutine scheduling between two checks, changing the queue library has gained little.

## What to test

The highest-value tests force an operation to pause between making a decision and acting on it. The [existing hand-off tests](../../internal/bridge/turn_internal_test.go) already check that a late return leaves the newer prompt running. Two related cases deserve closer inspection. Both are hypotheses from reading the code.

**Late child cleanup.** Pause a posted prompt before `stopShowing`, let its replacement open a child tool call, then release the old handler. `answering` checks prompt identity before changing phase, but returns the old prompt's `posted` flag. `stopShowing` uses that flag to take [all open child calls](../../internal/bridge/child.go) from the session. Check that the old prompt cannot mark the replacement's call failed.

**Work during confirmation.** Pause the final HTTP busy check, then deliver an event that creates a new report obligation. Return the earlier idle answer. `confirmIdle` checks whether a steer arrived during the read. Check that other newly observed work also prevents a premature answer. If the test exposes a gap, compare a work revision at the point the prompt commits to answering, under the same coordination that admits new work.

Run these scenarios with explicit gates so the test controls the order without relying on scheduler timing. The [Go race detector](https://go.dev/doc/articles/race_detector) complements them by finding unsynchronised accesses on executed paths. A lock checker can flag some inversions, but neither tool knows which prompt owns a tool call. For broader coverage, a small model in [P](https://p-org.github.io/P/) could explore combinations of hand-off, cancellation, stream loss, and late completion. Its value depends on keeping the model consistent with the implementation.

Use [Go's `testing/synctest`](https://go.dev/blog/testing-time) for the quiet period and grace timers with an in-memory backend. Its virtual clock can advance while goroutines wait on channels inside the test. Real network I/O and mutex contention do not count as durable blocking. Keep explicit gates for the order of competing events, and run the same scenario with the idle reply arriving on either side of the new child event.
