package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/repomap"
	"github.com/lokalhub/kloo/internal/tools"
)

// Working-memory budget fractions and caps. They are named consts (greppable)
// so P01's contextProfile can later scale them per model; for P00 they are
// fixed. The 70% compaction trigger is taken verbatim from overview §3, and the
// component caps (map + hot) sum to it deliberately, leaving headroom between the
// trigger and the hard ceiling (1.0 × window) for the running-summary slot.
const (
	compactTriggerFrac = 0.70 // projected prompt > this × window ⇒ start a compaction
	// The map and hot budgets are a PARTITION OF WHAT FITS BEFORE COMPACTION, as
	// fractions of the compaction trigger — not independent fractions of whatever
	// base each happened to use.
	//
	// They used to be 0.35 of the curator budget and 0.35 of the raw WINDOW, two
	// different bases, and their sum EXCEEDED the trigger:
	//
	//	window 65536 -> usable 52428, trigger 36700
	//	  map 0.35 x 52428 = 18350
	//	  hot 0.35 x 65536 = 22937
	//	                     -----
	//	                     41287  >  36700
	//
	// So once both filled, every turn projected over the trigger and compacted.
	// Measured on kloo-bench C17: 16 compactions in 21 steps, ~25k tokens/step, the
	// same test file read four times, zero edits — the model could never hold the
	// test and the source at once long enough to write a fix.
	//
	// 0.75 is now a CEILING on their sum, not the sum: measured against the real
	// trigger, map + hot comes to 75.0% only where the working-set cap binds and the
	// curator cap is lifted, and to 66.0% at ctx 8000 and ctx 32768, where it does
	// not. 66 rather than 75 because hotBudgetTokens is handed the already-usable
	// window and applies usableWindow a SECOND time (its own comment records this),
	// so hot lands at 36% of the trigger instead of 45% wherever the cap is a no-op.
	// Either way a quarter of the trigger or more is left for the fresh conversation
	// compaction exists to make room for.
	//
	// The ceiling was BREACHED until the map budget was given the real trigger:
	// measured at ctx 131072 with the curator cap lifted, map was 37.6% of the
	// trigger and hot 45%, summing to 82.6%.
	mapBudgetFrac     = 0.30 // repo-map section cap, as a fraction of the compaction trigger
	hotBudgetFrac     = 0.45 // pin-hot set + recent tail cap, nominally the same base (see above)
	maxKeepItemTokens = 256  // per-item verbatim cap; a larger kept item is truncated-with-marker
	ceilSlack         = 4    // tokens reserved when truncating, to absorb ApproxTokens rounding so the hard ceiling holds strictly
	// usableWindowFrac budgets the PROMPT to a fraction of the model's context
	// window (maxContextTokens), reserving the rest for: the COMPLETION (n_ctx holds
	// prompt + output), the tool/function schemas added to each request (not counted
	// in the message budget), and ApproxTokens slack (chars/4 undercounts dense
	// code/markup). Without it, a prompt budgeted to the full window overflowed
	// n_ctx — a real 33570-token prompt on a 32768 server returned a 400.
	usableWindowFrac = 0.80
)

// usableWindow is the prompt-token budget for a model whose context window is
// `window` (maxContextTokens): a fraction of it, leaving headroom for the output,
// the request's tool schemas, and estimation slack so the real request stays under
// the server's n_ctx.
// The two fractions are OVERRIDABLE. Together they decide how much of a declared
// context window kloo actually works in, and they multiply: at the defaults a
// --ctx of 131072 starts compacting at 0.70 x 0.80 = 56% of it, i.e. 73399 tokens.
// That was invisible and unchangeable, and it is most of why a like-for-like
// comparison against a driver that uses its full declared window is not like for
// like at all.
//
// usableWindowFrac protects the request from overflowing the server's n_ctx and
// should stay conservative. compactTriggerFrac only decides WHEN shedding starts,
// against a budget that already has that headroom — it is the one worth raising.
var (
	usableFrac  = usableWindowFrac
	triggerFrac = compactTriggerFrac
)

// SetContextFractions overrides the defaults. Values outside (0,1] are ignored so
// a bad config degrades to the built-in behaviour rather than producing a window
// of zero.
func SetContextFractions(usable, trigger float64) {
	if usable > 0 && usable <= 1 {
		usableFrac = usable
	}
	if trigger > 0 && trigger <= 1 {
		triggerFrac = trigger
	}
}

// ContextFractions reports the values in force, for `kloo doctor`.
func ContextFractions() (usable, trigger float64) { return usableFrac, triggerFrac }

func usableWindow(window int) int { return int(float64(window) * usableFrac) }

// UsableWindow is the prompt-token budget for a context window of `window`
// tokens — the same budget the loop assembles against. Exported so `kloo tokens`
// can answer "does this task fit" by the rule the loop actually applies, rather
// than keeping a second copy that drifts.
func UsableWindow(window int) int { return usableWindow(window) }

// CompactTriggerTokens is the projected prompt size at which the loop begins a
// compaction. A task already above it compacts on step one.
func CompactTriggerTokens(window int) int { return triggerTokens(window) }

