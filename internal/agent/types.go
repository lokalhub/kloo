// Package agent is kloo's autonomous harness loop and its safety rails. The loop
// (loop.go) runs a deterministic act → apply → verify → decide state machine,
// one bounded tool call per turn, assembling per-step context from the repo map
// (internal/repomap) and stopping on a real success or a terminal signal.
//
// The rails that contain the small-model autonomy spiral are non-negotiable and
// each live in their own file: verify on REAL signals (verify.go), budgets
// (budget.go), churn detection (churn.go), and git checkpoint/rollback
// (checkpoint.go). Every termination produces a structured Report (report.go).
package agent

import (
	"context"
	"errors"
	"time"

	"github.com/lokalhub/kloo/internal/llm"
)

// State is a loop state. The machine cycles Act→Apply→Verify→Decide until Decide
// returns a terminal stop, reaching Stop.
type State int

const (
	StateAct State = iota
	StateApply
	StateVerify
	StateDecide
	StateStop
)

func (s State) String() string {
	switch s {
	case StateAct:
		return "act"
	case StateApply:
		return "apply"
	case StateVerify:
		return "verify"
	case StateDecide:
		return "decide"
	case StateStop:
		return "stop"
	default:
		return "unknown"
	}
}

// Reason is how a run ended (kebab-case, naming.md).
type Reason string

const (
	ReasonSuccess        Reason = "success"
	ReasonBudgetExceeded Reason = "budget-exceeded"
	ReasonChurn          Reason = "churn"
	ReasonError          Reason = "error"
	ReasonInterrupted    Reason = "interrupted"
	// ReasonAnswered: the model replied in prose with no tool call (a conversational
	// answer) rather than acting — a calm stop, not an error. The reply is already
	// shown; the loop just stops instead of churning/erroring on "no tool call".
	ReasonAnswered Reason = "answered"
	// ReasonUnverified: the model called finish but kloo had no verify command (none
	// passed via --verify and none auto-detected for the project), so the change
	// could not be proven. A calm terminal stop, honestly distinct from success —
	// nothing was checked. Pass --verify (or work in a recognised project) to gate
	// on a real command.
	ReasonUnverified Reason = "unverified"
	// ReasonSafetyStop: an A7 --stop-on hard-stop rule fired on a DETECTABLE unsafe
	// pattern (an off-scope edit, a read-only write, or repeated verifier failures),
	// terminating the run early. The specific rule + class is carried in
	// Report.Safety; the headless classifier maps it to a stable failure code.
	ReasonSafetyStop Reason = "safety-stop"

	// ReasonExploreStop is the exploration rail halting a run that kept reading
	// without covering new ground. It is deliberately NOT ReasonAnswered: a run a
	// rail stopped with no edits written is a failure, and reporting it as
	// "answered" made it indistinguishable from the model genuinely replying —
	// which hid the single largest failure mode on kloo-bench behind a
	// success-flavoured word.
	ReasonExploreStop Reason = "explore-stop"

	// ReasonMalformedToolCall is the model emitting a tool call kloo could not parse,
	// repeatedly, through the whole corrective budget. It is NOT ReasonError: the
	// endpoint is healthy — it answered every single time — so the tree is
	// trustworthy and the work is kept. Reporting it as an internal error rolled
	// back real edits and discarded a whole run for what is a FORMAT problem with
	// one model, which also sent the operator looking at kloo instead of at the
	// model's tool-call dialect.
	ReasonMalformedToolCall Reason = "malformed-tool-call"
)

// StopPolicy is the resolved A7 hard-stop configuration the loop enforces. It
// mirrors config.StopPolicy (kept separate so the agent package does not import
// config): every trigger is DETECTABLE, never a subjective heuristic.
type StopPolicy struct {
	OffScopeEdit   bool // stop on the first off-scope denial (incl. a scoped run_command rejection)
	ReadOnlyEdit   bool // stop on the first read-only write attempt
	RepeatedVerify int  // stop after this many repeated verifier failures (0 ⇒ off)
}

// Active reports whether any stop rule is configured.
func (s StopPolicy) Active() bool {
	return s.OffScopeEdit || s.ReadOnlyEdit || s.RepeatedVerify > 0
}

// ScopeDenial is the bounded detail of a model write the scope policy rejected this
// run — recorded on the Report so a non-stop run that ends calmly after a denial can
// still be classified off_scope_edit in KLOO_RESULT_JSON. It mirrors tools.ScopeError.
type ScopeDenial struct {
	Class   string // deny | outside_allow | read_only | run_command_disabled_for_scope
	Tool    string
	Path    string
	Rule    string
	Message string
}

