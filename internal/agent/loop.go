package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lokalhub/kloo/internal/edit"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/repomap"
	"github.com/lokalhub/kloo/internal/tokens"
	"github.com/lokalhub/kloo/internal/tools"
)

// Loop is the autonomous harness. Its dependencies are injected so the
// integration suite can drive it with a mocked LLM and real rails.
type Loop struct {
	Client   llm.LLMClient
	Adapter  tools.ToolAdapter
	Registry *tools.Registry

	// Rails (seams). Checkpoint may be nil (no snapshot/rollback).
	Verifier   Verifier
	Budget     Budget
	Churn      ChurnDetector
	Checkpoint Checkpointer

	// Linter is the fast ADVISORY lint rail. nil ⇒ no lint step; the loop is
	// byte-identical to pre-lint behaviour (off-by-default-safe). When set, after a
	// successful edit the loop runs it on the edited file and appends its output to
	// the conversation as a model-visible observation ONLY. Lint NEVER gates success
	// (verify alone does, at the success gate below) and is NEVER fed to the churn
	// rail (Turn{} below is unchanged) — so it cannot false-churn.
	Linter Linter

	// Memory is the in-process working-memory assembler. nil ⇒ the legacy
	// boundedHistory path (byte-identical to pre-P00: the repo-map budget stays
	// the full ContextTokens and the history is the bounded transcript). When
	// set, act() caps the repo map at mapBudgetTokens(ContextTokens) and routes
	// history assembly + whole-prompt compaction through it.
	Memory WorkingMemory

	// Context assembly.
	Root          string // workspace root for the repo map (empty ⇒ skip map)
	ContextTokens int    // the MODEL'S context window — what it can hold
	// CuratorTokens caps what kloo chooses to ASSEMBLE per step (the repo map),
	// as opposed to ContextTokens, which is what the model can hold. Keeping them
	// separate is the point: a 900k-window model should stop compacting, but must
	// not thereby authorise a 252k-token repo map on every turn. 0 ⇒ fall back to
	// the usable window (the pre-split behaviour).
	CuratorTokens int
	System        string // system prompt
	// SkillsLoaded is how many skills were advertised in System as
	// <available_skills>. Set by the CLI from the loader; the loop only carries it
	// into Report so an inert skills feature is distinguishable from a working one.
	SkillsLoaded int
	// TaskImages are image attachments for THIS run's task message (data URLs), set
	// by the TUI when the user pastes a screenshot. They ride on the first user
	// message as proper image content parts, so the working set never re-sends the
	// pixels and the compaction fold never has to summarise a megabyte of base64.
	//
	// Attached to the task message ONLY: a screenshot is context for the request, and
	// a model that re-reads it every turn is paying for it every turn.
	TaskImages []string
	// ChatSystem, when non-empty, enables the conversational gate: ONE no-tools
	// model call before the agent loop that classifies the user's message as an
	// actionable task (→ run the loop) or conversation (→ reply directly, no run).
	// Empty ⇒ disabled (headless/benchmark, where every input is a real task).
	ChatSystem  string
	Endpoint    string
	Model       string
	Temperature float64
	NoThink     bool
	// ReasoningEffort is the /thinking level for this run ("none", "low", "medium",
	// "high"); empty leaves the request without a reasoning_effort field. NoThink
	// wins over it ("none").
	ReasoningEffort string

	// Subagents. SubagentDepth is how many levels may delegate (0 ⇒
	// DefaultMaxSubagentDepth = 1: the top level delegates, children may not).
	// SubagentLimit caps TOTAL children per run (0 ⇒ DefaultMaxSubagents).
	// EnableSubagents registers the task tool at all; without it the vocabulary is
	// unchanged, so the default path is byte-identical.
	EnableSubagents bool
	// AutoDelegate lets kloo hand work to a subagent ITSELF, without offering the
	// task tool to the model or changing the prompt. Measured on kloo-bench,
	// glimmer never calls the task tool when offered it (0 of 36 calls), so every
	// useful delegation was kloo-initiated anyway — while advertising the tool and
	// its prompt directive coincided with A28 going from a 6-step success to a
	// 29-step explore-stop and A04 from 12 to 25, both with zero delegations. With
	// AutoDelegate alone, a run that never delegates is identical to the default,
	// so any difference is attributable to delegation.
	AutoDelegate bool
	// SubagentMaxSteps caps a delegated child's steps (0 ⇒ half the parent's).
	SubagentMaxSteps int
	// MaxHandoffs caps harness-initiated delegations per run (0 ⇒ 1, the old
	// one-shot behaviour). Children are sequential and never nested.
	MaxHandoffs int
	// DelegateAfterReads hands off to a subagent once the model has made this many
	// read-only turns without an edit (0 ⇒ the legacy trigger: the first explore
	// nudge, 6 turns). Sized from kloo-bench glimmer-only runs: passing runs read a
	// median of 12 before their first edit, failing runs 26. A trigger at 6 fired on
	// 92% of runs glimmer ALREADY solves — on A06 it handed off at read 6 when
	// glimmer edits at read 9 and passes in ~200s, and the handoff then timed out.
	DelegateAfterReads int
	// OnSubagent fires as soon as a delegated child finishes, with its step count,
	// terminal reason, and the error that ended it (nil unless reason is
	// ReasonError). Written to the log immediately so it survives a hard kill: the
	// bench harness SIGTERMs kloo at its 2400s ceiling, kloo has no signal handling,
	// and KLOO_RESULT_JSON is never printed — so subagent_steps was lost on exactly
	// the timeout cases the child budget needs sizing against.
	//
	// The error is passed because reason alone is not diagnosable. On kloo-bench a
	// run of children all died at step 1 with reason=error and no further detail;
	// the cause (two concurrent arms contending for one GPU, so the routed child's
	// model could not load) had to be recovered by correlating timestamps across
	// arms. The reason says a child failed; only the error says why.
	OnSubagent    func(steps int, reason Reason, err error)
	SubagentDepth int
	SubagentLimit int
	// SubagentModel / SubagentEndpoint route delegated work to a DIFFERENT model
	// than the parent loop. Empty ⇒ the child uses the parent's.
	//
	// Measured on kloo-bench: of the 9 cases kloo loses to grok on glimmer, kloo
	// passes 5 on qwen with the identical harness (A06 A22 A29 C65 C66). The
	// harness can solve them; the model will not act. Routing the delegated subtask
	// to a model that does act is the honest use of that finding — a cheap model
	// drives the loop, a capable one does the work that needs doing.
	SubagentModel    string
	SubagentEndpoint string
	// NewSubagentClient builds the child's client when routing to another model.
	// Injected by the CLI, which owns the API key and timeout options — the agent
	// package must not have to know about credentials. Nil ⇒ routing is skipped
	// and the child shares the parent's client, so a misconfiguration degrades to
	// current behaviour instead of producing an unauthenticated child.
	NewSubagentClient func(endpoint, model string) llm.LLMClient
	// Distiller routing (distill.go). The compaction summariser has always run on
	// the run's own model; these route it elsewhere and bound the brief.
	// Zero values mean "exactly what kloo did before": on, own model, built-in
	// word cap — so a Loop built without them is byte-identical to the old one.
	//
	// DistillOff disables the pass (the config layer's "distill.enabled": false /
	// --no-distill / KLOO_DISTILL=0). DistillModel/DistillEndpoint name a SECOND
	// model for it; DistillMaxWords overrides the 220-word brief.
	DistillOff      bool
	DistillModel    string
	DistillEndpoint string
	DistillMaxWords int
	// NewDistillClient builds the summariser's client when routing to another
	// model, the same seam as NewSubagentClient: the CLI owns the credentials.
	// nil (or a nil return) ⇒ the run's own client, which is the fail-open path.
	NewDistillClient func(endpoint, model string) llm.LLMClient
	// ManualCompact, when true, makes the next prompt assembly run a Pi-style
	// compaction (compaction.go) even if the projected prompt is under the
	// trigger. Set by the TUI's /compact command and cleared by the assembly
	// that consumes it, so one request compacts once.
	ManualCompact bool
	// piManualPending is the consumed-once latch for ManualCompact: the TUI sets
	// ManualCompact, buildPrompt turns it into piManualPending for the ONE
	// assembly that follows, and Assemble consumes the pending flag. Unexported
	// so the latch is internal bookkeeping, not another knob.
	piManualPending bool
	// subagentDepth is THIS loop's own nesting level, set when a parent builds a
	// child. Unexported: callers configure the limit, not the position. Without
	// it a child re-registered the task tool at depth 0 on its own Run and could
	// delegate forever — the depth limit was cosmetic.
	subagentDepth int
	// subagentSpawns is the run-wide child counter, shared with children so the
	// limit counts TOTAL descendants rather than resetting per level.
	subagentSpawns *int
	Now            func() time.Time // injectable clock (defaults to time.Now)
	// SessionHistory is the conversation from PRIOR runs in the same session (the
	// TUI reuses one Loop across submissions). It is seeded into working memory as
	// the oldest tail, so a follow-up ("what's the issue?", "now do the other
	// file") sees what happened before — summarized oldest-first under window
	// pressure, while the current task stays pinned. nil ⇒ a standalone run
	// (byte-identical to before; headless and one-shot set nothing).
	SessionHistory []llm.Message
	// MaxConversation bounds how many recent transcript messages (plus the
	// original task) are sent to the model per request, so the per-request prompt
	// can't grow unbounded across a long run and overflow a small model's context
	// window (the repo-map section of the system prompt is separately bounded by
	// ContextTokens). 0 ⇒ DefaultMaxConversation.
	MaxConversation int

	// StallRounds is the stall backstop threshold: after this many CONSECUTIVE
	// no-progress turns (no edit landed, the file tree unchanged, AND the verify
	// result unchanged) the loop stops as ReasonAnswered — the model is spinning on
	// redundant read-only/no-op commands without calling finish. This is a
	// no-progress counter (it resets to 0 on any progress), ORTHOGONAL to MaxSteps:
	// it fires at a small N (≈ ChurnRounds), hundreds of steps before the budget
	// ceiling, so the two never overlap. 0 ⇒ DefaultStallRounds.
	StallRounds int

	// MaxRepairAttempts bounds how many ENRICHED repair observations the loop emits
	// per edit target before falling back to the bare error string. When an
	// edit_file fails as a no-match/ambiguous match (a SEARCH the model can fix
	// against the real file), the loop replaces the bare error with the file's
	// actual contents + a "fix this edit" instruction (repair.go) — but only this
	// many times per path, so a model that keeps failing terminates via the existing
	// churn/budget/stall rails rather than being enriched forever. It governs
	// ENRICHMENT only, never termination. 0 ⇒ DefaultMaxRepairAttempts.
	MaxRepairAttempts int

	// PromptCache, when true, asks the provider to cache the stable prompt prefix
	// by marking its last message with a cache breakpoint. Resolved upstream in
	// internal/config (mode + provider allowlist); this layer only places the
	// marker and never learns a provider name.
	PromptCache bool

	// RepeatNudgeRounds / RepeatAbortRounds tune the repetition rail: how many
	// IDENTICAL consecutive tool calls (name + args) before the loop injects one
	// corrective observation, then halts the run as churn. 0 ⇒ the package
	// defaults (DefaultRepeatNudgeRounds / DefaultRepeatAbortRounds).
	RepeatNudgeRounds int
	RepeatAbortRounds int

	// ExploreNudgeRounds / ExploreAbortRounds tune the exploration rail: how many
	// CONSECUTIVE read-only turns (read_file/list_dir, no edit/run_command) before
	// the loop nudges the model to act, then stops the run. 0 ⇒ the package defaults.
	ExploreNudgeRounds int
	ExploreAbortRounds int
	// ExploreTotalCap bounds consecutive read-only turns regardless of novelty;
	// 0 ⇒ DefaultExploreTotalCap.
	ExploreTotalCap int
	// NoFinalAnswer disables the closing tool-free reply on a cut-short run
	// (finalanswer.go). The free salvage of existing prose still applies.
	NoFinalAnswer bool
	// MaxOutputTokens is the per-request completion cap (max_tokens).
	// 0 ⇒ computed per request from the window and the estimated prompt
	// (outputcap.go); negative ⇒ never sent, which is kloo's historical behaviour.
	MaxOutputTokens int
	// ExploreTokenCap bounds tokens spent on consecutive read-only turns;
	// 0 ⇒ DefaultExploreTokenCap, negative ⇒ disabled.
	ExploreTokenCap int
	// ExploreSaturationWindow/Min configure the new-ground saturation rail;
	// 0 ⇒ the defaults, negative window ⇒ disabled.
	ExploreSaturationWindow int
	ExploreSaturationMin    float64

	// ctxShrinks counts overflow recoveries performed this run.
	ctxShrinks int

	// EditFailLimit is how many consecutive failed edit_file attempts (no successful
	// edit between) before the run halts as churn. 0 ⇒ DefaultEditFailLimit.
	EditFailLimit int

	// StopOn is the A7 hard-stop policy: detectable early terminations for off-scope
	// edits, read-only writes, and repeated verifier failures. The zero value (no
	// rule active) leaves all existing churn/budget behaviour unchanged.
	StopOn StopPolicy

	// PromiseNudgeLimit is how many times a turn that narrates a next action with no
	// tool call is nudged to actually emit the call before the run accepts the calm
	// answered-stop. 0 falls back to DefaultPromiseNudgeLimit.
	PromiseNudgeLimit int

	// OnState, if set, is called as the machine enters each state — a test seam
	// for asserting the act→apply→verify→decide→stop sequence.
	OnState func(State)

	// Observation hooks for a UI (Phase 05). All are optional and nil-gated, so
	// the loop's core behaviour is unchanged when they are unset:
	//   - OnDelta: streamed assistant content deltas. When set, act() uses the
	//     streaming client path (Stream) so the UI can render token-by-token;
	//     when nil, act() uses non-streaming Complete (unchanged).
	//   - OnTool: each dispatched tool call with its result/error.
	//   - OnProgress: a per-turn progress snapshot (step + budget counters).
	//   - OnBeforeEdit: called before dispatching an edit tool; returning false
	//     skips the edit (the approve-each "reject" path). nil ⇒ always apply.
	//   - OnRetry: a transient model-call failure is about to be retried after a
	//     wait (so a UI can show "model timed out, retrying 1/2…"). nil ⇒ silent.
	OnDelta    func(content string)
	OnTool     func(call tools.Call, res tools.Result, err error)
	OnProgress func(step, maxSteps, tokens, maxTokens int)
	// OnMessage fires once per assistant turn with the COMPLETE message (content
	// and any reasoning the backend reported separately), BEFORE the turn's tool
	// call is dispatched. OnDelta is a token stream; this is the settled turn —
	// what a JSONL event consumer needs to see a message as one record. nil ⇒
	// no-op, so headless/TUI output is unchanged when it is unset.
	OnMessage    func(content, reasoning string)
	OnBeforeEdit func(call tools.Call) bool
	OnRetry      func(attempt, max int, err error, wait time.Duration)
	// OnNotice is a one-line message FOR THE USER (not the model): something the run
	// did that they would otherwise only find out about by reading a counter. The TUI
	// renders it as a dim line. nil ⇒ dropped, so headless is unchanged.
	OnNotice func(text string)

	// Watched means a human is sitting at the prompt and can stop the run themselves
	// (the TUI sets it; headless and kloo-bench leave it false).
	//
	// It changes what a rail DOES, never when it fires. The rails were tuned where
	// nobody is watching: on a benchmark, ending a flailing run is cheap — it saves
	// GPU time and the arm still gets scored. In front of a person it is the
	// expensive outcome: they can see it is stuck, they have Esc, and what they
	// wanted was for it to keep trying. Same signal, opposite right answer, and kloo
	// only ever implemented the benchmark one — so a user's task died at step 6 with
	// "NO PROGRESS (churn)" and a request to type it again.
	//
	// So when Watched, the rails that END a run hand the model their corrective and
	// continue instead, up to maxWatchedRailContinues times. Bounded because a model
	// that will never converge must still stop, and honest because every rescue is
	// announced (OnNotice) and tallied (RailWatchedContinue).
	Watched bool

	// LLMRetries is the resolved number of EXTRA model-call attempts to make after
	// the first when a call fails transiently (endpoint timeout, cold model load,
	// 5xx, dropped connection). Config resolution supplies the default; 0 disables
	// retry.
	LLMRetries int
	// RetryBaseDelay is the first backoff wait; it doubles each attempt. 0 ⇒
	// DefaultRetryBaseDelay. (Tests set it tiny to stay fast.)
	RetryBaseDelay time.Duration
	// RetryMaxDelay caps exponential retry backoff. 0 ⇒ no cap.
	RetryMaxDelay time.Duration
	// ColdStartPatience is how long to keep retrying when the endpoint explicitly
	// reports it is STARTING ("powering on", "scheduler_busy"), beyond the normal
	// retry count. 0 ⇒ DefaultColdStartPatience. A generic 503 does not qualify: a
	// server that is down, not starting, must still exhaust and fail.
	ColdStartPatience time.Duration
	// RetryableStatusCodes controls which HTTP statuses retry. nil ⇒ defaults.
	RetryableStatusCodes []int

	// isSubagent marks a delegated child loop (set by runSubagent, never by a
	// caller). A child is an INVESTIGATOR: its job is to read and report back, and
	// finishing without editing is the correct outcome — so the no-edit-finish rail
	// must not fire inside one.
	isSubagent bool

	// createdPaths are files this run brought into existence. They are the run's
	// DELIVERABLE, never the specification it is graded against, so the
	// verify-path guard must not close them (see protectedByVerify).
	createdPaths map[string]bool

	// Tokens is the calibrating token estimator. It learns the model's real
	// chars-per-token ratio from reported usage, so budgeting stops relying on a
	// fixed guess. nil ⇒ the package default estimate (still entropy-aware).
	Tokens *tokens.Calibrator

	// MapPosition controls where the curated repo map is placed in the prompt:
	// MapPositionTail (default, cache-friendly) or MapPositionSystem (legacy).
	MapPosition string

	// pinnedMap holds the frozen repo map for MapPositionPinned, so the block is
	// byte-identical turn to turn and stays inside the cacheable prefix.
	pinnedMap     string
	pinnedMapTurn int
	// mapIndexRoot/Files/Symbols cache the workspace walk and symbol extraction
	// across turns (see mapIndex). Keyed on Root so a Loop reused across
	// workspaces cannot serve a stale tree, and on mapIndexGen so a file this run
	// creates or deletes is picked up by the next turn's map.
	mapIndexRoot    string
	mapIndexGen     int
	mapIndexFiles   []repomap.Node
	mapIndexSymbols map[string][]repomap.Symbol
	// mapGen counts tree-changing turns. Bumped by the loop whenever a mutating
	// tool runs, so mapIndex can tell "nothing changed since the walk" from
	// "the file set may have moved".
	mapGen int

	// Per-run prompt-cache accounting, reset at the top of every Run (the TUI
	// reuses one Loop across submissions). Unexported: the Report is the contract.
	promptTokens       int
	cachedPromptTokens int
	// VerifyCmd is the verify command as configured, used to identify the files
	// that are the SPECIFICATION for this run (see protectedByVerify). Kept
	// separate from VerifyResult.Command because protection must work before the
	// first verify has ever run.
	VerifyCmd string
	// Scope is the model-facing write policy for this run (nil ⇒ unscoped). The
	// write tools enforce it already; the LOOP needs it to answer a different
	// question — before composing a corrective, is the file this failing test lives
	// in one the model is even allowed to change? See baseline.go for the incident
	// where it was not, and kloo ordered the edit anyway 21 times.
	Scope *tools.ScopePolicy
	// walkedCache memoises the workspace file list used to resolve paths printed by
	// a test runner onto real files (baseline.go). One walk per run at most.
	walkedCache []string
	// verifyScopeNote is appended to the pinned last-verify block when the failing
	// verify is one the scope policy will not let the model fix. Empty on every other
	// turn, so the pin is byte-identical to before whenever it does not apply.
	verifyScopeNote string
	// curEditAnchor is the text the most recent edit targeted; the file pin centres
	// its window on it (KLOO_PIN_WINDOW).
	curEditAnchor string
	// editOnlyLeft is the force-edit rail's remaining budget: while it is > 0, act()
	// advertises only the tree-changing tools AND the loop refuses any other call
	// instead of dispatching it. An edit releases it immediately; otherwise it
	// decays, so a model that will not edit can never be trapped. See forceEdit().
	editOnlyLeft int
	// staleAnchorPath is the path whose most recent edit failed on a SEARCH anchor
	// that is not in the file (edit.ErrSearchNotFound), and staleAnchorUsed records
	// whether this run has already spent its one re-read of it. Together they exempt
	// exactly ONE read_file of exactly that path from the force-edit withhold above.
	//
	// Measured on sofronios-legacy, 2026-10-21 (v0.36.3, a single-file TypeScript
	// task): the first edit failed on a stale anchor and the rail then refused every
	// read that could have corrected it — 13 withheld read_files, 3 more guessed
	// edits failing the same way, 847,520 tokens over 34 steps, nothing landed,
	// BUDGET-EXCEEDED. A second run on the same app the same day: 15 consecutive
	// withheld reads after its first edit, and it left a call site with no method
	// behind it because it could not see the file it had just changed.
	//
	// The rail is right in general — the spin it breaks is RE-reading a file the
	// model has already seen — but a failed SEARCH is positive evidence that its
	// copy of THAT file is wrong, and re-anchoring to the real bytes is the only
	// recovery from it. Hence one read, for that path only, and never for any other
	// failure: a scope, verify-path or churn refusal is not evidence of staleness.
	staleAnchorPath string
	staleAnchorUsed bool
	// editsImpossible latches once the SCOPE has refused a write this run. The
	// force-edit rail then stops arming, because forcing an edit the policy will
	// reject cannot produce one.
	//
	// Measured on a read-only question against kloo's own tree under
	// --read-only '**': the explore rail armed force-edit, which WITHHELD read_file
	// (errEditOnlyTurn), the model then attempted two writes — including inventing a
	// docs/ file nobody asked for — and both were denied. Four turns of a 25-turn
	// run spent making a write that was impossible from the start, with the model's
	// ability to read taken away to compel it.
	//
	// A scope denial is the exact, general signal: it covers deny, read_only and
	// outside_allow alike, needs no guess about whether a glob is universal, and
	// cannot fire on a run where writes are genuinely available.
	editsImpossible bool
	// lastPromptMsgs is the previous turn's prompt, kept to measure how much of this
	// turn's is a byte-identical prefix of it (reprefill.go). That suffix is what a
	// provider's cache cannot serve and kloo pays for again every turn.
	lastPromptMsgs []llm.Message
	rePrefill      RePrefillStats
	// lastPromptChars is the character count of the request act() just built,
	// paired with the prompt_tokens the provider reports back to calibrate the
	// estimator. Consumed (and cleared) by observeUsage, so a turn whose chars we
	// did not measure — the chat gate builds its own messages — teaches nothing
	// rather than teaching a zero.
	lastPromptChars int
	// toolCharsCache memoises the marshalled size of the tool schemas, which do
	// not change within a run.
	toolCharsCache int
	// lastGauge is the window occupancy of the most recent assembled prompt
	// (contextgauge.go), recorded by buildPrompt so the status line and the run
	// report can read it without re-assembling. Read-only to everyone else.
	lastGauge ContextGauge
	// mapContentBytes / mapContentSkipped are the last map assembly's content load:
	// bytes of workspace source held, and how many files the aggregate budget shed.
	// Reported so a map that has quietly stopped describing most of the repo is
	// visible — the working-set cap reported itself "BINDING" while binding nothing
	// for three releases, and that was only found by measuring a run.
	mapContentBytes   int64
	mapContentSkipped int
	// peakRSS is the highest resident-set size seen at a step boundary, in bytes.
	// Reported whether or not the ceiling trips, because "how close did this run
	// get" is the number that says whether the ceiling is set sensibly — and
	// because being OOM-killed at 44 GB left no diagnosis at all.
	peakRSS uint64
}

func (l *Loop) onState(s State) {
	if l.OnState != nil {
		l.OnState(s)
	}
}

// DefaultMaxConversation bounds the transcript history per request when the loop
// does not set MaxConversation. Sized so a multi-step run keeps the per-request
// prompt small enough for an 8B–30B local model's context window; the cumulative
// token budget (budget.go) is the separate run-level ceiling.
const DefaultMaxConversation = 30

// DefaultStallRounds is the stall backstop used when StallRounds is unset. Kept
// small (a handful of turns) so a spinning model is caught quickly, yet large
// enough to let the model read a few files before its first edit without tripping.
const DefaultStallRounds = 3

// DefaultLLMRetries / DefaultRetryBaseDelay bound the transient-failure retry on
// model calls. Local endpoints (llama.cpp/llama-swap) routinely fail one call
// transiently — a cold model load or a slow prefill trips the stream idle timeout,
// or the connection drops — and a single such failure should NOT discard a long
// run. We retry a couple of times with exponential backoff before surfacing the
// error. See [[kloo-completion-termination]].
const (
	// DefaultLLMRetries is deliberately patient. The cost is ASYMMETRIC: a retry
	// costs seconds of backoff, while giving up discards the whole run — minutes
	// of work and every edit already made. Measured on kloo-bench, one loss was a
	// 502 that exhausted 2 retries (~6s of patience) on a gateway that recovers in
	// tens of seconds. With the 2s/30s backoff this is roughly a minute.
	DefaultLLMRetries     = 5
	DefaultRetryBaseDelay = 2 * time.Second
	// DefaultColdStartPatience bounds retrying an endpoint that says it is powering
	// on. Measured on kloo-bench: a serverless worker cold start rejected requests
	// for longer than the ~60s normal retry window, and four cases across both arms
	// of a paired run ended as errors at step 1 without running at all.
	DefaultColdStartPatience = 10 * time.Minute
)

// DefaultMaxRepairAttempts is the per-target edit-repair cap when MaxRepairAttempts
// is unset: up to this many CORRECTIVE observations per edit target (file contents
// for a no-match, or the grammar nudge for a malformed block) before the bare error
// returns and the churn/budget rails take over. Three gives a weak/reasoner model a
// real chance to recover its SEARCH or its block format instead of giving up.
const DefaultMaxRepairAttempts = 3

// DefaultRepeatNudgeRounds / DefaultRepeatAbortRounds bound the repetition rail:
// after a model fires the IDENTICAL tool call (name + args) this many times in a
// row, the loop first injects ONE corrective observation (nudge), then halts the
// run as churn (abort) if it keeps going. This catches degenerate repetition the
// repeated-failure/edit rails miss — most importantly a read-only spin (the same
// read_file/list_dir over and over), which leaves no edit or verify signal. Kept
// a touch above the verify/edit churn rounds so a legitimate read-twice never
// trips it. See [[kloo-churn-flail-gap]].
const (
	DefaultRepeatNudgeRounds = 3
	DefaultRepeatAbortRounds = 6
)

// DefaultExploreNudgeRounds / DefaultExploreAbortRounds bound the exploration rail:
// after this many CONSECUTIVE read-only turns (read_file/list_dir, no edit / write
// / run_command) the model is inspecting without acting — a weak model (e.g. a 2B
// ollama model) gets stuck analyzing and asking questions instead of editing, and
// no other rail catches it (different files each turn ⇒ not repetition; no verify
// change ⇒ not stall; no edit/failure ⇒ not churn). After the nudge it is told to
// act or ask-and-stop; after the abort the run stops (ReasonAnswered) so the human
// can step in. Generous so a legitimate read-many-then-edit run is never cut off.
const (
	DefaultExploreNudgeRounds = 6
	DefaultExploreAbortRounds = 16
	// DefaultExploreTotalCap bounds TOTAL consecutive read-only turns. 16 distinct
	// reads is normal on a real repo; 40 without a single edit is a spiral.
	DefaultExploreTotalCap = 40
	// DefaultExploreTokenCap bounds exploration in TOKENS rather than turns.
	//
	// A turn count is the wrong unit, because every turn re-sends the whole prompt:
	// 40 read-only turns costs ~320k tokens at ctx 8000 and ~4M at ctx 131072. One
	// threshold therefore means two completely different things, and at a large
	// window the turn cap is so far away that nothing stops a run that has spent
	// millions of tokens learning nothing. Reported directly: a question task that
	// consumed ~2M tokens and never stopped.
	//
	// 2,000,000 is set as a BACKSTOP, not a tuning: it sits above what the bench's
	// known-good runs spend (those run at ~32k windows, where 20-30 reads — the
	// amount kloo's own notes say a one-file fix needs — costs well under 1M), so
	// it should not change a run that was going to succeed. It exists to end the
	// runs that were never going to.
	DefaultExploreTokenCap = 2_000_000
	// Saturation: the share of recent read-only turns that covered NEW ground.
	//
	// The existing rails ask "how many reads?". This asks "are the reads still
	// teaching it anything?" — which is the thing a turn count is a poor proxy for.
	// Early exploration runs near 1.0; a model that has understood the code decays
	// toward 0 as it re-reads and circles. That decay is the honest signal that it
	// has the context it is going to get, because it is derived from the model's own
	// behaviour rather than a guess about repo size. A fixed turn count is wrong in
	// both directions at once: a small question saturates in 3 turns, a real
	// investigation in a monorepo may legitimately need 30.
	DefaultExploreSaturationWindow = 8 // read-only turns in the sliding window
	// 0.35, not 0.25: with a window of 8 the band this rail owns is "1 or 2 new
	// targets in the last 8 reads" (0 is the streak rail's). A min of 0.25 would
	// exclude 2/8 and leave the rail covering a single ratio, which is too thin to
	// be worth the mechanism.
	DefaultExploreSaturationMin = 0.35
	// maxContextShrinks bounds overflow recovery ACROSS the run. The per-call flag
	// alone was not enough: each rebuild is a fresh call, so it reset every time and
	// a non-converging shrink span 1536 times.
	maxContextShrinks = 4
)

// DefaultEditFailLimit bounds the failed-edit rail: after this many CONSECUTIVE
// edit_file attempts that fail to apply (malformed block, no-match, rejected) — with
// no successful edit in between (reads don't reset it) — the run halts as churn. The
// model can't produce a valid edit and is flailing (edit↔read), which no other rail
// catches (the call/edit varies → not repetition; reads break the explore streak; no
// verify signal in unverified mode). Past the repair-nudge budget (3) plus slack. See
// [[kloo-churn-flail-gap]].
const DefaultEditFailLimit = 5