// mapBudgetTokens caps the repo-map section. It is the SMALLER of two numbers: a
// fraction of the REAL compaction trigger (triggerTokens, working-set cap included),
// and the appetite figure `curator x triggerFrac x mapBudgetFrac` the curator budget
// has always produced. So the map can never on its own be large enough to force a
// compaction, and it can never be larger than it was before this cap existed.
//
// IT CARRIED TWO DOC COMMENTS AND THEY CONTRADICTED EACH OTHER. One said the base
// is the curator budget and must NOT follow the window; the next said it is
// "budgeted against the COMPACTION TRIGGER, so the map can never be large enough to
// force a compaction by itself". The code did neither: it was
// `curator x triggerFrac x mapBudgetFrac` alone, a trigger RECONSTRUCTED from a
// fraction, and since v0.26.0 the real trigger is the window-adaptive working set
// (workingset.go), not that fraction. So the second comment's guarantee failed
// exactly where the cap binds. Measured at --ctx 131072 --working-set-tokens 12000:
// trigger 12,000, map budget 22,019 — 184% of the trigger, a map that guaranteed a
// compaction on turn one on its own. Now 3,600, 30% of it.
//
// WHY A MIN AND NOT THE TRIGGER ALONE. Taking mapBudgetFrac of the trigger and
// nothing else is the coherent formula, and it RAISES the budget by 43% wherever the
// curator budget is the smaller input — at the stock curator cap and --ctx 131072,
// 6,881 to 9,830. Measured end to end with `kloo context --ctx 131072
// --curator-budget 32768 --json "fix the bug"` on kloo's own tree: the assembled
// prompt goes 34,526 -> 43,115 chars, i.e. +8,589 bytes of repo map (+24.9%) on
// every turn, for +2,959 tokens of map. A ~22k map re-prefilling every call was
// the worst performance bug kloo has had; nothing measured says a bigger map helps,
// and a correctness fix must not smuggle in a token increase to pay for itself. The
// min makes this change MONOTONE: at every window and every curator value the budget
// either stays byte-identical or goes down. Pinned by
// TestMapBudgetNeverExceedsTheAppetiteFormula.
//
// The trigger arm is therefore reachable only where it is the TIGHTER of the two,
// which is where the working-set cap bit: a lifted curator cap on a large window, or
// an explicit --working-set-tokens. Below ~47k declared the cap is a strict no-op,
// trigger == triggerFrac x usable and curator <= usable, so the appetite arm always
// wins and the result is byte-identical to before.
//
// hotBudgetTokens, the sibling this was meant to match, is NOT on the same base
// either: it is handed the already-usable window and applies usableWindow a second
// time (see its own comment), so its base is ~20% below triggerTokens at any window
// where the cap does not bind. That is a separate defect with its own cost, left
// alone here deliberately.
//
// THE CONSTRAINT THE FIRST COMMENT WAS PROTECTING STILL HOLDS, and more tightly: a
// model advertising a huge window must not authorise an enormous map. Capacity is
// discovered from the endpoint, appetite is chosen by us. Measured at --ctx 900000
// with the curator cap lifted to the usable window (the worst case): 46,080 tokens,
// against 151,200 from the appetite arm alone — the working-set curve bounds the
// trigger at 153,600 there while 0.70 x usable is 504,000.
//
// `window` is the DECLARED context window and `curatorCap` the configured cap, both
// taken raw from the Loop. EffectiveCuratorBudget is applied here and only here, so
// the caller cannot clamp it twice. Note that triggerTokens expects the USABLE
// window, which is the convention every other caller follows (loop.go hands Assemble
// usableWindow(ctx)) and the one workingset.go documents.
func mapBudgetTokens(window, curatorCap int) int {
	n := int(float64(triggerTokens(usableWindow(window))) * mapBudgetFrac)
	// The appetite arm, spelled out as the arithmetic that shipped, so the monotone
	// guarantee is visible here rather than inferred from two call sites.
	if appetite := int(float64(EffectiveCuratorBudget(window, curatorCap)) * triggerFrac * mapBudgetFrac); appetite < n {
		n = appetite
	}
	return n
}

// EffectiveCuratorBudget resolves the per-step context-assembly budget from the
// model's window and the configured curator cap, clamped so the curator can never
// promise more than the prompt budget can hold.
//
// A configured cap of 0 (or one above the usable window) means "no separate cap"
// and falls back to the usable window — which is the pre-split behaviour, so a
// small-window model resolves byte-identically to before.
func EffectiveCuratorBudget(window, configured int) int {
	usable := usableWindow(window)
	if configured <= 0 || configured > usable {
		return usable
	}
	return configured
}

// hotBudgetTokens caps the pin-hot set + recent tail (verbatim hot state). This
// one scales with the WINDOW, not the curator budget: hot state is conversation
// you already have, so a bigger window should keep more of it. Only the repo map
// (which kloo re-assembles and re-pays for each turn) is appetite.
func hotBudgetTokens(window int) int {
	// The working-set cap applies HERE too, and that is the fix.
	//
	// The cap used to lower only the TRIGGER — the point at which compaction is
	// entered — and leave the amount KEPT derived straight from the window. So
	// compaction was entered and then discovered it was not required to fold
	// anything. Measured live, a 23-step run with --working-set-tokens 12000:
	// trigger 12000, tail still allowed 26423, compactions 0, nothing shed, while
	// `kloo doctor` reported "BINDING — holds the prompt here". It held it nowhere.
	//
	// At the default the number barely moves (26423 -> 26377 at ctx 131072), and at
	// any window where the fraction is already tighter than the cap it does not move
	// at all — so no benched small-ctx behaviour changes.
	//
	// NOT fixed here, deliberately: usableWindow is applied a SECOND time below.
	// Assemble is handed the already-usable window (loop.go passes usableWindow(ctx))
	// and triggerTokens treats it that way, so these two budgets disagree about what
	// `window` means and the hot budget is ~20% smaller than the fractions describe.
	// That is a real defect, but correcting it moves every small-ctx run, and there
	// is no evidence that a larger hot budget there is better. Two changes with
	// evidence for one is how a regression becomes unattributable.
	return int(float64(capWorkingSet(int(float64(usableWindow(window))*triggerFrac), window)) * hotBudgetFrac)
}

// summaryPrefix labels the running-summary slot inserted right after the task.
const summaryPrefix = "Progress so far (compacted):\n"

// workingMemory is the deterministic in-process WorkingMemory. It assembles the
// pin-hot set (task, last verify, current file, recent tail) under the budget
// split and folds the cold middle into a running summary when the projected
// prompt crosses the 70% trigger. No LLM call: every decision is structural, so
// the assembly is byte-for-byte testable and adds no latency.
type workingMemory struct {
	stats       MemoryStats
	compactions int    // cumulative across the run (overview §3: the ⟲ counter)
	prevVerify  string // #4: normalized previous failing verify, to flag a repeat
	// MONOTONIC FOLD STATE. folded is how many of allTail's messages have already
	// been folded into the running summary, and foldedEntries is that summary.
	//
	// They exist because the compaction path re-derived the summary from scratch
	// every turn it ran, and once the history crosses the trigger it runs on EVERY
	// turn. The summary sits above the tail, so a summary that changes each turn
	// invalidates the whole prompt below it — measured at --ctx 8000 as the prompt
	// oscillating 15713B → 5159B → 10003B → 5318B → 10630B with ~4844B re-prefilled
	// on alternate turns, and a prefix cache that is worth ~15x on the endpoint
	// (30k prompt: 16.2s cold, 1.05s on a shared prefix).
	//
	// Folding only ever ADVANCES, and already-folded entries are never recomputed,
	// so the summary is byte-stable and the boundary moves rarely.
	folded        int
	foldedEntries []string
	// droppedEntries is how many of the OLDEST summary entries have been collapsed
	// into the counted placeholder, so the summary itself stays bounded. Monotonic,
	// like folded.
	droppedEntries int
	// distilled counts entries folded into a model-written brief; distillFailures
	// counts the times the summariser could not be used and they were dropped
	// instead. Both are reported so a run that is quietly losing its record is
	// visible rather than inferred.
	distilled       int
	distillFailures int

	// ── Pi-style compaction state (compaction.go) ──────────────────────────────
	// The Pi compactor keeps ONE structured summary plus a cut boundary into
	// allTail, and repeats from the previous cut. piFolded is that boundary (how
	// many of allTail's messages are summarized), piSummary is the summary text,
	// and piReadFiles / piModifiedFiles are the cumulative file lists carried
	// across repeated compactions.
	piFolded        int
	piSummary       string
	piReadFiles     []string
	piModifiedFiles []string
	// piUsage is the cumulative usage of the summarization calls this run made,
	// so session totals include compaction work the way Pi's do.
	piUsage llm.Usage
}