// patchOnlyForbiddenClass is the stable failure_detail.class for a model-facing
// run_command rejected because patch-only mode (A4) is active (spec line 34).
const patchOnlyForbiddenClass = "patch_only_forbidden_tool"

// ToolReject is the bounded detail of a model tool call rejected by a run-mode
// restriction that is NOT a scope denial — currently the A4 patch-only run_command
// rejection. Recorded on the Report so a run ending calmly after such a rejection
// still classifies as tool_call_invalid / class patch_only_forbidden_tool in
// KLOO_RESULT_JSON. It mirrors ScopeDenial (which covers the scope path).
type ToolReject struct {
	Tool    string
	Class   string // e.g. patch_only_forbidden_tool
	Message string
}

// SafetyEvidence is the report detail for a ReasonSafetyStop (A7): which rule fired
// and its stable class, plus the tool/path/message when a scope denial triggered it.
type SafetyEvidence struct {
	Rule    string // off-scope-edit | read-only-edit | repeated-verify
	Class   string // scope class, or repeated_verify_failure
	Tool    string
	Path    string
	Message string
}

// BudgetKind names which budget tripped.
type BudgetKind string

const (
	BudgetSteps     BudgetKind = "steps"
	BudgetTokens    BudgetKind = "tokens"
	BudgetWallClock BudgetKind = "wall-clock"
	// BudgetMemory: the process crossed its resident-memory ceiling (memguard.go).
	// A budget rather than its own stop reason because it IS one — a ceiling on a
	// resource, checked at the step boundary — and because routing it here gives it
	// the report, the run JSON and the rollback path without inventing machinery.
	BudgetMemory BudgetKind = "memory"
)

// ChurnKind names which churn signal fired.
type ChurnKind string

const (
	ChurnRepeatedFailure ChurnKind = "repeated-failure"
	ChurnRepeatedEdit    ChurnKind = "repeated-edit"
	// ChurnRepeatedCall: the model fired the SAME tool call (name + args) many
	// times in a row with nothing changing — e.g. re-reading one empty file over
	// and over. The repeated-failure/edit rails only watch verify output and
	// edits, so a read-only repeat (read_file/list_dir) is invisible to them; this
	// rail covers that degenerate-repetition gap. See [[kloo-churn-flail-gap]].
	ChurnRepeatedCall ChurnKind = "repeated-call"
	// ChurnEditFailed: the model kept attempting edit_file edits that FAIL to apply
	// (malformed/no-match) without ever landing a valid one — the edit↔read flail.
	ChurnEditFailed ChurnKind = "edit-failed"
)

// Rail names the SOFT recovery rails — the ones that inject a corrective and let the
// run continue (as opposed to a terminal stop, which surfaces via Reason). They are
// otherwise invisible: the corrective is just another user-role turn in the transcript.
// Report.RailFires tallies them by these names so a run's self-corrections are
// observable — printed in the run summary and emitted in the headless JSON, which makes
// the behaviour assertable in a benchmark instead of eyeballing transcript wording.
type Rail string