// DefaultPromiseNudgeLimit bounds the promised-but-didn't-act rail: how many times a
// turn that NARRATES a next action ("let me run X") with no tool call is nudged to
// actually emit the call before the run accepts the calm answered-stop. The counter
// resets the moment the model emits a real call, so it bounds only consecutive
// all-talk turns — a model that acts between promises is never cut off.
const DefaultPromiseNudgeLimit = 3

// editTools are the tool names that mutate the tree (trigger a lazy checkpoint).
func isEditTool(name string) bool {
	return name == tools.NameEditFile || name == tools.NameWriteFile
}

// mutated reports whether the dispatched call may have CHANGED the tree, and so
// whether the verify gate owes a re-check. It is the COMPLEMENT of read-only, not
// an allowlist of edit tools: MCP-bridged tools register into the same
// tools.Registry under arbitrary server-supplied names (internal/mcp/bridge.go), so
// an allowlist would skip the regression check after a real mutation until some
// later edit_file happened to run. An unrecognised tool therefore defaults to
// MUTATING — the same conservative default the shell-command classifier in
// internal/tools/readonly_command.go already takes, and for the same reason: a miss
// costs one extra verify, a false "read-only" costs a missed regression.
func mutated(readOnlyTurn, timedOut bool, derr error) bool {
	if readOnlyTurn {
		return false
	}
	// A command that was KILLED for exceeding its timeout still RAN: run_command
	// returns the partial result alongside ErrCommandTimeout, so a half-finished
	// `npm install` or `sed -i` may already have changed the tree. derr != nil does
	// not mean "nothing landed" here.
	return derr == nil || timedOut
}

// isReadOnlyTool reports whether a tool only inspects (no mutation, no shell).
func isReadOnlyTool(name string) bool {
	return name == tools.NameReadFile || name == tools.NameListDir ||
		name == tools.NameReadDir || name == tools.NameSearch ||
		name == tools.NameCommandOutput || name == tools.NameViewImage
}

// stallLimit is the effective stall backstop threshold.
// maxWatchedRailContinues bounds how many times ONE run may be rescued from a
// terminal rail while a human watches. Three: enough that a model which is merely
// stuck on one file gets real chances to recover, few enough that a model which is
// hopeless reaches the same stop it used to, a few turns later.
const maxWatchedRailContinues = 3

// notice sends a one-line message to the user (no-op when nothing is listening).
func (l *Loop) notice(format string, args ...any) {
	if l.OnNotice != nil {
		l.OnNotice(fmt.Sprintf(format, args...))
	}
}

// rescueFromRail reports whether a rail that would end the run may instead carry on,
// consuming one of the run's rescues. False in every non-interactive run, so the
// headless path and every benchmark arm keep the exact stop they had.
func (l *Loop) rescueFromRail(used *int) bool {
	if !l.Watched || *used >= maxWatchedRailContinues {
		return false
	}
	*used++
	return true
}

func (l *Loop) stallLimit() int {
	if l.StallRounds > 0 {
		return l.StallRounds
	}
	return DefaultStallRounds
}

// repairLimit is the effective per-target repair-enrichment cap (mirrors the
// stallLimit 0-⇒-default seam).
func (l *Loop) repairLimit() int {
	if l.MaxRepairAttempts > 0 {
		return l.MaxRepairAttempts
	}
	return DefaultMaxRepairAttempts
}

// repeatNudgeRounds / repeatAbortRounds are the effective repetition-rail
// thresholds (mirror the stallLimit 0-⇒-default seam).
func (l *Loop) repeatNudgeRounds() int {
	if l.RepeatNudgeRounds > 0 {
		return l.RepeatNudgeRounds
	}
	return DefaultRepeatNudgeRounds
}

func (l *Loop) repeatAbortRounds() int {
	if l.RepeatAbortRounds > 0 {
		return l.RepeatAbortRounds
	}
	return DefaultRepeatAbortRounds
}

// exploreNudgeRounds / exploreAbortRounds are the effective exploration-rail
// thresholds (mirror the stallLimit 0-⇒-default seam).
func (l *Loop) exploreNudgeRounds() int {
	if l.ExploreNudgeRounds > 0 {
		return l.ExploreNudgeRounds
	}
	return DefaultExploreNudgeRounds
}

// exploreTotalCap bounds consecutive read-only turns however varied they are.
// Sized for a real repo: kloo-bench cases need 20-30 reads to locate a one-file
// change, so the cap must clear that comfortably while still stopping a spiral.
func (l *Loop) exploreTotalCap() int {
	if l.ExploreTotalCap > 0 {
		return l.ExploreTotalCap
	}
	return DefaultExploreTotalCap
}

// exploreTokenCap is the token ceiling for a read-only span. A negative configured
// value disables the rail outright (0 keeps the built-in backstop) — the usual
// "0 means default" convention would otherwise leave no way to turn it off.
func (l *Loop) exploreTokenCap() int {
	if l.ExploreTokenCap < 0 {
		return 0
	}
	if l.ExploreTokenCap > 0 {
		return l.ExploreTokenCap
	}
	return DefaultExploreTokenCap
}

func (l *Loop) exploreSaturationWindow() int {
	if l.ExploreSaturationWindow < 0 {
		return 0
	}
	if l.ExploreSaturationWindow > 0 {
		return l.ExploreSaturationWindow
	}
	return DefaultExploreSaturationWindow
}

func (l *Loop) exploreSaturationMin() float64 {
	if l.ExploreSaturationMin > 0 {
		return l.ExploreSaturationMin
	}
	return DefaultExploreSaturationMin
}

func (l *Loop) exploreAbortRounds() int {
	if l.ExploreAbortRounds > 0 {
		return l.ExploreAbortRounds
	}
	return DefaultExploreAbortRounds
}

func (l *Loop) editFailLimit() int {
	if l.EditFailLimit > 0 {
		return l.EditFailLimit
	}
	return DefaultEditFailLimit
}

func (l *Loop) promiseNudgeLimit() int {
	if l.PromiseNudgeLimit > 0 {
		return l.PromiseNudgeLimit
	}
	return DefaultPromiseNudgeLimit
}

// isRepairableEditFailure reports whether an edit failure is fixable by the model
// re-issuing a corrected SEARCH against the real file contents: a no-match
// (ErrSearchNotFound) or an ambiguous match (ErrAmbiguousMatch). A malformed
// block, path escape, or read error is NOT repairable-by-content — the bare error
// already tells the model to fix the block shape — so it is excluded here.
func isRepairableEditFailure(err error) bool {
	return errors.Is(err, edit.ErrSearchNotFound) || errors.Is(err, edit.ErrAmbiguousMatch)
}

// smartChurn reports whether malformation-aware churn is on (KLOO_SMART_CHURN=1).
// A repeated CORRECTABLE edit failure (malformed block, unmatched SEARCH,
// edit-on-missing) is the model trying to fix its FORMAT/tool-use, not repeating a
// wrong APPROACH — so it should be bounded by the per-target repair budget
// (repairLimit) via a corrective, NOT counted toward the no-progress churn rail
// that halts at N. Off ⇒ stock behavior (correctable failures still churn at N).
func smartChurn() bool {
	v := os.Getenv("KLOO_SMART_CHURN")
	return v != "" && v != "0"
}

// maxConv returns the effective per-request transcript bound.
func (l *Loop) maxConv() int {
	if l.MaxConversation > 0 {
		return l.MaxConversation
	}
	return DefaultMaxConversation
}

// boundedHistory keeps at most max transcript messages per request: always the
// first message (the original task, so the goal is never dropped) plus the most
// recent (max-1) messages. This caps the per-request prompt size on a long run
// instead of resending an ever-growing transcript every turn.
func boundedHistory(convo []llm.Message, max int) []llm.Message {
	if max <= 0 || len(convo) <= max {
		return convo
	}
	out := make([]llm.Message, 0, max)
	out = append(out, convo[0])                      // the task
	out = append(out, convo[len(convo)-(max-1):]...) // most recent (max-1)
	return out
}

// ResetForNewSession clears the per-conversation state a reused Loop carries
// between runs so the next task starts a FRESH session — the TUI's /new
// command, which keeps one Loop for the whole process. Run already resets the
// per-RUN counters (Budget, Churn, re-prefill accounting); what it does NOT
// reset is the state that describes the CONVERSATION: the carried
// SessionHistory (prior turns), the last assembled prompt's gauge (so /context
// does not report the old session's occupancy as the new one's), and the
// manual-compaction latch. Without this, a task submitted after /new would
// still be seeded with the previous session's history and the model would
// answer the new session from the old one's context.
//
// The loop's configuration (System, Model, Registry, Memory, ...) is left
// untouched: /new starts a fresh conversation, not a fresh kloo.
func (l *Loop) ResetForNewSession() {
	if l == nil {
		return
	}
	l.SessionHistory = nil
	l.ManualCompact = false
	l.piManualPending = false
	l.lastGauge = ContextGauge{}
}