// summaryPlaceholder is the one line that stands in for collapsed entries. It
// names the count so the model can see that earlier context existed, and says
// what to do about it — the files are on disk and re-readable.
func summaryPlaceholder(n int) string {
	return fmt.Sprintf("[%d earlier steps dropped to bound this summary; re-read any file you still need]", n)
}

// collapseSummary bounds the running summary to `budget` tokens by dropping
// entries, replacing them with one counted placeholder.
//
// It overshoots to lowWaterFrac of the budget for the same reason the fold
// boundary does: collapsing to exactly the limit means the next entry crosses it
// again, and every collapse rewrites the summary and so costs the whole prompt
// below it on a prefix cache.
//
// DROP ORDER IS BY VALUE, NOT BY AGE. summarizeCold keeps an applied edit as "the
// actionable record" — what this run has already changed — while padding
// observations and command echoes are incidental. A plain oldest-first drop threw
// the edit record away and kept the noise (caught by
// TestMemoryB3ClassifyVerbatimVsStub), which is backwards: the edits are the one
// part of the history that cannot be recovered by re-reading a file.
//
// So sheddable entries go first, oldest among them first; the actionable record is
// only touched if dropping everything else still leaves the summary over budget.
//
// Returns true when anything was dropped.
func (w *workingMemory) collapseSummary(budget int, est func(string) int, distill func([]string) (string, error)) bool {
	if budget <= 0 || len(w.foldedEntries) == 0 {
		return false
	}
	if summaryTokens(w.summaryEntries(), est) <= budget {
		return false
	}
	target := int(float64(budget) * lowWaterFrac)
	dropped := false
	// Entries leaving the summary are COLLECTED, not discarded on the spot: if a
	// distiller is wired, they are handed to the model and come back as one brief.
	// Collected in chronological order (firstDroppable walks oldest-first within a
	// class, but the two classes interleave in time) so the brief reads as a
	// narrative rather than a shuffled list.
	var gone []leavingEntry
	// Pass 1: the incidental entries, oldest first.
	// Pass 2 (only if still over): the actionable record, oldest first.
	for _, durable := range []bool{false, true} {
		for summaryTokens(w.summaryEntries(), est) > target {
			i := w.firstDroppable(durable)
			if i < 0 {
				break
			}
			// Keep at least one real entry: a summary that is nothing but a
			// placeholder tells the model less than the step counter already does.
			if len(w.foldedEntries) <= 1 {
				return w.finishCollapse(gone, dropped, distill)
			}
			// Only the INCIDENTAL entries are ever handed to the summariser. The
			// actionable record — applied edits, failures, read stubs — is dropped the
			// old way if it has to go, never rewritten by a model.
			//
			// This is not caution, it is measured. Given six entries, five of them read
			// stubs, plus the rail's own line "You have inspected 3 files without
			// changing a single line", qwen3.8-next wrote back:
			//
			//	"Edited frontend/src/app/pages/game/game.page.ts"
			//
			// Nothing had been edited. It inverted the one fact the input stated
			// outright and wrote it into the agent's memory as history — which is
			// exactly how a run convinces itself it is already finished. A summariser
			// may compress narration; it may not restate the record of what was done.
			if distillableSummaryEntry(w.foldedEntries[i]) {
				gone = append(gone, leavingEntry{idx: w.absoluteIndex(i), text: w.foldedEntries[i]})
			} else {
				w.droppedEntries++
			}
			w.foldedEntries = append(w.foldedEntries[:i], w.foldedEntries[i+1:]...)
			dropped = true
		}
	}
	return w.finishCollapse(gone, dropped, distill)
}

// leavingEntry is a summary entry on its way out, with the position it held, so a
// set removed across both passes can be restored to the order it happened in.
type leavingEntry struct {
	idx  int
	text string
}

// absoluteIndex converts an index into foldedEntries into a monotonically growing
// position, so entries removed across both passes can be re-ordered back into the
// order they happened before the brief is written.
func (w *workingMemory) absoluteIndex(i int) int { return w.droppedEntries + i }

// finishCollapse turns the removed entries into a model-written brief, or — when
// there is no distiller, or it fails — accounts for them as dropped exactly as
// before. This is the fail-open path: distillation can only ever ADD information
// back relative to the old behaviour.
func (w *workingMemory) finishCollapse(gone []leavingEntry, dropped bool, distill func([]string) (string, error)) bool {
	if len(gone) == 0 {
		return dropped
	}
	if distill == nil {
		w.droppedEntries += len(gone)
		return dropped
	}
	sort.SliceStable(gone, func(a, b int) bool { return gone[a].idx < gone[b].idx })
	texts := make([]string, 0, len(gone))
	for _, g := range gone {
		texts = append(texts, g.text)
	}
	brief, err := distill(texts)
	if err != nil || strings.TrimSpace(brief) == "" {
		// Unchanged behaviour on failure: the entries are gone and counted.
		w.droppedEntries += len(gone)
		w.distillFailures++
		return dropped
	}
	// The brief goes to the FRONT: it describes the oldest part of the run, and the
	// summary reads oldest-first. A previous brief is itself in `gone` (it is
	// durable, so it leaves last), which makes this a summary of summaries.
	w.foldedEntries = append([]string{distilledEntry(brief)}, w.foldedEntries...)
	w.distilled += len(gone)
	return true
}

// firstDroppable is the index of the oldest entry whose durability matches, or -1.
func (w *workingMemory) firstDroppable(durable bool) int {
	for i, e := range w.foldedEntries {
		if durableSummaryEntry(e) == durable {
			return i
		}
	}
	return -1
}

// durableSummaryEntry reports whether an entry is the actionable record of a
// change this run made, rather than an incidental observation.
//
// It keys off the shapes summarizeCold produces: an applied edit is rendered by
// editSigFromArgs, and a verify failure carries the test output that explains why
// the run is still going. Everything else — read stubs, command echoes, padding
// observations — is recoverable from the workspace or simply noise.
// distillableSummaryEntry reports whether an entry may be handed to the model to
// be rewritten. It is a SEPARATE question from durability, which only decides the
// order things leave in — conflating the two broke the summary-of-summaries, since
// a brief must go last AND still be re-summarisable.
//
// The rule: the model may compress narration; it may not restate the RECORD of what
// the run did. An applied edit, a failure and a read stub are facts with a specific
// shape, already one line each, and rewriting them reclaims nothing while risking
// everything.
//
// Measured, which is why this exists at all: handed five read stubs and the rail's
// own "You have inspected 3 files without changing a single line",
// qwen3.8-next wrote back "Edited frontend/src/app/pages/game/game.page.ts".
// It inverted the one fact its input stated and filed it as history.
func distillableSummaryEntry(entry string) bool {
	if strings.HasPrefix(entry, distilledPrefix) {
		return true // a brief is itself narration: fold it into the next one
	}
	return !durableSummaryEntry(entry)
}