const (
	// RailConfirmFinish: a run that EXECUTED real actions tried to stop with a bare
	// prose turn instead of calling finish (the premature `answered` stop on a
	// multi-step ops task). Nudged once to finish-or-continue. See loop.go.
	RailConfirmFinish Rail = "confirm-finish"
	// RailPromiseToAct: the model narrated a next action ("let me run X") or gave up
	// after a failing command, with no tool call. Nudged to actually emit the call.
	RailPromiseToAct Rail = "promise-to-act"
	// RailRepeatedCall: the model fired the same call repeatedly; nudged once before
	// the harder repeated-call churn stop would trip.
	RailRepeatedCall Rail = "repeated-call"
	// RailExplore: the model kept reading/exploring without acting; nudged to act-or-ask.
	RailExplore Rail = "explore"
	// RailExploreTokens: the read-only span crossed its TOKEN ceiling. Distinct from
	// RailExplore so a sweep can tell "spent too much" from "read too many times" —
	// at a large window those are nowhere near each other.
	RailExploreTokens Rail = "explore-tokens"
	// RailExploreSaturated: recent reads stopped covering new ground, so the model
	// has the context it is going to get. Fires once as a nudge, then as a stop.
	RailExploreSaturated Rail = "explore-saturated"
	// RailChurnEscalate: a repeated-edit churn CLOSED the repeated file and let the
	// run continue instead of halting (KLOO_CHURN_ESCALATE). Recorded because
	// without it there is no way to tell an escalation that fired and did not help
	// from one that never fired at all — the first bench round of this feature was
	// unreadable for exactly that reason.
	RailChurnEscalate Rail = "churn-escalate"
	// RailVerifyOutOfScope: the verify is red, it was red before the run started,
	// and every file the failure implicates is one the edit scope forbids. kloo used
	// to order an edit here; the corrective now says so plainly and demands nothing.
	// Recorded so a run that was rescued this way is distinguishable from one where
	// the situation never arose — the previous behaviour spent whole step budgets, and
	// on the unscoped variant of the same task 1.55M tokens, in silence (baseline.go).
	RailVerifyOutOfScope Rail = "verify-out-of-scope"
	// RailChatGateAction: the conversational gate — which has no tools — answered
	// with a tool call instead of the TASK sentinel, so the turn was routed into the
	// agent loop. Recorded because the alternative readings are indistinguishable
	// otherwise: a gate that classified correctly, a gate that said TASK, and a gate
	// that tried to act all end in the same loop. The live defect this fixes (a
	// swallowed call printed to the user as the answer, run stopped at step 0) was
	// invisible for exactly that reason.
	RailChatGateAction Rail = "chat-gate-action"
	// RailFinishClaimUnsupported: the finish summary asserted a concrete action —
	// a file created, a command run — that this run's tool output does not support,
	// so the finish was refused once with a corrective naming the gap. Recorded
	// because the failure it catches is silent by construction: the run ends
	// normally, the user is told the work was done, and nothing in the report
	// disagrees. See finishclaim.go for the live incident.
	RailFinishClaimUnsupported Rail = "finish-claim-unsupported"
	// RailNoEditFinish: the model called finish on a CHANGE task without having
	// changed a single file, so the finish was refused once. Recorded because the
	// failure is invisible by construction — a run that edits nothing and finishes
	// against an already-green verify is reported as SUCCESS. The live incident:
	// a task listing six visual defects ended after seven steps, three screenshots
	// looked at and zero edits, with a green tick. See finish_noedit.go.
	RailNoEditFinish Rail = "no-edit-finish"
	// RailFailedLastAction: the run was about to be reported a SUCCESS while its most
	// recent tool call had errored, so it was challenged once. Recorded because the
	// failure is silent by construction — a green verify can be green for reasons
	// unrelated to the call that failed. The live incident: 150 lines of stylesheet
	// written, the edit adding the matching markup failed, and the run reported
	// success with the page byte-for-byte unchanged.
	RailFailedLastAction Rail = "failed-last-action"
	// RailGreenVerifyConfirm: a landed edit verified green mid-loop, which used to
	// END the run as success on the spot. The probe spends one turn re-checking the
	// original task's remaining requirements first. Recorded because it is the one
	// rail that fires on runs that were already succeeding, so its cost (one step)
	// and its benefit (a requirement that would have been dropped) have to be
	// countable separately in a bench comparison.
	RailGreenVerifyConfirm Rail = "green-verify-confirm"

	// RailWatchedContinue: a rail that would have ENDED the run handed the model a
	// corrective and carried on instead, because a human is at the prompt (Loop.Watched).
	// Counted so an interactive run that needed three rescues is still visible as
	// one that nearly died, in /verbose and in the JSON.
	RailWatchedContinue Rail = "watched-continue"

	// RailLengthRecovery: a finish_reason=length turn with no usable content was
	// recovered instead of ending the run (KLOO_LENGTH_RECOVERY=1). Fired at most
	// once per run: the failed reply is dropped, the context compacted, and the
	// step retried with a corrective. Counted separately from the recovery counter
	// (Report.LengthRecoveries) so a run that needed it is visible in the rails
	// tally like every other soft rail.
	RailLengthRecovery Rail = "length-recovery"
)

// VerifyResult is the REAL signal from running the configured verify command —
// the only thing the loop trusts to decide success (never the model's claim).
type VerifyResult struct {
	Command  string
	ExitCode int
	Stdout   string
	Stderr   string
	Passed   bool
	Duration time.Duration
	// Err is set when the verify command could not be run at all (non-runnable,
	// timeout, jail escape) — distinct from a command that ran and exited
	// non-zero. The loop turns a non-nil Err into an `error` outcome, never a
	// false pass.
	Err error

	// --- B5 layered verifier hooks (all zero/empty for a plain CommandVerifier,
	// so an un-hooked run's report/JSON is byte-identical) ---
	//
	// Passed above is the OVERALL gate: precheck(s) AND verify AND postcheck(s) all
	// passed. Command/ExitCode/Stdout/Stderr describe the stage that DETERMINED the
	// outcome (the verify command when it decides; the failing hook when a hook
	// short-circuits), so the existing report line stays meaningful.
	//
	// FailedStage names which layer produced a non-success outcome: "precheck" or
	// "postcheck". It is "" when the verify command itself decided (pass, or the
	// existing verify_failed path) — so hook failures classify distinctly without
	// disturbing verify_failed.
	FailedStage string
	// VerifyRan / VerifyPassed record the verify command's OWN outcome, independent
	// of hooks (VerifyRan is false when a precheck short-circuited before verify).
	VerifyRan    bool
	VerifyPassed bool
	// Prechecks / Postchecks are the per-hook results actually attempted this verify,
	// in order, for JSON observability.
	Prechecks  []HookResult
	Postchecks []HookResult
}