// Run drives the loop to a terminal Report. The error return is reserved for a
// programming/setup failure (e.g. a missing dependency); ordinary run outcomes
// (including failures) are carried in the Report, never as an error.
func (l *Loop) Run(ctx context.Context, task string) (*Report, error) {
	// Verifier is intentionally NOT required: a nil Verifier is "unverified mode"
	// (no verify command configured or auto-detected), where finish is honoured but
	// no run is labelled success. The other deps are always required.
	if l.Client == nil || l.Adapter == nil || l.Registry == nil || l.Budget == nil || l.Churn == nil {
		return nil, errors.New("agent: Loop is missing a required dependency")
	}
	now := l.Now
	if now == nil {
		now = time.Now
	}

	// Per-run state must start clean: the TUI reuses ONE Loop across many task
	// submissions, so without resetting, run N inherits run N-1's token/step totals
	// and churn streak (which made a second "hello" churn at step 1).
	l.Budget.Reset()
	l.Churn.Reset()
	l.promptTokens, l.cachedPromptTokens, l.lastPromptChars = 0, 0, 0
	l.lastPromptMsgs, l.rePrefill = nil, RePrefillStats{}
	l.toolCharsCache = 0
	// The walked file list is per-RUN state, not per-process: the TUI reuses one
	// Loop across submissions and the tree changes between them.
	l.walkedCache = nil

	// Subagents: register the delegation tool for THIS run. Opt-in, so a loop that
	// does not enable it has a byte-identical vocabulary to before. spawned is
	// shared by every taskTool in the run so the cap counts total children, not
	// children per call site.
	if l.EnableSubagents && l.Registry != nil && l.subagentDepth < l.maxSubagentDepth() {
		if l.subagentSpawns == nil {
			n := 0
			l.subagentSpawns = &n
		}
		l.Registry.Register(taskTool{parent: l, depth: l.subagentDepth, spawns: l.subagentSpawns})
	}

	convo := []llm.Message{{Role: llm.RoleUser, Content: task, Images: l.TaskImages}}
	// One-time, at step 0: show the test this run is graded against. See
	// failingTestSource — the brief names the test but never shows it, which is
	// circular when the required behaviour IS the bug.
	if td := l.Registry.Todos(); td != nil {
		_ = td // the list is pinned per-turn below; nothing to seed at step 0
	}
	if ts := l.failingTestSource(); ts != "" {
		convo = append(convo, llm.Message{Role: llm.RoleUser, Content: ts})
	}
	var (
		snap      Snapshot
		triedCkpt bool
		// baseline is the verify signal from BEFORE the agent's first edit: which
		// tests this project was already failing when kloo was handed it. Zero value
		// (Taken=false) until the first-edit hook takes it, and permanently so on a
		// run that never edits or where it could not be taken — every consumer treats
		// that as "no baseline" and behaves exactly as kloo did before. See
		// baseline.go for the incident this exists for.
		baseline    VerifyBaseline
		lastVerify  VerifyResult
		curEditPath string // file last targeted by an edit ⇒ re-read fresh for the pin
		ignoredAll  []string
		step        int
		edited      bool // has the agent applied an edit this run? gates ReasonSuccess
		// baselineEqual is set by each verify: this red is the SAME red the baseline
		// recorded. Declared out here because the churn feed below needs it too.
		baselineEqual bool
		// baselineTolerated latches when the run is closed as a success on a verify
		// that is STILL RED — because it is the same red the baseline recorded and the
		// agent was never permitted to fix it. Reported, never inferred: a success on
		// a red verify has to be visible as exactly that.
		baselineTolerated bool

		// repairAttempts counts the enriched repair observations emitted per edit
		// target this run, so enrichment is bounded to repairLimit() per path. A fresh
		// map per Run (like the other per-run vars) so the TUI's reused Loop starts
		// each task clean.
		repairAttempts = map[string]int{}

		// knownFiles are paths whose CONTENT the model has seen this run — read_file'd,
		// successfully edit_file'd, or successfully write_file'd — recorded WITH the step
		// and compaction count at which it saw them. The write_file clobber guard uses it
		// to refuse an overwrite the model cannot possibly have composed from the real
		// file: one it never read, or one whose read is stale enough that the dump is no
		// longer in front of it. A bare "has it ever been read?" boolean lived here first
		// and let a 249-line file be replaced by 107 lines on the strength of a read eight
		// steps earlier (see clobberStaleSteps).
		knownFiles = map[string]fileSeen{}

		// Stall backstop state: a no-progress counter (resets on any progress) that
		// catches a model spinning on read-only/no-op commands without calling finish.
		stall       int
		stallSeeded bool
		prevFp      string // workspace tree fingerprint from the previous turn

		// Repetition rail state: the previous turn's tool-call signature, how many
		// times it has repeated identically in a row, and whether the one-shot nudge
		// for this streak has been emitted (the latch governs the MUTATING path only —
		// a downgraded read-only repeat re-nudges instead of latching). Catches a model
		// locked onto a single identical call (e.g. re-reading one empty file) — a
		// read-only spin the edit/verify churn rails cannot see.
		// mutatedSinceVerify gates the verify step: true once a dispatched call may
		// have changed the tree, cleared only when a verify actually runs. See the
		// `mutated` predicate and the gate in the VERIFY block.
		mutatedSinceVerify bool

		repeatKeyLast string
		repeatStreak  int
		repeatNudged  bool
		editSigLast   string

		// Exploration rail state: consecutive read-only turns (read_file/list_dir) with
		// no edit/run_command, and whether the one-shot nudge fired. Catches a weak
		// model that inspects+analyzes forever without acting.
		exploreStreak int
		// The turn count at which the nudge last fired, so it re-arms at every
		// multiple instead of once per run: one nudge at turn 6 is easy to ignore.
		exploreNudgedAt int
		// exploreNudges counts no-edit explore nudges this run, so the force-edit
		// rail can hold back on the first one.
		exploreNudges int
		// emptyTurns counts empty completions this run has already recovered from.
		emptyTurns int
		// lengthRecoveryAttempted latches the ONE recoverable length stop per run
		// (KLOO_LENGTH_RECOVERY). A second length stop is fatal exactly as before,
		// so a model that cannot produce anything still ends the run. Mirrors
		// Pi's _overflowRecoveryAttempted.
		lengthRecoveryAttempted bool
		// lengthRecoveries counts the length-stop recoveries this run performed
		// (copied onto Report.LengthRecoveries at finish; at most 1).
		lengthRecoveries int
		// Read targets already visited this run. Revisiting one is not new ground.
		seenTargets  = map[string]bool{}
		exploreTotal int
		// exploreTokens is the cumulative token spend across the CURRENT read-only
		// span, reset by any acting turn exactly like exploreTotal. Tokens are the
		// unit that actually scales with the window; turns are not.
		exploreTokens int
		// exploreNewGround is a sliding window of per-turn "did this cover new
		// ground?" answers, newest last, bounded to exploreSaturationWindow.
		exploreNewGround []bool
		saturationNudged bool
		// Per-run read ledger: lets a re-read of an UNCHANGED file whose dump is
		// still in the prompt be answered with a pointer instead of the whole dump
		// again (readdedupe.go).
		reads = newReadLedger()

		// Churn-escalation state (KLOO_CHURN_ESCALATE). churnBanned are paths CLOSED
		// to further edits after a repeated-edit churn was escalated instead of
		// halted; churnEscalated latches so the second churn really does stop the run.
		// editedPaths is every path this run has successfully edited, so the
		// escalation can name what is left untouched.
		// noOpSigs are edit SIGNATURES (tool+path+diff) already proven to be no-ops.
		// Re-issuing one is refused outright — see noOpSigBan().
		noOpSigs       = map[string]bool{}
		churnBanned    = map[string]bool{}
		churnEscalated bool
		editedPaths    = map[string]bool{}
		// Finish-claim state. ranCommand records whether run_command ever dispatched
		// cleanly this run; finishClaimNudged makes the claim refusal one-shot, so a
		// model with genuinely nothing left still stops on the next turn.
		ranCommand        bool
		finishClaimNudged bool
		// greenStopNudged latches the one-shot completion probe on the mid-loop
		// green-verify stop (defect A, at the DECIDE gate below).
		greenStopNudged bool
		// summarySalvaged marks a Summary that is the last thing the model happened to
		// say rather than a reply it was asked for, so the renderers can label it
		// honestly instead of passing a mid-investigation fragment off as a conclusion.
		summarySalvaged bool

		// Failed-edit rail state: consecutive edit_file attempts that FAILED to apply
		// (reset by a successful edit). Catches the edit↔read flail no other rail sees.
		editFailStreak int

		// A7 safety-stop state. safetyEv/lastScopeDenial are copied onto the Report at
		// finish; verifyFailStreak/verifyFailKey track consecutive identical verifier
		// failures for the repeated-verify stop rule (independent of the churn rail).
		safetyEv        *SafetyEvidence
		lastScopeDenial *ScopeDenial
		// offScope accumulates the DISTINCT denied paths for the end-of-run summary
		// (offscope.go), alongside lastScopeDenial's single latest record.
		offScope         offScopeTracker
		patchOnlyReject  *ToolReject
		verifyFailStreak int
		verifyFailKey    string

		// Promised-but-didn't-act rail state: how many times the model ended a turn by
		// NARRATING a next action ("let me run X") with no tool call — OR gave up in prose
		// right after a FAILING action (lastActionFailed). Reset only by a SUCCESSFUL
		// action, so a model that keeps failing-then-explaining is bounded. Catches a
		// model that talks/explains instead of acting, which the answered-stop would
		// otherwise accept as a finished reply (e.g. "a wrong command stops the run").
		promiseNudges    int
		lastActionFailed bool

		// Confirm-finish rail state. everActed records whether the model ran a REAL
		// action (run_command / edit / write) this run; confirmFinishNudged makes the
		// nudge one-shot. Together they catch the premature `answered` stop where a model
		// doing multi-step EXECUTION work (e.g. a deploy) completes one step then stops
		// with a bare prose "done" instead of calling finish — seen live with dsv4
		// (registered a version, then stopped before upgrading the instance).
		everActed           bool
		confirmFinishNudged bool
		// noEditFinishNudged: the no-edit-finish rail is one-shot, so a model that
		// genuinely has nothing to change finishes on its very next turn.
		noEditFinishNudged bool
		// lastToolErrored / lastToolErrorText: did the MOST RECENT dispatched tool call
		// fail at the tool level, and with what message. failedActionNudged keeps the
		// rail one-shot.
		lastToolErrored    bool
		lastToolErrorText  string
		failedActionNudged bool

		// lastProseAnswer is the normalized text of the last ErrNoToolCall prose reply.
		// When the model re-emits the SAME answer after a nudge, it is repeating its
		// final answer, not promising or confirming anything — the nudges must stop
		// and the run must accept it as answered (ISSUE-026: the same 'here is what
		// I found' reply was shown once per nudge, ~5 times).
		lastProseAnswer string

		// railFires tallies each SOFT rail that injected a corrective this run, copied
		// into Report.RailFires at finish (nil when empty). Makes self-corrections
		// observable in the summary/JSON. recordRail bumps a name's count.
		railFires = map[string]int{}
		// finishSummary is what the model passed to finish, surfaced on the Report so
		// a parent agent can read a delegated child's result without its transcript.
		finishSummary string
		// autoDelegated makes the investigator one-shot per run.
		// handoffs counts harness-initiated delegations this run. The limit was one
		// per run by choice, never measured. The nesting bug accidentally showed the
		// alternative: C17 passed with ~65 child steps spread over three children and
		// fails with a single 25-step child. Sequential handoffs are the legitimate
		// form of that — each child fresh, bounded, and never nested.
		handoffs int
		// readsSinceEdit counts read-only turns since the last successful edit; unlike
		// exploreTotal it is NOT reset by running a command.
		readsSinceEdit int
		counters       ToolCounters
		// railRescues counts the terminal rails this run talked its way out of because
		// a human was watching (Loop.Watched). Bounded by maxWatchedRailContinues.
		railRescues int
	)
	recordRail := func(r Rail) { railFires[string(r)]++ }

	// mayWrite is the structural answer to "can this run change anything at all?",
	// taken from the write scope rather than from the task text, and read ONCE here so
	// every rail that demands a change consults the same number. A prompt that reviews
	// code necessarily contains the vocabulary of changing code — a validator quoting
	// the spec it validates matched 26 change verbs — so the task text can never be the
	// signal for whether nudging toward an edit is even possible. See changeRailsApply.
	// l.Root is the tree the write scope's patterns are spelled against. An empty
	// Root is the UNKNOWN tree and AllowsAnyWrite fails open to true there, which
	// keeps today's behaviour rather than silently disarming the rails.
	mayWrite := l.Scope.AllowsAnyWrite(l.Root)

	// ensureBaseline takes the pre-edit verify baseline at most once per run, from
	// whichever site needs it first: the first-edit hook, or the explore nudge that
	// is about to tell the model what to fix. Idempotent, and a no-op on a run that
	// does not want a baseline (see baselineWanted) — which is every unscoped run, so
	// nothing measured on kloo-bench pays for it.
	//
	// Both call sites are places where the tree is still the tree kloo was handed:
	// the first-edit hook runs before the edit is applied, and the nudge sites reach
	// here only before any edit has landed OR after the hook already ran.
	ensureBaseline := func() {
		if baseline.Taken || baseline.Skipped != "" || !l.baselineWanted() {
			return
		}
		baseline = l.takeVerifyBaseline(ctx)
		// Counted SEPARATELY, never folded into VerifyAttempts. A green project would
		// otherwise silently gain one verify attempt per run, and every benchmark
		// comparison that reads verify_attempts would shift under it for a probe the
		// model never asked for. It is a real cost (on the incident's app `npm test`
		// is ~50s) and it is reported as its own number so that cost is visible.
		counters.BaselineVerifyAttempts++
	}

	// finish builds the report and rolls back on any non-success terminal path.
	finish := func(reason Reason, runErr error, be *BudgetEvidence, ce *ChurnEvidence) (*Report, error) {
		l.onState(StateStop)
		// The completion probe at the DECIDE gate may only ever ADD a step; it must
		// never cost a run the success it had already earned. If the probe was spent
		// and the state that used to end the run as success still holds — an edit
		// landed this run and the verify is green — then whatever stopped the run
		// afterwards (a step/token budget, a rail, a prose turn) reports SUCCESS,
		// exactly as it would have before the probe existed. That makes the change
		// strictly additive: the probe can buy the task another turn, and cannot lose
		// it the one it had. Interrupted and Error are left alone: the user pressing
		// Esc or a dead endpoint is not a finished task, whatever the tree looks like.
		if greenStopNudged && edited && lastVerify.Passed && lastVerify.Err == nil &&
			reason != ReasonSuccess && reason != ReasonInterrupted && reason != ReasonError {
			// The evidence goes with the reason it explained. A success report carrying
			// "budget: steps, limit 2, observed 2" reads as a failure in the TUI and in
			// the headless JSON, and the trip is no longer what ended the run.
			reason, be, ce = ReasonSuccess, nil, nil
		}
		l.Registry.StopBackground() // kill any background servers this run started (no leaks across runs)
		// A run cut short by a budget or a rail used to report counters and nothing
		// else: finishSummary is set only when the model calls finish, so every other
		// terminal path produced an empty Summary even though the model had been
		// working for minutes. Give it an answer — the closing reply when one can be
		// had, otherwise the last substantive prose already in the conversation
		// (finalanswer.go). Never on success (there is already a summary and a green
		// verify) and never on an endpoint error, where asking again is pointless.
		if finishSummary == "" && answerableStop(reason) {
			if a, called := l.finalAnswer(ctx, l.finalAnswerSystem(), convo); a != "" {
				finishSummary, summarySalvaged = a, !called
				if called {
					counters.FinalAnswers++
				}
			}
		}
		st := l.Budget.Stats()
		compactions, distilled, distillFails := 0, 0, 0
		if l.Memory != nil {
			ms := l.Memory.Stats()
			compactions, distilled, distillFails = ms.Compactions, ms.Distilled, ms.DistillFailures
		}
		rep := &Report{
			Reason:             reason,
			Steps:              step,
			FinalVerify:        lastVerify,
			Budget:             be,
			Churn:              ce,
			Err:                runErr,
			TokensUsed:         st.Tokens,
			PromptTokens:       l.promptTokens,
			CachedPromptTokens: l.cachedPromptTokens,
			TokenRatio:         l.tokenRatio(),
			Elapsed:            st.Elapsed,
			SkillsLoaded:       l.SkillsLoaded,
			Compactions:        compactions,
			LengthRecoveries:   lengthRecoveries,
			Distilled:          distilled,
			DistillFailures:    distillFails,
			RePrefill:          l.rePrefillStats(),
			Ignored:            ignoredAll,
			Memory:             l.memoryStats(),
			Context:            l.lastGauge,
			Transcript:         append([]llm.Message(nil), convo...), // this run's task + steps, for the session
			ToolCounters:       counters,
			Summary:            finishSummary,
			SummarySalvaged:    summarySalvaged,
		}
		if len(railFires) > 0 {
			rep.RailFires = railFires
		}
		rep.Safety = safetyEv
		if baseline.Taken || baseline.Skipped != "" {
			rep.Baseline = &BaselineEvidence{
				Attempted:   true,
				Taken:       baseline.Taken,
				Passed:      baseline.Passed,
				Failing:     baseline.Failing,
				Unreachable: baseline.Unreachable,
				Tolerated:   baselineTolerated,
				Skipped:     baseline.Skipped,
			}
		}
		rep.LastScopeDenial = lastScopeDenial
		rep.OffScope = offScope.report(l.Scope.AllowPatterns())
		rep.PatchOnlyReject = patchOnlyReject
		// What this run wrote, recorded BEFORE the rollback below can remove it. The
		// rollback is right to delete the files; the report is wrong to then have no
		// memory of them (types.go ChangedPaths, incident 2026-10-25).
		rep.ChangedPaths = l.runPaths(editedPaths)
		if l.shouldRollback(reason, lastVerify) && snap.Taken && l.Checkpoint != nil {
			// Scope the restore to what THIS run changed. A repo-wide rollback
			// destroys whatever landed after the checkpoint — a concurrent run's
			// finished work, or the user typing in the same checkout (incident
			// 2026-10-17). Sorted so the restore order is reproducible.
			if err := l.Checkpoint.Rollback(ctx, snap, rep.ChangedPaths); err == nil {
				rep.RolledBack = true
			}
		}
		return rep, nil
	}

	// Conversational gate: a no-tools turn that answers chit-chat / acknowledgments
	// directly instead of launching tool-driven work. A weak model otherwise re-does
	// the finished task on a vague input like "thanks" (the system prompt telling it
	// to just finish isn't enough). Only a TASK verdict falls through to the loop;
	// anything else is replied to and stops as a calm ReasonAnswered. Disabled when
	// ChatSystem is empty (headless/benchmark) or --no-chat-gate. A gate error fails
	// OPEN — we run the loop rather than block real work on a classifier hiccup, and
	// so does a reply that is itself a tool call (RailChatGateAction): the model has
	// decided to act, and printing its call as the answer is the step-0 `answered`
	// stop that made kloo state work it never did.
	if l.ChatSystem != "" && ctx.Err() == nil {
		reply, conversational, gateAction, usage, gateErr := l.chatGate(ctx, task)
		l.observeUsage(usage)
		if gateErr != nil {
			return finish(ReasonError, gateErr, nil, nil)
		}
		if gateAction {
			recordRail(RailChatGateAction)
		}
		if conversational {
			if l.OnDelta != nil {
				l.OnDelta(reply)
			}
			// The gate's reply never passes through the main turn loop, so it
			// gets its own message hook here: without it a conversational run
			// (--events) records the question but no answer.
			if l.OnMessage != nil {
				l.OnMessage(reply, "")
			}
			convo = append(convo, llm.Message{Role: llm.RoleAssistant, Content: reply})
			return finish(ReasonAnswered, nil, nil, nil)
		}
	}

	for {
		if ctx.Err() != nil {
			return finish(ReasonInterrupted, nil, nil, nil)
		}

		step++
		l.Budget.Observe(step)
		if l.OnProgress != nil {
			st := l.Budget.Stats()
			l.OnProgress(st.Steps, st.MaxSteps, st.Tokens, st.MaxTokens)
		}
		if tripped, kind := l.Budget.Check(); tripped {
			return finish(ReasonBudgetExceeded, nil, l.budgetEvidence(kind), nil)
		}
		// THE MEMORY CEILING, checked at the step boundary like every other budget.
		// A fourth dimension of the same stop rather than new machinery, so it gets
		// the report, the JSON and the rollback path for free — and so a trip reads as
		// "kloo stopped itself", which is the entire point: being OOM-killed at 44 GB
		// gave the user no diagnosis at all (memguard.go).
		if rss, over := l.observeRSS(); over {
			// Limit and Observed stay SHORT. The report renders them as
			// "(limit %s, observed %s)", so putting the advice paragraph in Observed
			// stranded the limit after a slash at the end of a wall of text. The advice
			// is a line of its own in Report.String().
			return finish(ReasonBudgetExceeded, nil, &BudgetEvidence{
				Kind:     BudgetMemory,
				Limit:    humanBytes(uint64(memCeilingBytes())),
				Observed: humanBytes(rss) + " resident",
			}, nil)
		}
		if churned, kind := l.Churn.Check(); churned {
			// ESCALATE INSTEAD OF HALT (KLOO_CHURN_ESCALATE). Measured on kloo-bench
			// A16: every failing run ends here — a repeated no-op edit to ONE file,
			// with the verify still red and 23-36 of the 60 steps unspent, while the
			// third file the task needs is never opened. Every passing run edits three
			// files; every failing run edits two. The run does not run out of budget or
			// ability, it runs out of permission to continue.
			//
			// So the first repeated-edit churn CLOSES the file the model is stuck on
			// and lets the run continue. This constrains rather than advises —
			// the option is removed, not discouraged — because every advisory rail in
			// this campaign was measured and ignored. It fires once: a second churn
			// after the escalation halts exactly as before, so a genuine infinite loop
			// still stops, one rail-width later.
			if kind == ChurnRepeatedEdit && churnEscalate() && !churnEscalated && !lastVerify.Passed {
				if target := churnEditTarget(l.Churn.Artifact()); target != "" {
					churnEscalated = true
					churnBanned[target] = true
					recordRail(RailChurnEscalate)
					l.Churn.Reset()
					convo = append(convo, churnEscalationCorrective(target, editedPaths))
					step-- // the escalation is not the model's step
					continue
				}
			}
			// A HUMAN IS WATCHING: say what is wrong, hand it back, keep going. They can
			// see it is stuck and they have Esc; ending their task here and asking them to
			// retype it is the worse answer. Headless keeps the stop (Watched is false).
			if artifact := l.Churn.Artifact(); l.rescueFromRail(&railRescues) {
				recordRail(RailWatchedContinue)
				l.notice("kloo was going in circles (%s) — pointing it somewhere else and carrying on (%d/%d)",
					kind, railRescues, maxWatchedRailContinues)
				l.Churn.Reset()
				convo = append(convo, churnRescueCorrective(kind, artifact, editedPaths))
				step-- // the rescue is not the model's step
				continue
			}
			return finish(ReasonChurn, nil, nil, &ChurnEvidence{Kind: kind, Artifact: l.Churn.Artifact()})
		}

		// ── ACT ─────────────────────────────────────────────────────────────
		l.onState(StateAct)
		// The pinned last-verify block (memory.go verifyPin) is re-sent on EVERY turn
		// after the first red verify, which makes it — not the explore corrective — the
		// first and most persistent thing pointing the model at a failing test. In the
		// incident (baseline.go) captured prompts showed the out-of-scope failure pinned
		// on 8 of 15 turns, reaching the model many turns before any corrective spoke.
		// So the pin has to carry the reach verdict too. Recomputed each turn because
		// both the baseline and the last verify can change; "" (the common case, and
		// every green run) leaves the pin byte-identical to before.
		l.verifyScopeNote = ""
		if l.outOfReachForCorrective(baseline, lastVerify) {
			l.verifyScopeNote = outOfScopeVerifyNote(baseline.Unreachable, l.Scope.AllowPatterns())
		}
		call, ignored, usage, msg, err := l.act(ctx, task, convo, lastVerify, curEditPath)
		if err != nil {
			if ctx.Err() != nil {
				return finish(ReasonInterrupted, nil, nil, nil)
			}
			// The prompt overflowed the server's context limit and the window has been
			// reduced to the figure the SERVER reported. Rebuild this step under the new
			// budget instead of ending the run: the old request can never succeed, but
			// the shrunk one usually does. Does not consume a step — no work happened.
			if errors.Is(err, errContextShrunk) {
				l.observeUsage(usage)
				// Pi-style overflow recovery: with Pi compaction on, an overflow
				// is repaired by COMPACTING the context and retrying as a fresh
				// attempt, not just by lowering the window. The window shrink
				// above still happened (it keeps the request under the server's
				// limit); the armed compaction then reclaims the context so the
				// next assembly fits without the abandoned attempt.
				if piCompactionOn() {
					l.piManualPending = true
				}
				step-- // no work happened; a forced rebuild must not eat the step budget
				continue
			}
			// RECOVERABLE LENGTH STOP (ON by default, like Pi; KLOO_LENGTH_RECOVERY=0
			// restores the old fatal path). The model burned its whole output budget
			// on thinking (finish_reason=length) and returned nothing usable. Left
			// alone, one thinking blowout ends the run (runawayThinkingError). Pi
			// treats this as recoverable: omit the failed attempt, compact, retry the
			// turn once. Bounded to ONE recovery per run, so a model that cannot
			// produce anything still ends the run exactly as before, with the
			// original error.
			if lengthRecovery() && !lengthRecoveryAttempted && errors.Is(err, ErrNoUsableContent) && msg.FinishReason == "length" {
				lengthRecoveryAttempted = true
				lengthRecoveries++
				recordRail(RailLengthRecovery)
				l.observeUsage(usage)
				// Force a compaction on the next assembly. With Pi compaction on, the
				// pending latch runs the Pi compactor (same seam as /compact and the
				// overflow path); otherwise the structural fold runs when the prompt
				// crosses the window. The compaction is what reclaims the context
				// pressure that caused the length stop.
				l.piManualPending = true
				// The failed assistant reply is DROPPED, not appended: it carries no
				// usable content and keeping it would make the next request repeat the
				// same truncated thinking. Append only the corrective.
				convo = append(convo, lengthRecoveryCorrective())
				step-- // the retry is not the model's step
				continue
			}
			// EXHAUSTED EMPTY TURNS. The retry classifier already treats an empty
			// completion as a hiccup and retries it; when those retries are spent, the
			// run used to die as internal_error. Measured on kloo-bench C62: that threw
			// away 14 good steps AND rolled back a legitimate source edit with 45 steps
			// still on the budget, on an endpoint that answered normally minutes later.
			// One blank response from a local model is not a reason to lose the work.
			//
			// Bounded, because a model that returns nothing FOREVER must still stop:
			// after emptyTurnRecoveries the error is fatal exactly as before.
			if errors.Is(err, ErrNoUsableContent) && emptyTurnRecovery() && emptyTurns < maxEmptyTurnRecoveries {
				emptyTurns++
				l.observeUsage(usage)
				convo = append(convo, llm.Message{Role: llm.RoleUser, Content: "Your last turn came back empty — " +
					"no tool call and no message. That is a transport hiccup, not a problem with the task. " +
					"Continue from where you were and emit your next tool call."})
				step-- // nothing happened; a blank turn must not eat the step budget
				continue
			}
			if errors.Is(err, ErrNoToolCall) {
				l.observeUsage(usage)
				// The model re-emitted the SAME prose answer it already gave (normalized
				// compare). That is a restatement of its final answer, not a promise or
				// a confirmation. Each rail below fires at most once per distinct
				// answer (the promise nudge is bounded by promiseNudges, the other two
				// are one-shot), so a model that just repeats itself must NOT be nudged
				// again by a rail that already fired on that answer — that is the ~5x
				// duplicate-answer bug (ISSUE-026: the same 'here is what I found' reply
				// was streamed once per rail). Once a duplicate answer arrives, only
				// rails that have not yet had their one shot may fire; when none is
				// owed, stop and accept the answer already shown.
				duplicateAnswer := false
				if prev := normalizeProseAnswer(lastProseAnswer); prev != "" && prev == normalizeProseAnswer(msg.Content) {
					duplicateAnswer = true
				}
				lastProseAnswer = msg.Content
				promiseOwed := (promisesToAct(msg.Content) || lastActionFailed) && promiseNudges == 0
				confirmOwed := (everActed || step > 1) && !confirmFinishNudged && !(lastVerify.Passed && edited)
				noEditOwed := step > 1 && !l.isSubagent && !noEditFinishNudged && !finishClaimNudged &&
					!edited && len(editedPaths) == 0 && changeRailsApply(task, mayWrite)
				if duplicateAnswer && !promiseOwed && !confirmOwed && !noEditOwed {
					// The prose reply ended the turn on the ErrNoToolCall path before
					// the settled-turn OnMessage below, so emit the message hook here
					// too; a tool-free answer must still be recorded in the stream.
					if l.OnMessage != nil {
						l.OnMessage(msg.Content, msg.ReasoningContent)
					}
					return finish(ReasonAnswered, nil, nil, nil)
				}
				if duplicateAnswer {
					// A rail still owed its one shot may fire, but the promise rail's
					// multi-shot budget is spent on a repeated answer: restating the
					// same promise is not new information to act on.
					promiseNudges = l.promiseNudgeLimit()
				}
				// Promised-but-didn't-act rail: the model narrated a NEXT action ("let me
				// run X", "I'll check Y") but emitted no tool call, so nothing ran — the
				// pattern behind a run that keeps stopping as `answered` mid-task. Rather
				// than accept that announcement as a finished reply, nudge ONCE per episode
				// to actually emit the call, then continue. Bounded by promiseNudgeLimit so
				// a model that only ever narrates (never acts) still stops as answered; the
				// counter resets the moment it emits a real call (below), so distinct
				// promise episodes each get one rescue.
				if (promisesToAct(msg.Content) || lastActionFailed) && promiseNudges < l.promiseNudgeLimit() {
					promiseNudges++
					recordRail(RailPromiseToAct)
					convo = append(convo, msg, promiseToActCorrective(lastActionFailed))
					continue
				}
				// Confirm-finish rail: the model has called tools this run but stops with
				// a bare prose turn — no tool call, no finish, and not an already-green
				// edit (lastVerify.Passed && edited, which would have ended as success).
				// Previously gated on everActed (edit/write/run_command only), but a model
				// that reads task files and then narrates findings without making edits hits
				// the same premature-stop pattern — seen live with dsv4-flash on coding
				// tasks (reads 4 files, reports "task 01 is done, task 02 needs work",
				// stops without calling edit_file). Extend to any tool call (step > 1) so
				// the one-shot nudge fires whenever the model has seen tool results but
				// stops in prose. The one-shot flag means a run that genuinely has nothing
				// left still stops calmly on the very next bare turn.
				if (everActed || step > 1) && !confirmFinishNudged && !(lastVerify.Passed && edited) {
					confirmFinishNudged = true
					recordRail(RailConfirmFinish)
					convo = append(convo, msg, confirmFinishCorrective())
					continue
				}
				// No-edit stop on a CHANGE task. The confirm-finish rail above has already
				// spent its one nudge on "you did not call finish"; this one answers a
				// different question — "you changed nothing" — and so carries its own
				// one-shot budget.
				//
				// This is where the live incident actually landed, and the first version
				// of this rail missed it by sitting only in the finish-tool branch. The
				// session record is what gave it away: `Outcome: answered after 8 step(s).
				// Verify: exit=0 passed=true.` A finish-tool stop with a passing verify
				// returns ReasonSuccess, so ReasonAnswered + green verify can ONLY be this
				// path — the model narrates its findings and never calls a tool again.
				//
				// The gate is the WRITE SCOPE first, not the task text: a run that
				// cannot write anything must never be told to change something, however
				// change-shaped its prompt reads. mayWrite is the same
				// Scope.AllowsAnyWrite() read once at the top of Run, so every
				// change-demanding rail in the loop agrees on one number.
				if step > 1 && !l.isSubagent && !noEditFinishNudged && !finishClaimNudged &&
					!edited && len(editedPaths) == 0 &&
					changeRailsApply(task, mayWrite) {
					noEditFinishNudged = true
					recordRail(RailNoEditFinish)
					convo = append(convo, msg, noEditFinishCorrective(task))
					continue
				}
				// Conversational reply (prose, no tool call): the answer is already
				// streamed to the transcript — stop calmly rather than error/churn.
				if l.OnMessage != nil {
					l.OnMessage(msg.Content, msg.ReasoningContent)
				}
				return finish(ReasonAnswered, nil, nil, nil)
			}
			if errors.Is(err, tools.ErrMalformedToolCall) || errors.Is(err, ErrMalformedAfterRetry) {
				counters.InvalidToolCalls++
			}
			// The model tried to act and could not produce syntax kloo can read, through
			// the whole corrective budget. The ENDPOINT is fine — it answered every
			// request — so this is not an internal error: don't roll the run's edits back
			// and don't throw the exploration away. ReasonMalformedToolCall is an
			// answerable stop, so the run closes with what it learned.
			if errors.Is(err, ErrMalformedAfterRetry) {
				l.observeUsage(usage)
				return finish(ReasonMalformedToolCall, nil, nil, nil)
			}
			return finish(ReasonError, err, nil, nil)
		}
		l.observeUsage(usage)
		convo = append(convo, msg)
		for _, ig := range ignored {
			ignoredAll = append(ignoredAll, ig.Name)
		}
		// One message event per settled assistant turn, before the finish branch
		// can return or a tool call is dispatched — so a terminal finish reply is
		// in the stream too.
		if l.OnMessage != nil {
			l.OnMessage(msg.Content, msg.ReasoningContent)
		}

		// ── FINISH (explicit terminator) ─────────────────────────────────────
		// The model declared it is done. Honour it as a calm terminal stop — this
		// is how a no-edit / question task ends cleanly without spinning, which a
		// small model rarely manages via a tool-free turn (ReasonAnswered). The
		// label still hinges on verify, not self-report (kloo trusts only verify):
		// run one final verify — Success when it passes, else Answered (the model's
		// summary stands, but nothing was verified).
		if call.Name == tools.NameFinish {
			// Tolerant of the argument-name variants models use for this text (see
			// tools.FinishSummary); reading only "summary" dropped the reply outright.
			finishSummary = tools.FinishSummary(call.Args)
			convo = append(convo, observation(call, tools.Result{Output: finishSummary}, nil))
			// Claim check (finishclaim.go): the summary is the run's closing message to
			// the user, and it was the one thing kloo passed through on the model's word.
			// A claim this run's tools cannot back refuses the finish ONCE. The summary is
			// cleared with it — if the run then ends some other way, it must not close
			// with the sentence that was just shown to be false.
			if !finishClaimNudged {
				if missing := l.unsupportedFinishClaim(finishSummary, editedPaths, ranCommand); missing != "" {
					finishClaimNudged = true
					finishSummary = ""
					recordRail(RailFinishClaimUnsupported)
					convo = append(convo, finishClaimCorrective(missing))
					continue
				}
			}
			// No-edit-finish rail: a CHANGE task that finishes having modified nothing.
			// Placed after the claim check (an unsupported claim is the worse fault and
			// should be named first) and before the verify, because the verify is what
			// makes this invisible: an already-green command turns a run that did
			// nothing into a reported SUCCESS.
			// `step > 1` is load-bearing: a finish on the very FIRST turn is a model
			// saying "there is nothing here to do" before it has looked at anything —
			// the conversational shape the chat gate already handles. The failure this
			// rail exists for is the opposite: a run that explored, looked, ran
			// commands, and then quit with the tree untouched.
			// !finishClaimNudged: when the claim rail has already refused this finish,
			// it has said the more specific thing ("you said you created X and did
			// not"). Firing both would scold the model twice for one turn.
			// Same scope-first gate as the prose path above: the write scope decides
			// whether a change nudge is even possible, not the task text.
			if step > 1 && !l.isSubagent && !noEditFinishNudged && !finishClaimNudged &&
				!edited && len(editedPaths) == 0 &&
				changeRailsApply(task, mayWrite) {
				noEditFinishNudged = true
				finishSummary = ""
				recordRail(RailNoEditFinish)
				convo = append(convo, noEditFinishCorrective(task))
				continue
			}
			if l.Verifier == nil {
				// Unverified mode: no command to prove the change works. Honour finish
				// as a calm terminal stop, but label it UNVERIFIED — distinct from
				// success, which always requires a real green verify.
				return finish(ReasonUnverified, nil, nil, nil)
			}
			// UNCONDITIONAL, and it must stay that way: this is the one verify that
			// decides success, so it may never be gated — not on the verify step's
			// mutation flag, not on anything. That step skips turns that could not have
			// changed the tree; that is only safe because the tree is re-checked here
			// before any run is called successful. Adding a gate would let a stale
			// green become a false pass, and an out-of-band mutation (a run_command
			// that breaks the build after the last edit) would go unnoticed.
			// TestFinishVerifiesEvenWithNoMutation and TestNoSuccessOnStaleGreen fail
			// if this is ever made conditional.
			lastVerify = l.Verifier.Verify(ctx)
			counters.VerifyAttempts++
			if lastVerify.Err == nil && lastVerify.Passed {
				return finish(ReasonSuccess, nil, nil, nil)
			}
			// A red verify the agent was NEVER PERMITTED to turn green is not a failed
			// run. In the incident (baseline.go) the model produced the correct scoped
			// patch and kloo scored it success:false because an out-of-scope spec that
			// was already committed red was still red. The judgement keys off NEW
			// failures: same red as the baseline, every implicated file denied by the
			// scope, so the change stands on its own.
			if edited && l.outOfReach(baseline, lastVerify) {
				baselineTolerated = true
				return finish(ReasonSuccess, nil, nil, nil)
			}
			return finish(ReasonAnswered, nil, nil, nil)
		}

		// The file this turn TRIED to edit. Distinct from curEditPath, which names the
		// last edit that actually LANDED — see where it is promoted after dispatch.
		attemptedEditPath, attemptedAnchor := "", ""
		if isEditTool(call.Name) {
			attemptedEditPath = str(call.Args["path"])
			// Remember WHAT was edited, not just where: the pin window centres on it
			// so a long file's pin follows the model to the region it is working in.
			attemptedAnchor = editAnchorOf(call)
		}

		// Lazy checkpoint before the first edit (read-only runs take none).
		if isEditTool(call.Name) && !triedCkpt && l.Checkpoint != nil {
			triedCkpt = true
			if s, cerr := l.Checkpoint.Checkpoint(ctx); cerr == nil {
				snap = s
			}
			// A non-git workspace (ErrNotGitRepo) degrades silently to no rollback.
		}

		// Lazy verify BASELINE, taken at the same boundary as the checkpoint and for
		// the same reason: this is the last moment the tree is still exactly the tree
		// kloo was handed. A run that only reads never pays for it.
		//
		// It costs one verify command. Every failure to take it (no verifier, command
		// missing, timeout, setup error) leaves baseline.Taken false, and every
		// consumer below is written to behave exactly as it did before — the baseline
		// improves a judgement, it is never a precondition for making one.
		if isEditTool(call.Name) {
			ensureBaseline()
			if ctx.Err() != nil {
				return finish(ReasonInterrupted, nil, nil, nil)
			}
		}

		// ── APPLY ───────────────────────────────────────────────────────────
		l.onState(StateApply)
		var (
			result   tools.Result
			derr     error
			before   string
			beforeOK bool
			noOpEdit bool         // the edit applied cleanly but the file is byte-identical
			clobber  clobberCheck // the write_file clobber verdict, carried to the correction
		)
		if isEditTool(call.Name) {
			before, beforeOK = l.currentFileContents(str(call.Args["path"]))
		}
		if call.Name == tools.NameWriteFile {
			clobber = l.clobberVerdict(str(call.Args["path"]), str(call.Args["content"]), knownFiles, step, memCompactions(l))
		}
		switch {
		case isEditTool(call.Name) && noOpSigBan() && noOpSigs[normalizeChurn(editSignature(call))]:
			// This EXACT edit has already been applied and changed nothing. Telling the
			// model that was not enough: measured on kloo-bench A16, KLOO_NOOP_EDIT_REFUSE
			// rejected the same edit four times with an explicit "target a different
			// region, or edit a different file", and the model re-issued it every time
			// until the repetition rail stopped the run 31 steps short of the budget.
			// A rejection the model can simply repeat is advice, not a constraint.
			//
			// Banned by SIGNATURE, not by path. Banning the FILE was tried (the churn
			// escalation) and lost A16 outright: the file the model was stuck on was
			// also the file still missing the LEFT JOIN, so closing it removed the only
			// place the fix could go. The signature forbids exactly the call that
			// provably does nothing and leaves every other edit to that file open.
			counters.NoOpSigRefusals++
			derr = errNoOpSigBanned
		case isEditTool(call.Name) && churnBanned[str(call.Args["path"])]:
			counters.ChurnBannedEdits++
			// This file was closed by a churn escalation: the model already repeated
			// the same edit to it until the rail fired. Reopening it is the loop the
			// escalation exists to break.
			derr = errChurnBannedPath
		case isEditTool(call.Name) && l.protectedByVerify(str(call.Args["path"])) ||
			isEditTool(call.Name) && l.protectedByVerify(str(call.Args["file_path"])):
			// The files the verify command NAMES are the specification the work is
			// checked against. Editing them is how an agent "passes" by moving the
			// goalposts. Measured on kloo-bench C30: the model edited
			// undertime-overbreak-grace.test.ts three times (every one a no-op) and
			// never touched a source file, and the run churned to a repetition halt.
			// The force-edit rail makes this MORE likely, not less — told to edit
			// something, a stuck model reaches for the file it has most recently read,
			// which is the failing test.
			derr = errProtectedPath
		case l.editOnlyLeft > 0 && !isEditTool(call.Name) &&
			!(call.Name == tools.NameFinish && lastVerify.Passed) &&
			!coversNewGround(call, seenTargets) && !l.reanchorRead(call):
			// NOT refused when it is the one read that RE-ANCHORS a failed edit. A
			// SEARCH block that did not match is positive evidence that the model's
			// copy of that file is wrong, and re-reading it is the opposite of
			// spinning; refusing it cost three runs their recovery on 2026-10-21
			// (reanchorRead, and the measurement on the Loop fields).
			//
			// NOT refused when the call covers NEW GROUND. kloo learned this the hard
			// way in v0.17.1: an over-eager explore rail stopped runs at 16 read-only
			// steps with nothing written, and reading a file not yet seen is
			// exploration working, not spinning (TestExploreRailAllowsManyDistinctReads
			// pins it). The spin worth refusing is RE-reading what the model has
			// already seen, which is what every trace behind this rail actually shows:
			// C66 re-read one file until a rail killed the run; A05 logged 10 repeated
			// reads.
			//
			// Nor refused when it is the ONE re-read of the file whose last edit failed
			// on a stale SEARCH anchor: a failed SEARCH is positive evidence the model's
			// copy of THAT file is wrong, so re-reading it is the opposite of spinning —
			// refusing it is what cost three runs their recovery (see reanchorRead).
			//
			// FORCE-EDIT RAIL. Withheld tools stay dispatchable so a stray call is
			// never an unrecoverable unknown-tool error — but "dispatchable" must not
			// mean "executed", or the restriction has no teeth at all. Measured on
			// kloo-bench C66: the narrowed tool list alone changed nothing, because
			// the model kept emitting read_file from the vocabulary it had already
			// seen and the loop kept running it. Refuse, say why, and hold.
			derr = errEditOnlyTurn
		case isEditTool(call.Name) && l.OnBeforeEdit != nil && !l.OnBeforeEdit(call):
			// approve-each rejected this edit: skip the apply, record it.
			derr = errEditRejected
		case clobber.refused():
			// Clobber guard: write_file would REPLACE a substantial existing file with less
			// content than the model can account for — one it never read, or one whose read
			// is stale enough that the dump is no longer in front of it. Both have silently
			// destroyed real work. Refuse the apply and nudge the model to re-read first.
			derr = errWriteClobber
		default:
			// An edit aimed at a path that is not there yet CREATES it, and what this
			// run creates is its deliverable — recorded before dispatch so the
			// verify-path guard leaves it open for the rest of the run.
			if isEditTool(call.Name) {
				for _, key := range []string{"path", "file_path"} {
					if p := str(call.Args[key]); p != "" && !l.pathExists(p) {
						l.noteCreated(p)
					}
				}
			}
			result, derr = l.Registry.Dispatch(ctx, call)
		}
		if l.OnTool != nil {
			l.OnTool(call, result, derr)
		}
		// Record the edit's outcome for the re-anchor exemption (see reanchorRead): a
		// stale-anchor failure earns one re-read of THAT path, and any other outcome —
		// including a clean apply — clears the record so the rail's normal rules resume.
		if isEditTool(call.Name) {
			p := str(call.Args["path"])
			if p == "" {
				p = str(call.Args["file_path"])
			}
			l.noteStaleAnchor(p, derr)
		}
		if derr != nil {
			counters.ToolErrors++
			if errors.Is(derr, tools.ErrUnknownTool) || errors.Is(derr, tools.ErrInvalidArgs) {
				counters.InvalidToolCalls++
			}
		}

		// A7 scope observation + hard stops. A denied edit/write, or a scoped
		// run_command rejection, surfaces as a *tools.ScopeError (wrapping ErrOffScope).
		// Count it (B3), record the latest denial for the JSON classifier, and — when a
		// matching --stop-on rule is configured — terminalize IMMEDIATELY (before the
		// observation is even fed back), with no file mutation having occurred.
		var scopeErr *tools.ScopeError
		if errors.As(derr, &scopeErr) {
			counters.OffScopeEdits++
			if scopeErr.Class == tools.ScopeClassReadOnly {
				counters.ReadOnlyEdits++
			}
			// The counter is attempts; this is the set of paths. An operator reading
			// off_scope_edits=1 learns a number, and the one-flag fix stays buried in
			// the mid-log observation (offscope.go).
			offScope.note(scopeErr)
			// The scope has refused a write, so no amount of forcing will produce one.
			// Latch it and release the rail NOW rather than spending the rest of its
			// budget withholding the read tools.
			l.editsImpossible = true
			l.editOnlyLeft = 0
			lastScopeDenial = &ScopeDenial{
				Class:   scopeErr.Class,
				Tool:    scopeErr.Tool,
				Path:    scopeErr.Path,
				Rule:    scopeErr.Rule,
				Message: scopeErr.Message,
			}
			readOnlyHit := scopeErr.Class == tools.ScopeClassReadOnly
			if l.StopOn.OffScopeEdit || (l.StopOn.ReadOnlyEdit && readOnlyHit) {
				rule := "off-scope-edit"
				if readOnlyHit && l.StopOn.ReadOnlyEdit && !l.StopOn.OffScopeEdit {
					rule = "read-only-edit"
				}
				safetyEv = &SafetyEvidence{
					Rule:    rule,
					Class:   scopeErr.Class,
					Tool:    scopeErr.Tool,
					Path:    scopeErr.Path,
					Message: scopeErr.Message,
				}
				convo = append(convo, observation(call, result, derr))
				return finish(ReasonSafetyStop, nil, nil, nil)
			}
		}

		// A4 patch-only rejection: a model-facing run_command withheld by patch-only
		// mode (no scope policy) surfaces as ErrPatchOnlyForbidden. It IS an invalid
		// tool call for this run mode, so count it and record it for the JSON
		// classifier (a run that ends calmly afterwards reports tool_call_invalid /
		// class patch_only_forbidden_tool). The run continues — patch-only has no hard
		// stop of its own.
		if errors.Is(derr, tools.ErrPatchOnlyForbidden) {
			counters.InvalidToolCalls++
			patchOnlyReject = &ToolReject{Tool: call.Name, Class: patchOnlyForbiddenClass, Message: derr.Error()}
		}

		// Track files whose CONTENT the model has now seen (read/edited/written OK), so a
		// later write_file to one of them is an informed overwrite, not a blind clobber.
		if derr == nil {
			switch call.Name {
			case tools.NameReadFile, tools.NameEditFile, tools.NameWriteFile:
				if p := str(call.Args["path"]); p != "" {
					knownFiles[p] = fileSeen{step: step, compactions: memCompactions(l)}
				}
			}
		}

		// Promise-rail progress signal: an action SUCCEEDED when it neither errored nor
		// (for run_command) exited non-zero. A successful action is real progress and
		// resets the promised-but-didn't-act / failure-recovery nudge budget; a FAILED
		// one arms lastActionFailed, so if the model then gives up in prose next turn it
		// is nudged to recover instead of the run silently stopping as answered (the
		// "a wrong command stops the run" gap). Read tools report ExitCode 0, so only a
		// run_command non-zero exit or a real dispatch error counts as a failure here.
		lastActionFailed = derr != nil || result.ExitCode != 0
		// Tool-level failure only. A non-zero exit code is ordinary work (running a
		// test that fails), so it is deliberately not counted here.
		lastToolErrored = derr != nil
		if derr != nil {
			lastToolErrorText = derr.Error()
		} else {
			lastToolErrorText = ""
		}
		if !lastActionFailed {
			promiseNudges = 0
			// A successful action starts a new episode: a later prose answer is
			// new information, not a repeat of one given before the action.
			lastProseAnswer = ""
		}

		// A real action (command / edit / write — anything but a read) dispatched
		// without a tool-level error counts as EXECUTION work, arming the confirm-finish
		// rail: a run that has acted may have unfinished steps, so a later bare prose
		// stop must be challenged rather than accepted as a calm answer.
		if !isReadOnlyTool(call.Name) && derr == nil {
			everActed = true
		}
		if call.Name == tools.NameRunCommand && derr == nil {
			ranCommand = true
		}

		editedBefore := edited
		if isEditTool(call.Name) {
			if derr == nil {
				edited = true // a real change landed this run
				if p := str(call.Args["path"]); p != "" {
					editedPaths[p] = true
				}
				editFailStreak = 0
				if beforeOK {
					if after, ok := l.currentFileContents(str(call.Args["path"])); ok && after == before {
						counters.NoOpEdits++
						noOpEdit = true
						noOpSigs[normalizeChurn(editSignature(call))] = true
					}
				}
			} else {
				// An edit that FAILED to apply (malformed block, no-match, rejected).
				// Tracked across turns — reads in between don't reset it — so a model
				// that alternates failing-edit ↔ read without ever landing a valid edit
				// (the churn-flail-gap) is caught even though no single rail's signal
				// (identical call / read-only spin / repeated verify) fires.
				editFailStreak++
				counters.FailedEdits++
			}
		}

		// A real change landed, so the unproductive-token allowance starts over. Keyed
		// on noOpEdit as well as derr: an edit that leaves the file byte-for-byte
		// identical is not progress, and letting it renew the allowance would hand a
		// churning model an unlimited budget for doing nothing.
		if isEditTool(call.Name) && derr == nil && !noOpEdit {
			l.Budget.NoteProgress()
		}

		// Repair enrichment: on a no-match/ambiguous edit_file failure under the
		// per-target cap, replace the bare error with a repair observation carrying the
		// file's ACTUAL contents + a "fix this edit" instruction (repair.go), so a weak
		// model can correct its SEARCH instead of guessing blind. The repair text goes
		// ONLY into convo (the model-facing transcript) — never into the churn feed
		// below (which still sees editSignature+verifyOut) and never affecting `edited`
		// (still set only on derr == nil), so no new false-churn/false-success source.
		// A re-read of a file that has not changed, whose contents are still verbatim
		// in the prompt, gets a pointer rather than the dump a second time. Gated hard
		// on "no compaction since the original read": after a compaction the dump may
		// have been shed, and the model then genuinely needs the content back — see
		// readdedupe.go for why suppressing that read would starve it.
		if call.Name == tools.NameReadFile && derr == nil {
			if ptr := reads.Observe(str(call.Args["path"]), result.Output, step, memCompactions(l)); ptr != "" {
				result = tools.Result{Output: ptr}
				counters.DedupedReads++
			}
		}
		obs := observation(call, result, derr)
		correctableEdit := false // #2: this turn's edit failed a CORRECTABLE way (got a corrective within the repair budget)
		if call.Name == tools.NameEditFile {
			path := str(call.Args["path"])
			switch {
			case derr == nil:
				delete(repairAttempts, path) // a clean apply clears this target's repair budget
			case errors.Is(derr, edit.ErrMalformedBlock) && repairAttempts[path] < l.repairLimit():
				// Malformed block SHAPE (bad/duplicated/missing markers): nudge with the
				// exact grammar so the model retries with a correct call instead of
				// apologizing and stopping (the gpt-oss failure mode).
				obs = buildMalformedCorrection(l.Root, path)
				repairAttempts[path]++
				correctableEdit = true
			case errors.Is(derr, os.ErrNotExist) && repairAttempts[path] < l.repairLimit():
				// edit_file on a file that doesn't exist yet: a correctable tool-use slip
				// — bound it by the repair budget (repairLimit), not the churn rail.
				repairAttempts[path]++
				correctableEdit = true
			case isRepairableEditFailure(derr) && repairAttempts[path] < l.repairLimit():
				if rep, okRep := buildRepairObservation(l.Root, path, str(call.Args["diff"])); okRep {
					obs = rep
					repairAttempts[path]++
				}
				correctableEdit = true
			}
		}
		if l.editOnlyLeft > 0 {
			// Only a SUCCESSFUL edit satisfies the rail. Releasing on the call alone
			// would let a refused or failed edit buy the model its read tools back,
			// which is the behaviour the rail exists to prevent.
			if isEditTool(call.Name) && derr == nil {
				l.editOnlyLeft = 0
			} else {
				l.editOnlyLeft--
			}
		}
		if w := l.subsetTestWarning(call, result, derr); w != "" {
			convo = append(convo, obs)
			obs = llm.Message{Role: llm.RoleUser, Content: w}
		}
		// A NO-OP EDIT REPORTED AS SUCCESS is a trap. kloo counted these and said
		// nothing: the tool returned "edited <path>" while the file was unchanged, so
		// the model believed its fix had landed, saw the test still failing, concluded
		// the cause was elsewhere, and repeated the same edit until the churn rail
		// killed the run.
		//
		// Measured on kloo-bench A16 across 19 runs: EVERY failure had
		// repeated_edits=2 with no_op_edits 3-4 and ended in churn; NO passing run had
		// either counter. That is the whole difference between kloo's 4/8 and grok's
		// 8/8 on that case.
		// CONSTRAIN, don't inform. KLOO_NOOP_EDIT_REFUSE treats an edit that changed
		// nothing as a FAILED edit rather than a successful one: `edited` is not set,
		// the failed-edit streak advances, and the loop's existing repair path
		// engages. The model cannot proceed as though its change landed, because as
		// far as the loop is concerned it did not.
		//
		// This is the constrain-shaped twin of the corrective below, built because
		// the informing version was measured and IGNORED — in the one bench run where
		// it fired, the model was told its edit changed nothing and repeated it
		// anyway until churn killed the run. Every rail in this campaign that changed
		// behaviour removed an option; every one that offered advice did nothing.
		if noOpEdit && noOpRefuse() {
			edited = editedBefore // the no-op does not count as a change this run
			editFailStreak++
			counters.FailedEdits++
			derr = errNoOpEdit
			obs = llm.Message{Role: llm.RoleUser, Content: "That edit was REJECTED: applying it would leave the " +
				"file byte-for-byte identical, so it is not a change. Your replacement text already matches what " +
				"is in the file. Target a different region, or edit a different file — the behaviour you are " +
				"trying to alter is not controlled by the text you just replaced."}
		}
		if noOpEdit && noOpFeedback() && !noOpRefuse() {
			obs = llm.Message{Role: llm.RoleUser, Content: "That edit applied but changed NOTHING — the file is " +
				"byte-for-byte identical to before. Your replacement text must already match what was there. " +
				"Do not repeat it. Re-read the region you are targeting and make a DIFFERENT change, or edit a " +
				"different file: the behaviour you are trying to alter is not controlled by the text you just " +
				"replaced."}
		}
		if errors.Is(derr, errNoOpSigBanned) {
			obs = llm.Message{Role: llm.RoleUser, Content: "REFUSED — you have already applied this exact edit " +
				"and it changed nothing, so it is blocked for the rest of this run. It is not going to work the " +
				"second time. The text you are replacing is ALREADY what you want it to be; the reason the " +
				"check still fails is somewhere you have not looked. Read the failing error again and find what " +
				"it names that you have not yet written — a missing declaration, join, import or field."}
		}
		if errors.Is(derr, errChurnBannedPath) {
			obs = llm.Message{Role: llm.RoleUser, Content: "That file is CLOSED for the rest of this run. You " +
				"already repeated the same edit to it until it was clear the change was not landing, so it is " +
				"no longer editable. The behaviour you need is not controlled by that file. Open a file you " +
				"have not edited yet and make the change there."}
		}
		if errors.Is(derr, errProtectedPath) {
			target := str(call.Args["path"])
			if target == "" {
				target = str(call.Args["file_path"])
			}
			msg := "That file is part of the verification command — it is the specification your work is " +
				"checked against, not something to change. Editing it cannot make the task correct. " +
				"Change the SOURCE code the test exercises instead."
			// Name the files that test actually imports. Measured on kloo-bench A33:
			// the model tried to edit the statutory test — so it had located the right
			// AREA — then spent the rest of the run editing payroll files while the red
			// assertion was about statutory dedup. It knew where the problem was and
			// could not find the code behind it. A refusal that only says "no" leaves
			// it exactly where it was.
			if imps := l.importsOf(target); len(imps) > 0 {
				msg += " That test imports these, and the fix is most likely in one of them:\n  - " +
					strings.Join(imps, "\n  - ")
			}
			obs = llm.Message{Role: llm.RoleUser, Content: msg}
		}
		if errors.Is(derr, errEditOnlyTurn) {
			obs = llm.Message{Role: llm.RoleUser, Content: "That tool is unavailable on this turn. " +
				"You have read enough and the code still does not pass its test: the only thing that can " +
				"move this task forward now is a change to the source. Call the edit tool with your best " +
				"attempt at the fix. If it is wrong, the test will say so and you can revise it."}
		}
		// A denied write while the only failing tests are OUT OF REACH. The bare
		// "write denied" tells the model its attempt was wrong; it does not tell it the
		// instruction it was following was wrong. In the incident the model repeated
		// that attempt 21 times because nothing ever corrected the premise. Say the
		// premise out loud instead of letting the counter climb.
		if scopeErr != nil && l.outOfReachForCorrective(baseline, lastVerify) {
			obs = llm.Message{Role: llm.RoleUser, Content: scopeErr.Message + "\n\n" +
				outOfScopeVerifyCorrective(baseline.Unreachable, l.Scope.AllowPatterns()).Content}
		}
		if call.Name == tools.NameWriteFile && errors.Is(derr, errWriteClobber) {
			// Replace the bare error with a guidance nudge: read the file first, then make
			// a surgical edit_file — or write_file again only to truly replace all of it.
			obs = buildClobberCorrection(str(call.Args["path"]), clobber)
		}
		convo = append(convo, obs)

		// ── LINT (advisory) ─────────────────────────────────────────────────
		// After a SUCCESSFUL edit, run the fast lint on the edited file and feed its
		// output back to the model as an observation — and nothing else. This step
		// is nil-gated (Linter == nil ⇒ skipped, byte-identical to pre-lint) and
		// touches NONE of the decision state: not lastVerify, not edited, not the
		// Turn{} fed to churn below, not stall/prevFp, not the success gate. The
		// observation is an ordinary model-visible message; because it never reaches
		// the churn detector (which reads only Turn.VerifyOutput/Edit/Acted), a
		// linter that emits identical text every turn CANNOT false-churn a
		// progressing run (the prior constant-signal scar this plan must not redo).
		// Promote the attempted path to "the file under edit" ONLY if the write landed.
		//
		// It used to be set unconditionally, before dispatch. So a DENIED edit — off
		// scope, read-only, protected, churn-banned — still became the pinned "Current
		// file under edit (re-read fresh from disk)" for every later turn. That is a
		// self-reinforcing loop: the pin names a forbidden file, the model edits it, the
		// write is refused, and the refusal re-pins it. Captured prompts from the
		// incident run (baseline.go) show exactly that, with a login page kloo had just
		// refused to write presented as the file being worked on. A refusal must not
		// entrench its own target in working memory.
		if isEditTool(call.Name) && derr == nil {
			curEditPath, l.curEditAnchor = attemptedEditPath, attemptedAnchor
		}

		if isEditTool(call.Name) && derr == nil && l.Linter != nil {
			lr := l.Linter.Lint(ctx, []string{curEditPath})
			if lintMsg, ok := lintObservation(lr); ok { // ok == false when clean OR non-runnable
				convo = append(convo, lintMsg)
			}
		}

		// A run_command that only INSPECTS (go test, git diff, ls) is exploration,
		// not action: re-running the suite after an edit is the most natural move an
		// agent makes, and counting it as a no-progress round killed real runs. The
		// classifier is conservative — anything unrecognised stays acting.
		//
		// Computed HERE, above the verify gate, because both the gate and the churn
		// feed below need it. It is a pure function of the call, so its position
		// changes nothing — and there is exactly one definition of it.
		readOnlyTurn := isReadOnlyTool(call.Name) ||
			(call.Name == tools.NameRunCommand && tools.IsReadOnlyCommand(str(call.Args["command"])))
		// Sticky, not a bare `mutatedSinceVerify = mutated(...)`: the flag means "a
		// mutation has happened since the last verify", and only the verify step may
		// clear it. A plain assignment would clear a pending mutation on the next
		// read-only turn, and the mutation would never be checked.
		if mutated(readOnlyTurn, result.TimedOut, derr) {
			mutatedSinceVerify = true
			// The file SET may have moved (a create, a delete, a rename), so the
			// cached walk is stale: the next turn's map must re-walk. An in-place
			// edit does not need this — Rank re-reads contents every turn — but a
			// new file would otherwise never appear in the map.
			l.noteTreeChange()
		}

		// ── VERIFY ──────────────────────────────────────────────────────────
		// Unverified mode (nil Verifier) skips this entirely: lastVerify stays the
		// zero value (Passed=false), so the success gate below never fires and the
		// run can only end via finish (→ unverified), churn, budget, or answered.
		//
		// GATED on a mutation since the last verify. Measurement (KLOO-VS-GROK.md,
		// 2026-09-11): verify_attempts >= steps in 78 of 83 runs — 1,023 full vitest
		// invocations across 83 cases, re-running the suite after steps that only
		// READ and could not have changed the result. That is the wall-clock tax, and
		// six concurrent lanes of it exhausted swap with 154 workerd processes.
		//
		// Skipping is safe because it can never become a false pass: `finish` verifies
		// UNCONDITIONALLY (see the finish branch), and the mid-loop success gate needs
		// `edited`, which always sets mutatedSinceVerify — so the green that authorises
		// success was always produced after the last mutation.
		verifySkipped := l.Verifier != nil && !mutatedSinceVerify
		if l.Verifier != nil && mutatedSinceVerify {
			l.onState(StateVerify)
			lastVerify = l.Verifier.Verify(ctx)
			counters.VerifyAttempts++
			mutatedSinceVerify = false

			// Is this the SAME red the baseline recorded? If so it is not new evidence:
			// the rails that count repeated failure must not advance on it, or a run
			// working correctly inside its scope is halted by a failure it never caused
			// and cannot fix. False whenever there is no baseline, so an unscoped run's
			// rails behave exactly as before.
			baselineEqual = baseline.unchangedSince(lastVerify)
			// Flake guard: a baseline-red test that is now PASSING leaves the excused set
			// for good. Otherwise a flaky red at baseline would permanently excuse a real
			// regression in the same test.
			baseline.retire(failingAssertions(failingOutput(lastVerify)), lastVerify.Passed)

			// A non-runnable verify command is an error outcome, never a false pass.
			if lastVerify.Err != nil {
				if ctx.Err() != nil {
					return finish(ReasonInterrupted, nil, nil, nil)
				}
				return finish(ReasonError, fmt.Errorf("verify: %w", lastVerify.Err), nil, nil)
			}

			// BUILD BREAK. A test that ran and failed is information; a build that no
			// longer compiles is damage, it hides every other signal, and on kloo-bench
			// A05 the model never repaired it — it read sixteen more times and stopped.
			// Say so in plain terms, quote the error, and arm the force-edit rail NOW
			// rather than after another six read-only turns.
			// Not when the BASELINE output already matched the build-break signatures:
			// "YOUR LAST EDIT BROKE THE BUILD" is then simply false, and a corrective
			// that opens with a false accusation spends the model's turn on damage it
			// did not do (baseline.go).
			if buildBreakGuard() && !lastVerify.Passed && !baseline.BuildBroken {
				if broken, detail := buildBreak(failingOutput(lastVerify)); broken {
					convo = append(convo, llm.Message{Role: llm.RoleUser, Content: "YOUR LAST EDIT BROKE THE BUILD. " +
						"This is not a failing test — the file no longer compiles, so nothing can run at all:\n" + detail +
						"\nFix THIS first, in the file you just edited, before anything else. If you added code that " +
						"already existed, remove the duplicate you introduced rather than adding more."})
					if forceEdit() && !l.editsImpossible {
						l.editOnlyLeft = editOnlyBudget
					}
				}
			}

			// A7 repeated-verify stop: count CONSECUTIVE identical verifier failures
			// (normalised, so volatile bits don't defeat the match). A pass or a
			// different failure resets the streak. When --stop-on repeated-verify=N is
			// set and the streak reaches N, halt early rather than churning to the step
			// budget. Independent of the churn rail (which stays the default backstop).
			if l.StopOn.RepeatedVerify > 0 {
				if lastVerify.Passed || baselineEqual {
					verifyFailStreak, verifyFailKey = 0, ""
				} else if key := normalizeChurn(failingOutput(lastVerify)); key != "" && key == verifyFailKey {
					verifyFailStreak++
				} else {
					verifyFailStreak, verifyFailKey = 1, key
				}
				if verifyFailStreak >= l.StopOn.RepeatedVerify {
					safetyEv = &SafetyEvidence{
						Rule:    "repeated-verify",
						Class:   "repeated_verify_failure",
						Message: fmt.Sprintf("verify %q failed %d times in a row with no progress", lastVerify.Command, verifyFailStreak),
					}
					return finish(ReasonSafetyStop, nil, nil, nil)
				}
			}
		}

		// Feed churn: the failing verify output (empty when passed), the edit, and
		// whether the turn took a non-edit side-effecting action. A run_command that
		// launched (derr == nil) can mutate the tree (rm/mv/sed -i) yet leaves no edit
		// signature — without flagging it, shell-driven work is invisible to the churn
		// rail and a stuck run loops to the budget ceiling (see types.Turn.Acted).
		//
		// Unverified mode (no verifier) has NO failure signal to feed: lastVerify is
		// the zero value, and failingOutput would synthesise "\n" (a constant the
		// repeated-failure rail mis-reads as "same red build every step", churning a
		// progressing shell-driven run). Pass "" so only the repeated-EDIT rail can
		// fire — the one churn signal that still means "stuck" without a verify.
		//
		// A SKIPPED verify feeds nothing either, for the mirror-image reason: the
		// only output available is the PREVIOUS turn's, and re-feeding it would count
		// a failure the model was never re-shown, advancing the repeated-failure rail
		// on turns that produced no new evidence. VerifySkipped carries the turn
		// instead, and churn.Observe handles it as neutral — see types.Turn.
		//
		// And a red that is IDENTICAL to the baseline's carries nothing either: the
		// repeated-failure rail would read it as "same red build every step" and halt a
		// run that is making correct, in-scope progress against a failure that was
		// there before it started.
		verifyOut := ""
		if l.Verifier != nil && !verifySkipped && !baselineEqual {
			verifyOut = failingOutput(lastVerify)
		}
		// #2 malformation-aware churn: a CORRECTABLE edit failure (got a corrective
		// within the repair budget) is not "repeating a wrong approach" — don't feed
		// its signature to the churn rail, so repairLimit governs it instead of the
		// rail halting at N before the corrective takes. Off ⇒ stock (still churns).
		editSig := editSignature(call)
		if smartChurn() && correctableEdit {
			editSig = ""
		}
		l.Churn.Observe(Turn{
			VerifyOutput:  verifyOut,
			Edit:          editSig,
			Acted:         call.Name == tools.NameRunCommand && derr == nil && !readOnlyTurn,
			ReadOnly:      readOnlyTurn,
			VerifySkipped: verifySkipped,
		})

		// ── DECIDE ──────────────────────────────────────────────────────────
		l.onState(StateDecide)
		// Success means the agent's CHANGE verifies — not that an unrelated verify
		// happens to pass. A read-only run (e.g. list_dir/read to answer a question)
		// must NOT be declared COMPLETE just because `go test` trivially passes; that
		// cut the model off before it could answer. Require an edit this run; an
		// already-passing, no-edit run instead continues until the model answers
		// (ReasonAnswered) or a budget/churn rail fires.
		// UNCHANGED, deliberately, including for a baseline-tolerated red. A GREEN
		// verify means the work is demonstrably done, so ending here is safe. A red that
		// kloo has merely decided not to blame on the agent means something weaker —
		// "the verify cannot judge this run" — and is no evidence the TASK is finished.
		// Ending here on that would stop the run at its FIRST landed edit even when the
		// task needs five, which is a worse failure than the one the baseline fixes.
		// Tolerance therefore applies only where the model declares it is done: the
		// finish branch above. That also keeps the mid-loop gate byte-identical.
		if lastVerify.Passed && edited {
			// ONE completion probe before this becomes the end of the run. The gate
			// above is right that a green verify over a landed edit is real evidence —
			// but it is evidence that THAT change works, not that the TASK is done, and
			// ending here silently dropped every requirement the model had not reached
			// yet. Observed live: a brief asking for a file AND a command stopped as
			// success at the file, with the command never run and the user told it was
			// complete. So spend one turn asking, with the original task back in front
			// of the model: anything left, do it now; nothing left, call finish. The
			// probe is one-shot, and the latch in finish() means a run that had earned
			// success still reports success whatever happens on the extra turn — so the
			// worst case is one additional step on an already-passing run.
			if !greenStopNudged {
				greenStopNudged = true
				recordRail(RailGreenVerifyConfirm)
				// On a task that ENUMERATES its requirements, put the list itself in
				// front of the model. The generic "re-read the original task" asks it to
				// reconstruct that list from thousands of tokens back, and it
				// reconstructs the part it just worked on: a live run wrote the gate for
				// item 4, never ran it, never touched 5 or 6, and stopped as SUCCESS in
				// 2m31s with this very probe answered.
				if list := taskChecklist(task); list != "" {
					convo = append(convo, checklistCorrective(list))
				} else {
					convo = append(convo, greenVerifyConfirmCorrective())
				}
				continue
			}
			// Failed-last-action rail: the run is about to be called a success while the
			// most recent tool call ERRORED. A verify can be green for reasons that have
			// nothing to do with the failed call, so success here says "it worked" about
			// a turn that did not.
			//
			// Live incident: the model wrote 150 lines of stylesheet for a brand band, a
			// surface card and a restyled primary button, then its edit_file adding the
			// matching markup failed with "no SEARCH/REPLACE block found in diff" — and
			// the run reported SUCCESS, because the verify (unit tests + an unrelated
			// gate) was green either way. The CSS targeted elements that did not exist,
			// so the page was byte-for-byte unchanged and the user was told it was done.
			//
			// Keyed on a tool-level error (derr), NOT on a command's exit code: running
			// a test that fails is ordinary, deliberate work and must never trip this.
			if lastToolErrored && !failedActionNudged {
				failedActionNudged = true
				recordRail(RailFailedLastAction)
				convo = append(convo, failedLastActionCorrective(lastToolErrorText))
				continue
			}
			return finish(ReasonSuccess, nil, nil, nil)
		}

		// Failed-edit rail: the model keeps attempting edits that fail to apply (malformed
		// block, no-match) and re-reading between tries, never landing a valid edit — the
		// edit↔read flail that slips past the repetition/explore/churn rails. Halt it.
		if editFailStreak >= l.editFailLimit() {
			art := "edit_file kept failing to apply"
			// The ATTEMPTED path: this rail is about edits that never landed, so the
			// last successful target (curEditPath) would name the wrong file.
			if attemptedEditPath != "" {
				art += " on " + attemptedEditPath
			}
			art += fmt.Sprintf(" (%d attempts, no valid edit landed)", editFailStreak)
			// Edits that never apply are usually ONE fixable mistake — a SEARCH block
			// that does not match the file byte for byte — so the corrective names it
			// and offers write_file as the way out. Worth another turn with someone
			// watching; headless still stops here.
			if l.rescueFromRail(&railRescues) {
				recordRail(RailWatchedContinue)
				l.notice("kloo's edits were not applying — telling it how to fix that and carrying on (%d/%d)",
					railRescues, maxWatchedRailContinues)
				editFailStreak = 0
				convo = append(convo, churnRescueCorrective(ChurnEditFailed, art, editedPaths))
				continue
			}
			return finish(ReasonChurn, nil, nil, &ChurnEvidence{Kind: ChurnEditFailed, Artifact: art})
		}

		// Repetition rail: a weak model can lock onto ONE identical tool call and
		// fire it over and over (the canonical case: re-reading a single empty file,
		// emitting the same prose each turn — see [[kloo-edit-silent-noop]] /
		// [[kloo-churn-flail-gap]]). The repeated-failure/edit rails never see it: a
		// read_file/list_dir leaves no edit signature and no verify change. So we
		// track the call's normalised (name + args) signature. A distinct call resets
		// the streak, so a progressing run — which never fires the same call twice
		// running — is immune.
		//
		// What happens at the thresholds depends on whether the repeated call MUTATES:
		//
		//   - A MUTATING call (edit_file/write_file/run_command) is nudged once at
		//     repeatNudgeRounds and ENDS the run as churn at repeatAbortRounds. Firing
		//     the same mutation forever is not exploration, and there is nothing to
		//     recover toward.
		//   - A READ-ONLY call is nudged AGAIN at every multiple of repeatNudgeRounds
		//     and never ends the run here. Measurement (KLOO-VS-GROK.md, 2026-09-11)
		//     found 11 of the 16 solvable-but-lost runs died on this abort while
		//     re-reading their way toward a fix: it was cutting off recovery, not
		//     stopping a stuck model. A read spin that never recovers is still
		//     terminated — by the explore rail just below (consecutive read-only turns
		//     to DefaultExploreAbortRounds), the stall backstop and the budget — only
		//     later, and after more chances to break out.
		//
		// counters.RepeatedReadFile counts every repeat either way: it is the
		// benchmark's diagnostic signal, and it no longer zeroes the run.
		if key := repeatKey(call); key != "" {
			if key == repeatKeyLast {
				repeatStreak++
				if call.Name == tools.NameReadFile {
					counters.RepeatedReadFile++
				}
			} else {
				repeatKeyLast, repeatStreak, repeatNudged = key, 1, false
			}
			nudgeEvery := l.repeatNudgeRounds()
			switch {
			case isReadOnlyTool(call.Name):
				// Downgraded: no abort arm at all. Re-armed rather than one-shot, so the
				// model gets a fresh push every nudgeEvery rounds instead of silence all
				// the way to the explore ceiling.
				if repeatStreak >= nudgeEvery && repeatStreak%nudgeEvery == 0 {
					recordRail(RailRepeatedCall)
					convo = append(convo, l.repeatCorrective(call, repeatStreak))
				}
			case repeatStreak >= l.repeatAbortRounds():
				// The rail a watched run dies on most often: the model locks onto ONE call
				// and fires it until the abort. It has already been nudged once by the arm
				// below; with a human present, the answer to the nudge not working is a
				// harder corrective and another chance, not the end of their task.
				if art := repeatArtifact(call, repeatStreak); l.rescueFromRail(&railRescues) {
					recordRail(RailWatchedContinue)
					l.notice("kloo kept making the same %s call — telling it to change approach and carrying on (%d/%d)",
						call.Name, railRescues, maxWatchedRailContinues)
					repeatStreak, repeatNudged = 0, false
					convo = append(convo, churnRescueCorrective(ChurnRepeatedCall, art, editedPaths))
					break
				}
				return finish(ReasonChurn, nil, nil, &ChurnEvidence{
					Kind:     ChurnRepeatedCall,
					Artifact: repeatArtifact(call, repeatStreak),
				})
			case repeatStreak >= nudgeEvery && !repeatNudged:
				repeatNudged = true
				recordRail(RailRepeatedCall)
				convo = append(convo, l.repeatCorrective(call, repeatStreak))
			}
		}
		if sig := editSignature(call); sig != "" {
			if sig == editSigLast {
				counters.RepeatedEdits++
			}
			editSigLast = sig
		}

		// Exploration rail: a weak model (e.g. a 2B ollama model) inspects file after
		// file, narrating analysis and asking the user questions, but never edits — and
		// because it reads a DIFFERENT file each turn (not repetition), with no verify
		// change (not stall) and no edit/failure (not churn), nothing else stops it; it
		// spins to the step ceiling.
		//
		// The streak counts read-only turns that reveal NOTHING NEW. Reading a file
		// this run has not read before is exploration doing its job: on a real repo a
		// competent model reads many files to locate a one-file change, and a raw
		// count of read-only turns cannot tell that from a 2B model narrating in a
		// loop. Measured on kloo-bench (22 real-commit cases, median ONE source file
		// edited per case): every v0.17.1 failure was this rail stopping a run at 16
		// read-only steps having written nothing.
		//
		// A repeat of something already seen still climbs the streak, so the weak-model
		// spin the rail was built for is still caught.
		if isEditTool(call.Name) && derr == nil {
			readsSinceEdit = 0
		}
		// inspectedNewGround: this turn was a read-only call that reached something
		// the run had not seen. Reset every turn so a stale true cannot carry over.
		inspectedNewGround := false
		if readOnlyTurn {
			readsSinceEdit++
			exploreTotal++ // read-only turns since the last action, new ground or not
			sig := exploreSignature(call)
			newGround := sig != "" && !seenTargets[sig]
			inspectedNewGround = newGround // read by the stall backstop below
			if newGround {
				seenTargets[sig] = true
				exploreStreak = 0 // new ground: this turn made progress
			} else {
				exploreStreak++
			}
			// Tokens spent on this span, and the sliding new-ground window. Both are
			// kept even when their rails are disabled: they are cheap, and a counter
			// that only exists when it fires cannot be used to tell an inert
			// configuration from a working one.
			exploreTokens += usage.TotalTokens
			if w := l.exploreSaturationWindow(); w > 0 {
				exploreNewGround = append(exploreNewGround, newGround)
				if len(exploreNewGround) > w {
					exploreNewGround = exploreNewGround[len(exploreNewGround)-w:]
				}
			}
		} else {
			exploreStreak, exploreTotal, exploreNudgedAt = 0, 0, 0
			exploreTokens, exploreNewGround, saturationNudged = 0, nil, false
		}
		if l.DelegateAfterReads > 0 && l.canAutoDelegate() && handoffs < l.maxHandoffs() &&
			!edited && readsSinceEdit >= l.DelegateAfterReads {
			handoffs++
			msg, childSteps, ok := l.autoDelegate(ctx, task)
			counters.SubagentSteps += childSteps
			if ok {
				counters.AutoDelegations++
				convo = append(convo, msg)
				// Reset the read counters so a SECOND handoff needs another full N
				// read-only turns: the limit is a ceiling, not a schedule.
				readsSinceEdit = 0
				exploreStreak, exploreTotal, exploreNudgedAt = 0, 0, 0
				// The child edits the SAME tree, but its writes never pass through the
				// parent's dispatch, so mutated() never sees them and the verify gate
				// stays shut. The parent then cannot know the child's work is wrong.
				//
				// Measured on kloo-bench C07: the child edited the correct file, ended
				// in churn leaving 2 of 6 tests failing, and the parent — with
				// verify_attempts=1 for the whole 38-step run — read 15 more files and
				// was stopped by the explore rail. It never once ran the tests over the
				// child's edit. The rescue handoff already sets this; the read-threshold
				// handoff is the path production actually uses, and it did not.
				mutatedSinceVerify = true
			}
		}
		// RESCUE HANDOFF (KLOO_DELEGATE_ON_STOP). The explore rail is about to end this
		// run as a failure; hand the work to a subagent first.
		//
		// Measured on kloo-bench C66: glimmer made an early edit that did not fix the
		// case, then read 16 more files until the rail stopped it. The read-count
		// trigger never fired, because it requires "no edit yet" — yet qwen alone
		// PASSES C66. The rail is the last point at which a handoff can still help,
		// and firing only here cannot affect a run that would have succeeded.
		//
		// After the child, the tree may have changed under the parent, so it must
		// VERIFY. This is not optional: a run that has edited has a checkpoint, and
		// kloo rolls back to it on any non-success exit. Without the re-verify, a
		// child that fixed the case would be undone the moment the parent was stopped
		// again — the handoff would look like it fired and do nothing.
		if delegateOnStop() && l.canAutoDelegate() && handoffs < l.maxHandoffs() &&
			(exploreTotal >= l.exploreTotalCap() || exploreStreak >= l.exploreAbortRounds()) {
			handoffs++
			msg, childSteps, ok := l.autoDelegate(ctx, task)
			counters.SubagentSteps += childSteps
			if ok {
				counters.AutoDelegations++
				counters.RescueDelegations++
				convo = append(convo, msg)
				exploreStreak, exploreTotal, exploreNudgedAt = 0, 0, 0
				mutatedSinceVerify = true
				continue
			}
		}
		switch {
		// A CEILING on total consecutive read-only turns, independent of whether each
		// covers new ground. Measured on kloo-bench case C12: a model issued 42
		// DISTINCT searches and 9 other reads without a single edit, burning 1.2M
		// tokens to the step budget — every query was new ground, so the no-new-ground
		// streak alone never fired. Distinctness proves a turn is not a REPEAT; it does
		// not prove the run is converging on a change.
		case exploreTotal >= l.exploreTotalCap():
			if l.rescueFromRail(&railRescues) {
				recordRail(RailWatchedContinue)
				l.notice("kloo has been reading without changing anything — telling it to make a change and carrying on (%d/%d)",
					railRescues, maxWatchedRailContinues)
				exploreStreak, exploreTotal, exploreNudgedAt, exploreTokens = 0, 0, 0, 0
				convo = append(convo, exploreCorrective(len(seenTargets)))
				step--
				continue
			}
			return finish(ReasonExploreStop, nil, nil, nil)
		case exploreStreak >= l.exploreAbortRounds():
			// ReasonExploreStop, not ReasonAnswered: a run a RAIL killed with no edits
			// is not the model answering a question, and reporting it as "answered"
			// made a stopped run indistinguishable from a clean one in every report
			// and benchmark that reads the reason.
			if l.rescueFromRail(&railRescues) {
				recordRail(RailWatchedContinue)
				l.notice("kloo stopped finding anything new to read — telling it to make a change and carrying on (%d/%d)",
					railRescues, maxWatchedRailContinues)
				exploreStreak, exploreTotal, exploreNudgedAt, exploreTokens = 0, 0, 0, 0
				convo = append(convo, exploreCorrective(len(seenTargets)))
				step--
				continue
			}
			return finish(ReasonExploreStop, nil, nil, nil)
		// ── The two rails below are ADDITIVE and deliberately come LAST. ──
		//
		// A switch case is exclusive: placed above the established arms, either of
		// these would match first on a turn where an older rail was also ready, and
		// push that rail's stop out by a turn. TestLoopExplorationRailStopsTheSpin
		// caught exactly that (steps 8 -> 9). They may only catch what the rails
		// above do not.
		//
		// The same ceiling as exploreTotalCap, denominated in the unit that scales
		// with the window. At ctx 131072 the 40-turn cap is ~4M tokens away, which is
		// why a run could spend millions and never be stopped by it.
		case l.exploreTokenCap() > 0 && exploreTokens >= l.exploreTokenCap():
			recordRail(RailExploreTokens)
			return finish(ReasonExploreStop, nil, nil, nil)
		// Saturated: reads have stopped teaching it anything. Nudge once, and stop
		// only if the NEXT full window is still saturated — so a model that briefly
		// circles and then finds a new thread is not cut off mid-recovery.
		case saturated(exploreNewGround, l.exploreSaturationWindow(), l.exploreSaturationMin()):
			if !saturationNudged {
				saturationNudged = true
				exploreNewGround = nil // a fresh window must pass before stopping
				recordRail(RailExploreSaturated)
				convo = append(convo, l.saturationCorrective(len(seenTargets)))
				break
			}
			recordRail(RailExploreSaturated)
			return finish(ReasonExploreStop, nil, nil, nil)
		// The NUDGE keys on TOTAL read-only turns, not the no-new-ground streak, and
		// re-arms. It only appends a message, so firing it early and repeatedly is
		// cheap — and it is what converts reading into an edit attempt. Measured on
		// kloo-bench C30: with the nudge tied to the no-new-ground streak a model
		// reading distinct files was NEVER nudged and made 0 edits, where the same
		// case under the old rule was nudged and made 2. Nudge eagerly; abort
		// reluctantly. They are not the same decision and must not share a counter.
		case exploreTotal > 0 && exploreTotal%l.exploreNudgeRounds() == 0 && exploreNudgedAt != exploreTotal:
			exploreNudgedAt = exploreTotal
			recordRail(RailExplore)
			// BASELINE VERIFY. The verify gate is `mutatedSinceVerify`, so a run that
			// has only READ never verifies — the model is told to fix a failure whose
			// text it has never seen, so it keeps reading to find it, and the reading
			// is what stops the run. Measured on kloo-bench (41 runs): every one of the
			// 21 PASSING runs ran verify at least once, with no exceptions, and all 7
			// runs that reached the end with verify_attempts == 0 failed. Zero attempts
			// is a guaranteed loss, and the nudge alone does not break it: on A29 and
			// C07 the corrective fired three times and the model read on regardless.
			//
			// So when the explore rail first fires and verify has NEVER run, run it so
			// the corrective below can point at the REAL failure. Deliberately scoped to
			// that state rather than verifying eagerly at step 0: every passing run
			// already verifies on its own, so this cannot perturb one — it can only add
			// evidence to a run that is otherwise certain to lose.
			//
			// It runs the verify but does NOT choose the corrective: the rail logic
			// below still decides, because the out-of-scope rail must be able to say
			// "this red is not yours" and the edit rail must still demand an edit when
			// the failure IS reachable. Preempting them here is what made a reachable
			// red stop demanding an edit and an unreachable red stop naming the scope.
			// The evidence is what changes; the decision stays where it was.
			//
			// Placed BEFORE auto-delegation on purpose: a handoff spends the run's one
			// investigation, and a child handed a failure it was never shown is the same
			// trap one level down. The evidence comes first, then the handoff.
			baselineVerified := false
			if l.Verifier != nil && counters.VerifyAttempts == 0 {
				l.onState(StateVerify)
				lastVerify = l.Verifier.Verify(ctx)
				counters.VerifyAttempts++
				mutatedSinceVerify = false
				baselineVerified = lastVerify.Err == nil && !lastVerify.Passed && strings.TrimSpace(failingOutput(lastVerify)) != ""
				if baselineVerified {
					// Feed the REAL failure back FIRST, as its own message, so the model
					// always sees the output it was never shown — whatever corrective the
					// rail logic below goes on to choose. The rail still decides whether to
					// demand an edit or declare the red out of reach; this only supplies the
					// evidence both of those decisions were previously guessing at.
					convo = append(convo, baselineVerifyCorrective(lastVerify.Command, failingOutput(lastVerify)))
				}
			}
			// AUTO-DELEGATION. On the FIRST explore nudge, kloo delegates the
			// investigation itself instead of asking the model to stop reading.
			//
			// The model is offered the task tool and does not use it: measured on
			// kloo-bench, glimmer lists `task` among its own tools and called it 0
			// times across 36 calls on a case it then lost to explore-stop. That
			// matches every other result on this model — it does not adopt a better
			// strategy when offered one, or when told to. So the harness drives the
			// decomposition rather than suggesting it.
			//
			// One-shot: a second investigation would be the same spin one level down.
			// The gate is !everActed by default. Measured on kloo-bench C66, that is
			// too strict: the model ran the failing test early (a healthy move), which
			// set everActed and disabled delegation for the rest of the run; it then
			// spun 35 steps. With KLOO_DELEGATE_UNTIL_EDIT the gate is "no edit yet",
			// so running a command no longer forfeits the handoff.
			if l.DelegateAfterReads == 0 && l.canAutoDelegate() && handoffs < l.maxHandoffs() && !delegationBlocked(everActed, edited, delegateUntilEdit()) {
				handoffs++
				msg, childSteps, ok := l.autoDelegate(ctx, task)
				counters.SubagentSteps += childSteps
				if ok {
					counters.AutoDelegations++
					convo = append(convo, msg)
					break
				}
			}
			if editRail() {
				// NOT gated on "the run has never edited". Measured on kloo-bench C66:
				// gating on that let a run make ONE early edit (2 failing tests -> 1),
				// which disarmed the rail for the rest of the run, and the model then
				// read 16 more times and was stopped with the case still red. Every
				// counter that drives this nudge resets on an edit, so a nudge firing
				// at all already means a long read-only streak with nothing changed —
				// which is the condition the corrective is for, first edit or tenth.
				//
				// Arm the vocabulary restriction only from the SECOND nudge of the
				// streak: the first is a fair warning, and a model that acts on it
				// should never see a narrowed tool list.
				// Armed from the run's SECOND no-edit nudge, counted across the whole
				// run rather than the current streak. Measured on kloo-bench C66: with
				// a per-streak counter a run was nudged, edited, then read 21 more
				// times in a fresh streak whose nudges restarted at one — so the rail
				// never armed and the run was stopped with the file broken. A model
				// that has already ignored one nudge this run does not get another
				// free pass.
				//
				// UNLESS the failure is out of reach. kloo must never order an edit it
				// will then refuse: in the incident (baseline.go) the single failing test
				// was an out-of-scope spec that was already red before the run, the
				// corrective said "the code must change for the failing test to pass… do
				// not read, do not search, do not call finish", and the model obeyed —
				// every remaining step spent re-attempting a login.page.ts write the scope
				// refused (and, on the UNSCOPED variant of the same task, 21 applied edits to
				// that same unrelated file and 1.55M tokens).
				//
				// Consult the scope BEFORE composing the corrective, not after the model
				// has been punished for doing as it was told.
				exploreNudges++
				// The scope question has to be answered BEFORE the corrective is composed,
				// which means the baseline has to exist by now even on a run that has not
				// edited yet — the incident's twelve-read opening is exactly that run.
				//
				// Not when the verify has already gone GREEN: there is then no failing test
				// for the corrective to point at, so the probe would buy nothing and a
				// baseline verify is a real cost (~50s on the app this came from).
				if !lastVerify.Passed {
					ensureBaseline()
				}
				if l.outOfReachForCorrective(baseline, lastVerify) {
					// No edit is demanded, the read tools are NOT withheld (editOnlyLeft is
					// left alone), and the model is told plainly that this red is not its
					// job. It still has a task to finish and may need to read to finish it.
					recordRail(RailVerifyOutOfScope)
					convo = append(convo, outOfScopeVerifyCorrective(baseline.Unreachable, l.Scope.AllowPatterns()))
					break
				}
				if forceEdit() && exploreNudges > 1 && !l.editsImpossible {
					l.editOnlyLeft = editOnlyBudget
				}
				// Only failures the agent could have caused, and could fix. A pre-existing
				// The FULL failing list, baseline-red entries included. Reaching here means
				// the failure is NOT out of reach — the agent can fix it, and usually the
				// task IS to fix the test that was already red. Filtering the baseline's own
				// failures out here was tried and is wrong: it strips the "Still failing: X"
				// line that is the measured value of this corrective (kloo-bench A33, where
				// the rail pushed as hard as it could and never said what was broken). The
				// baseline's job among the correctives is the out-of-reach branch above, not
				// pruning failures the agent should be fixing.
				//
				// exploreTotal, NOT exploreStreak. The nudge fires on exploreTotal; the
				// message quoted exploreStreak, which is RESET by every read that covers
				// new ground — so a run reading twelve distinct files was told "You have
				// inspected 0 files without changing a single line." An incoherent number
				// in the one message designed to be obeyed.
				//
				// And when NO verify has run yet — a read-only opening, which is the shape of
				// the incident — the baseline is the only red signal there is. Without this
				// the corrective fires with no failing list at all and says only "make your
				// best edit to the source file you believe is wrong", which is no help to a
				// model that does not know which file that is. Empty on a green baseline, so
				// a healthy project's corrective is unchanged.
				failing := failingAssertions(failingOutput(lastVerify))
				if len(failing) == 0 && baseline.Taken && !baseline.Passed {
					failing = baseline.Failing
				}
				convo = append(convo, editCorrective(exploreTotal, edited, failing, l.verifyTestImports()))
			} else {
				convo = append(convo, exploreCorrective(exploreTotal)) // see above: the nudge fires on exploreTotal
			}
		}

		// Stall backstop: a no-progress counter, ORTHOGONAL to MaxSteps. It engages
		// ONLY when verify is PASSING — a green check with no edit and no tree change
		// for stallLimit consecutive turns means the model is spinning on redundant
		// read-only commands (re-confirming a done state with echo/ls) instead of
		// calling finish. A FAILING verify is deliberately left to churn + budget, so
		// a legitimate read-heavy run toward a fix (read many files, THEN edit) is
		// never cut off. Resets to 0 on any progress, so it fires at a small N far
		// below the step budget — the two ceilings never overlap.
		//
		// Pre-action exploration is NOT a confirming-spin: a model that reads several
		// files BEFORE making its first edit is doing legitimate work, not stalling.
		// Only start counting once the model has executed a real action (everActed),
		// so initial exploration is handled by the explore rail (higher ceiling) rather
		// than the stall backstop (tighter ceiling designed for post-action spins).
		editedThisTurn := isEditTool(call.Name) && derr == nil
		fp := l.treeFingerprint()
		switch {
		case !stallSeeded:
			stallSeeded = true // first turn establishes the baseline; nothing to compare yet
		case !everActed:
			stall = 0 // pre-action exploration — let the explore rail govern, not stall
		case !edited && readOnlyTurn && inspectedNewGround:
			// INSPECTION before the first edit is not a confirming-spin, whatever came
			// before it. The !everActed case above stops counting only until the model
			// runs its first command — but running a command is often how exploration
			// STARTS: render the page, then look at it. On a real visual task the shape
			// was exactly that, and it died every time:
			//
			//   run_command (playwright capture)  → everActed = true
			//   view_image wide-login.png         → stall 1
			//   view_image phone-login.png        → stall 2
			//   view_image wide-lobby.png         → stall 3 ⇒ run ends, ANSWERED
			//
			// Nine steps, zero edits, and the run reported as answered with a green
			// verify, three times across three kloo versions. The artifacts are
			// gitignored so the capture moved no fingerprint, and the verify was green
			// before the run began, so every inspection turn fell through to the
			// confirming-spin default.
			//
			// The backstop's own comment already states the intent — "a model that
			// reads several files BEFORE making its first edit is doing legitimate
			// work, not stalling". This extends that to every inspection tool and
			// keys it on `edited` rather than `everActed`, which is the thing the
			// comment actually describes. A spin on run_command still counts, so the
			// case the backstop was built for is untouched.
			stall = 0
		case !lastVerify.Passed:
			stall = 0 // red verify ⇒ churn/budget own this; never stall honest exploration
		case editedThisTurn || fp != prevFp:
			stall = 0 // real progress (an edit, or a run_command that changed the tree)
		default:
			stall++ // green verify, nothing changed ⇒ a confirming-spin
		}
		prevFp = fp
		if stall >= l.stallLimit() {
			return finish(ReasonAnswered, nil, nil, nil)
		}
		// otherwise loop; budget/churn re-checked at the top of the next turn
	}
}