func durableSummaryEntry(entry string) bool {
	switch {
	case strings.HasPrefix(entry, tools.NameEditFile+" "), strings.HasPrefix(entry, tools.NameWriteFile+" "):
		return true
	case strings.Contains(entry, "FAIL"):
		return true
	case strings.HasPrefix(entry, distilledPrefix):
		// A brief is the compacted form of everything before it. Dropping it loses
		// the whole early run at once, so it leaves last — at which point it is
		// folded into the NEXT brief rather than deleted.
		return true
	case strings.HasPrefix(entry, "[read "):
		// A read stub is ALREADY the compacted form of a whole file dump: one line
		// naming what the run has looked at. Dropping it reclaims almost nothing and
		// costs the model its map of where it has been — the worst trade available
		// here, and it would push the model straight back into re-reading.
		return true
	default:
		return false
	}
}

// summaryEntries is the summary as rendered: the counted placeholder (when any
// entries have been collapsed) followed by the entries still held.
func (w *workingMemory) summaryEntries() []string {
	if w.droppedEntries == 0 {
		return w.foldedEntries
	}
	return append([]string{summaryPlaceholder(w.droppedEntries)}, w.foldedEntries...)
}

// lowWaterFrac is the hysteresis. When the fold boundary has to advance, it
// advances PAST what is minimally required — to this fraction of the tail budget —
// so the next few turns fit without moving it again.
//
// Shedding to exactly the limit is what produced the oscillation: the next read
// dump crossed it immediately and the boundary moved again. Every move costs the
// prefix below it, which on this endpoint is a full re-prefill.
// It is a var only so TestHysteresisIsWorthItsValue can measure alternatives; it
// is never set outside tests.
var lowWaterFrac = 0.60

// summaryBudgetFrac is the RUNNING SUMMARY's own share of the compaction trigger.
//
// Without it the summary grows without bound, and compaction stops reclaiming
// anything. summarizeCold keeps non-dump observations — run_command exit lines,
// verify-fail tails, small tool outputs — verbatim up to maxKeepItemTokens (256),
// so a cold message already under that cap is copied, not summarized. Fold 161
// such messages and you get 161 entries of the same size. The monotonic fold
// above then guarantees they are never revisited, so nothing can ever shrink them.
//
// Measured directly (TestWorkingSetCapActuallyShedsOnALargeWindow): 60714 tokens
// of history at --ctx 131072 compacted from 241 messages to 80, and the assembled
// prompt went from 60714 tokens to 60865 — the compaction ran and gave back
// NOTHING, costing slightly more than it saved once the summary prefix is counted.
//
// So the summary gets a budget of its own, and the oldest entries collapse into a
// counted placeholder when it is exceeded. The entries lost this way are the
// oldest observations in the run; their file contents were already stubs that are
// re-read from disk on demand, which is what makes them safe to drop.
const summaryBudgetFrac = 0.25

// summaryFrac is the value in force, overridable via KLOO_SUMMARY_BUDGET_FRAC.
//
// It has an escape hatch because it is the piece that changes behaviour most and
// its value (0.25) is bounded by measurement but not tuned by a sweep. lowWaterFrac
// shipped in v0.25.5 without one and promptly looked wrong under a paired bench,
// with no way to back it out short of a new build.
//
// Sign convention: a value in (0,1] is used verbatim; <= 0 or > 1 DISABLES the
// summary budget, restoring the unbounded append-only summary. Disabling it is the
// pre-v0.25.6 behaviour, in which compaction reclaims nothing on a long run.
var summaryFrac = summaryBudgetFrac

// SetSummaryBudgetFrac overrides the summary's share of the compaction trigger.
// Out-of-range values disable the budget rather than producing a summary of zero.
func SetSummaryBudgetFrac(f float64) { summaryFrac = f }

// SummaryBudgetFrac reports the value in force, for `kloo doctor`. A non-positive
// return means the summary is unbounded.
func SummaryBudgetFrac() float64 {
	if summaryFrac <= 0 || summaryFrac > 1 {
		return 0
	}
	return summaryFrac
}

// smartVerify reports whether the verify same-failure marker is on
// (KLOO_SMART_VERIFY=1): when a failing verify is IDENTICAL to the previous turn's,
// prepend a note telling the model its last change had no effect and to try a
// DIFFERENT fix — breaking the "repeat the same non-working edit" verify-churn.
func smartVerify() bool {
	v := os.Getenv("KLOO_SMART_VERIFY")
	return v != "" && v != "0"
}

// NewWorkingMemory builds the deterministic in-process working memory. It takes
// no config in P00 (the fractions are fixed consts); P01's contextProfile will
// add per-model scaling here.
func NewWorkingMemory() *workingMemory { return &workingMemory{} }

// Stats returns the last assembly's accounting.
func (w *workingMemory) Stats() MemoryStats { return w.stats }

