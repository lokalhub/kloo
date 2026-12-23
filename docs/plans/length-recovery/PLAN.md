# Recoverable length-stop and repeated-reasoning guard

## Problem

A small local model that thinks until its output budget is exhausted
(`finish_reason=length`) with no usable content/tool call ends the kloo run.
`runawayThinkingError` (internal/agent/loop.go) treats that as a fatal
`ErrNoUsableContent` after one retry with thinking disabled. A long-running
task therefore dies on a single thinking blowout instead of continuing.

Pi handles exactly this case: a length stop that ended *below* the caller's
intended output limit is **recoverable** — Pi omits the failed attempt, runs
auto-compaction, and retries the turn once (bounded by
`_overflowRecoveryAttempted`). kloo has the Pi compactor already (opt-in), but
no recoverable-length path.

Two related gaps:

1. **Silent context overflow**: a `finish_reason=length` with output≈0 and the
   prompt filling the window (MiMo-style truncation) is a context overflow, not
   a thinking blowout. kloo's `complete()` only recognises server-reported
   overflow (`contextOverflowLimit(err)`).
2. **Repeated reasoning with no tool call**: the repetition rail (`repeatKey`)
   only compares tool calls. A model that emits near-identical reasoning content
   turn after turn with no tool call is not caught.

## Scope (this change)

Ship the highest-value piece first, **ON by default with a counter** (Pi
parity), with `KLOO_LENGTH_RECOVERY=0` as the kill switch:

- `KLOO_LENGTH_RECOVERY` (env, default **on**) — the recoverable length-stop
  path; `=0` restores the old fatal path.
- A `RailLengthRecovery` soft rail (recorded in `Report.RailFires`) so the
  recovery is observable in the summary and headless JSON.
- `Report.LengthRecoveries` counter (JSON `length_recoveries,omitempty`) so a
  run's recovery count is observable without changing output when zero.

### Behaviour when enabled

On a turn where `runawayThinkingError` would fire (finish_reason=length, no
tool call, no usable content) AND the recovery has not yet been spent this run:

1. Do NOT return the error. Record `RailLengthRecovery`.
2. Drop the failed assistant message from the conversation (it carries no
   usable content; keeping it would make the next request repeat the same
   truncated thinking).
3. Force a compaction on the next assembly (`piManualPending = true`) when Pi
   compaction is on; otherwise the existing structural fold runs. The compaction
   is what reclaims the context pressure that caused the length stop.
4. Append a short corrective user message: the previous reply was cut off at
   the output limit; continue from where you were and emit a tool call.
5. Retry the step (do not consume a step).

Bounded: at most ONE recovery per run (`lengthRecoveryAttempted`). A second
length stop is fatal exactly as before, with the original message.

When `KLOO_LENGTH_RECOVERY=0`, every existing path is byte-identical (no new
rail, no new counter, no changed error).

### Silent-overflow detection (same change)

In `complete()`'s overflow branch, also treat a `finish_reason=length` response
with zero output and prompt usage at/near the window as a context overflow:
shrink the window and rebuild (`errContextShrunk`), the same path a
server-reported overflow takes. This is the MiMo-style case Pi's
`isContextOverflow` Case 3 handles.

## Out of scope (follow-ups)

- Agent-level retry of a completed-but-bad assistant turn beyond the length
  stop.
- `agent_before_settle`-style continuation boundary.
- Repeated-reasoning-content guard (separate issue; needs a normalized
  reasoning hash + nudge/abort threshold).

## Files

- `internal/agent/loop.go` — `runawayThinkingError` call site; recovery branch;
  `lengthRecoveryAttempted`; `lengthRecoveries` counter; env helper.
- `internal/agent/types.go` — `RailLengthRecovery`; `Report.LengthRecoveries`.
- `internal/agent/loop.go` — `complete()` silent-overflow branch.
- `internal/cli/headless.go` — emit `length_recoveries` (omitempty) + human line.
- `docs/convergence-rails.md` — document `KLOO_LENGTH_RECOVERY`.
- Tests: `internal/agent/length_recovery_test.go` (unit + loop-level, mocked
  LLM), silent-overflow test in the loop/complete tests.

## Acceptance

- With the flag off: existing suite byte-identical; `make check` green.
- With the flag on: a mocked LLM that returns a length stop with no tool call
  once, then a valid tool call, produces a run that recovers (rail fired, counter
  1) instead of `ErrNoUsableContent`.
- A second consecutive length stop is fatal.
- Silent overflow: `finish_reason=length`, output=0, prompt≈window ⇒ window
  shrinks and the step rebuilds (no fatal).