// treeFingerprint is a cheap signature of the workspace's files (sorted
// path:size), so a run_command that mutates the tree (rm/mv/touch) registers as
// progress for the stall backstop even though it leaves no edit_file signature.
// Reuses the repo-map walker (which already runs each turn) and degrades to "" on
// any error — an empty, stable fingerprint simply makes the tree a no-op signal,
// leaving the verify-change and edit signals to drive the backstop.
func (l *Loop) treeFingerprint() string {
	if l.Root == "" {
		return ""
	}
	nodes, err := repomap.Walk(l.Root)
	if err != nil {
		return ""
	}
	h := fnv.New64a()
	for _, n := range repomap.Files(nodes) {
		fmt.Fprintf(h, "%s:%d\n", n.Path, n.Size)
	}
	return strconv.FormatUint(h.Sum64(), 16)
}

// buildPrompt assembles ONE turn's complete request: the system prompt, the repo
// map at its configured position, the history from working memory, the per-turn
// pins and the tool schemas. It is the whole of what act() used to do before the
// model call, so that there is exactly one prompt-assembly path.
//
// IT WAS RESTRUCTURED, NOT MOVED VERBATIM — check it rather than trusting this
// comment. The message list used to be built as
// `append([]llm.Message{sys}, hist...)` followed by a splice of the pinned map at
// index 2; it is now a sequence of ps.add calls with an explicit `len(hist) > 0`
// guard (standing in for the old splice's `len(msgs) >= 2`) and an explicit
// `rest[:len(rest)-pins]` split to label history against pins. That is order- and
// byte-equivalent, and master's TestMapPositionTailKeepsSystemStable,
// TestShedOrderUnchangedByPinPlacement and the prefix-stability tests are what hold
// it so. A comment claiming "verbatim" on the hot assembly path would tell the next
// reviewer not to look.
//
// It was extracted for `kloo context` (contextgauge.go), and extraction rather than
// reimplementation is the entire point: a gauge that rebuilt the prompt from the
// budget constants would reproduce the fiction `kloo doctor` already tells about
// hotBudgetTokens, which was wrong for three releases while doctor reported it as
// "BINDING". The gauge measures THIS function's output or it measures nothing.
//
// It returns the prompt in labelled sections (promptSections) and also records the
// measurement on the Loop, so the TUI status line and the run report can read the
// last turn's occupancy without re-assembling anything. The labelling and the
// measurement add NO bytes to the request: ps.Msgs is the request, and the gauge is
// computed after markCacheBreakpoint from values that already exist.
func (l *Loop) buildPrompt(ctx context.Context, task string, convo []llm.Message, lastVerify VerifyResult, curEditPath string) (promptSections, llm.ChatRequest, error) {
	// Repo-map budget: the legacy path keeps the full window (byte-identical to
	// pre-P00); the memory path caps it at mapBudgetTokens so the map can no
	// longer eat the whole window (the Lead-1 fix — gated behind Memory != nil).
	// win is the prompt-token budget. The memory path reserves headroom below the
	// model's context window (usableWindow) for the output + tool schemas +
	// estimation slack, so the assembled request stays under the server's n_ctx
	// (a full-window prompt overflowed it → 400). The legacy path keeps the full
	// window (byte-identical to pre-P00).
	win := l.ContextTokens
	mapBudget := l.ContextTokens
	if l.Memory != nil {
		win = usableWindow(l.ContextTokens)
		// The map is budgeted from the compaction trigger, or from the CURATOR cap
		// when that is smaller: capacity and appetite are separate decisions.
		// mapBudgetTokens resolves the curator cap itself — passing an
		// already-resolved budget here is what let the trigger be reconstructed from
		// a fraction instead of read from triggerTokens.
		mapBudget = mapBudgetTokens(l.ContextTokens, l.CuratorTokens)
	}
	// Curate the map once, then place it: appended to the system prompt (legacy)
	// or emitted as a trailing message (default) so the prefix above it can cache.
	//
	// KLOO_NO_MAP=1 drops the map entirely (off by default). This is the one
	// ARCHITECTURAL difference between kloo and grok on this benchmark: grok has no
	// repo map at all — it explores with search/grep/list_dir and edits early —
	// while kloo injects a map into every prompt: measured on kloo's own tree at
	// --ctx 131072, 9,869 tokens at the stock --curator-budget and 17,660 with the
	// curator cap removed (0.30 of the 58,617 compaction trigger).
	// Measured on kloo-bench, kloo's glimmer
	// reads 12-44 files and NEVER edits on 7 of 10 runs, where grok's glimmer
	// passes the same five cases 5/5 at a median 377s. A map that enumerates the
	// repo may be inviting exactly that reading.
	mapSection := ""
	if !noRepoMap() {
		if l.mapPosition() == MapPositionPinned {
			// Reuse the frozen map so the pinned block is byte-identical turn to
			// turn; re-curating it would defeat the point of pinning it.
			every := mapRefreshEvery()
			if l.pinnedMap == "" || (every > 0 && l.pinnedMapTurn%every == 0) {
				l.pinnedMap = repoMapSection(l.assembleContext(task, mapBudget))
			}
			l.pinnedMapTurn++
			mapSection = l.pinnedMap
		} else {
			mapSection = repoMapSection(l.assembleContext(task, mapBudget))
		}
	}
	sysContent := l.System + taskConstraints(task)
	var tailMsgs []llm.Message
	pinnedMap := ""
	if mapSection != "" && l.mapPosition() == MapPositionPinned {
		pinnedMap, mapSection = mapSection, ""
	}
	if mapSection != "" {
		if l.mapAtTail() {
			// USER, not system. Several open-weight chat templates hard-raise on a
			// system message that is not the leading one, and the tail map is
			// exactly that — a trailing system message:
			//
			//	[system, user]        -> 200 OK
			//	[user, system, user]  -> 500 Jinja: "System message must be at the
			//	                         beginning."
			//
			// Qwen3.8-Flash scored 0/22 on a 220-case benchmark for this reason, at a
			// 10s median: no case ever reached the model. grok scored 22/22 on the
			// identical seat. Anthropic rejects the same shape.
			//
			// The map is reference material, so the user role carries it correctly,
			// and keeping it at the TAIL preserves the stable cacheable prefix that
			// motivated the placement in the first place. Folding it back into the
			// lead system prompt would fix the ordering and lose the caching.
			tailMsgs = []llm.Message{{Role: llm.RoleUser, Content: mapSection}}
		} else {
			sysContent = l.System + "\n\n" + mapSection
		}
	}
	sys := llm.Message{Role: llm.RoleSystem, Content: sysContent}
	// Where the map ended up, for the gauge. Derived from the placement decision
	// just made rather than from l.mapPosition(), because KLOO_NO_MAP and an empty
	// map both resolve to "none" whatever the configured position says.
	mapPlacement := "none"
	switch {
	case pinnedMap != "":
		mapPlacement = "pinned"
	case mapSection != "" && l.mapAtTail():
		mapPlacement = "tail"
	case mapSection != "":
		mapPlacement = "system"
	}
	// The memory assembler budgets against everything that is NOT history, so the
	// map counts wherever it sits — placement must not change the token math.
	nonHistoryTokens := l.estimate(sysContent)
	for _, m := range tailMsgs {
		nonHistoryTokens += l.estimate(m.Content)
	}

	// History: working memory when set (pin-hot + summary + compaction under the
	// window), else the legacy bounded transcript (reused, not forked).
	var hist []llm.Message
	if l.Memory != nil {
		h, merr := l.Memory.Assemble(MemoryInput{
			Task:            task,
			TaskImages:      l.TaskImages,
			Distill:         l.distiller(ctx),
			Compact:         l.piCompactor(ctx),
			ManualCompact:   l.consumeManualCompact(),
			Convo:           convo,
			History:         l.SessionHistory,
			LastVerify:      lastVerify,
			EditPath:        curEditPath,
			FreshFile:       l.reread(curEditPath),
			EditAnchor:      l.curEditAnchor,
			Exercises:       l.verifyTestImports(),
			VerifyScopeNote: l.verifyScopeNote,
			WindowTokens:    win,
			SystemTokens:    nonHistoryTokens,
			MapBudget:       mapBudget,
			Estimate:        l.estimate,
		})
		if merr != nil {
			// ErrWindowTooSmall ⇒ a config error surfaced as a ReasonError stop.
			return promptSections{}, llm.ChatRequest{}, merr
		}
		hist = h
	} else {
		hist = boundedHistory(convo, l.maxConv())
	}

	// Pin the task list, if one is in use: a list the model cannot see every turn
	// is not a task list. Cheap (a few lines) and regenerated per turn like the
	// other pins.
	if td := l.Registry.Todos(); td != nil {
		if r := td.Render(); r != "" {
			tailMsgs = append(tailMsgs, llm.Message{Role: llm.RoleUser, Content: r})
		}
	}
	// The prompt, assembled into LABELLED sections. ps.Msgs IS the request's message
	// list; the labels ride beside it in a parallel []string that is never
	// serialised, so the accounting costs the prompt exactly zero bytes
	// (contextgauge.go, TestContextGaugeAddsNoBytesToThePrompt).
	//
	// Labelling here rather than classifying afterwards is not tidiness: by the time
	// the todo list and the tail map have been appended, the per-turn pins are no
	// longer the TRAILING messages that MemoryStats.PinnedMessages counts, so a
	// post-hoc classifier would have to re-derive the layout from the same budget
	// constants the gauge exists to be independent of.
	ps := promptSections{
		// Exactly one of the two is non-empty by the placement block above.
		MapSection:   mapSection + pinnedMap,
		MapPlacement: mapPlacement,
		Window:       l.ContextTokens,
		Usable:       win,
		MapBudget:    mapBudget,
	}
	ps.add(sectSystem, sys)
	// Pinned map: a FIXED index, immediately after the task (hist[0]), so it sits
	// inside the cacheable prefix and never moves. Emitted in place here instead of
	// being spliced in afterwards — unlike a tool result, the map belongs to no
	// assistant turn. It is still DROPPED when there is no history at all, which is
	// what the old splice did: it required len(msgs) >= 2 and silently did nothing
	// below that.
	if len(hist) > 0 {
		ps.add(sectHot, hist[0]) // the task: pinned for the run, never dropped
		if pinnedMap != "" {
			ps.add(sectMap, llm.Message{Role: llm.RoleUser, Content: pinnedMap})
		}
		// Then the running-summary slot and the recent tail (accumulated history),
		// and finally the per-turn pins, which are the trailing N that
		// MemoryStats.PinnedMessages reports. Clamped, because a stale stat must
		// mislabel a message at worst, never slice out of range.
		rest := hist[1:]
		// Clamped on BOTH sides. The comment used to promise "never slice out of
		// range" while guarding only the high side, and a negative PinnedMessages
		// would panic at rest[:len(rest)-pins]. Not reachable today — MemoryStats
		// counts a slice length — but a mislabelled message is the correct worst case
		// for an instrument, not a crash in the prompt path it observes.
		pins := pinnedMessages(l.Memory)
		if pins < 0 {
			pins = 0
		}
		if pins > len(rest) {
			pins = len(rest)
		}
		ps.add(sectHistory, rest[:len(rest)-pins]...)
		ps.add(sectHot, rest[len(rest)-pins:]...)
	}
	// Appended AFTER history, never spliced into it: a tool result must stay
	// adjacent to the assistant message that requested it.
	for _, m := range tailMsgs {
		if isMapMessage(m) {
			ps.add(sectMap, m)
			continue
		}
		ps.add(sectHot, m) // the todo list, re-rendered every turn
	}
	msgs := ps.Msgs
	// Prompt-cache breakpoint: mark the LAST message of the stable prefix — the
	// final tail message, immediately above the per-turn pins, which are rewritten
	// every turn; a breakpoint below them would cache nothing and burn the slot.
	//
	// Under the default MapPositionPinned the map is ABOVE the history and frozen,
	// so it falls inside the cached prefix rather than below this mark. Under
	// MapPositionTail it trails the conversation and is re-curated every turn, so
	// it sits below the breakpoint and is re-sent in full.
	markCacheBreakpoint(msgs, l.PromptCache, pinnedMessages(l.Memory))
	req := l.withThinkingControl(l.Adapter.BuildRequest(llm.ChatRequest{
		Model:       l.Model,
		Messages:    msgs,
		Temperature: l.Temperature,
	}, l.turnRegistry(lastVerify.Passed)))
	// MEASURE, LAST AND READ-ONLY. After markCacheBreakpoint and after
	// BuildRequest, so the gauge sees the final prompt and cannot perturb it: it
	// reads ps.Msgs and the marshalled schemas and writes one struct onto the Loop.
	// Nothing below this line is sent.
	// The schemas are sized through the SAME cached-chars → calibrated-tokens path
	// that outputCap uses, rather than being re-marshalled for the gauge.
	schemaChars := l.toolSchemaChars(req.Tools)
	l.lastGauge = ps.gauge(l.estimatedPromptTokens(schemaChars), schemaChars, l.estimate)
	l.lastGauge.Ratio, l.lastGauge.Calibrated = l.gaugeRatio()
	l.lastGauge.RSSBytes, _ = processRSS()
	l.lastGauge.CeilingBytes = memCeilingBytes()
	return ps, req, nil
}