// Assemble builds the per-request history under the window budget: the pin-hot
// set + recent tail verbatim, with the cold middle folded into a running summary
// once the projected prompt crosses the 70% soft trigger, then shed in a fixed
// order to honor the hard ceiling (1.0 × window). convo[0] (the task) is never
// dropped; if the window cannot even hold system+task, it returns
// ErrWindowTooSmall (§2.4).
func (w *workingMemory) Assemble(in MemoryInput) ([]llm.Message, error) {
	window := in.WindowTokens

	// Irreducible floor: the already-built system prompt (base + repo map) plus
	// the task message, which is never dropped. If the window cannot hold even
	// that, there is no honest way to honor the hard ceiling — surface a config
	// error rather than emit an over-ceiling prompt or drop the goal (§2.4).
	floor := in.SystemTokens + in.estimate(in.Task)
	if window > 0 && floor > window {
		w.stats = MemoryStats{WindowTokens: window, Compactions: w.compactions, MapBudget: in.MapBudget, HotBudget: hotBudgetTokens(window)}
		return nil, ErrWindowTooSmall
	}

	hotBudget := hotBudgetTokens(window)
	task := llm.Message{Role: llm.RoleUser, Content: in.Task, Images: in.TaskImages}
	// #4: flag a verify failure identical to the previous turn's (opt-in).
	repeatedVerify := false
	if !in.LastVerify.Passed {
		cur := normalizeChurn(strings.TrimSpace(in.LastVerify.Stdout + "\n" + in.LastVerify.Stderr))
		if cur != "" && cur == w.prevVerify && smartVerify() {
			repeatedVerify = true
		}
		w.prevVerify = cur
	} else {
		w.prevVerify = ""
	}
	vp, hasVerify := verifyPin(in.LastVerify, repeatedVerify, in.Exercises, in.VerifyScopeNote)
	fp, hasFile := filePin(in.EditPath, in.FreshFile, in.EditAnchor)

	// Recent tail: prior-session turns (oldest) followed by this run's transcript
	// after the task, verbatim — nothing is removed retroactively (see recentTail).
	// Seeding History as the oldest tail means a follow-up has the prior run's
	// context, and it's the first thing the compactor folds into the summary under
	// window pressure — while the current task (in.Task) stays pinned regardless.
	allTail := append(append([]llm.Message{}, in.History...), recentTail(in.Convo)...)

	// Pin tokens (everything pinned besides the task) — they share the hot budget
	// with the tail.
	pinMsgs := []llm.Message{}
	if hasVerify {
		pinMsgs = append(pinMsgs, vp)
	}
	if hasFile {
		pinMsgs = append(pinMsgs, fp)
	}
	pinTokens := tokensOfWith(pinMsgs, in.estimate)

	// Pi-style compaction (compaction.go), opt-in via KLOO_PI_COMPACT=1. It runs
	// BEFORE the structural fast path because it has its own trigger (the Pi
	// reserve-token threshold) and its own manual override; the fast path below
	// is the structural path's "don't get in the way" shortcut.
	if piCompactionOn() && in.Compact != nil {
		return w.assemblePi(in, task, allTail, pinMsgs, window, hotBudget)
	}

	// No-compaction fast path: if the whole transcript projects under the soft
	// trigger (or the window is unbounded), keep everything verbatim — the
	// manager steps aside (overview §1: don't get in the way when there's room).
	projectedFull := in.SystemTokens + in.estimate(in.Task) + pinTokens + tokensOfWith(allTail, in.estimate)
	if window <= 0 || projectedFull <= triggerTokens(window) {
		out := assemble(task, nil, pinMsgs, allTail)
		w.stats = MemoryStats{
			PromptTokens:    in.SystemTokens + tokensOfWith(out, in.estimate),
			WindowTokens:    window,
			Compactions:     w.compactions,
			MapBudget:       in.MapBudget,
			HotBudget:       hotBudget,
			PinnedMessages:  len(pinMsgs),
			Distilled:       w.distilled,
			DistillFailures: w.distillFailures,
		}
		return out, nil
	}

	// ── Compaction ────────────────────────────────────────────────────────────
	// Keep the newest turns verbatim within the hot budget; fold the rest (the
	// cold middle) into the running-summary slot via structural extraction.
	tailBudget := hotBudget - pinTokens
	// Where the boundary WOULD have to be to fit the tail budget.
	tail, _ := keepTailWithin(allTail, tailBudget)
	needFold := len(allTail) - len(tail)
	if needFold > w.folded {
		// It must advance. Advance it FURTHER than required (hysteresis) so the next
		// turns fit without moving it again, and fold only what is newly cold —
		// already-folded entries are never recomputed, so the summary stays
		// byte-identical and the prefix below it survives.
		deepTail, _ := keepTailWithin(allTail, int(float64(tailBudget)*lowWaterFrac))
		if deep := len(allTail) - len(deepTail); deep > needFold {
			needFold = deep
		}
		w.foldedEntries = append(w.foldedEntries,
			summarizeCold(allTail[w.folded:needFold], maxKeepItemTokens)...)
		w.folded = needFold
		w.compactions++
	}
	// The tail is always everything after the boundary. When the boundary did not
	// move, this turn is a pure APPEND to the previous prompt — which is the whole
	// point: the compaction path running again must not by itself change the prompt.
	// Bound the summary itself. The fold above is append-only by design, so this is
	// the only thing that can reclaim space from it.
	// Not counted as a separate compaction: it is part of the same shedding event,
	// and double-counting it would misreport the ⟲ counter the UI and the bench read.
	w.collapseSummary(int(float64(triggerTokens(window))*SummaryBudgetFrac()), in.estimate, in.Distill)
	tail = allTail[w.folded:]
	entries := w.summaryEntries()

	// Shed in the fixed order until the hard ceiling holds (§2.4): the task and
	// system base are the floor and never shed; window ≥ floor guarantees
	// termination.
	tailTrimmed := false
	rebuildPins := func() []llm.Message {
		p := []llm.Message{}
		if hasVerify {
			p = append(p, vp)
		}
		if hasFile {
			p = append(p, fp)
		}
		return p
	}
	projected := func() int {
		return in.SystemTokens + tokensOfWith(assemble(task, entries, rebuildPins(), tail), in.estimate)
	}
	// fixedTokens is everything that is NOT the named component, so a component's
	// available budget is window − everything-else.
	fixedExcept := func(skipSummary, skipFile, skipVerify bool) int {
		t := in.SystemTokens + in.estimate(in.Task) + tokensOfWith(tail, in.estimate)
		if !skipSummary {
			t += summaryTokens(entries, in.estimate)
		}
		if hasFile && !skipFile {
			t += in.estimate(fp.Content)
		}
		if hasVerify && !skipVerify {
			t += in.estimate(vp.Content)
		}
		return t
	}

	// (2) shrink the running summary, oldest entry first.
	for projected() > window && len(entries) > 1 {
		entries = entries[1:]
	}
	// (2b) one entry still too big ⇒ truncate it head/tail-with-marker so the
	// summary fits (resolves B6: a single oversized item is never dropped whole).
	if projected() > window && len(entries) == 1 {
		avail := window - fixedExcept(true, false, false) - in.estimate(summaryPrefix) - ceilSlack
		if t, _ := truncateToTokens(entries[0], avail); t != "" {
			entries[0] = t
		} else {
			entries = nil
		}
	}
	// (3) shrink the recent tail, oldest turn first.
	for projected() > window && len(tail) > 0 {
		tail = tail[1:]
		tailTrimmed = true
	}
	// (4) truncate the current-file pin (re-read from disk next turn, recoverable).
	if projected() > window && hasFile {
		avail := window - fixedExcept(false, true, false) - ceilSlack
		if t, _ := truncateToTokens(fp.Content, avail); t != "" {
			fp.Content = t
		} else {
			hasFile = false
		}
	}
	// (5) truncate the last-verify tail.
	if projected() > window && hasVerify {
		avail := window - fixedExcept(false, false, true) - ceilSlack
		if t, _ := truncateToTokens(vp.Content, avail); t != "" {
			vp.Content = t
		} else {
			hasVerify = false
		}
	}

	finalPins := rebuildPins()
	out := assemble(task, entries, finalPins, tail)
	w.stats = MemoryStats{
		PinnedMessages:  len(finalPins),
		PromptTokens:    in.SystemTokens + tokensOfWith(out, in.estimate),
		WindowTokens:    window,
		Compactions:     w.compactions,
		SummaryTokens:   summaryTokens(entries, in.estimate),
		DroppedTurns:    w.folded, // messages folded into the summary so far (monotonic)
		TrimmedTail:     tailTrimmed,
		MapBudget:       in.MapBudget,
		HotBudget:       hotBudget,
		Distilled:       w.distilled,
		DistillFailures: w.distillFailures,
	}
	return out, nil
}