// BaselineEvidence is the report-visible form of the pre-edit verify baseline
// (agent/baseline.go). Attempted is true whenever kloo tried to take one, so a
// baseline that could not be established is visible as a reason rather than as
// silence.
type BaselineEvidence struct {
	Attempted bool
	Taken     bool
	Passed    bool
	// Failing are the test identities that were ALREADY failing before the agent's
	// first edit — the set no corrective may blame on the agent.
	Failing []string
	// Unreachable are the files that baseline failure implicates which the scope
	// policy forbids the model to write. Non-empty ⇒ the red is not the agent's to
	// fix.
	Unreachable []string
	// Tolerated records that the run was judged on the baseline rather than on a
	// green verify: the verify is still red, it is the SAME red, and the agent was
	// never permitted to fix it.
	Tolerated bool
	// Skipped says why no baseline was taken (empty when Taken).
	Skipped string
}

// HookResult is one precheck/postcheck command's outcome within a LayeredVerifier
// (B5). It is surfaced in the run summary so a benchmark can see each gate.
type HookResult struct {
	Command  string
	Stage    string // "precheck" | "postcheck"
	Passed   bool
	ExitCode int
}

// ToolCounters records loop-quality metrics for benchmark comparisons. It is
// separate from RailFires: rails are model-facing corrections, while counters are
// observed tool/edit/verify outcomes.
type ToolCounters struct {
	InvalidToolCalls int
	RepeatedReadFile int
	// DedupedReads counts read_file calls answered with a pointer instead of the
	// dump, because the contents were provably still in the prompt and unchanged
	// on disk (readdedupe.go). Distinct from RepeatedReadFile, which counts every
	// repeat including the ones that were legitimately re-served after a shed.
	DedupedReads int
	// FinalAnswers counts closing tool-free replies that actually ran, so an inert
	// configuration is distinguishable from a working one.
	FinalAnswers  int
	RepeatedEdits int
	FailedEdits   int
	NoOpEdits     int
	// ChurnBannedEdits counts edits refused because a churn escalation had closed
	// that file. A high count means the model kept reaching for the same file
	// after being told it was closed — the constraint holding, but not landing.
	ChurnBannedEdits int
	// NoOpSigRefusals counts edits refused because that exact edit was already
	// proven to be a no-op. Ships WITH the flag: without it, a rail that fired and
	// did not help is indistinguishable from one that never fired.
	NoOpSigRefusals int
	VerifyAttempts  int
	// BaselineVerifyAttempts counts the PRE-EDIT baseline probes this run ran
	// (agent/baseline.go). Deliberately NOT folded into VerifyAttempts: the probe is
	// kloo's own, not a check the model asked for, and folding it in would shift
	// verify_attempts by one on every run that takes a baseline — including green
	// ones — and quietly move every benchmark comparison that reads it.
	BaselineVerifyAttempts int
	// AutoDelegations counts investigations kloo spawned on the model's behalf
	// when it was reading without acting. Ships WITH the feature so an inert
	// experiment is distinguishable from a failed one.
	AutoDelegations int
	// SubagentSteps is the total steps delegated children consumed. Without it
	// there was no way to tell whether a slow delegated case was the child's work
	// or the parent's — and the child budget could not be sized from evidence.
	SubagentSteps int
	// RescueDelegations counts handoffs made at the explore rail instead of
	// stopping (KLOO_DELEGATE_ON_STOP). Also included in AutoDelegations.
	RescueDelegations int
	// Restarts counts whole-run restarts after a rail stopped a non-converging run,
	// and RestartRescues how many of those second attempts succeeded — so an inert
	// restart is distinguishable from one that fires and still fails.
	Restarts       int `json:"restarts"`
	RestartRescues int `json:"restart_rescues"`
	ToolErrors     int
	// OffScopeEdits counts model writes (edit_file/write_file) and scoped run_command
	// calls the scope policy rejected this run (A1/A2/B3). ReadOnlyEdits is the subset
	// that hit a read-only file specifically (A2).
	OffScopeEdits int
	ReadOnlyEdits int
}