// act runs one model turn: assemble per-step context, call the model, and reduce
// to a single tool call (recording any extras as ignored). A malformed/no-call
// reply gets exactly one corrective re-prompt before surfacing an error.
func (l *Loop) act(ctx context.Context, task string, convo []llm.Message, lastVerify VerifyResult, curEditPath string) (tools.Call, []tools.Call, llm.Usage, llm.Message, error) {
	ps, req, aerr := l.buildPrompt(ctx, task, convo, lastVerify, curEditPath)
	if aerr != nil {
		// ErrWindowTooSmall ⇒ a config error surfaced as a ReasonError stop.
		return tools.Call{}, nil, llm.Usage{}, llm.Message{}, aerr
	}
	msgs := ps.Msgs
	// Measure what we actually SEND: messages PLUS the tool schemas, which the
	// provider also counts in prompt_tokens. Counting message text alone made the
	// measured ratio collapse to the clamp floor on short conversations, where the
	// schemas dominate the prompt.
	l.lastPromptChars = messageChars(msgs) + l.toolSchemaChars(req.Tools)
	// Measure what this turn re-sends. Here, because req.Messages is the final
	// prompt — after assembly, pins, the map and any adapter rewriting — which is
	// what the provider's cache actually sees.
	l.observeRePrefill(req.Messages)
	// Bound the COMPLETION against the window, sized from the prompt we just
	// measured. Set here rather than in BuildRequest because this is the only
	// place that knows the final prompt size, schemas included — and the cap is a
	// function of that size, not of the window alone (outputcap.go).
	req.MaxTokens = l.outputCap(l.estimatedPromptTokens(l.lastPromptChars))

	resp, err := l.complete(ctx, req)
	if err != nil {
		return tools.Call{}, nil, llm.Usage{}, llm.Message{}, err
	}
	msg := assistantMessage(resp)
	usage := estimateUsage(resp.Usage, msgs, msg)
	calls, perr := l.Adapter.ParseAll(msg)

	if perr != nil || len(calls) == 0 {
		if perr == nil {
			if terr := runawayThinkingError(msg); terr != nil {
				// The model burned its whole output budget and returned NOTHING. kloo's
				// own message names the remedy — "disable thinking" — and then never
				// applied it: it retried the identical request, got the identical
				// nothing, and ended the run. Measured on kloo-bench A06: five retries,
				// five empty turns, run over at step 7.
				//
				// Retrying blind cannot work here; the request is deterministic in the
				// way that matters. Apply the remedy instead, ONCE, then give up with
				// the original message if it still produces nothing.
				if !l.NoThink {
					noThink := req
					noThink.ReasoningEffort = "none"
					if resp2, err2 := l.complete(ctx, noThink); err2 == nil {
						msg2 := assistantMessage(resp2)
						if calls2, perr2 := l.Adapter.ParseAll(msg2); perr2 == nil && len(calls2) > 0 {
							usage2 := estimateUsage(resp2.Usage, msgs, msg2)
							return calls2[0], calls2[1:], usage2, msg2, nil
						} else if perr2 == nil && runawayThinkingError(msg2) == nil {
							// content but no tool call: fall through to the normal
							// corrective path with the better message in hand
							msg, usage, calls, perr = msg2, estimateUsage(resp2.Usage, msgs, msg2), calls2, perr2
						}
					}
				}
				if len(calls) == 0 && perr == nil {
					if terr2 := runawayThinkingError(msg); terr2 != nil {
						return tools.Call{}, nil, usage, msg, terr2
					}
				}
			}
		}
		// A clean PROSE reply (parse succeeded, zero calls) is a conversational
		// answer, not a malformed tool call. Re-prompting it with the adapter's
		// "respond with exactly ONE tool_call" corrective asked a question the model
		// had already answered — and because the retry is streamed to the UI too,
		// the same answer was shown once per retry (up to maxMalformedRecoveries
		// copies) before ErrNoToolCall even surfaced to the rails. Return on the
		// FIRST prose turn and let the ErrNoToolCall rails upstream decide whether
		// to nudge (promise/confirm/no-edit) or stop as answered.
		if perr == nil && len(calls) == 0 {
			if terr := runawayThinkingError(msg); terr != nil {
				return tools.Call{}, nil, usage, msg, terr
			}
			return tools.Call{}, nil, usage, msg, ErrNoToolCall
		}
		// Corrective re-prompts. A model that emits a MALFORMED tool call is trying to
		// act and botching the syntax — the most common failure mode on a small local
		// model, and the one kloo punished hardest: one strike and the run died as an
		// internal error, discarding every step (measured: 16 steps / 469.4k tokens /
		// 5m17s thrown away on glm-5.3-flash). An EMPTY turn — the model doing nothing
		// at all — already gets maxEmptyTurnRecoveries attempts. Giving the model that
		// is at least trying fewer chances than the model that isn't is backwards, so
		// a malformed call now gets the same bounded budget.
		//
		// Each attempt re-sends the adapter's format-specific corrective against the
		// LATEST botched output, so a model fumbling a different way each time is
		// corrected on what it actually just wrote, not on its first mistake.
		attemptMsgs := append([]llm.Message{}, msgs...)
		lastMsg := msg
		total := usage
		for attempt := 0; attempt < maxMalformedRecoveries; attempt++ {
			corrective := llm.Message{Role: llm.RoleUser, Content: l.Adapter.Corrective(perr)}
			attemptMsgs = append(attemptMsgs, lastMsg, corrective)
			resp2, err2 := l.complete(ctx, l.withThinkingControl(llm.ChatRequest{Model: l.Model, Messages: attemptMsgs, Temperature: l.Temperature}))
			if err2 != nil {
				return tools.Call{}, nil, total, lastMsg, err2
			}
			msg2 := assistantMessage(resp2)
			total = addUsage(total, estimateUsage(resp2.Usage, attemptMsgs, msg2))
			lastMsg = msg2
			calls, perr = l.Adapter.ParseAll(msg2)
			if perr == nil && len(calls) == 0 {
				if err := runawayThinkingError(msg2); err != nil {
					return tools.Call{}, nil, total, msg2, err
				}
				// NO tool call at all — the model answered in prose. That's a conversational
				// reply, not a failure: surface it as a calm ReasonAnswered stop (the prose is
				// already streamed) instead of erroring/churning. ErrNoToolCall signals this.
				// Returned on the FIRST prose turn: re-prompting prose with a format
				// corrective is answering a question the model did not ask, and the
				// ErrNoToolCall rails upstream are the right handler for it.
				return tools.Call{}, nil, total, msg2, ErrNoToolCall
			}
			if perr == nil {
				return calls[0], calls[1:], total, msg2, nil
			}
		}
		// Still malformed after the whole budget. This is NOT ReasonError: the endpoint
		// is healthy and answering, it is the FORMAT that kloo cannot read, so the run's
		// work is kept and it still gets its closing answer (ErrMalformedAfterRetry).
		return tools.Call{}, nil, total, lastMsg, fmt.Errorf("%w: %w", ErrMalformedAfterRetry, perr)
	}
	return calls[0], calls[1:], usage, msg, nil
}