// assemblePi is the Pi-style compaction path (compaction.go): the projected
// prompt crossed the Pi threshold (contextTokens > contextWindow - reserveTokens)
// or the user asked for a manual compaction. It summarizes everything before the
// cut point with ONE structured LLM call, keeps the tail after the cut verbatim,
// and then sheds anything that still exceeds the hard window in the same fixed
// order the structural path uses.
//
// Unlike the structural fold, the cut is NOT advanced on every turn once the
// trigger is crossed: a repeat compaction only happens when the kept tail itself
// grows past keepRecentTokens again (the Pi rule), so a long run costs one
// summarization call per ~keepRecentTokens of new conversation rather than one
// per turn.
func (w *workingMemory) assemblePi(in MemoryInput, task llm.Message, allTail, pinMsgs []llm.Message, window, hotBudget int) ([]llm.Message, error) {
	// The Pi threshold: contextTokens > contextWindow - reserveTokens. The
	// prompt budget the loop assembled against is `window` (usableWindow), and
	// reserveTokens is the completion/schema headroom below it.
	reserve := piReserveTokens()
	keep := piKeepRecentTokens()
	projected := in.SystemTokens + in.estimate(in.Task) + tokensOfWith(pinMsgs, in.estimate) + tokensOfWith(allTail, in.estimate)

	needCompact := in.ManualCompact || piShouldCompact(projected, window, reserve)
	// A repeat compaction also fires when the kept tail has grown past
	// keepRecentTokens since the last cut, even if the total projection is under
	// the trigger — otherwise a long tail that fit under the reserve would never
	// be re-summarized.
	if !needCompact && w.piSummary != "" {
		folded := w.piFolded
		if folded > len(allTail) {
			folded = len(allTail)
		}
		keptTailTokens := tokensOfWith(allTail[folded:], in.estimate)
		if keptTailTokens > keep {
			needCompact = true
		}
	}

	if needCompact {
		// The cut walk is over allTail, and the summary covers everything before
		// the cut. On a repeat, the previous cut (w.piFolded) is where the new
		// summary starts FROM — messages that survived the earlier compaction are
		// included in the next summarization pass as well, which is Pi's
		// "repeated compaction starts at the previous kept boundary" rule.
		cut := piFindCutPoint(allTail, keep, in.estimate)
		// Never cut BEFORE the previous boundary: that would re-summarize the
		// same prefix and lose nothing but cost a call. On a repeat the new cut
		// must be at least w.piFolded, and the summarized slice starts at 0 (the
		// previous summary already covers 0..piFolded, and passing it as
		// previousSummary lets the model extend rather than repeat).
		if w.piSummary != "" && cut.Index < w.piFolded {
			cut.Index = w.piFolded
		}
		// The new span to summarize is everything before the cut, but on a repeat
		// only the part NOT already covered by the previous summary is new — the
		// whole prefix is still passed so the model has the conversation, with the
		// previous summary as the thing to extend.
		//
		// The TASK is not in allTail (it is pinned separately as the first prompt
		// message), so it must be prepended here: a summarizer handed only tool
		// calls cannot say what the goal is and writes "no user request is
		// present" — measured in a live run, where the first compaction
		// summarised two tool messages and lost the task entirely.
		toSummarize := append([]llm.Message{task}, allTail[:cut.Index]...)
		summary, usage, err := in.Compact(context.Background(), toSummarize, w.piSummary, w.piReadFiles, w.piModifiedFiles)
		if err == nil && strings.TrimSpace(summary) != "" {
			body, modelRead, modelModified := piParseFileLists(summary)
			readFiles, modifiedFiles := piExtractFileOps(toSummarize)
			w.piReadFiles = piMergeUnique(w.piReadFiles, readFiles, modelRead)
			w.piModifiedFiles = piMergeUnique(w.piModifiedFiles, modifiedFiles, modelModified)
			w.piSummary = piRenderSummary(body, w.piReadFiles, w.piModifiedFiles)
			w.piFolded = cut.Index
			w.compactions++
			w.piUsage = addUsage(w.piUsage, usage)
		}
		// A failed summarization call FAILS OPEN: the previous summary (if any)
		// stays in place and the tail is whatever it was, exactly as the
		// structural path leaves the state when its distiller fails.
	}

	// Never let a stale boundary slice out of range (a reused Loop with a
	// shorter new transcript — e.g. a fresh task on the same workingMemory).
	if w.piFolded > len(allTail) {
		w.piFolded = len(allTail)
	}
	tail := allTail[w.piFolded:]
	var entries []string
	if w.piSummary != "" {
		entries = []string{w.piSummary}
	}

	// From here the shed order is the SAME as the structural path: the hard
	// ceiling must hold whatever the compactor left. The task and system base
	// are the floor and never shed.
	tailTrimmed := false
	projectedNow := func() int {
		return in.SystemTokens + tokensOfWith(assemble(task, entries, pinMsgs, tail), in.estimate)
	}
	fixedExcept := func(skipSummary bool) int {
		t := in.SystemTokens + in.estimate(in.Task) + tokensOfWith(tail, in.estimate) + tokensOfWith(pinMsgs, in.estimate)
		if !skipSummary {
			t += summaryTokens(entries, in.estimate)
		}
		return t
	}
	// (2) shrink the summary: one entry, so truncate it head/tail-with-marker.
	if projectedNow() > window && len(entries) == 1 {
		avail := window - fixedExcept(true) - in.estimate(summaryPrefix) - ceilSlack
		if t, _ := truncateToTokens(entries[0], avail); t != "" {
			entries[0] = t
		} else {
			entries = nil
		}
	}
	// (3) shrink the recent tail, oldest turn first.
	for projectedNow() > window && len(tail) > 0 {
		tail = tail[1:]
		tailTrimmed = true
	}
	// (4) truncate the trailing pins.
	for projectedNow() > window && len(pinMsgs) > 0 {
		pinMsgs = pinMsgs[:len(pinMsgs)-1]
	}

	out := assemble(task, entries, pinMsgs, tail)
	w.stats = MemoryStats{
		PinnedMessages:  len(pinMsgs),
		PromptTokens:    in.SystemTokens + tokensOfWith(out, in.estimate),
		WindowTokens:    window,
		Compactions:     w.compactions,
		SummaryTokens:   summaryTokens(entries, in.estimate),
		DroppedTurns:    w.piFolded,
		TrimmedTail:     tailTrimmed,
		MapBudget:       in.MapBudget,
		HotBudget:       hotBudget,
		Distilled:       w.distilled,
		DistillFailures: w.distillFailures,
	}
	return out, nil
}

// assemble lays out the per-request messages in prompt order, ASCENDING BY
// VOLATILITY: task (fixed for the run), the running-summary slot (changes only on
// a compaction), the append-only tail, then the pins — which are regenerated every
// single turn (the verify pin changes whenever verify output does, and the file pin
// is re-read from disk each turn).
//
// The pins used to sit above the tail. That put a guaranteed per-turn diff above
// the entire conversation, so a provider's prefix cache was cut at the top of the
// prompt and the whole history was re-prefilled every turn. Below the tail they sit
// immediately before the trailing repo map that (*Loop).act appends — the two
// volatile blocks together, at the end, where a cut costs only themselves.
//
// Position must not change the token math: Assemble's shed steps operate on totals,
// not indices (TestShedOrderUnchangedByPinPlacement pins that).
func assemble(task llm.Message, summaryEntries []string, pins, tail []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, 2+len(pins)+len(tail))
	out = append(out, task)
	if len(summaryEntries) > 0 {
		out = append(out, llm.Message{Role: llm.RoleUser, Content: summaryPrefix + strings.Join(summaryEntries, "\n")})
	}
	out = append(out, tail...)
	out = append(out, pins...)
	return out
}