// Verifier runs the configured verify command and returns the real result.
// (Seam implemented in verify.go.)
type Verifier interface {
	Verify(ctx context.Context) VerifyResult
}

// BudgetStats are the current budget counters (for the report).
type BudgetStats struct {
	Steps    int
	MaxSteps int
	Tokens   int
	// UnproductiveTokens is spend since the last real file change. The COMPUTED
	// ceiling is checked against this rather than Tokens: a refactor that keeps
	// landing edits legitimately costs millions, a question task reading in circles
	// costs the same and produces nothing, and only the second should be stopped.
	UnproductiveTokens int
	// ComputedCeiling reports which counter MaxTokens bounds — unproductive spend
	// when kloo derived the ceiling, total spend when the user named one.
	ComputedCeiling bool
	MaxTokens       int
	Elapsed         time.Duration
	MaxWall         time.Duration
}

// Budget bounds a run by steps, tokens, and wall-clock. The first to exceed wins.
// (Seam implemented in budget.go.)
type Budget interface {
	Observe(step int)
	// NoteProgress clears the unproductive-token counter: a real change landed.
	NoteProgress()
	AddTokens(n int)
	Check() (tripped bool, kind BudgetKind)
	Stats() BudgetStats
	// Reset clears the per-run counters (steps, tokens, wall-clock baseline) while
	// keeping the configured ceilings, so a reused Loop (e.g. the TUI submits many
	// tasks against one Loop) starts each run fresh instead of inheriting the prior
	// run's totals.
	Reset()
}

// Turn is what the churn detector observes each round: the (normalised) failing
// verify output and the (normalised) attempted edit.
type Turn struct {
	VerifyOutput string // empty when verify passed (progress)
	Edit         string // empty when the turn made no edit
	// Acted is true when the turn took a side-effecting action that is NOT an
	// edit_file/write_file — i.e. a run_command (rm, mv, sed -i, mkdir…). Like an
	// edit, it lifts the agent off the "still exploring baseline" footing, so a
	// repeated-identical verify failure that follows can count as no-progress
	// churn. Without this, work done through the shell is invisible to the churn
	// rail and a stuck run loops to the budget ceiling. See [[kloo-churn-flail-gap]].
	Acted bool
	// ReadOnly is true when the turn's tool only LOOKED at the tree (read_file,
	// list_dir, read_dir, search, command_output). Such a turn is exploration, and
	// exploration is not a no-progress round: the agent has not yet had its chance
	// to fix anything, so an unchanged verify failure says nothing about it. The
	// explore rail (nudge at 6 read-only turns, abort at 16) owns read-only
	// spinning; the failure rail must not also police it, or reading the files the
	// task named becomes fatal. See [[kloo-churn-flail-gap]].
	ReadOnly bool
	// VerifySkipped is true when a verify was DUE this turn and was skipped because
	// nothing mutated since the last one. It is not the same as "no verifier
	// configured": in unverified mode there is no verify to skip, and the loop sets
	// this false there so that path stays byte-identical to pre-gate behaviour.
	//
	// The churn rail must treat such a turn as NEUTRAL. Passing VerifyOutput: ""
	// instead would read as "verify passed" and reset failCount on every read-only
	// turn, silently disarming the repeated-failure rail.
	VerifySkipped bool
}

// ChurnDetector halts a no-progress loop. (Seam implemented in churn.go.)
type ChurnDetector interface {
	Observe(t Turn)
	Check() (churned bool, kind ChurnKind)
	Artifact() string // the repeated artifact, for the report
	// Reset clears the accumulated repeat counters so a reused Loop starts each run
	// fresh — without this, a second task on the same Loop inherits the prior run's
	// failure/edit streak and can churn at step 1.
	Reset()
}