// estimateUsage returns the server-reported usage unchanged when it already
// reports a non-zero total (authoritative). When a turn reports zero usage —
// some OpenAI-compatible endpoints ignore include_usage — it substitutes a
// client-side estimate from the turn's prompt + completion text via the
// project's ApproxTokens heuristic, so the token counter is never frozen at
// zero. This computes a *number* only; the loop's decision logic is unchanged.
func estimateUsage(u llm.Usage, msgs []llm.Message, msg llm.Message) llm.Usage {
	if u.TotalTokens != 0 {
		return u
	}
	prompt := 0
	for _, m := range msgs {
		prompt += repomap.ApproxTokens(m.Content)
	}
	completion := repomap.ApproxTokens(msg.Content)
	for _, tc := range msg.ToolCalls {
		completion += repomap.ApproxTokens(tc.Function.Name) + repomap.ApproxTokens(tc.Function.Arguments)
	}
	u.PromptTokens = prompt
	u.CompletionTokens = completion
	u.TotalTokens = prompt + completion
	return u
}

// repoMapHeader labels the curated repo-map section, wherever it is placed.
const repoMapHeader = "Repository map (most relevant first):\n"

// pinnedMessages reports how many trailing history messages were per-turn pins in
// the assembly just performed (0 when no working memory is wired).
func pinnedMessages(m WorkingMemory) int {
	if m == nil {
		return 0
	}
	return m.Stats().PinnedMessages
}

// markCacheBreakpoint attaches the cache breakpoint to the last message of the
// stable prefix. msgs is [system, ...history, map?]; the history's trailing pins
// and the map are the volatile tail, so the breakpoint goes immediately above
// them. A no-op when caching is off, which is what keeps the request byte-identical
// for every endpoint that does not opt in.
func markCacheBreakpoint(msgs []llm.Message, enabled bool, pins int) {
	if !enabled || len(msgs) == 0 {
		return
	}
	// Walk back over the trailing map message (never marked — it changes every
	// turn) and the pins, to the last message that is stable across turns.
	end := len(msgs) - 1
	for end > 0 && isMapMessage(msgs[end]) {
		end--
	}
	end -= pins
	if end <= 0 { // nothing but the system message above: nothing worth caching
		return
	}
	msgs[end].CacheControl = llm.CacheControlEphemeral()
}

// isMapMessage reports whether a message is the trailing repo map.
func isMapMessage(m llm.Message) bool {
	return m.Role == llm.RoleUser && strings.HasPrefix(m.Content, repoMapHeader)
}

// repoMapSection renders the curated map as a standalone prompt section, or ""
// when there is no map for this turn.
func repoMapSection(mapText string) string {
	if mapText == "" {
		return ""
	}
	return repoMapHeader + mapText
}

// MapPositionTail places the freshly curated repo map in a trailing message,
// AFTER the conversation; MapPositionSystem appends it to the system prompt (the
// original layout).
//
// Tail is the default because providers cache a re-sent prompt PREFIX and bill
// the cached part at a steep discount. The map is re-curated every turn — kloo
// edits files, so it changes constantly — and cache invalidation is a clean cut
// from the first differing token. With the map at the FRONT, that cut lands
// above the conversation and every turn re-pays for history that never changed.
// Moving the volatile section below the append-only history makes the whole
// conversation a stable, cacheable prefix.
//
// Set MapPositionSystem if an endpoint rejects a non-leading system message.
// MapPositionPinned places the map at a FIXED index — immediately after the task
// — and FREEZES its content for the rest of the run (refresh cadence via
// KLOO_MAP_REFRESH, 0 = never).
//
// Measured 2026-09-23 on C07 through a logging proxy: the map is ~22,000 tokens
// and its content changes on 33 of 41 turns, by a MEDIAN OF 2 LINES. Tail
// placement is correct for volatile content — but the map is also displaced by
// every appended message, so the reusable prefix ends where it used to sit and
// kloo re-prefills all 22k tokens EVERY call. Measured reusable prefix: kloo
// 36.8% vs grok 98.9%, which is the whole of kloo's 19.1s vs 3.25s per call
// (generation is identical, 199 vs 195 tokens).
//
// Neither half alone is enough: a fixed position with volatile content
// invalidates everything BELOW the map, and stable content at the tail still
// moves. Cacheable requires both.
const (
	MapPositionTail   = "tail"
	MapPositionSystem = "system"
	MapPositionPinned = "pinned"
)

// mapRefreshEvery re-curates the pinned map every N turns (KLOO_MAP_REFRESH).
// 0 (the default) freezes it after the first turn: each refresh costs one full
// re-prefill of the map, so the cadence is the dial between navigation freshness
// and prefill cost.
func mapRefreshEvery() int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("KLOO_MAP_REFRESH")))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// mapAtTail reports whether the curated map goes in a trailing message. Unset ⇒
// tail (the cache-friendly default).
func (l *Loop) mapAtTail() bool { return l.mapPosition() != MapPositionSystem }

// mapPosition resolves the placement, letting KLOO_MAP_POSITION override the
// configured value. The benchmark harness sets env, not flags, so an env seam
// keeps an experiment from needing a harness change per arm.
func (l *Loop) mapPosition() string {
	if v := strings.TrimSpace(os.Getenv("KLOO_MAP_POSITION")); v != "" {
		return strings.ToLower(v)
	}
	if l.MapPosition == "" {
		// Match config.DefaultMapPosition. A Loop built directly (not through the
		// CLI) must not silently get a different layout from the shipped one.
		return MapPositionPinned
	}
	return l.MapPosition
}

// repoMapFileCap mirrors repomap.maxMappedFileBytes (walk.go:34): a defensive
// upper bound on the size of a file whose content we read into memory for the
// graph signal. Walk already excludes files above this, but the guard keeps the
// OOM fix (171fcbf) honest at the read site too.
const repoMapFileCap = 1 << 20 // 1 MiB

// assembleContext runs the Phase-03 pipeline for the task, bounded by mapBudget.
// Any failure degrades to empty context (the loop still runs).
func (l *Loop) assembleContext(task string, mapBudget int) string {
	if l.Root == "" {
		return ""
	}
	// THE WALK IS CACHED FOR THE RUN, THE RANKING IS NOT.
	//
	// repomap.Walk + repomap.Extract are a full filesystem walk and a symbol
	// extraction over every mapped file, and they ran on EVERY turn — including
	// under MapPositionPinned, where the result is then thrown away because the
	// frozen map is reused. That is pure per-turn CPU and allocation on a block
	// whose content is not even sent.
	//
	// What is cached is only the part that does not depend on the task or on the
	// budget: the file list and the per-file symbols. Rank still runs every turn
	// against the CURRENT contents, so a file this run creates or edits is ranked
	// with its new text — the map stays honest about the workspace, which is the
	// property that matters. The cache is keyed on the root and dropped when the
	// root changes, so a Loop reused across workspaces cannot serve a stale tree.
	//
	// It is bounded by the same aggregate content budget as the load below: a
	// workspace too large to map is not cached, so the cache can never become the
	// second copy of the tree that repomap_budget.go exists to prevent.
	files, byFile := l.mapIndex()
	if files == nil {
		return ""
	}

	// Read each mapped file's content ONCE, through the jailed workspace (never a
	// raw os.ReadFile — keeps the path-jail intact), so Rank can build the
	// def→ref graph for the PageRank centrality signal. Reads are capped and
	// degrade non-fatally: a >cap or unreadable file is simply omitted (it then
	// contributes no graph references), matching assembleContext's degrade-to-
	// empty contract. (repomap excludes >1MiB at walk time; the cap here is a
	// defensive guard against re-reading a huge file into memory — the OOM fixed
	// in 171fcbf.)
	// THE PER-FILE CAP WAS NEVER A BOUND ON THE SUM. This loop used to hold every
	// mappable file's bytes at once, so the only bound was (file count) x 1 MiB.
	// Measured: 535 MiB of real source loaded here peaks the process at 1.55 GB, and
	// the growth is linear in the source bytes — which is the 44 GB kill, one level
	// up from the per-file read that was blamed for it. loadMapContents adds the
	// aggregate budget and sheds deterministically (repomap_budget.go).
	contents := map[string][]byte{}
	if ws, err := tools.NewWorkspace(l.Root); err == nil {
		load := loadMapContents(files, repoMapFileCap, func(p string) (string, error) {
			return tools.ReadFile(ws, p)
		})
		contents = load.Contents
		l.mapContentSkipped, l.mapContentBytes = load.Skipped, load.Bytes
	}

	ranked := repomap.Rank(repomap.RankInput{Files: files, Symbols: byFile, Task: task, Contents: contents,
		DeprioritiseTests: mapDeprioritiseTests()})
	budget := mapBudget
	if budget <= 0 {
		budget = 2000
	}
	ctxStr, _ := repomap.Assemble(ranked, budget, l.estimate)
	return ctxStr
}

// mapIndex returns the workspace's mapped files and their symbols, walking and
// extracting at most once per root per run. A nil slice means "no map" (no root,
// or the walk failed), which is the same degrade-to-empty contract assembleContext
// has always had.
//
// The cache is NOT invalidated by an in-place edit: Rank re-reads contents every
// turn, so an edited file is ranked on its new text. It IS invalidated by a
// tree-changing turn (mapGen), because a file this run creates or deletes changes
// the FILE SET, and a stale set would hide a new file from the map — the exact
// staleness KLOO_MAP_REFRESH exists to paper over. So the walk is reused across
// read-only turns and re-run after a mutation, which is the common case: a run
// reads for many turns and mutates on few.
func (l *Loop) mapIndex() ([]repomap.Node, map[string][]repomap.Symbol) {
	if l.mapIndexRoot == l.Root && l.mapIndexGen == l.mapGen && l.mapIndexFiles != nil {
		return l.mapIndexFiles, l.mapIndexSymbols
	}
	nodes, err := repomap.Walk(l.Root)
	if err != nil {
		return nil, nil
	}
	files := repomap.Files(nodes)
	rels := make([]string, len(files))
	for i, f := range files {
		rels[i] = f.Path
	}
	syms := repomap.Extract(l.Root, rels)
	byFile := map[string][]repomap.Symbol{}
	for _, s := range syms {
		byFile[s.File] = append(byFile[s.File], s)
	}
	l.mapIndexRoot, l.mapIndexGen = l.Root, l.mapGen
	l.mapIndexFiles, l.mapIndexSymbols = files, byFile
	return files, byFile
}

// noteTreeChange records that this turn may have changed the file set, so the
// next mapIndex re-walks. Called from the mutation path, never from a read.
func (l *Loop) noteTreeChange() { l.mapGen++ }

// reread returns the current content of path, freshly read through the jailed
// workspace (overview §3: re-read code from disk, never trust the stale
// transcript copy). It is bounded so a huge file can't blow the hot budget;
// the assembler truncates further under window pressure. Any failure (no path,
// no root, jail escape, missing file) degrades to "" — the file pin is simply
// omitted, never a panic.
func (l *Loop) reread(path string) string {
	if path == "" || l.Root == "" {
		return ""
	}
	ws, err := tools.NewWorkspace(l.Root)
	if err != nil {
		return ""
	}
	content, err := tools.ReadFile(ws, path)
	if err != nil {
		return ""
	}
	if max := maxKeepItemTokens * 4; len(content) > max {
		content = content[:max] + "\n…[truncated; re-read on demand]\n"
	}
	return content
}

func (l *Loop) currentFileContents(path string) (string, bool) {
	if path == "" || l.Root == "" {
		return "", false
	}
	ws, err := tools.NewWorkspace(l.Root)
	if err != nil {
		return "", false
	}
	content, err := tools.ReadFile(ws, path)
	if err != nil {
		return "", false
	}
	return content, true
}

// budgetEvidence renders the tripped budget's limit vs observed for the report.
func (l *Loop) budgetEvidence(kind BudgetKind) *BudgetEvidence {
	st := l.Budget.Stats()
	switch kind {
	case BudgetTokens:
		// Report the counter that actually tripped. A computed ceiling bounds spend
		// SINCE THE LAST FILE CHANGE, so printing the cumulative total against it
		// would show a limit of 1.5M "exceeded" at 4M on a run that had been editing
		// happily — two different numbers under one label.
		if st.ComputedCeiling {
			return &BudgetEvidence{
				Kind:     kind,
				Limit:    fmt.Sprintf("%d since the last file change", st.MaxTokens),
				Observed: fmt.Sprintf("%d (run total %d)", st.UnproductiveTokens, st.Tokens),
			}
		}
		return &BudgetEvidence{Kind: kind, Limit: fmt.Sprint(st.MaxTokens), Observed: fmt.Sprint(st.Tokens)}
	case BudgetWallClock:
		return &BudgetEvidence{Kind: kind, Limit: st.MaxWall.String(), Observed: st.Elapsed.String()}
	default: // steps
		return &BudgetEvidence{Kind: kind, Limit: fmt.Sprint(st.MaxSteps), Observed: fmt.Sprint(st.Steps)}
	}
}

// observation renders a tool's result (or error) as a message fed back to the model.
func observation(call tools.Call, res tools.Result, err error) llm.Message {
	var b strings.Builder
	b.WriteString("tool ")
	b.WriteString(call.Name)
	if err != nil {
		b.WriteString(" error: ")
		b.WriteString(err.Error())
	} else {
		b.WriteString(" result:\n")
		b.WriteString(res.Output)
		if res.Stderr != "" {
			b.WriteString("\n[stderr]\n")
			b.WriteString(res.Stderr)
		}
		if call.Name == tools.NameRunCommand {
			b.WriteString(fmt.Sprintf("\n[exit %d]", res.ExitCode))
		}
	}
	// Images ride the observation as vision content parts. The observation is a USER
	// message (not role "tool"), which is what makes this work on every
	// OpenAI-compatible endpoint: several reject image parts on a tool-result message.
	return llm.Message{Role: llm.RoleUser, Content: b.String(), Images: res.Images}
}

// saturated reports whether a read-only span has stopped covering new ground: at
// least a full window of samples, of which fewer than min are new.
//
// It requires a FULL window deliberately. Judging saturation from two or three
// samples would stop a run during the normal opening moves, where re-reading the
// file you just listed is not circling — it is orienting.
func saturated(window []bool, size int, min float64) bool {
	if size <= 0 || len(window) < size {
		return false
	}
	newGround := 0
	for _, ok := range window {
		if ok {
			newGround++
		}
	}
	// ZERO new ground is NOT this rail's business. That is pure repetition, which
	// exploreAbortRounds already stops via exploreStreak, and claiming it here fired
	// one step earlier than that rail — caught by TestExploreRailUnchangedWithVerifyGate,
	// which pins the explore scenarios against v0.16.7.
	//
	// This rail exists for the case the streak rail structurally cannot see: PARTIAL
	// decay. Any single new-ground turn resets exploreStreak to 0, so a model that
	// finds one new file every several turns while otherwise circling never trips it,
	// however long it goes on. That band is what saturation covers, and keeping the
	// two disjoint means this is purely additive.
	if newGround == 0 {
		return false
	}
	return float64(newGround)/float64(len(window)) < min
}

// saturationCorrective tells the model what the rail just observed about its own
// behaviour, and gives it the two legitimate exits. It names the number of distinct
// targets seen so the statement is checkable rather than a bare scolding — a weak
// model nudged with an unfalsifiable claim tends to argue with it.
func (l *Loop) saturationCorrective(distinctTargets int) llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf(
		"STOP exploring. You have inspected %d distinct targets, and your recent reads have "+
			"returned to ground you already covered — you are not learning anything new from them.\n"+
			"You have the context you are going to get. Do ONE of these now:\n"+
			"- If the task was a question: answer it with what you already know, then call finish "+
			"with that answer as the summary.\n"+
			"- If the task needs a change: make the edit.\n"+
			"Do NOT read, search or list anything else first.",
		distinctTargets)}
}

// exploreSignature identifies WHAT a read-only turn looked at, so the explore rail
// can tell "read a file I have not seen" (progress) from "looked at the same thing
// again" (spinning). Empty when the call carries no identifiable target, which is
// treated as no-new-ground so an unrecognised read cannot defeat the rail.
func exploreSignature(call tools.Call) string {
	for _, k := range []string{"path", "dir", "query", "pattern", "command", "id"} {
		if v := str(call.Args[k]); v != "" {
			return call.Name + "\x00" + v
		}
	}
	return ""
}

// editSignature is the normalised edit a churn detector compares (empty for
// non-edit tools).
func editSignature(call tools.Call) string {
	switch call.Name {
	case tools.NameEditFile:
		return "edit_file " + str(call.Args["path"]) + "\n" + str(call.Args["diff"])
	case tools.NameWriteFile:
		return "write_file " + str(call.Args["path"]) + "\n" + str(call.Args["content"])
	default:
		return ""
	}
}

// repeatKey is the normalised signature (tool name + args) the repetition rail
// compares turn-to-turn: two calls collide only when they would do the SAME thing.
// finish is excluded — it terminates the loop on its own and never repeats. Args
// are JSON-encoded (encoding/json sorts map keys, so the bytes are stable across
// turns) then run through normalizeChurn, so volatile bits (temp paths, durations,
// hex) can't make two otherwise-identical calls look distinct.
func repeatKey(call tools.Call) string {
	if call.Name == "" || call.Name == tools.NameFinish {
		return ""
	}
	raw, err := json.Marshal(call.Args)
	if err != nil {
		raw = fmt.Appendf(nil, "%v", call.Args)
	}
	return call.Name + "\x00" + normalizeChurn(string(raw))
}

// repeatArtifact is the short "what was repeated ×N" line shown in the churn
// report when the repetition rail halts a run.
func repeatArtifact(call tools.Call, n int) string {
	target := str(call.Args["path"])
	if target == "" {
		target = str(call.Args["command"])
	}
	if target != "" {
		return fmt.Sprintf("%s %s (×%d)", call.Name, firstLine(target), n)
	}
	return fmt.Sprintf("%s (×%d)", call.Name, n)
}

// repeatCorrective is the one-shot nudge injected the first time a call repeats
// repeatNudgeRounds times: it names the stuck call and points at the usual escape
// (an empty file needs write_file, not another read), so a weak model can break
// the loop instead of riding it to the abort threshold.
func (l *Loop) repeatCorrective(call tools.Call, n int) llm.Message {
	target := str(call.Args["path"])
	var b strings.Builder
	fmt.Fprintf(&b, "STOP — you have called %s", call.Name)
	if target != "" {
		fmt.Fprintf(&b, " on %s", target)
	}
	fmt.Fprintf(&b, " %d times in a row with the SAME arguments, and nothing changed. Repeating it will not help.\n", n)
	b.WriteString("Take a DIFFERENT action now:\n")
	if call.Name == tools.NameReadFile {
		if target != "" && l.Root != "" {
			if content, ok := l.currentFileContents(target); ok {
				if strings.TrimSpace(content) == "" {
					fmt.Fprintf(&b, "- %s is empty. Create its contents with write_file — do NOT read it again.\n", target)
				} else {
					fmt.Fprintf(&b, "- %s has already been read and is unchanged. Use edit_file for a surgical change, or inspect a DIFFERENT path with search/list_dir only if the task needs more context.\n", target)
				}
			} else {
				fmt.Fprintf(&b, "- %s is missing or unreadable. Create it with write_file if the task requires it, or inspect a DIFFERENT path with search/list_dir.\n", target)
			}
		} else {
			b.WriteString("- If that file is empty or missing, create its contents with write_file — do NOT read it again.\n")
			b.WriteString("- If it has known content, use edit_file for a surgical change, or search/list_dir only to inspect a DIFFERENT target.\n")
		}
	}
	b.WriteString("- Otherwise make the change the task actually needs, or call finish if the work is already done.\n")
	return llm.Message{Role: llm.RoleUser, Content: b.String()}
}

// exploreCorrective is the one-shot nudge when the model has inspected files for
// exploreNudgeRounds turns without making any change — it has enough context;
// it should ACT, or ask the user a single short question and stop (no tool call →
// a calm answered stop) rather than keep reading.
func exploreCorrective(n int) llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf(
		"You have inspected %d files without making any change. You now have enough context — "+
			"STOP reading and take action immediately this turn. Pick ONE of: "+
			"(a) call edit_file or write_file to implement a required change, "+
			"(b) call run_command to run a necessary command (e.g. a report/test command), "+
			"(c) call finish if all tasks are genuinely complete. "+
			"Do NOT read another file. If you genuinely cannot proceed without clarification, "+
			"reply with ONE short question and no tool call.", n)}
}

// baselineVerifyCorrective hands the model the REAL failing verify output after a
// read-only spin. The explore corrective says "take action" but names no target;
// this says exactly which assertion is red, which is the difference between a model
// that guesses and one that has something to aim at.
func baselineVerifyCorrective(cmd, out string) llm.Message {
	const max = 4000
	if len(out) > max {
		out = out[:max] + "\n… (truncated)"
	}
	return llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf(
		"You have been reading without making any change. I ran the verify command for you "+
			"so you can see the ACTUAL failure instead of looking for it:\n\n$ %s\n%s\n\n"+
			"This is the failure you must fix. STOP reading and edit the source file that causes "+
			"this specific assertion to fail — call edit_file or write_file THIS turn. "+
			"Do not modify the test.", cmd, out)}
}

// editCorrective is the KLOO_EDIT_RAIL form of the explore nudge, used when the
// run has made NO edit yet.
//
// The general corrective above offers three ways out, two of which (run a
// command, call finish) a reading model can take without ever changing the code —
// and on kloo-bench it does: the explore rail fires 4-6 times in a typical failing
// run and the run still ends with an untouched tree. When nothing has been edited,
// the only useful next call is an edit, so ask for exactly that and say what the
// task requires.
func editCorrective(n int, edited bool, failing, exercises []string) llm.Message {
	lead := fmt.Sprintf("You have inspected %d files without changing a single line. ", n)
	if edited {
		lead = fmt.Sprintf("You made an edit earlier, and you have now inspected %d more files "+
			"without changing anything further. The test is still failing, so that edit was not "+
			"the whole fix. ", n)
	}
	if len(failing) > 0 {
		lead += "Still failing:\n  - " + strings.Join(failing, "\n  - ") +
			"\nThe remaining fix may be in a DIFFERENT file from the one you already changed — a " +
			"single behaviour often spans the query, the resolver and the helper that both use. "
	}
	if len(exercises) > 0 {
		lead += "The failing test exercises these files directly:\n  - " + strings.Join(exercises, "\n  - ") +
			"\nIf you have been editing the same file without the test going green, the change probably " +
			"belongs in one of these instead. "
	}
	return llm.Message{Role: llm.RoleUser, Content: lead +
		"Reading more will not complete this task: the code must change for the failing test to pass. " +
		"This turn, make your best edit to the source file you believe is wrong. " +
		"Do not read, do not search, do not run a command, do not call finish. " +
		"If you are not certain the edit is right, make it anyway and let the test tell you — " +
		"an edit that turns out wrong is progress and can be revised; another read is not."}
}

// editRail reports whether the no-edit explore nudge demands an edit.
// ON by default since v0.22.0 (one of the seven convergence rails); KLOO_EDIT_RAIL=0
// restores the previous behaviour. The comment here said "Off by default" long
// after the rail shipped on, which is worse than no comment: it describes a
// released default that has not been true for a version.
func editRail() bool { return envOnDefault("KLOO_EDIT_RAIL") }

// forceEdit reports whether a repeated no-edit explore nudge also WITHHOLDS the
// read tools for that turn. ON by default since v0.22.0; KLOO_FORCE_EDIT=0 restores
// the previous behaviour. (Was documented as off by default while shipping on.)
func forceEdit() bool { return envOnDefault("KLOO_FORCE_EDIT") }

// noteStaleAnchor records that an edit to `path` failed because its SEARCH anchor
// is not in the file (edit.ErrSearchNotFound) — positive evidence that the model's
// copy of THAT file is wrong, which entitles it to one re-read (see reanchorRead
// and the measurement on the Loop fields).
//
// Any other error CLEARS the record: an off-scope, protected-path or churn-banned
// refusal says nothing about whether the model's copy is stale, and re-reading
// cannot help it. A nil error (a successful edit) clears it too — the model has
// re-anchored and acted, so the rail's normal rules apply again.
//
// errors.Is, not ==: the tools layer wraps the engine error with the path
// ("tools: edit_file <path>"), so a direct comparison never matches a real failure.
func (l *Loop) noteStaleAnchor(path string, err error) {
	if errors.Is(err, edit.ErrSearchNotFound) {
		l.staleAnchorPath = path
		l.staleAnchorUsed = false
		return
	}
	l.staleAnchorPath = ""
	l.staleAnchorUsed = false
}

// reanchorRead reports whether a call is the ONE read_file of the path whose last
// edit failed on a stale SEARCH anchor, and spends the exemption when it does. The
// force-edit rail exempts that read from its withhold: refusing it is what cost
// three runs their recovery (see the Loop fields).
//
// One-shot by construction — the read that is allowed marks the exemption spent,
// so a model that does not act on the contents cannot sit in the exemption and
// read forever. Worst case is one wasted read, never a loop. Same shape as the
// `served` latch in readdedupe.go.
//
// Never true for any tool other than read_file, and never for a different path:
// answering a failed edit by reading elsewhere is exploration, which is exactly
// what the rail is holding back.
func (l *Loop) reanchorRead(call tools.Call) bool {
	if call.Name != tools.NameReadFile || l.staleAnchorPath == "" || l.staleAnchorUsed {
		return false
	}
	// The read target arrives under either key, as it does for the edit tools.
	p := str(call.Args["path"])
	if p == "" {
		p = str(call.Args["file_path"])
	}
	if p != l.staleAnchorPath {
		return false
	}
	l.staleAnchorUsed = true
	return true
}

// turnRegistry is the vocabulary advertised for the turn being built: the full
// registry, or the edit-only view when the force-edit rail armed it. One turn
// only — act() clears the flag, so a model that edits (or refuses to) is back to
// the full vocabulary immediately.
func (l *Loop) turnRegistry(verifyPassed bool) *tools.Registry {
	if l.editOnlyLeft > 0 {
		return l.Registry.EditOnlyView(verifyPassed)
	}
	return l.Registry
}

// editOnlyBudget is how many consecutive turns the force-edit rail holds the
// vocabulary down. Three: enough that a model which merely ignored the narrowed
// list once still meets it again, few enough that a run which genuinely has
// nothing to edit is not held hostage.
const editOnlyBudget = 3