// triggerTokens is the soft compaction trigger: compactTriggerFrac × window,
// then bounded by the absolute working-set cap (workingset.go).
//
// The fraction alone scales the trigger with the declared window, but the useful
// working set does not scale with it — so on a large window the fraction means
// "accumulate for thirty turns before shedding anything". capWorkingSet only ever
// lowers the result, so a window already tighter than the cap is untouched.
func triggerTokens(window int) int {
	return capWorkingSet(int(triggerFrac*float64(window)), window)
}

// summaryTokens is the token cost of the summary slot for the given entries
// (0 when there are none).
func summaryTokens(entries []string, est func(string) int) int {
	if len(entries) == 0 {
		return 0
	}
	return est(summaryPrefix + strings.Join(entries, "\n"))
}

// estimate sizes a string with the caller's estimator, falling back to the
// package default when none was supplied.
func (in MemoryInput) estimate(s string) int {
	if in.Estimate != nil {
		return in.Estimate(s)
	}
	return repomap.ApproxTokens(s)
}

// tokensOfWith sizes a message slice with the given estimator.
func tokensOfWith(msgs []llm.Message, est func(string) int) int {
	n := 0
	for _, m := range msgs {
		n += est(m.Content)
	}
	return n
}

func tokensOf(msgs []llm.Message) int {
	return tokensOfWith(msgs, repomap.ApproxTokens)
}

// verifyPin synthesizes the pinned last-verify message: the verify command, the
// pass/fail + exit code, and (on failure) the failing output verbatim — the one
// signal the loop trusts, kept whole so the model sees exactly what failed.
// Returns false when there is no verify signal yet.
func verifyPin(v VerifyResult, repeated bool, exercises []string, scopeNote string) (llm.Message, bool) {
	if v.Command == "" {
		return llm.Message{}, false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Last verify: %s\npassed=%t exit=%d", v.Command, v.Passed, v.ExitCode)
	if !v.Passed {
		// The reach verdict goes FIRST, above the failing output, because the output is
		// what makes the failure look actionable. This pin is re-sent every turn for the
		// rest of the run, so if it is silent about reach it is the most persistent
		// instruction kloo gives — and in the incident (baseline.go) it pointed at an
		// out-of-scope spec on 8 of 15 turns, long before any corrective spoke. Empty
		// note ⇒ byte-identical to the pin as it was.
		if scopeNote != "" {
			b.WriteString("\n")
			b.WriteString(scopeNote)
		}
		if repeated {
			// #4: the failure is IDENTICAL to last turn — the model's change had no
			// effect. Steer it off the repeat loop toward a different diagnosis.
			b.WriteString("\n⚠️ This is the SAME verify failure as your previous attempt — your last change did NOT fix it. Do not repeat the same edit; read the exact error below, inspect the relevant file/schema, and try a DIFFERENT fix.")
			// Name the OTHER files the failing test exercises. Measured on kloo-bench
			// A16 and A33, both lost the same way: kloo kept editing the file it was
			// already in (A16: service.ts five times, two of them identical, three
			// no-ops) while the change the test actually needed lived elsewhere — a
			// SQL join in A16, a resolver in A33. grok passed both with a three-file
			// change. "Try a different fix" is the wrong advice when what is needed is
			// a different FILE.
			if len(exercises) > 0 {
				b.WriteString("\nIf the same assertion keeps failing after you edit the same file, the cause is " +
					"probably NOT in that file. The failing test also exercises:\n  - " +
					strings.Join(exercises, "\n  - "))
			}
		}
		if out := strings.TrimSpace(v.Stdout + "\n" + v.Stderr); out != "" {
			b.WriteString("\n")
			b.WriteString(out)
		}
	}
	return llm.Message{Role: llm.RoleUser, Content: b.String()}, true
}

// filePin synthesizes the current-file pin from the FRESH on-disk content
// (re-read this turn through the jail), never the stale transcript copy. Returns
// false when no file is under edit. The body is re-read next turn, so truncating
// it under budget pressure is recoverable (§2.4 shed order, step 4).
func filePin(path, fresh, anchor string) (llm.Message, bool) {
	if path == "" || fresh == "" {
		return llm.Message{}, false
	}
	body := fresh
	note := ""
	if w, n, windowed := pinWindowOf(fresh, anchor); windowed {
		body, note = w, n
	}
	return llm.Message{
		Role:    llm.RoleUser,
		Content: "Current file under edit (re-read fresh from disk): " + path + note + "\n" + body,
	}, true
}

// pinMaxLines bounds the file pin.
//
// The pin is re-sent in FULL on every single turn, so its size is a per-turn tax
// for the rest of the run. Measured on kloo-bench C66, whose file under edit is
// ~1,770 lines: the per-step prompt sat at 22-24k tokens from the moment that file
// came under edit, and the run's cumulative total passed 900k by step 30. That is
// the most likely explanation for kloo running ~2x longer than grok on cases both
// pass, and on a case that dies to the clock it is the difference itself.
//
// ON BY DEFAULT since v0.37. It shipped opt-in (KLOO_PIN_WINDOW=1) because the pin
// is load-bearing for edit correctness and narrowing it had not been benched. But
// the pin is also the single largest per-turn cost in the prompt, and the window is
// centred on the last edit and always says what it withheld and how to see the
// rest — so the default is now the bounded pin, and KLOO_PIN_WINDOW=0 restores the
// whole-file pin for anyone who wants the old behaviour.
const pinMaxLines = 600

// pinWindowOf returns the slice of a long file worth pinning: a window centred on
// the most recent edit, since that is the region the model is working in. Without
// an anchor it keeps the head, which is where imports and declarations live.
//
// It always reports what it withheld. A silently truncated file is a correctness
// hazard — the model would believe it had seen the whole thing and write an edit
// against a function it never read.
func pinWindowOf(fresh, anchor string) (body, note string, windowed bool) {
	if !pinWindowOn() {
		return "", "", false
	}
	lines := strings.Split(fresh, "\n")
	if len(lines) <= pinMaxLines {
		return "", "", false
	}
	centre := 0
	if a := firstAnchorLine(lines, anchor); a >= 0 {
		centre = a
	}
	start := centre - pinMaxLines/2
	if start < 0 {
		start = 0
	}
	end := start + pinMaxLines
	if end > len(lines) {
		end, start = len(lines), len(lines)-pinMaxLines
	}
	return strings.Join(lines[start:end], "\n"),
		fmt.Sprintf(" — showing lines %d-%d of %d (the region around your last edit; read_file with an offset for the rest)",
			start+1, end, len(lines)), true
}

// pinWindowOn reports whether the file pin is bounded. On unless explicitly
// disabled: KLOO_PIN_WINDOW=0/false/no/off restores the whole-file pin.
func pinWindowOn() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("KLOO_PIN_WINDOW"))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// firstAnchorLine locates the most recent edit inside the re-read file. The anchor
// is matched one line at a time so a multi-line SEARCH block still finds its spot
// after the replacement changed the surrounding text. -1 when it cannot be placed.
func firstAnchorLine(lines []string, anchor string) int {
	for _, a := range strings.Split(anchor, "\n") {
		a = strings.TrimSpace(a)
		if len(a) < 12 { // too short to identify a location
			continue
		}
		for i, l := range lines {
			if strings.Contains(l, a) {
				return i
			}
		}
	}
	return -1
}