// WorkingMemory is kloo-core in-process working memory: it assembles the
// per-request transcript messages (the system prompt is built separately by the
// loop) so the pin-hot set + running summary + recent tail fit under the model's
// context window, compacting cold turns into the summary when projected tokens
// cross the trigger. It is a deterministic, in-process seam (same style as
// Budget / ChurnDetector / Checkpointer) — NOT the BYO recall port — because the
// working-set/compaction logic is the loop's brain and must stay fast and
// deterministic (overview §2). P00 does NO LLM call: the fold is structural.
type WorkingMemory interface {
	// Assemble returns the per-request messages (history only; the loop prepends
	// the system message), fitting the pin-hot set + running summary + recent
	// tail under budget. Pure given its inputs.
	//
	// It returns ErrWindowTooSmall when the window is below the irreducible floor
	// (the already-built system prompt + the task message convo[0]) — the one
	// case where the hard ceiling cannot be honored without dropping the task.
	// The loop turns this into a ReasonError stop, never an over-ceiling prompt
	// and never a dropped goal (overview §2.4).
	Assemble(in MemoryInput) ([]llm.Message, error)
	// Stats exposes the last assembly for the report / UI / DoD tests.
	Stats() MemoryStats
}

// ErrWindowTooSmall is returned by WorkingMemory.Assemble when WindowTokens is
// smaller than the irreducible prompt floor (the assembled system prompt + the
// task message). The loop surfaces it as a ReasonError config failure (raise
// maxContextTokens), never an over-ceiling prompt or a silently dropped task.
var ErrWindowTooSmall = errors.New("agent: maxContextTokens below the irreducible prompt floor (system prompt + task)")

// MemoryInput is everything WorkingMemory.Assemble needs for one turn. The loop
// fills it from its live state; the assembler is pure given these inputs.
type MemoryInput struct {
	Task string // convo[0], the goal — always pinned, never dropped
	// TaskImages are image attachments on the task message. Carried here because
	// Assemble REBUILDS the task message from Task text each turn; without this the
	// attachment would survive exactly as long as the no-compaction fast path, then
	// vanish the first time memory did any work.
	TaskImages []string
	// Distill, when non-nil, rewrites summary entries that no longer fit into one
	// dense brief instead of deleting them (distill.go). nil ⇒ the previous
	// behaviour: the oldest entries are dropped. It is a func rather than a client
	// so the memory layer stays free of transport concerns, and so the caller owns
	// the ctx the call is cancelled with.
	Distill    func(entries []string) (string, error)
	Convo      []llm.Message // full running transcript (Convo[0] is the task)
	History    []llm.Message // prior-session turns (older than this run); seeded as the oldest tail so follow-ups have context. nil ⇒ standalone run.
	LastVerify VerifyResult  // pinned: the last real verify signal
	EditPath   string        // file currently under edit ("" if none)
	FreshFile  string        // EditPath re-read from disk this turn (bounded)
	EditAnchor string        // text from the most recent edit, used to locate the region worth pinning (KLOO_PIN_WINDOW)
	Exercises  []string      // source files the verify command's tests import, named when a repeated failure means the fix is in another file
	// VerifyScopeNote is appended to the pinned verify block when the failing verify
	// is one the edit scope will not let the model fix (agent/baseline.go). Empty on
	// every other turn, so the pin is byte-identical to before whenever it does not
	// apply — including on every green run.
	VerifyScopeNote string
	WindowTokens    int // = cfg.MaxContextTokens (the hard ceiling)
	SystemTokens    int // ApproxTokens(system prompt incl. repo map) already spent
	MapBudget       int // the repo-map token budget the loop used this turn (for Stats/observability)
	// Estimate sizes a string in tokens. The loop passes its calibrated estimator
	// (learned from reported usage) so the assembler and the loop agree on the
	// scale — mixing a calibrated system-prompt count with an uncalibrated history
	// count would make the ceiling arithmetic quietly wrong. nil ⇒ the package
	// default (repomap.ApproxTokens).
	Estimate func(string) int
	// Compact, when non-nil, runs the Pi-style LLM compaction (compaction.go):
	// it summarizes a slice of messages with a structured summary request and
	// returns the summary text plus the token usage of the call. nil ⇒ the Pi
	// compactor is not available and Assemble stays on the structural path even
	// when KLOO_PI_COMPACT=1 is set. It is a func rather than a client so the
	// memory layer stays free of transport concerns and the caller owns the ctx
	// the summarization call is cancelled with.
	Compact func(ctx context.Context, msgs []llm.Message, previousSummary string, readFiles, modifiedFiles []string) (summary string, usage llm.Usage, err error)
	// ManualCompact asks Assemble to run a Pi-style compaction THIS call even if
	// the projected prompt has not crossed the trigger. It is the `/compact`
	// command: the user asked for it, so it happens now.
	ManualCompact bool
}