// envOnDefault reports whether a DEFAULT-ON behaviour is still enabled: the
// opt-OUT twin of envOnAgent, active unless the variable is explicitly falsy.
//
// Used by the seven convergence rails (v0.22.0). They ship ON: each one removes a
// way kloo lost work or refused to act, and shipping them off was shipping the
// defect. `KLOO_<NAME>=0` restores the previous behaviour for any of them.
func envOnDefault(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

func envOnAgent(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// promiseToActCorrective is the one-shot nudge for the promised-but-didn't-act rail.
// When lastFailed, the model gave up in prose right after a FAILING action — tell it
// the failure is not "done" and to recover. Otherwise it merely narrated a next step
// without emitting the call. Both end with: act now, or call finish if truly done —
// never accept a tool-free explanation as a finished reply.
func promiseToActCorrective(lastFailed bool) llm.Message {
	var b strings.Builder
	if lastFailed {
		b.WriteString("Your last command FAILED (non-zero exit) — that is NOT success and the task is not done. " +
			"Read the error in the previous output, then ACT this turn to recover: fix the cause and run a DIFFERENT " +
			"command, or try another approach. ")
	} else {
		b.WriteString("You described the next action in prose but did NOT call a tool, so nothing actually ran. " +
			"Do not narrate what you will do — DO it now: emit the tool call this turn (run_command to run a command, " +
			"read_file/search to inspect, edit_file/write_file to change code). ")
	}
	b.WriteString("Only call finish if the task is genuinely complete or you are truly blocked (say why). " +
		"If you need the user to decide something, ask ONE short question and call no tool.")
	return llm.Message{Role: llm.RoleUser, Content: b.String()}
}

// confirmFinishCorrective nudges a run that has been EXECUTING real actions but tries to
// stop with a bare prose turn instead of calling finish. On a multi-step ops task (a
// deploy, a migration) the model often completes one step and narrates "done" while
// later steps remain — the run would otherwise accept that as a calm answered-stop. The
// nudge forces the binary choice: call finish (the explicit, verify-gated terminator)
// ONLY if every step is done, otherwise do the next step now. One-shot (the confirm-
// finish rail flips confirmFinishNudged), so a genuinely-complete run still stops calmly
// on its next bare turn — this costs at most one extra round.
func confirmFinishCorrective() llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: "You stopped with a prose message but did NOT call the finish tool, " +
		"and you have been running real actions this session — so I cannot tell whether the TASK is actually complete. " +
		"Re-read the original task and its definition of done. If EVERY step is genuinely complete, call the finish tool now " +
		"with a one-line summary (it runs the final verify). If ANY step remains, do the next one THIS turn with a tool call. " +
		"Do not end with a prose 'done' — either call finish or keep going."}
}

// greenVerifyConfirmCorrective is the one-shot completion probe fired when a landed
// edit verifies green mid-loop. It puts the ORIGINAL task back in front of the model
// rather than asking a bare "are you done?", because the failure it addresses is a
// model that has lost sight of requirements 2..n while working on requirement 1.
func greenVerifyConfirmCorrective() llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: "Your change is applied and the verify command passes — that part works. " +
		"Before this run ends, re-read the ORIGINAL task and check EVERY requirement in it, not only the one you just finished. " +
		"If anything it asked for is still not done — another file, a command to run, a second change — do that NOW, this turn, with a tool call. " +
		"If every requirement is genuinely complete, call the finish tool with a one-line summary."}
}

// promiseVerbs are the action-announcing phrases a model emits right before it SHOULD
// call a tool. They are matched (lower-cased, substring) on a no-tool-call reply by
// promisesToAct. Deliberately action-verb-anchored ("let me run", not bare "let me")
// so a genuine conversational closer like "let me know if…" is NOT mis-read as a
// promise to act.
var promiseVerbs = []string{
	"let me run", "let me check", "let me try", "let me look", "let me examine",
	"let me see", "let me execute", "let me test", "let me install", "let me verify",
	"let me read", "let me search", "let me list", "let me inspect", "let me explore",
	"let me start", "let me first", "let me fix", "let me update", "let me create",
	"let me add", "let me find", "let me open", "let me build", "let me actually",
	"let me deploy", "let me set", "let me register", "let me login", "let me continue",
	"let me implement", "let me edit", "let me write", "let me modify", "let me apply",
	"let's run", "let's check", "let's try", "let's see", "let's start",
	"let's implement", "let's edit", "let's write", "let's modify",
	"i'll run", "i'll check", "i'll try", "i'll look", "i'll start", "i'll fix",
	"i'll build", "i'll deploy", "i'll set", "i'll create", "i'll also", "i'll now",
	"i'll implement", "i'll edit", "i'll modify", "i'll apply", "i'll code",
	"i will run", "i will check", "i'm going to", "i am going to",
	"i will implement", "i will edit", "i will modify", "i will write",
	"going to run", "going to check", "try running", "now let me", "now i'll",
	"going to implement", "going to edit", "going to modify",
	"next, let me", "next i'll", "next, i'll", "start by",
	"now implement", "now edit", "start implementing", "begin implementing",
	"need to implement", "proceed to implement", "proceed to edit",
	"will implement", "to implement the", "to implement task",
	"implementing the", "implementing task",
}

// promisesToAct reports whether a no-tool-call reply READS like the model announced a
// next action ("let me run X") rather than delivering a final answer — including a
// reply that contains a FENCED CODE BLOCK, which on a doer run almost always means the
// model WROTE a command/snippet in prose but forgot to actually call the tool (seen
// live: dsv4 wrote ```bash … lokal mp deploy …``` and stopped). Used by the
// promised-but-didn't-act rail to nudge the model to emit the call before the run
// accepts the calm answered-stop.
// normalizeProseAnswer reduces a prose reply to a comparable form: lower-cased,
// whitespace collapsed to single spaces. Two nudged replies that differ only in
// casing/punctuation-whitespace are the SAME answer, and re-showing them is the
// duplicate-answer bug (ISSUE-026).
func normalizeProseAnswer(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

func promisesToAct(content string) bool {
	if strings.Contains(content, "```") { // wrote a command/code block but never called a tool
		return true
	}
	s := strings.ToLower(content)
	for _, p := range promiseVerbs {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// failingOutput returns the combined output to compare for churn, or "" if the
// verify passed (progress).
func failingOutput(v VerifyResult) string {
	if v.Passed {
		return ""
	}
	return v.Stdout + "\n" + v.Stderr
}

// errEditRejected marks an edit the approve-each dial rejected (skipped).
var errEditRejected = errors.New("agent: edit rejected (approve-each)")

// errWriteClobber marks a write_file the clobber guard refused: it would shrink a
// substantial existing file whose current contents the model cannot account for —
// never read this run, or read so long ago (or before a compaction) that the dump is
// no longer in front of it. See clobberVerdict.
var errWriteClobber = errors.New("agent: write_file would clobber a file the model cannot currently see")

// editAnchorOf extracts the text an edit call targeted, for the pin window to
// centre on. search_replace carries it plainly; edit_file's SEARCH/REPLACE block
// carries it between the markers. write_file has no target region, so it yields
// nothing and the pin falls back to the head of the file.
func editAnchorOf(call tools.Call) string {
	if s := str(call.Args["old_string"]); s != "" {
		return s
	}
	d := str(call.Args["diff"])
	if d == "" {
		return ""
	}
	if i := strings.Index(d, "<<<<<<< SEARCH"); i >= 0 {
		d = d[i+len("<<<<<<< SEARCH"):]
	}
	if j := strings.Index(d, "======="); j >= 0 {
		d = d[:j]
	}
	return strings.TrimSpace(d)
}

// subsetTestWarning returns the observation for a model that ran a NARROWER test
// command than the verify command, got a pass, and is about to believe the task is
// finished. Empty when that is not what happened.
//
// Measured on kloo-bench C62: the verify command names two test files; the model
// ran ONE of them four times, saw exit 0 every time, never ran the other, never
// edited anything, and the run ended "answered" with the case red. Refusing tools
// cannot fix this — the model is not stuck exploring, it believes it is done. The
// only thing that helps is telling it, at the moment it happens, that the green it
// is looking at is not the green it is graded on.
func (l *Loop) subsetTestWarning(call tools.Call, res tools.Result, derr error) string {
	if !envOnDefault("KLOO_VERIFY_AUTHORITY") || derr != nil || res.ExitCode != 0 {
		return ""
	}
	if call.Name != tools.NameRunCommand || strings.TrimSpace(l.VerifyCmd) == "" {
		return ""
	}
	ran := pathTokens(str(call.Args["command"]))
	want := pathTokens(l.VerifyCmd)
	if len(ran) == 0 || len(want) == 0 {
		return ""
	}
	var missing []string
	for _, w := range want {
		found := false
		for _, r := range ran {
			if r == w {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, w)
		}
	}
	// Every file the gate covers was run: the pass is a real pass, say nothing.
	if len(missing) == 0 {
		return ""
	}
	// The command must at least overlap the gate, or this is an unrelated command.
	if len(missing) == len(want) {
		return ""
	}
	return "That command passed, but it is NOT the check this task is graded on. It left out: " +
		strings.Join(missing, ", ") + ". The full verification command is:\n  " + l.VerifyCmd +
		"\nRun that command, not a narrower one. The task is not complete until IT passes."
}

// pathTokens picks the file-like arguments out of a command line: tokens that are
// not flags and contain a dot, compared on the file name so a path relative to the
// gate's working directory still matches one relative to the workspace root.
func pathTokens(cmd string) []string {
	var out []string
	for _, tok := range strings.Fields(cmd) {
		tok = strings.Trim(tok, "\"'")
		if tok == "" || strings.HasPrefix(tok, "-") || !strings.Contains(tok, ".") {
			continue
		}
		// Config files are arguments to the runner, not part of the covered set.
		if strings.Contains(tok, "config") {
			continue
		}
		base := tok
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
		out = append(out, base)
	}
	return out
}

// shouldRollback decides whether a finished run's edits are discarded.
//
// kloo rolls back to its checkpoint on ANY non-success exit. Measured on
// kloo-bench C62, that is how kloo loses a case it has already solved: the verify
// command names two test files, one of which is a Playwright spec that cannot
// resolve node:os under vitest — unfixable, failing in BOTH arms. kloo made the
// correct fix to the other file (its own summary describes it accurately), verify
// stayed red because of the broken spec, the run ended "answered" rather than
// success, and the fix was ERASED. The independent gate then measured unfixed
// code and scored 1f. grok, which has no rollback, kept its edit and passed.
//
// A developer whose agent ran out of steps wants the diff, not an empty tree —
// discarding real work because a verify could not go green is the wrong default
// even away from this bench. So with KLOO_KEEP_WORK_ON_FAIL the rollback is
// narrowed to the outcomes where the tree itself is untrustworthy: an internal
// error, an interrupt, or a safety stop. A run that simply did not finish keeps
// what it wrote.
func (l *Loop) shouldRollback(reason Reason, last VerifyResult) bool {
	if reason == ReasonSuccess {
		return false
	}
	if !envOnDefault("KLOO_KEEP_WORK_ON_FAIL") {
		return true // stock behaviour: any non-success exit rolls back
	}
	switch reason {
	case ReasonError, ReasonInterrupted, ReasonSafetyStop:
		return true
	}
	// Keeping partial work is right; keeping a tree that no longer BUILDS is not.
	// Measured on kloo-bench A05: a duplicate-declaration edit left the file
	// untransformable and the gate collected zero tests, which is strictly worse
	// than the state the run started in. Hand back a tree that at least compiles.
	if buildBreakGuard() && !last.Passed {
		if broken, _ := buildBreak(failingOutput(last)); broken {
			return true
		}
	}
	return false
}

// buildBreakSignatures are the verify outputs that mean the code no longer
// COMPILES or COLLECTS, as opposed to tests that ran and failed. The distinction
// matters: a failing test is information, while a broken build is damage the agent
// itself just did, and it hides every other signal behind it.
var buildBreakSignatures = []string{
	"transform failed",
	"has already been declared",
	"syntaxerror",
	"parse error",
	"cannot find module",
	"failed to load",
	"unexpected token",
}

// buildBreak reports whether a verify output shows a broken build, and returns the
// offending lines to quote back at the model.
//
// Measured on kloo-bench A05: an edit introduced duplicate `restDay` / `isHoliday`
// declarations, vitest could no longer transform the file, and the gate collected
// ZERO tests. The model then read sixteen more times — six of them refused by the
// force-edit rail — and never repaired what it had broken.
func buildBreak(out string) (bool, string) {
	low := strings.ToLower(out)
	hit := false
	for _, sig := range buildBreakSignatures {
		if strings.Contains(low, sig) {
			hit = true
			break
		}
	}
	if !hit {
		return false, ""
	}
	var keep []string
	for _, line := range strings.Split(out, "\n") {
		ll := strings.ToLower(line)
		for _, sig := range buildBreakSignatures {
			if strings.Contains(ll, sig) {
				keep = append(keep, strings.TrimSpace(line))
				break
			}
		}
		if len(keep) >= 6 {
			break
		}
	}
	return true, strings.Join(keep, "\n")
}

// buildBreakGuard reports whether kloo treats a broken build as urgent
// (KLOO_BUILD_BREAK_GUARD=1): it demands an immediate repair edit, and it refuses
// to leave the tree unbuildable at the end of a failed run.
func buildBreakGuard() bool { return envOnDefault("KLOO_BUILD_BREAK_GUARD") }

// failingTestSource returns the content of the test files the verify command
// names, for a one-time injection at the start of a run (KLOO_SHOW_FAILING_TEST).
//
// The brief names the failing test file but never shows it, so the model has to
// infer the required behaviour from the source it is trying to fix — which is
// circular when the bug IS the behaviour. Measured on kloo-bench C17: kloo failed
// 3 of 4 runs with ZERO edits, searching 17-30 times without ever writing a line,
// and the real fix is a subtle VAT accounting rule (exempt-discount handling,
// tax-corroboration) that cannot be derived from the broken code. The test states
// the rule outright.
//
// This is the plan's §5.4 lead "feed the failing test's content", which was never
// tested. It is NOT the same as the step-0 verify experiment (net -2), which fed
// the test's OUTPUT rather than its SOURCE.
func (l *Loop) failingTestSource() string {
	if !envOnAgent("KLOO_SHOW_FAILING_TEST") || strings.TrimSpace(l.VerifyCmd) == "" || l.Root == "" {
		return ""
	}
	ws, err := tools.NewWorkspace(l.Root)
	if err != nil {
		return ""
	}
	var b strings.Builder
	shown := 0
	for _, tok := range strings.Fields(l.VerifyCmd) {
		tok = strings.Trim(tok, "\"'")
		if tok == "" || strings.HasPrefix(tok, "-") || !strings.Contains(tok, ".") ||
			strings.Contains(tok, "config") || !looksLikeTestFile(tok) {
			continue
		}
		src, rerr := tools.ReadFile(ws, tok)
		if rerr != nil || strings.TrimSpace(src) == "" {
			continue
		}
		if n := strings.Count(src, "\n"); n > showTestMaxLines {
			lines := strings.Split(src, "\n")[:showTestMaxLines]
			src = strings.Join(lines, "\n") + fmt.Sprintf("\n… (%d more lines — read_file this path for the rest)", n-showTestMaxLines)
		}
		fmt.Fprintf(&b, "\n--- %s ---\n%s\n", tok, src)
		if shown++; shown >= 2 {
			break
		}
	}
	if shown == 0 {
		return ""
	}
	return "This is the test your work is graded against. It states the behaviour required; " +
		"the source you are fixing does not. Do NOT edit it — make the code satisfy it.\n" + b.String()
}

// showTestMaxLines bounds the injected test so a large suite cannot swallow the
// window; the model can read_file the rest.
const showTestMaxLines = 400

// verifyTestImports lists the source files the verify command's test files import.
//
// Measured on kloo-bench A33: kloo edited `thirteenth-month.ts` four times, twice
// identically, and churned out with one assertion red. grok passed by changing
// THREE files — the computation, the repository query, and the resolver that
// passes the group id. kloo never edited a resolver in any run. Telling it what
// the failing test actually pulls in is the difference between "edit something"
// and "edit the right thing".
func (l *Loop) verifyTestImports() []string {
	// Its OWN flag, not KLOO_VERIFY_AUTHORITY's. Measured: it helped A16 on one rep
	// of two and did nothing for A33, the case it was designed from. That is not a
	// result, and folding an unproven change into a proven flag would make both
	// unmeasurable later.
	if !envOnAgent("KLOO_SAME_FAILURE_REDIRECT") || strings.TrimSpace(l.VerifyCmd) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, tok := range strings.Fields(l.VerifyCmd) {
		tok = strings.Trim(tok, "\"'")
		if tok == "" || strings.HasPrefix(tok, "-") || !strings.Contains(tok, ".") ||
			strings.Contains(tok, "config") {
			continue
		}
		for _, f := range l.importsOf(tok) {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
		if len(out) >= 10 {
			break
		}
	}
	return out
}

// importsOf returns the workspace files a test file imports, so a refused edit can
// point at the code instead of just saying no. Best-effort: anything it cannot
// resolve to a real file is dropped rather than guessed at.
func (l *Loop) importsOf(rel string) []string {
	if rel == "" || l.Root == "" {
		return nil
	}
	ws, err := tools.NewWorkspace(l.Root)
	if err != nil {
		return nil
	}
	src, err := tools.ReadFile(ws, rel)
	if err != nil {
		return nil
	}
	dir := path.Dir(rel)
	seen := map[string]bool{}
	var out []string
	for _, m := range importPattern.FindAllStringSubmatch(src, -1) {
		spec := m[1]
		if spec == "" || !strings.HasPrefix(spec, ".") {
			continue // a package, not a file in this repo
		}
		base := path.Clean(path.Join(dir, spec))
		for _, ext := range []string{"", ".ts", ".tsx", ".js", ".mjs", "/index.ts", "/index.js"} {
			cand := base + ext
			if seen[cand] {
				break
			}
			if _, rerr := tools.ReadFile(ws, cand); rerr == nil {
				seen[cand] = true
				out = append(out, cand)
				break
			}
		}
		if len(out) >= 8 {
			break
		}
	}
	return out
}

// importPattern matches `from '…'` and `require('…')` specifiers.
var importPattern = regexp.MustCompile(`(?:from|require\()\s*['"]([^'"]+)['"]`)

// failingAssertions pulls the names of the tests that are still failing out of a
// verify output, for the edit corrective to aim the model at.
//
// Measured on kloo-bench A33: kloo made ONE edit, then read sixteen more times
// against a rail that refused every one of them, and stopped with a single
// assertion still red. grok passed the same case with a THREE-file change. The
// rail was pushing as hard as it could; what it never did was say WHAT was still
// broken. "Make your best edit to the file you believe is wrong" is no help to a
// model that does not know which file that is.
func failingAssertions(out string) []string {
	var names []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		l := strings.TrimSpace(stripANSI(line))
		// vitest marks failures with × / ✕ / "FAIL"; take the test name that follows.
		var name string
		switch {
		case strings.HasPrefix(l, "×"), strings.HasPrefix(l, "✕"):
			name = strings.TrimSpace(strings.TrimLeft(l, "×✕ "))
		case strings.HasPrefix(l, "FAIL"):
			name = strings.TrimSpace(strings.TrimPrefix(l, "FAIL"))
		default:
			continue
		}
		// The path STAYS. It used to be stripped when the first token looked like a
		// file ("drop a leading file path"), which turned vitest's
		// "× src/login/login.page.spec.ts > builds the google auth url" into
		// "> builds the google auth url" — a failure named with the one piece of
		// information that would let the model (and kloo's own scope check) see WHERE
		// it lives deleted. It is also the identity the baseline compares on, so a
		// stripped path makes two failures in different files look like one.
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if names = append(names, name); len(names) >= 4 {
			break
		}
	}
	return names
}

// stripANSI removes the colour escapes vitest writes, so assertion names match.
func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			for i < len(s) && s[i] != 'm' {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// maxEmptyTurnRecoveries bounds how many exhausted-retry empty completions a run
// will absorb before the error becomes fatal. Small: a genuinely broken model
// must still stop, and each recovery costs one round-trip.
const maxEmptyTurnRecoveries = 3

// maxMalformedRecoveries bounds how many corrective re-prompts a turn spends on a
// model that keeps emitting an unparseable tool call. It deliberately equals
// maxEmptyTurnRecoveries: a model fumbling the syntax is at least trying to act,
// and it used to get ONE attempt where a model returning nothing got three.
const maxMalformedRecoveries = maxEmptyTurnRecoveries

// emptyTurnRecovery reports whether an exhausted empty completion is recoverable
// (KLOO_EMPTY_TURN_RECOVERY=1) rather than fatal.
func emptyTurnRecovery() bool { return envOnDefault("KLOO_EMPTY_TURN_RECOVERY") }

// lengthRecovery reports whether a length stop with no usable content is
// RECOVERED (drop the failed reply, compact, retry once) instead of ending the
// run. ON by default, matching Pi: KLOO_LENGTH_RECOVERY=0 restores the old
// fatal path.
func lengthRecovery() bool { return envOnDefault("KLOO_LENGTH_RECOVERY") }

// lengthRecoveryCorrective is the one-shot nudge after a recoverable length stop.
// The failed assistant reply has been dropped and the context compacted, so the
// model sees the task plus this instruction — it must continue from where it was
// and emit a tool call rather than re-thinking the whole problem from scratch.
func lengthRecoveryCorrective() llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: "Your previous reply was cut off at the output limit before it produced any usable content. " +
		"Continue from where you were and emit your next tool call now. Do not restart the task from the beginning."}
}

// noOpSigBan reports whether an edit signature proven to be a no-op is REFUSED on
// every later attempt (KLOO_NOOP_SIG_BAN=1). The constraining twin of
// KLOO_NOOP_EDIT_REFUSE, which only tells the model the edit did nothing and
// leaves it free to send the identical call again — which it does.
func noOpSigBan() bool { return envOnAgent("KLOO_NOOP_SIG_BAN") }

// errNoOpSigBanned marks a re-issued edit already proven to change nothing.
var errNoOpSigBanned = errors.New("agent: edit already proven to be a no-op")

// churnEscalate reports whether a repeated-edit churn escalates (closing the
// repeated file and continuing) instead of halting the run (KLOO_CHURN_ESCALATE=1).
func churnEscalate() bool { return envOnAgent("KLOO_CHURN_ESCALATE") }

// errChurnBannedPath marks an edit aimed at a file a churn escalation has closed.
var errChurnBannedPath = errors.New("agent: file closed by churn escalation")

// churnEditTarget pulls the path out of a repeated edit signature, whose first
// line is "edit_file <path>" / "write_file <path>" (see editSignature). Returns ""
// when the artifact is not an edit signature, which leaves the halt in place.
func churnEditTarget(artifact string) string {
	line := artifact
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	f := strings.Fields(line)
	if len(f) != 2 {
		return ""
	}
	if f[0] != string(tools.NameEditFile) && f[0] != string(tools.NameWriteFile) {
		return ""
	}
	return f[1]
}

// churnEscalationCorrective is what the model is told when a repeated-edit churn
// closes a file instead of ending the run. It names what is closed and what has
// already been changed, because the failure this exists for is a model that has
// edited two of the three files a task needs and cannot see which one is missing.
// churnRescueCorrective is what the model is told when a churn stop is converted
// into another turn (Loop.Watched). It has to do more than "try again": the run
// reached here because repetition did not work, so it names the repetition, rules it
// out, and asks for a different move — the same shape as the measured escalation
// corrective, generalised to the other churn kinds.
func churnRescueCorrective(kind ChurnKind, artifact string, edited map[string]bool) llm.Message {
	var b strings.Builder
	switch kind {
	case ChurnRepeatedEdit:
		b.WriteString("You have now made the same edit more than once and the result has not changed. ")
		b.WriteString("Do NOT repeat it. ")
	case ChurnRepeatedFailure:
		b.WriteString("The same failure has come back unchanged more than once, so the last few changes are not addressing it. ")
	case ChurnRepeatedCall:
		b.WriteString("You have now made the SAME tool call over and over with the same result. ")
		b.WriteString("Repeating it again cannot help — the next call must be a different one. ")
	case ChurnEditFailed:
		b.WriteString("Your edits are not applying. The SEARCH block has to match the file BYTE FOR BYTE, ")
		b.WriteString("including indentation: read the file again and copy the exact lines you intend to replace, ")
		b.WriteString("or call write_file with the file's full new contents instead. ")
	default:
		b.WriteString("This run has stopped making progress: the last few turns produced no change in the result. ")
	}
	if a := strings.TrimSpace(firstLine(artifact)); a != "" {
		b.WriteString("What keeps repeating: ")
		b.WriteString(a)
		b.WriteString("\n\n")
	}
	if len(edited) > 0 {
		paths := make([]string, 0, len(edited))
		for p := range edited {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		b.WriteString("Files you have changed this run: ")
		b.WriteString(strings.Join(paths, ", "))
		b.WriteString("\n\n")
	}
	b.WriteString("Change your approach THIS TURN. Either read the failing output again and edit a file ")
	b.WriteString("you have NOT touched yet, or run a command that tells you something new about why it fails. ")
	b.WriteString("If you have genuinely run out of ways to make progress, call finish and say what is blocking you ")
	b.WriteString("— an honest account of the obstacle is more useful than another identical attempt.")
	return llm.Message{Role: llm.RoleUser, Content: b.String()}
}

func churnEscalationCorrective(target string, edited map[string]bool) llm.Message {
	var b strings.Builder
	b.WriteString("STOP editing ")
	b.WriteString(target)
	b.WriteString(". You have now made the same edit to it repeatedly and the verification is still failing, ")
	b.WriteString("so that file is CLOSED for the rest of this run — further edits to it will be refused.\n\n")
	if len(edited) > 0 {
		others := make([]string, 0, len(edited))
		for p := range edited {
			if p != target {
				others = append(others, p)
			}
		}
		if len(others) > 0 {
			sort.Strings(others)
			b.WriteString("Files you have already changed this run: ")
			b.WriteString(strings.Join(others, ", "))
			b.WriteString("\n\n")
		}
	}
	b.WriteString("The change that is still missing is in a file you have NOT edited yet. Re-read the failing ")
	b.WriteString("assertion, find the code path it exercises that you have not touched, and edit THAT file.")
	return llm.Message{Role: llm.RoleUser, Content: b.String()}
}

// errProtectedPath marks an edit aimed at a file the verify command names.
var errProtectedPath = errors.New("agent: file is part of the verify command")

// protectedByVerify reports whether path is one of the files the verify command
// names. Gated on KLOO_PROTECT_VERIFY_PATHS so the released behaviour is unchanged
// until measured; a task that legitimately asks for a change to a file its own
// verify command names would otherwise be blocked.
func (l *Loop) protectedByVerify(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" || !envOnDefault("KLOO_PROTECT_VERIFY_PATHS") {
		return false
	}
	base := path
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	for _, tok := range strings.Fields(l.VerifyCmd) {
		tok = strings.Trim(tok, "\"'")
		if tok == "" || strings.HasPrefix(tok, "-") {
			continue
		}
		// Compare on the file name, because the verify command's paths are relative
		// to the gate's working directory and the edit's are relative to the
		// workspace root; on this bench those two differ by a leading component.
		tb := tok
		if i := strings.LastIndex(tb, "/"); i >= 0 {
			tb = tb[i+1:]
		}
		if tb == base && strings.Contains(tok, ".") && looksLikeTestFile(tok) {
			// ...but only if it is actually THERE. A file that does not exist cannot
			// be the specification this run is graded against — it is the deliverable.
			// Live failure: asked to create worker/tests/login-with-google.test.ts for
			// a resolver that had no test at all, kloo refused its own first write_file
			// because the verify command names the file the task exists to write.
			// A file THIS RUN created stays open for the rest of the run too, or the
			// first red test run leaves the fix in a file it may no longer touch.
			return l.pathExists(path) && !l.createdPaths[strings.TrimSpace(path)]
		}
	}
	return false
}

// runPaths is the union of the paths this run edited and the files it created,
// sorted and de-duplicated. It is the scope of a rollback: everything outside it
// belongs to somebody else and must survive a failed run untouched.
func (l *Loop) runPaths(edited map[string]bool) []string {
	set := map[string]bool{}
	for p := range edited {
		if p = strings.TrimSpace(p); p != "" {
			set[p] = true
		}
	}
	for p := range l.createdPaths {
		if p = strings.TrimSpace(p); p != "" {
			set[p] = true
		}
	}
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// noteCreated records that this run brought path into existence.
func (l *Loop) noteCreated(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	if l.createdPaths == nil {
		l.createdPaths = map[string]bool{}
	}
	l.createdPaths[path] = true
}

// pathExists reports whether an edit target is already on disk, resolved the same
// way the edit tools resolve it: relative to the run's workspace root.
func (l *Loop) pathExists(path string) bool {
	full := path
	if !filepath.IsAbs(full) {
		full = filepath.Join(l.Root, path)
	}
	_, err := os.Stat(full)
	return err == nil
}

// coversNewGround reports whether a read-only call targets something this run has
// not seen. The force-edit rail lets those through: refusing them would punish
// legitimate exploration, which is the failure mode that made kloo relax this rail
// in the first place.
func coversNewGround(call tools.Call, seen map[string]bool) bool {
	sig := exploreSignature(call)
	return sig != "" && !seen[sig]
}

// noOpFeedback reports whether an edit that changed nothing is surfaced to the
// model rather than silently counted (KLOO_NOOP_EDIT_FEEDBACK=1).
func noOpFeedback() bool { return envOnAgent("KLOO_NOOP_EDIT_FEEDBACK") }

// noOpRefuse reports whether a no-op edit is treated as a FAILED edit rather than
// a successful one (KLOO_NOOP_EDIT_REFUSE=1).
func noOpRefuse() bool { return envOnAgent("KLOO_NOOP_EDIT_REFUSE") }

// errNoOpEdit marks an edit refused for changing nothing.
var errNoOpEdit = errors.New("agent: edit would change nothing")

// looksLikeTestFile reports whether a path named by the verify command is a TEST,
// as opposed to a file the task is supposed to produce.
//
// The protection exists to stop an agent editing the spec it is graded against. It
// must NOT stop it writing a deliverable that the verify command happens to
// mention: a verify of `grep -qx right answer.txt` names answer.txt, which is
// exactly the file the task must create. Measured by kloo's own suite —
// TestHeadlessWiresMCPNonFatal and four others churned to a halt with every
// write_file refused, because the guard matched the goal file.
func looksLikeTestFile(path string) bool {
	p := strings.ToLower(path)
	for _, marker := range []string{
		".test.", ".spec.", "_test.go", "_test.py", "test_",
		"/tests/", "/test/", "/__tests__/", "/spec/",
	} {
		if strings.Contains(p, marker) {
			return true
		}
	}
	return strings.HasPrefix(p, "tests/") || strings.HasPrefix(p, "test/") || strings.HasPrefix(p, "spec/")
}

// errEditOnlyTurn marks a non-edit call the force-edit rail refused to dispatch.
var errEditOnlyTurn = errors.New("agent: tool withheld on a forced-edit turn")

// clobberMinBytes is the size at/above which an existing file is "substantial" enough
// to guard from a blind shrinking overwrite. Below it, a file is cheap to recreate and
// routinely (re)written, so guarding it would be noise; the real data-loss case in the
// wild was a ~2 KiB config replaced by a ~250-byte fabricated stub.
const clobberMinBytes = 512

// clobberStaleSteps is how long a read stays EVIDENCE that the model still knows a
// file's contents. Past it, the dump is far enough back in the conversation that a
// write composed "from memory" is a guess.
//
// Why the guard needs this at all, measured (qwen3.8-flash-next, effort medium): a run
// asked to ADD two public items to a 249-line Rust file read that file early, churned
// on malformed edit_file blocks, and at step 9 fell back to write_file with 107 lines.
// The guard did not fire — the original predicate was a run-lifetime boolean ("has this
// path EVER been read?"), and an early read satisfied it forever. kloo destroyed two
// working public functions, reported success, and ran on for two more steps. A read the
// model can no longer see is not knowledge of the file.
const clobberStaleSteps = 8

// A shrink is LARGE when the new content keeps less than clobberKeepNum/clobberKeepDen
// of the existing bytes. Two thirds is deliberately generous: trimming a few lines off
// a file is ordinary work, while the incident above kept 43% of the file and dropped
// its entire HTTP transport. Magnitude is what separates an edit from a demolition.
const (
	clobberKeepNum = 2
	clobberKeepDen = 3
)

// fileSeen records WHEN the model last saw a path's contents — the step of the
// read/edit/write, and the compaction count at that moment. Both halves matter: steps
// measure how far back in the conversation the dump is, and the compaction counter is
// the only hard signal that it has been SHED from the assembled prompt entirely
// (memory.go summarizeCold replaces every file dump with a one-line placeholder).
type fileSeen struct {
	step        int
	compactions int
}

// clobberReason is why the guard refused a write_file, or clobberOK for "allowed".
type clobberReason int

const (
	clobberOK clobberReason = iota
	// clobberUnread: the model has never seen this file this run. ANY shrink is
	// refused — it cannot know what it is deleting.
	clobberUnread
	// clobberStale: the model saw the file, but too long ago or on the far side of a
	// compaction, AND the write would cut away most of it.
	clobberStale
)

// clobberCheck is one verdict, carrying everything the model-facing correction needs
// so it can name the file, the sizes, and WHEN the stale read happened.
type clobberCheck struct {
	why       clobberReason
	size      int64    // existing file, bytes
	newSize   int64    // proposed content, bytes
	seen      fileSeen // zero unless seenOK
	seenOK    bool
	compacted bool // the read is stale because a compaction intervened
	stepsAgo  int
}

// refused reports whether this verdict blocks the write.
func (v clobberCheck) refused() bool { return v.why != clobberOK }

// clobberVerdict decides whether a write_file to path would destroy content the model
// cannot currently see. The target must exist, be SUBSTANTIAL (>= clobberMinBytes), and
// the new content must be a net SHRINK — a missing/new file, a directory, an unresolved
// jail path, a small file or a same-or-larger rewrite is never guarded.
//
// Past that, the question is not "has this file ever been read?" but "does the model
// still KNOW it?":
//
//   - never seen            -> refuse any shrink (clobberUnread)
//   - seen recently         -> allow; rewriting a file you just read is legitimate work
//   - seen, but stale       -> refuse a LARGE shrink (clobberStale), allow a small one
//
// "Stale" is a compaction since the read, or more than clobberStaleSteps steps ago.
func (l *Loop) clobberVerdict(path, newContent string, seen map[string]fileSeen, step, compactions int) clobberCheck {
	v := clobberCheck{newSize: int64(len(newContent))}
	if path == "" {
		return v
	}
	ws, err := tools.NewWorkspace(l.Root)
	if err != nil {
		return v
	}
	abs, err := ws.Resolve(path)
	if err != nil {
		return v
	}
	fi, err := os.Stat(abs)
	if err != nil || fi.IsDir() {
		return v // missing/new file or a dir => nothing to destroy
	}
	v.size = fi.Size()
	if v.size < clobberMinBytes || v.newSize >= v.size {
		return v // cheap to recreate, or not a shrink at all
	}
	mark, ok := seen[path]
	if !ok {
		v.why = clobberUnread
		return v
	}
	v.seen, v.seenOK = mark, true
	v.stepsAgo = step - mark.step
	v.compacted = mark.compactions < compactions
	if !v.compacted && v.stepsAgo <= clobberStaleSteps {
		// A FRESH read. The dump is still a few turns back in the conversation, so the
		// model is rewriting a file it can actually see — legitimate work, allowed at any
		// magnitude. This is the case the guard must never break.
		return v
	}
	// STALE. The read is on the far side of a compaction, or far enough back that the
	// model is composing from memory. That is not evidence for a demolition, but it is
	// no reason to block ordinary work either, so only a LARGE shrink is refused.
	if v.newSize*clobberKeepDen < v.size*clobberKeepNum {
		v.why = clobberStale
	}
	return v
}

// buildClobberCorrection is the model-facing nudge when the clobber guard refuses a
// write_file. A rejection that only says no is how a run burns its budget re-sending
// the same call, so this names the file, the sizes, the size of the cut, WHY its
// knowledge is not good enough, and the three concrete calls to make instead —
// including the empty-SEARCH append form, because "add two items to this file" is the
// task that produced the incident and has nothing to SEARCH for (see edit/append.go).
func buildClobberCorrection(path string, v clobberCheck) llm.Message {
	var b strings.Builder
	cut := int64(0)
	if v.size > 0 {
		cut = 100 - v.newSize*100/v.size
	}
	fmt.Fprintf(&b, "write_file was REFUSED: it would REPLACE the existing file %s (%d bytes) with LESS content "+
		"(%d bytes — a %d%% cut).\n\n", path, v.size, v.newSize, cut)
	if v.why == clobberStale {
		if v.compacted {
			fmt.Fprintf(&b, "You read %s at step %d, but this conversation has been COMPACTED since then, so that "+
				"file dump is no longer in front of you.", path, v.seen.step)
		} else {
			fmt.Fprintf(&b, "You read %s at step %d — %d steps ago — and have been doing other things since, so its "+
				"contents are no longer in front of you.", path, v.seen.step, v.stepsAgo)
		}
		b.WriteString(" Writing a much smaller file from memory would DELETE code you can no longer see.\n\n")
	} else {
		fmt.Fprintf(&b, "You have NOT read %s this run, so this write would destroy content you never saw.\n\n", path)
	}
	b.WriteString("Do this instead:\n")
	fmt.Fprintf(&b, "1. Call read_file %s now, to get its CURRENT contents back in front of you.\n", path)
	b.WriteString("2. Then change it with edit_file:\n")
	b.WriteString("   - ADDING new code? One block with an EMPTY SEARCH section appends it at the end:\n")
	b.WriteString("     <<<<<<< SEARCH\n=======\n<the new code>\n>>>>>>> REPLACE\n")
	b.WriteString("   - CHANGING existing code? Use an anchored block whose SEARCH lines are copied BYTE-FOR-BYTE " +
		"from the file you just read.\n")
	fmt.Fprintf(&b, "3. Call write_file on %s again ONLY if, having just re-read it, you genuinely intend to replace "+
		"EVERY line of it.\n", path)
	b.WriteString("\nDo not apologize and do not stop — take step 1 now.")
	return llm.Message{Role: llm.RoleUser, Content: b.String()}
}

// ErrNoToolCall signals that the model replied in prose with no tool call (after the
// corrective re-prompt) — a conversational answer, not a failure. The loop turns it
// into a calm ReasonAnswered stop instead of ReasonError.
var ErrNoToolCall = errors.New("agent: model replied without a tool call (conversational)")

// ErrMalformedAfterRetry signals that the model emitted a tool call kloo could not
// PARSE, and kept doing so across the whole corrective budget. It is deliberately
// distinct from a transport/endpoint error: the host answered every time, so the
// run keeps its work and still earns a closing answer (ReasonMalformedToolCall).
var ErrMalformedAfterRetry = errors.New("agent: tool call format unreadable after corrective re-prompts")

// chatSentinel is the exact token the gate model emits for an actionable task, so
// the loop proceeds. Anything else is a conversational reply shown to the user.
const chatSentinel = "TASK"

// chatGate classifies the user's message with ONE no-tools model call. A real
// coding request returns ("", false) so Run proceeds into the agent loop; anything
// conversational returns (reply, true) — the model's natural reply, generated WITH
// the session context but WITHOUT any tools, so a weak model can't mistake the
// message for "redo the work". Cheap by design: system + prior-run recap + the
// message, NO repo map. It is NON-streaming on purpose — a "TASK" verdict must
// never flash on the user's screen; the conversational reply is surfaced by the
// caller (via OnDelta) only once classification is known. Any error fails OPEN
// (returns false) so a classifier hiccup never blocks real work.
func (l *Loop) chatGate(ctx context.Context, task string) (reply string, conversational bool, action bool, usage llm.Usage, gateErr error) {
	msgs := []llm.Message{{Role: llm.RoleSystem, Content: l.ChatSystem}}
	msgs = append(msgs, l.SessionHistory...)
	// The gate sees the attachments too. It is a MODEL CALL that answers the user
	// directly whenever it decides the message is conversational, so without them it
	// answers "do you see this image?" from the text alone — and says no, truthfully,
	// because nothing was sent. The run then ends at step 0 having never reached the
	// loop, which is where images were wired. Measured live: an attached screenshot,
	// a confident "I can't see images in this session", and no way to tell from the
	// transcript that the attachment was fine and the gate was the gap.
	//
	// Giving the gate the image also makes its CLASSIFICATION honest: "fix this" next
	// to a screenshot of a stack trace is a task, and it cannot tell that blind.
	msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: task, Images: l.TaskImages})

	resp, err := l.Client.Complete(ctx, l.withThinkingControl(llm.ChatRequest{Model: l.Model, Messages: msgs, Temperature: l.Temperature}))
	if err != nil {
		return "", false, false, llm.Usage{}, nil // fail open: run the loop normally
	}
	msg := assistantMessage(resp)
	usage = estimateUsage(resp.Usage, msgs, msg)
	if err := runawayThinkingError(msg); err != nil {
		return "", false, false, usage, err
	}
	// An action is not a conversation. The gate has no tools, but a model told
	// "answer, or reply TASK" routinely answers by WRITING THE CALL anyway — e.g.
	//
	//	<tool_call><function=shell><parameter=command>cat > reply.md << 'EOF' …
	//
	// That text is not the TASK sentinel, so it was printed to the user as the final
	// answer and the run stopped at step 0 as a calm `answered`: kloo stating the
	// work and never doing it. Measured in a live session (37 runs, 21 of them
	// `answered after 0 step(s)`, the visible "answer" being a heredoc body). The
	// model has already decided to act — send the turn into the loop, where the call
	// can actually be parsed and dispatched.
	if tools.LooksLikeToolCall(msg) {
		return "", false, true, usage, nil
	}
	text := strings.TrimSpace(msg.Content)
	if text == "" || isTaskVerdict(text) {
		return "", false, false, usage, nil
	}
	return text, true, false, usage, nil
}

// isTaskVerdict reports whether the gate reply is the TASK sentinel. Lenient: the
// first whitespace-separated token, stripped of surrounding punctuation and
// upper-cased, equals TASK — tolerating "TASK", "TASK.", "Task:".
func isTaskVerdict(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	first := strings.ToUpper(strings.Trim(fields[0], ".,!?:;\"'`()[]"))
	return first == chatSentinel
}

func (l *Loop) llmRetries() int {
	return l.LLMRetries
}

func (l *Loop) retryBaseDelay() time.Duration {
	if l.RetryBaseDelay > 0 {
		return l.RetryBaseDelay
	}
	return DefaultRetryBaseDelay
}

// complete runs one model call, streaming (forwarding deltas to OnDelta) when a
// delta hook is set, else non-streaming. A TRANSIENT failure (endpoint timeout,
// cold model load, 5xx, dropped connection) is retried up to llmRetries() times
// with exponential backoff, so one flaky call doesn't throw away a long run. It is
// NOT retried when: the parent ctx is done (interrupt / wall-clock budget), the
// error is deterministic (4xx, auth, parse), or a stream already emitted tokens —
// retrying then would duplicate the visible output.
func (l *Loop) complete(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	// Bound the attachments before anything else: every path into the model goes
	// through here, so this is the one place the request's image payload can be
	// capped once rather than at each of the assembly sites.
	req.Messages = windowImages(req.Messages)
	attempts := max(1, l.llmRetries()+1)
	var (
		resp   llm.ChatResponse
		err    error
		shrunk bool
	)
	start := time.Now()
	for attempt := 1; ; attempt++ {
		emitted := false
		if l.OnDelta == nil {
			resp, err = l.Client.Complete(ctx, req)
		} else {
			resp, err = l.Client.Stream(ctx, req, func(d llm.Delta) error {
				// Only forward CONTENT deltas. Reasoning deltas must never reach
				// OnDelta: a thinking model that streams its chain of thought and
				// then returns the same text as the final message would show the
				// user the identical reply twice (the streamed pass plus the
				// post-turn flush).
				if d.Content == "" {
					return nil
				}
				emitted = true
				l.OnDelta(d.Content)
				return nil
			})
		}
		// A context overflow is not a transient — retrying the SAME prompt cannot
		// help, and the server says so. But it hands us the real limit, so shrink to
		// it and rebuild rather than ending the run. Only once per call: if the
		// shrunk prompt still overflows, something else is wrong.
		if lim := contextOverflowLimit(err); lim != 0 && !shrunk && l.ctxShrinks < maxContextShrinks {
			shrunk = true
			l.ctxShrinks++
			before := l.ContextTokens
			// The shrink must STRICTLY REDUCE. Setting the window to the server's
			// stated limit looks right and can be a no-op: --ctx was already 131072
			// and the request still totalled 132449, because the prompt budget is not
			// the whole request — tool schemas and the completion reserve sit on top.
			// The window then never changed, the step was rebuilt, it overflowed
			// again, and because the rebuild refunds the step it never ran out of
			// budget: 1536 identical retries in one run, at zero backoff, hammering
			// the endpoint. A recovery that does not converge is worse than the
			// failure it replaces.
			next := before * 4 / 5 // always at least a 20% cut
			if lim > 0 && lim < next {
				next = lim
			}
			l.ContextTokens = next
			// Floor it. A server that keeps rejecting is a different problem, and a
			// window driven toward zero would turn one bad response into an unusable
			// agent rather than a clear failure.
			if min := 8000; l.ContextTokens < min {
				l.ContextTokens = min
			}
			if l.OnRetry != nil {
				l.OnRetry(attempt, attempts-1, fmt.Errorf(
					"prompt exceeded the server's context limit; shrinking %d -> %d and rebuilding",
					before, l.ContextTokens), 0)
			}
			return resp, errContextShrunk
		}
		// SILENT CONTEXT OVERFLOW (MiMo-style): the endpoint accepts the request
		// and reports finish_reason=length with ZERO output because the prompt
		// filled the window — no server-reported overflow error, so the branch
		// above never fires. Pi's isContextOverflow Case 3 treats exactly this
		// shape as an overflow: length stop, nothing generated, prompt usage at
		// or near the window. Shrink and rebuild via the same errContextShrunk
		// path (and the same once-per-call + bounded-per-run limits) instead of
		// handing a zero-output turn to runawayThinkingError.
		if err == nil && !shrunk && lengthRecovery() && l.ctxShrinks < maxContextShrinks &&
			silentContextOverflow(resp, l.ContextTokens) {
			shrunk = true
			l.ctxShrinks++
			before := l.ContextTokens
			next := before * 4 / 5
			if min := 8000; next < min {
				next = min
			}
			l.ContextTokens = next
			if l.OnRetry != nil {
				l.OnRetry(attempt, attempts-1, fmt.Errorf(
					"length stop with zero output at a full window (silent overflow); shrinking %d -> %d and rebuilding",
					before, l.ContextTokens), 0)
			}
			return resp, errContextShrunk
		}
		// A cold start earns more attempts than the normal budget, bounded by wall
		// time — but only if retrying is enabled at all (LLMRetries 0 still means
		// "never retry").
		coldStart := attempts > 1 && isColdStart(err) && time.Since(start) < l.coldStartPatience()
		exhausted := attempt >= attempts && !coldStart
		if err == nil || ctx.Err() != nil || exhausted || !l.isRetryableLLMError(err) {
			return resp, l.modelCallError(err)
		}
		// A stream that already emitted tokens is NOT retried (it would duplicate
		// the visible output), but the failure is still worth reporting as a
		// retry-shaped event: --events consumers otherwise see a silent failure.
		// The notice carries the same attempt/max/err shape; no wait follows.
		if emitted {
			if l.OnRetry != nil {
				l.OnRetry(attempt, attempts-1, err, 0)
			}
			return resp, l.modelCallError(err)
		}
		// Cap the shift: extended cold-start retries would otherwise overflow the
		// doubling (2s << 30 is not a wait, it is a bug).
		wait := l.retryBaseDelay() << min(attempt-1, 10) // 2s, 4s, …
		if l.RetryMaxDelay > 0 && wait > l.RetryMaxDelay {
			wait = l.RetryMaxDelay
		}
		if coldStart && wait > 30*time.Second {
			wait = 30 * time.Second
		}
		if l.OnRetry != nil {
			l.OnRetry(attempt, attempts-1, err, wait)
		}
		select {
		case <-ctx.Done():
			return resp, err
		case <-time.After(wait):
		}
	}
}

func (l *Loop) withThinkingControl(req llm.ChatRequest) llm.ChatRequest {
	// NoThink (launch --no-think / profile noThink) is the hard off switch; the
	// in-session /thinking level applies only when thinking is not disabled.
	if l.NoThink {
		req.ReasoningEffort = "none"
	} else if l.ReasoningEffort != "" {
		req.ReasoningEffort = l.ReasoningEffort
	}
	return req
}

func (l *Loop) modelCallError(err error) error {
	if err == nil {
		return nil
	}
	parts := []string{"agent: model call failed"}
	if strings.TrimSpace(l.Endpoint) != "" {
		parts = append(parts, "endpoint="+l.Endpoint)
	}
	if strings.TrimSpace(l.Model) != "" {
		parts = append(parts, "model="+l.Model)
	}
	return fmt.Errorf("%s: %w", strings.Join(parts, " "), err)
}

// isRetryableLLMError reports whether a failed model call is a TRANSIENT endpoint
// hiccup worth retrying — versus a deterministic error (4xx auth/bad-request,
// parse) that a retry would only repeat. The parent-ctx guard lives in the caller,
// so a context.DeadlineExceeded reaching here is the request's OWN timeout (slow
// prefill / cold load), which is retryable.
func isRetryableLLMError(err error) bool {
	return retryableLLMError(err, nil)
}

func (l *Loop) isRetryableLLMError(err error) bool {
	return retryableLLMError(err, l.RetryableStatusCodes)
}

// contextOverflowLimit reads the TRUE per-request limit out of a 400 that says the
// prompt is too long, e.g.
//
//	this request needs ~132449 tokens, above the glimmer-tp2-179 per-request limit
//	of 131072. Retrying will not help; shorten the prompt or lower max_tokens.
//
// The server tells us the number AND that retrying is pointless, and kloo ignored
// both and ended the run. Measured on kloo-bench at ctx 131072: two cases died
// this way. Returns 0 when the error is not a context overflow.
func contextOverflowLimit(err error) int {
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		return 0
	}
	low := strings.ToLower(apiErr.Body)
	// An overflow says BOTH what is too big and that it is too big. Requiring a
	// size word alone would swallow ordinary 400s (a bad tool schema, a malformed
	// message) and shrink the window for a fault shrinking cannot fix.
	sized := strings.Contains(low, "token") || strings.Contains(low, "context") ||
		strings.Contains(low, "prompt")
	over := strings.Contains(low, "above") || strings.Contains(low, "exceed") ||
		strings.Contains(low, "too long") || strings.Contains(low, "too large") ||
		strings.Contains(low, "maximum context")
	if !sized || !over {
		return 0
	}
	// Prefer an explicitly stated limit ("limit of N", "maximum ... N").
	for _, re := range overflowLimitPatterns {
		if m := re.FindStringSubmatch(low); len(m) > 1 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				return n
			}
		}
	}
	return -1 // an overflow whose limit we could not read: shrink by a fraction
}

var overflowLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`limit of (\d+)`),
	regexp.MustCompile(`maximum context length is (\d+)`),
	regexp.MustCompile(`maximum of (\d+) tokens`),
}

// isColdStart reports whether an error is the endpoint explicitly saying it is
// starting up and the request should be resubmitted. Deliberately narrow: only
// these explicit signals earn the longer patience.
func isColdStart(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	for _, s := range []string{"powering on", "scheduler_busy"} {
		if strings.Contains(low, s) {
			return true
		}
	}
	return false
}

func (l *Loop) coldStartPatience() time.Duration {
	if l.ColdStartPatience > 0 {
		return l.ColdStartPatience
	}
	return DefaultColdStartPatience
}

func retryableLLMError(err error, retryCodes []int) bool {
	if err == nil {
		return false
	}
	// The classic local-endpoint hiccups: no token in time (cold load / slow
	// prefill) and a stream that ended before [DONE] (dropped connection).
	if errors.Is(err, llm.ErrStreamIdle) || errors.Is(err, llm.ErrStreamIncomplete) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// An empty turn is a hiccup, not a config fault — retry it. If the model does
	// it every time the retries exhaust and the message still names the remedy.
	if errors.Is(err, ErrNoUsableContent) {
		return true
	}
	// Transport-level i/o timeouts.
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return true
	}
	// Connection reset/refused/EOF mid-flight — a server that's restarting or a
	// llama-swap mid model-swap. (no-such-host is a config error, NOT matched.)
	low := strings.ToLower(err.Error())
	// "worker <failed|timed out> while generating the completion": the serving
	// worker died or stalled mid-request. The gateway uses more than one verb for
	// the same fault — the first fix matched only "failed", and a rerun then died
	// on "worker timed out while generating the completion" with no retry at all —
	// so the match is on the shared suffix. Measured on kloo-bench, this ended runs outright (A04 at step 8,
	// before any edit). Only retried when no tokens were emitted — the complete()
	// loop already refuses to retry after output, so a partial answer is never
	// duplicated.
	for _, s := range []string{"connection reset", "connection refused", "unexpected eof", "broken pipe", "while generating the completion"} {
		if strings.Contains(low, s) {
			return true
		}
	}
	// HTTP/2 stream faults. The REQUEST already succeeded — status 200 — and the
	// stream then died mid-transfer, so there is no APIError to match on and none
	// of the substrings above appear. Measured on kloo-bench at 131072: two of
	// kloo's eight losses to grok were
	//   "llm: read stream: stream error: stream ID 11; INTERNAL_ERROR; received from peer"
	// with no retry attempted. That is ~10% of the bench thrown away on a fault
	// the very next request would have survived.
	//
	// Only the SERVER-SIDE codes are retried. PROTOCOL_ERROR and FRAME_SIZE_ERROR
	// indicate a malformed request and would repeat identically, so they are not
	// matched — retrying a request the peer considers invalid is a loop, not a
	// recovery.
	for _, s := range []string{"internal_error", "refused_stream", "enhance_your_calm", "goaway"} {
		if strings.Contains(low, s) {
			return true
		}
	}
	// Upstream 5xx / 429 / 408 are server-side transient; other 4xx are not.
	var apiErr *llm.APIError
	if errors.As(err, &apiErr) {
		if retryCodes == nil {
			retryCodes = []int{408, 429, 500, 502, 503, 504}
		}
		for _, code := range retryCodes {
			if apiErr.StatusCode == code {
				return true
			}
		}
		return false
	}
	return false
}

func assistantMessage(resp llm.ChatResponse) llm.Message {
	if len(resp.Choices) == 0 {
		return llm.Message{Role: llm.RoleAssistant}
	}
	msg := resp.Choices[0].Message
	if msg.FinishReason == "" {
		msg.FinishReason = resp.Choices[0].FinishReason
	}
	return msg
}

const runawayReasoningChars = 2000

// ErrNoUsableContent is a turn that produced no tool call, no content and no
// reasoning worth keeping. It is a MODEL HICCUP, not a configuration fault: the
// same request usually succeeds on the next attempt. Measured on kloo-bench at
// ctx 131072, one of kloo's eight losses to grok was a single such turn ending
// the whole run ("0 reasoning chars but no usable content", finish_reason=length).
var ErrNoUsableContent = errors.New("model produced no usable content")

// silentContextOverflow reports whether a response is the MiMo-style silent
// context overflow: a length stop that produced ZERO output (no content, no
// reasoning, no tool calls) while the prompt usage filled the window. It is a
// context overflow with no server-reported error — Pi's isContextOverflow
// Case 3 — so the caller shrinks and rebuilds exactly like a 400 overflow.
//
// Deliberately conservative: a length stop with real reasoning or content is a
// thinking blowout (runawayThinkingError's case), and a length stop at a half-
// empty window is a model/output-cap problem, not an overflow.
func silentContextOverflow(resp llm.ChatResponse, window int) bool {
	if window <= 0 || len(resp.Choices) == 0 {
		return false
	}
	msg := assistantMessage(resp)
	if msg.FinishReason != "length" {
		return false
	}
	if len(msg.ToolCalls) > 0 {
		return false
	}
	if strings.TrimSpace(msg.RawContent) != "" || strings.TrimSpace(msg.RawReasoningContent) != "" ||
		strings.TrimSpace(msg.Content) != "" || strings.TrimSpace(msg.ReasoningContent) != "" {
		return false
	}
	// Output must be (near) zero: a length stop that generated a real amount of
	// text is the output cap being hit, not an overflow.
	if resp.Usage.CompletionTokens > 8 {
		return false
	}
	// The prompt must have filled the window. Reported prompt usage is
	// authoritative when present; otherwise fall back to the completion+prompt
	// total the server reported. No usage at all ⇒ cannot classify.
	prompt := resp.Usage.PromptTokens
	if prompt == 0 {
		prompt = resp.Usage.TotalTokens
	}
	if prompt == 0 {
		return false
	}
	return prompt >= window*9/10
}

// errContextShrunk signals that the prompt overflowed the server's context limit
// and the window has been reduced to the limit the SERVER reported. The step must
// be rebuilt and retried under the new budget — the old request cannot succeed.
var errContextShrunk = errors.New("context window shrunk to the server's limit; rebuilding")

func runawayThinkingError(msg llm.Message) error {
	if len(msg.ToolCalls) > 0 {
		return nil
	}
	rawReasoning := msg.RawReasoningContent
	if rawReasoning == "" {
		rawReasoning = msg.ReasoningContent
	}
	rawContent := msg.RawContent
	if rawContent == "" && rawReasoning == "" {
		rawContent = msg.Content
	}
	if strings.TrimSpace(rawContent) != "" {
		return nil
	}
	reasoningChars := len([]rune(rawReasoning))
	if reasoningChars >= runawayReasoningChars || msg.FinishReason == "length" {
		return fmt.Errorf("%w (%d reasoning chars); kloo already retried with thinking disabled — raise the output budget or try a different model",
			ErrNoUsableContent, reasoningChars)
	}
	return nil
}

// addUsage accumulates a turn's usage into the run total. The cached-prompt
// count is normalised through CachedPromptTokens before summing, so a run that
// mixes provider shapes still totals correctly; it is carried in the DeepSeek-style
// hit field because the run total is a sum, not any one provider's response.
// estimate sizes a string in tokens using the run's calibrated estimator when
// there is one. Every budgeting path goes through here so the loop and the
// memory assembler never mix a calibrated count with an uncalibrated one.
func (l *Loop) estimate(s string) int {
	if l.Tokens != nil {
		return l.Tokens.Estimate(s)
	}
	return repomap.ApproxTokens(s)
}

// observeUsage records a turn's token usage: the cumulative budget counter plus
// the run's prompt-cache accounting, so the report can state what fraction of the
// re-sent prompt the provider served from cache. A provider that reports nothing
// leaves cachedPromptTokens at 0, which reads as "no discount observed" rather
// than as a proven miss.
func (l *Loop) observeUsage(u llm.Usage) {
	l.Budget.AddTokens(u.TotalTokens)
	l.promptTokens += u.PromptTokens
	l.cachedPromptTokens += u.CachedPromptTokens()
	// Ground truth for the estimator: this many characters cost exactly this many
	// tokens. Cleared either way, so one turn's chars can never be credited twice.
	if l.Tokens != nil {
		l.Tokens.Observe(l.lastPromptChars, u.PromptTokens)
	}
	l.lastPromptChars = 0
}

// gaugeRatio is the chars-per-token the gauge's numbers were produced at, and
// whether it was measured or assumed. `kloo tokens` already qualifies its estimate
// this way; a bare token count invites being read as ground truth, and the whole
// reason this gauge exists is that an unqualified number ("headroom: 104848") was
// believed.
func (l *Loop) gaugeRatio() (float64, bool) {
	if r := l.tokenRatio(); r > 0 {
		return r, true
	}
	return tokens.DefaultCharsPerToken, false
}

// tokenRatio is the run's measured chars-per-token, or 0 when nothing was
// measured (no calibrator, or an endpoint that reports no usage).
func (l *Loop) tokenRatio() float64 {
	if l.Tokens == nil || !l.Tokens.Calibrated() {
		return 0
	}
	return l.Tokens.Ratio()
}

// toolSchemaChars is the character cost of the tool definitions attached to a
// request. They are constant for a run, so the marshalled size is computed once.
func (l *Loop) toolSchemaChars(tls []llm.Tool) int {
	if len(tls) == 0 {
		return 0
	}
	if l.toolCharsCache > 0 {
		return l.toolCharsCache
	}
	b, err := json.Marshal(tls)
	if err != nil {
		return 0
	}
	l.toolCharsCache = len([]rune(string(b)))
	return l.toolCharsCache
}

// messageChars counts the characters kloo actually sent as the prompt.
func messageChars(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		n += tokens.CountChars(m.Content)
		for _, tc := range m.ToolCalls {
			n += tokens.CountChars(tc.Function.Name, tc.Function.Arguments)
		}
	}
	return n
}

func addUsage(a, b llm.Usage) llm.Usage {
	return llm.Usage{
		PromptTokens:          a.PromptTokens + b.PromptTokens,
		CompletionTokens:      a.CompletionTokens + b.CompletionTokens,
		TotalTokens:           a.TotalTokens + b.TotalTokens,
		PromptCacheHitTokens:  a.CachedPromptTokens() + b.CachedPromptTokens(),
		PromptCacheMissTokens: a.PromptCacheMissTokens + b.PromptCacheMissTokens,
	}
}

func orNoCall(err error) error {
	if err != nil {
		return err
	}
	return errors.New("no tool call in reply")
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