// recentTail returns the transcript after the task message, verbatim and in order.
// It is a pure function of convo — and must stay one: the tail is append-only, so a
// message that was sent once appears in every later prompt until the compactor
// legitimately folds it into the summary.
//
// It used to take editPath and drop any already-sent read-dump of the file now
// under edit, on the theory that the file pin carries it fresh anyway. That saving
// was real but small, and it was paid for at a terrible rate: removing a message
// from the MIDDLE of the prompt invalidates the provider's cache from that point
// down, so a few hundred saved tokens cost a re-prefill of the entire conversation
// below them — and the deletion re-appeared and re-vanished as the edit path moved,
// cutting the prefix at a different place each turn. If a duplicate dump ever does
// hurt the window, the compactor folds it (it already summarizes the cold middle);
// the hot tail is never rewritten retroactively.
func recentTail(convo []llm.Message) []llm.Message {
	if len(convo) <= 1 {
		return nil
	}
	out := make([]llm.Message, 0, len(convo)-1)
	out = append(out, convo[1:]...)
	return out
}

// argString extracts a string field from a tool call's JSON arguments ("" when
// absent or unparsable).
func argString(arguments, key string) string {
	if arguments == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(arguments), &m); err != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// keepTailWithin keeps the newest tail messages whose cumulative tokens fit
// budget (most recent nearest the end). It returns the kept slice and whether
// any message was dropped to fit.
func keepTailWithin(tail []llm.Message, budget int) ([]llm.Message, bool) {
	if budget <= 0 {
		return nil, len(tail) > 0
	}
	used, start := 0, len(tail)
	for i := len(tail) - 1; i >= 0; i-- {
		t := repomap.ApproxTokens(tail[i].Content)
		if used+t > budget {
			break
		}
		used += t
		start = i
	}
	return tail[start:], start > 0
}

// summarizeCold turns the cold middle into running-summary entries by structural
// extraction (overview §3: keep diffs + verify/exit outcomes verbatim; drop raw
// file dumps and stale prose) — NO LLM call. Each kept item is bounded by
// perItemCap (a larger one is truncated head/tail-with-marker, never dropped).
func summarizeCold(cold []llm.Message, perItemCap int) []string {
	entries := []string{}
	lastReadPath := ""
	for _, m := range cold {
		if m.Role == llm.RoleAssistant {
			if len(m.ToolCalls) == 0 {
				continue // stale assistant prose: dropped
			}
			for _, tc := range m.ToolCalls {
				switch tc.Function.Name {
				case tools.NameEditFile, tools.NameWriteFile:
					// Applied diff/content — kept verbatim (the actionable record).
					entries = append(entries, capEntry(editSigFromArgs(tc.Function.Name, tc.Function.Arguments), perItemCap))
				case tools.NameRunCommand:
					if cmd := argString(tc.Function.Arguments, "command"); cmd != "" {
						entries = append(entries, capEntry("$ "+cmd, perItemCap))
					}
				case tools.NameReadFile:
					lastReadPath = argString(tc.Function.Arguments, "path") // the dump follows
				}
			}
			continue
		}
		// User observation.
		if isReadDump(m.Content) {
			// Raw file-read dump → one-line stub; the file is re-read from disk on
			// demand, never stored as truth (overview §3/§8).
			entries = append(entries, readStub(lastReadPath, m.Content))
			lastReadPath = ""
			continue
		}
		// Other results — run_command exit lines, verify-fail tails, small tool
		// outputs — kept verbatim up to the cap.
		if s := strings.TrimSpace(m.Content); s != "" {
			entries = append(entries, capEntry(s, perItemCap))
		}
	}
	return entries
}

// editSigFromArgs renders an applied edit's signature from a tool call's JSON
// args (path + diff/content), mirroring loop.go's editSignature for the summary.
func editSigFromArgs(name, arguments string) string {
	path := argString(arguments, "path")
	switch name {
	case tools.NameEditFile:
		return "edit_file " + path + "\n" + argString(arguments, "diff")
	case tools.NameWriteFile:
		return "write_file " + path + "\n" + argString(arguments, "content")
	default:
		return name + " " + path
	}
}

// isReadDump reports whether content is a read_file observation (produced by the
// loop's observation() renderer), so it can be stubbed instead of stored.
func isReadDump(content string) bool {
	return strings.HasPrefix(content, "tool "+tools.NameReadFile+" result:")
}

// readStub is the one-line replacement for a file-read dump.
func readStub(path, content string) string {
	if path == "" {
		path = "(unknown)"
	}
	lines := strings.Count(content, "\n") + 1
	return fmt.Sprintf("[read %s: %d lines, re-read on demand]", path, lines)
}

// capEntry bounds a summary entry at capTok tokens, truncating head/tail-with-
// marker when it is larger (never dropping it).
func capEntry(s string, capTok int) string {
	t, _ := truncateToTokens(s, capTok)
	if t == "" {
		return s // cap too small to truncate meaningfully; the shed phase bounds the whole
	}
	return t
}

// truncateToTokens shortens s to ≤ capTok tokens, preserving the HEAD and TAIL
// and eliding the middle with an explicit marker (so a diff/verify tail's
// actionable ends survive). It returns (result, truncated). capTok ≤ 0 fully
// elides (returns ""). A string already within the cap is returned unchanged.
func truncateToTokens(s string, capTok int) (string, bool) {
	if capTok <= 0 {
		return "", true
	}
	if repomap.ApproxTokens(s) <= capTok {
		return s, false
	}
	elided := repomap.ApproxTokens(s) - capTok
	marker := fmt.Sprintf("\n… [truncated ~%d tokens; re-run verify / re-read on demand] …\n", elided)
	bodyTok := capTok - repomap.ApproxTokens(marker)
	if bodyTok < 2 {
		if repomap.ApproxTokens(marker) <= capTok {
			return marker, true // no room for head+tail; a bare marker still fits
		}
		return "", true
	}
	bodyChars := bodyTok * 4
	if bodyChars >= len(s) {
		return s, false
	}
	head, tail := bodyChars/2, bodyChars-bodyChars/2
	out := s[:head] + marker + s[len(s)-tail:]
	for repomap.ApproxTokens(out) > capTok && head > 0 {
		head -= 8
		tail -= 8
		if head < 0 {
			head = 0
		}
		if tail < 0 {
			tail = 0
		}
		out = s[:head] + marker + s[len(s)-tail:]
	}
	return out, true
}