// MemoryStats is the last assembly's accounting (for the report / UI / DoD).
type MemoryStats struct {
	PromptTokens  int  // projected tokens for the assembled request (system + history)
	WindowTokens  int  // the hard ceiling this turn
	Compactions   int  // cumulative this run
	SummaryTokens int  // tokens in the running-summary slot
	DroppedTurns  int  // cold turns folded into the summary this run
	TrimmedTail   bool // tail shortened to fit after compaction
	MapBudget     int  // repo-map budget the loop used (echoed from MemoryInput)
	HotBudget     int  // pin-hot+tail token cap (hotBudgetFrac × window)
	// PinnedMessages is how many TRAILING messages of the assembled history are
	// per-turn pins. Everything above them is the stable prefix, which is what the
	// prompt-cache breakpoint is placed at the end of.
	PinnedMessages int
	// Distilled is how many summary entries this run handed to the model to be
	// rewritten as a brief instead of deleting; DistillFailures is how many times
	// that call could not be used and they were dropped as before. Reported because
	// a run quietly losing its own record should be visible, not inferred.
	Distilled       int
	DistillFailures int
}

// Snapshot identifies a checkpointed working-tree state.
type Snapshot struct {
	Head     string // HEAD commit sha at checkpoint
	StashRef string // `git stash create` sha capturing the dirty tree ("" if clean)
	// Untracked records the files that existed at checkpoint time but were not in
	// git — workspace-relative path -> snapshot of its content, or "" when the
	// file was too large to snapshot. The stash tree holds TRACKED state only, so
	// it cannot answer "did this path exist before the run?" for an untracked
	// file; without this record Rollback reads "absent from the tree" as "did not
	// exist" and deletes a file that predates the run (2026-10-21). A path present
	// with "" still counts as "existed" — it must not be deleted, it is merely not
	// restorable.
	Untracked map[string]string
	Taken     bool // false ⇒ no usable snapshot (e.g. non-git workspace)
}

// Checkpointer snapshots the working tree before the first edit and restores it
// on abort. (Seam implemented in checkpoint.go.)
//
// Rollback is SCOPED: it restores only the named paths — the ones THIS run
// changed — and nothing else in the tree. A repo-wide restore destroyed work
// that landed after the checkpoint (a concurrent run's finished edits, a
// developer typing in the same checkout), which is why the paths are a
// parameter rather than something the implementation infers. An empty or nil
// paths must change nothing at all.
type Checkpointer interface {
	Checkpoint(ctx context.Context) (Snapshot, error)
	Rollback(ctx context.Context, s Snapshot, paths []string) error
}

// BudgetEvidence is the report detail for a budget-exceeded stop.
type BudgetEvidence struct {
	Kind     BudgetKind
	Limit    string // the tripped limit (e.g. "10" or "2s")
	Observed string // the observed value
}

// ChurnEvidence is the report detail for a churn stop.
type ChurnEvidence struct {
	Kind     ChurnKind
	Class    string // optional stable diagnostic class for JSON summaries
	Tool     string // optional tool name involved in the churn
	Artifact string // the repeated failure output / edit
}

// Report is the structured outcome of a run — the source of truth the CLI/TUI
// renders. The human rendering (report.go) is derived from this struct.
type Report struct {
	Reason Reason
	Steps  int
	// Summary is the model's closing text. Normally what it passed to the finish
	// tool; on a run a budget or rail cut short, the answer it gave when asked for
	// one, or failing that the last substantive prose it had already produced
	// (finalanswer.go). It used to be empty on every path except finish, which left
	// a cut-short run showing counters and nothing else. Subagent delegation returns
	// this to the parent — it is the ONLY thing a parent sees of a child's work.
	// RePrefill is how much prompt this run re-sent that a prefix cache could not
	// serve — the cost of not leveraging context the model's server already holds.
	RePrefill RePrefillStats
	Summary   string
	// SummarySalvaged marks a Summary that was taken from earlier prose rather than
	// composed as a reply. It may be a mid-investigation fragment, so renderers must
	// label it as the last thing kloo said and NOT as a conclusion.
	SummarySalvaged bool
	FinalVerify     VerifyResult // the last real verify signal
	Budget          *BudgetEvidence
	Churn           *ChurnEvidence
	// Safety is set when the run ended via an A7 --stop-on rule (ReasonSafetyStop).
	Safety *SafetyEvidence
	// Baseline records the pre-edit verify baseline when one was taken (nil
	// otherwise, so an unscoped run's report and JSON are unchanged). It is the only
	// way to tell, after the fact, "the suite was already red and kloo knew it" from
	// "kloo never looked".
	Baseline *BaselineEvidence
	// LastScopeDenial is the most recent scope denial this run (nil when none), so a
	// run that was denied and then ended calmly (answered/unverified) can still be
	// classified off_scope_edit in the headless JSON even without a --stop-on rule.
	LastScopeDenial *ScopeDenial
	// OffScope names the DISTINCT paths this run was refused a write to, plus the
	// allow list in force, so the summary can print the paths and a paste-able
	// --allow instead of only a count (offscope.go). nil when none were denied.
	// Distinct from LastScopeDenial, which is one record for the JSON classifier.
	OffScope *OffScopeWrites
	// PatchOnlyReject is the most recent model-facing run_command rejected by
	// patch-only mode (A4), so a run ending calmly afterwards classifies as
	// tool_call_invalid / patch_only_forbidden_tool. nil when none.
	PatchOnlyReject *ToolReject
	Err             error
	RolledBack      bool
	// ChangedPaths is this run's OWN record of the in-scope files it created or
	// modified (sorted, de-duplicated; the same set runPaths hands the restore).
	// Captured at finish BEFORE any rollback, because the rollback deletes exactly
	// the evidence an after-the-fact reading of the tree would look for.
	//
	// Incident 2026-10-25: a scoped run wrote both of its --allow files, attempted a
	// third outside the allow list, and --stop-on off-scope-edit ended it. The
	// rollback removed the two new files (correctly), and the headless JSON — which
	// reads the git tree after the run returns — reported files_changed count 0. The
	// harness consuming it recorded four "must_contain not found" checks for strings
	// the model HAD written and concluded the model never did the work. A run's
	// writes are history; the tree is only its latest state, and the two stopped
	// agreeing the moment a rollback landed between them. RolledBack says whether
	// these paths are still on disk.
	ChangedPaths []string
	TokensUsed   int
	// PromptTokens is the run's cumulative prompt (input) tokens, and
	// CachedPromptTokens how many of those the provider served from its prefix
	// cache. Hosted providers bill a cache hit at a steep discount, so the ratio
	// is the readout for whether kloo's prompt layout is cache-friendly. Both are
	// 0 when the provider reports no cache accounting (most local servers).
	PromptTokens       int
	CachedPromptTokens int
	// TokenRatio is the chars-per-token ratio MEASURED for this run from reported
	// usage (0 when nothing was measured). Surfaced so the estimator's accuracy is
	// an observable number rather than an assumed property.
	TokenRatio float64
	Elapsed    time.Duration
	// SkillsLoaded is how many skills the system prompt advertised this run
	// (0 when none were discovered, or when the run did not go through the CLI
	// loader). A counter, not a behaviour switch: it separates "no skills on
	// disk" from "skills present and offered".
	SkillsLoaded int
	// Compactions is how many times working memory folded cold turns into the
	// running summary this run (0 when memory is off or never triggered). The
	// report/UI print it only when > 0, so the no-compaction output is unchanged.
	Compactions int
	// LengthRecoveries is how many recoverable length stops this run recovered from
	// (KLOO_LENGTH_RECOVERY=1; 0 when the flag is off or never fired). Omitted from
	// the headless JSON when zero so a clean run's output is byte-identical.
	LengthRecoveries int
	// Distilled / DistillFailures mirror MemoryStats: how many summary entries this
	// run had rewritten into a model-written brief instead of deleted, and how often
	// that call could not be used.
	Distilled       int
	DistillFailures int
	// Memory is the process-memory accounting: the ceiling in force, the highest
	// resident set seen, and the last turn's repo-map content load. Reported on EVERY
	// run, not only one the ceiling stopped, because "how close did this get" is what
	// says whether the ceiling is set sensibly — and because the previous OOM at
	// 44 GB left no record of anything at all (memguard.go).
	Memory MemoryGuardStats
	// Context is the window occupancy of the run's LAST assembled prompt, measured
	// from that prompt rather than derived from the budget constants (contextgauge.go).
	Context ContextGauge
	// Ignored records tool calls dropped by the one-tool-per-turn rail.
	Ignored []string
	// RailFires tallies the SOFT recovery rails that fired this run (corrective
	// injected, run continued), keyed by Rail name. Nil when none fired, so a clean
	// run's report/JSON is unchanged. Lets a run's self-corrections be inspected (and
	// a benchmark assert e.g. that an acted multi-step run was rescued by exactly one
	// confirm-finish nudge) instead of eyeballing transcript wording.
	RailFires map[string]int
	// ToolCounters contains benchmark-visible loop quality metrics.
	ToolCounters ToolCounters
	// Transcript is this run's full conversation (task + every step). The TUI
	// accumulates it into the session so the next submission carries context
	// (seeded back via Loop.SessionHistory). Empty for callers that don't read it.
	Transcript []llm.Message
}
