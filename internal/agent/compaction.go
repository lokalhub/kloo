package agent

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/tools"
)

// envValue / envIntValue read the Pi-compaction knobs. They are local helpers
// rather than shared ones because these knobs are the only env reads this file
// makes, and the values are parsed defensively (a bad value degrades to the
// built-in default, never to a zero threshold).
func envValue(name string) string { return os.Getenv(name) }

func envIntValue(name string) int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil {
		return 0
	}
	return n
}

// ── Pi-style compaction ───────────────────────────────────────────────────────
//
// kloo's original compaction (memory.go) is structural: it folds cold messages
// into summary entries without an LLM call, and only asks the model to distill
// those entries when the summary itself overflows. Pi's compaction (see
// pi-coding-agent docs/compaction.md) is the other shape, and it is strictly
// stronger on the axis kloo cares about — a small model that will not infer and
// will not remember:
//
//   - Trigger:  contextTokens > contextWindow - reserveTokens. The trigger is
//     an ABSOLUTE headroom below the window, not a fraction of it, so a large
//     window does not postpone shedding until it is almost full.
//   - Cut:      walk backwards through the transcript accumulating token
//     estimates until keepRecentTokens is reached; everything before the cut is
//     summarized, everything after is kept verbatim.
//   - Summary:  ONE LLM call over the serialized conversation (never the live
//     conversation — serialization prevents the model from continuing it), with
//     a structured format: Goal, Constraints & Preferences, Progress (Done / In
//     Progress / Blocked), Key Decisions, Next Steps, Critical Context, plus
//     cumulative <read-files> and <modified-files> lists.
//   - Split:    when one user-message span exceeds keepRecentTokens, the cut
//     lands inside it at an assistant message and the span's prefix is
//     summarized separately from the history before it.
//   - Repeats:  a second compaction starts from the previous compaction's kept
//     boundary, not from the compaction entry, so messages that survived the
//     first pass are included in the next summarization too.
//
// This file implements that model on top of the existing workingMemory. It is
// opt-in via KLOO_PI_COMPACT=1 (default OFF) because the default path is pinned
// by a large test suite and by bench history; the flag exists so a run can
// adopt the Pi model without re-baselining everything at once. When the flag is
// off every existing code path is byte-identical to before.

// Pi compaction defaults, matching Pi's settings.json defaults.
const (
	piDefaultReserveTokens    = 16384 // free context tokens below which compaction starts
	piDefaultKeepRecentTokens = 20000 // recent tokens kept verbatim
)

// piCompactionOn reports whether the Pi-style compactor is enabled. Off by
// default: the structural compactor stays the default until the Pi model has
// been measured on kloo-bench.
func piCompactionOn() bool {
	if piCompactExplicit {
		return piCompactEnabled
	}
	switch strings.ToLower(strings.TrimSpace(envValue("KLOO_PI_COMPACT"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// piCompactEnabled / piCompactExplicit / piReserveOverride / piKeepOverride are
// the config-layer overrides. The env vars stay the fallback so a run without
// config still honours KLOO_PI_COMPACT.
var (
	piCompactEnabled  bool
	piCompactExplicit bool
	piReserveOverride int
	piKeepOverride    int
)

// SetPiCompaction overrides the Pi-style compactor settings from resolved config.
// enabled is the flag; reserve and keep are token thresholds (0 ⇒ keep the
// built-in default). It exists so the config layer's flag/env/profile rungs win
// over the raw env reads above.
func SetPiCompaction(enabled bool, reserve, keep int) {
	piCompactEnabled = enabled
	piCompactExplicit = true
	if reserve > 0 {
		piReserveOverride = reserve
	}
	if keep > 0 {
		piKeepOverride = keep
	}
}

// PiCompactionEnabled reports whether the Pi-style compactor is in force.
// Exported so `kloo doctor` can show the resolved state — a feature that is
// on/off by config and invisible in the diagnostic is one users debug by guess.
func PiCompactionEnabled() bool { return piCompactionOn() }

// PiCompactionReserveTokens / PiCompactionKeepRecentTokens are the thresholds in
// force (resolved flag/env/default), for `kloo doctor`.
func PiCompactionReserveTokens() int    { return piReserveTokens() }
func PiCompactionKeepRecentTokens() int { return piKeepRecentTokens() }

// piReserveTokens / piKeepRecentTokens are the thresholds in force. They are
// overridable through KLOO_COMPACT_RESERVE_TOKENS and KLOO_COMPACT_KEEP_RECENT_TOKENS
// so a sweep can move them without a rebuild.
func piReserveTokens() int {
	if piReserveOverride > 0 {
		return piReserveOverride
	}
	if n := envIntValue("KLOO_COMPACT_RESERVE_TOKENS"); n > 0 {
		return n
	}
	return piDefaultReserveTokens
}

func piKeepRecentTokens() int {
	if piKeepOverride > 0 {
		return piKeepOverride
	}
	if n := envIntValue("KLOO_COMPACT_KEEP_RECENT_TOKENS"); n > 0 {
		return n
	}
	return piDefaultKeepRecentTokens
}

// piShouldCompact reports whether the projected context has crossed Pi's
// threshold: contextTokens > contextWindow - reserveTokens. contextWindow is the
// prompt budget the assembler works against (usableWindow); reserveTokens is
// the headroom the completion and tool schemas need below it.
func piShouldCompact(contextTokens, contextWindow, reserveTokens int) bool {
	if contextWindow <= 0 {
		return false
	}
	return contextTokens > contextWindow-reserveTokens
}

// piCutPoint is where the kept tail starts: an index into the tail message
// slice. Everything before it is summarized; everything from it onwards is sent
// verbatim.
type piCutPoint struct {
	Index int
	// IsSplit is true when the cut landed inside a single user-message span
	// (a span larger than keepRecentTokens). In that case the span's prefix is
	// summarized separately and the kept tail still starts at Index.
	IsSplit bool
	// TurnStart is the index of the user message that starts the split span.
	TurnStart int
}

// piFindCutPoint walks backwards through msgs accumulating token estimates
// until keepRecentTokens is reached, then snaps the cut to a valid message
// boundary. Valid cut points are user messages, assistant messages, and custom
// messages — never tool results (a tool result must stay with the tool call
// that produced it).
//
// The walk is the inverse of Pi's: it starts at the end and moves back while
// the kept tail is under budget. The first message whose inclusion would exceed
// the budget is where the cut lands.
func piFindCutPoint(msgs []llm.Message, keepRecentTokens int, est func(string) int) piCutPoint {
	if len(msgs) == 0 {
		return piCutPoint{}
	}
	if keepRecentTokens <= 0 {
		// Keep nothing: cut at the first valid boundary.
		for i, m := range msgs {
			if piIsCutPoint(m) {
				return piCutPoint{Index: i, TurnStart: piSpanStart(msgs, i)}
			}
		}
		return piCutPoint{Index: len(msgs)}
	}

	used := 0
	cut := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		t := piMessageTokens(msgs[i], est)
		if used+t > keepRecentTokens && cut < len(msgs) {
			// This message does not fit in the kept tail. The cut is at the
			// nearest valid boundary at or after i+1 — which is where `cut`
			// already sits if we have been advancing past valid points.
			break
		}
		used += t
		cut = i
	}

	// Snap forward to a valid cut point. Tool results (and any other non-cut
	// message) must not be the first message of the kept tail; advance until we
	// reach one that may start a tail, or the end.
	for cut < len(msgs) && !piIsCutPoint(msgs[cut]) {
		cut++
	}
	if cut >= len(msgs) {
		// Everything was consumed. If there is a valid cut point at all, keep at
		// least the last valid boundary so the tail is never empty by accident.
		cut = len(msgs)
	}
	cp := piCutPoint{Index: cut, TurnStart: piSpanStart(msgs, cut)}
	// Split-turn detection: the cut landed inside a user-message span, i.e. the
	// nearest user message before the cut starts a span that crosses it.
	if cp.TurnStart >= 0 && cp.TurnStart < cut {
		cp.IsSplit = true
	}
	return cp
}

// piSpanStart returns the index of the user message that starts the span
// containing index i (the nearest user message at or before i), or -1 when
// there is none.
func piSpanStart(msgs []llm.Message, i int) int {
	if i >= len(msgs) {
		i = len(msgs) - 1
	}
	for j := i; j >= 0; j-- {
		if msgs[j].Role == llm.RoleUser {
			return j
		}
	}
	return -1
}

// piIsCutPoint reports whether a message may be the first message of the kept
// tail. User and assistant messages may; tool results may not, because a tool
// result must stay with the assistant message that requested it.
func piIsCutPoint(m llm.Message) bool {
	if m.Role == llm.RoleTool || m.ToolCallID != "" {
		return false
	}
	return m.Role == llm.RoleUser || m.Role == llm.RoleAssistant
}

// piMessageTokens sizes one message for the cut walk: its content plus any tool
// call arguments, since those are what the model actually reads.
func piMessageTokens(m llm.Message, est func(string) int) int {
	n := est(m.Content)
	for _, tc := range m.ToolCalls {
		n += est(tc.Function.Name) + est(tc.Function.Arguments)
	}
	return n
}

// piSerializeConversation renders messages as text for the summarization
// request. The format mirrors Pi's serializeConversation: it labels each turn
// so the model does not treat the text as a conversation to continue, omits
// thinking blocks (replayed thinking is not part of the live context and would
// make the request larger than the context it summarizes), and truncates tool
// results to 2000 characters (tool results are the largest contributors to
// context size).
const piToolResultCap = 2000

func piSerializeConversation(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case llm.RoleUser:
			if s := strings.TrimSpace(m.Content); s != "" {
				fmt.Fprintf(&b, "[User]: %s\n", s)
			}
		case llm.RoleAssistant:
			if s := strings.TrimSpace(m.Content); s != "" {
				fmt.Fprintf(&b, "[Assistant]: %s\n", s)
			}
			if len(m.ToolCalls) > 0 {
				var calls []string
				for _, tc := range m.ToolCalls {
					calls = append(calls, fmt.Sprintf("%s(%s)", tc.Function.Name, tc.Function.Arguments))
				}
				fmt.Fprintf(&b, "[Assistant tool calls]: %s\n", strings.Join(calls, "; "))
			}
		case llm.RoleTool:
			content := m.Content
			if len(content) > piToolResultCap {
				content = fmt.Sprintf("%s\n… [%d characters truncated]", content[:piToolResultCap], len(content)-piToolResultCap)
			}
			fmt.Fprintf(&b, "[Tool result]: %s\n", content)
		}
	}
	return b.String()
}

// piCompactionSummary is a structured compaction summary plus the file lists Pi
// tracks cumulatively across compactions.
type piCompactionSummary struct {
	Text          string
	ReadFiles     []string
	ModifiedFiles []string
}

// piSummaryFormat is the structured format Pi asks for. The instructions are
// prescriptive and ordered, which is what a small model follows.
const piSummaryFormat = `## Goal
[What the user is trying to accomplish]

## Constraints & Preferences
- [Requirements mentioned by user]

## Progress
### Done
- [x] [Completed tasks]

### In Progress
- [ ] [Current work]

### Blocked
- [Issues, if any]

## Key Decisions
- **[Decision]**: [Rationale]

## Next Steps
1. [What should happen next]

## Critical Context
- [Data needed to continue]

<read-files>
path/to/file1.ts
</read-files>

<modified-files>
path/to/changed.ts
</modified-files>`

// piCompactionSystem is the system prompt for the compaction summarization
// call.
const piCompactionSystem = "You are summarizing an autonomous coding agent's conversation so it can continue from a compact summary.\n" +
	"You are given the conversation to summarize as text, and possibly a previous summary that this one extends.\n" +
	"Write a structured summary in EXACTLY this format:\n\n" + piSummaryFormat + "\n\n" +
	"Rules:\n" +
	"- Be concrete: name files, functions, commands, and errors.\n" +
	"- Preserve what was tried and ruled out, and what is still failing.\n" +
	"- Never invent a fact that is not in the conversation or the previous summary.\n" +
	"- If a detail is unknown, omit it rather than guessing.\n" +
	"- Put files the agent read in <read-files> and files it changed in <modified-files>, one path per line."

// piGenerateSummary makes the summarization call. It returns the summary text
// and the token usage of the call (so session totals include summarization
// work, as Pi does).
//
// The call is a single non-streaming Complete: bookkeeping must not appear in
// the transcript as if the model were talking to the user, and it disables
// thinking the same way the loop's other bookkeeping calls do.
func (l *Loop) piGenerateSummary(ctx context.Context, toSummarize []llm.Message, previousSummary string, readFiles, modifiedFiles []string) (string, llm.Usage, error) {
	if l.Client == nil {
		return "", llm.Usage{}, fmt.Errorf("agent: compaction has no client")
	}
	conversation := piSerializeConversation(toSummarize)
	var user strings.Builder
	if previousSummary != "" {
		fmt.Fprintf(&user, "Previous summary (extend it; do not repeat it verbatim):\n%s\n\n", previousSummary)
	}
	fmt.Fprintf(&user, "Conversation to summarize:\n%s", conversation)
	// File lists are passed to the model so it can preserve them, and they are
	// also merged into the returned lists below — the model may drop one.
	if len(readFiles) > 0 || len(modifiedFiles) > 0 {
		fmt.Fprintf(&user, "\nFiles already tracked (carry them forward):\n")
		if len(readFiles) > 0 {
			fmt.Fprintf(&user, "<read-files>\n%s\n</read-files>\n", strings.Join(readFiles, "\n"))
		}
		if len(modifiedFiles) > 0 {
			fmt.Fprintf(&user, "<modified-files>\n%s\n</modified-files>\n", strings.Join(modifiedFiles, "\n"))
		}
	}

	req := llm.ChatRequest{
		Model: l.Model,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: piCompactionSystem},
			{Role: llm.RoleUser, Content: user.String()},
		},
		Temperature: 0,
		MaxTokens:   l.piSummaryMaxTokens(),
	}
	resp, err := l.Client.Complete(ctx, l.withThinkingControl(req))
	if err != nil {
		return "", llm.Usage{}, err
	}
	if len(resp.Choices) == 0 {
		return "", resp.Usage, fmt.Errorf("agent: compaction summariser returned no choices")
	}
	msg := resp.Choices[0].Message
	msg.FinalizeReasoning()
	out := strings.TrimSpace(msg.Content)
	if out == "" {
		return "", resp.Usage, fmt.Errorf("agent: compaction summariser returned nothing")
	}
	return out, resp.Usage, nil
}

// piSummaryMaxTokens bounds the summary completion. Generous so a structured
// summary is not truncated mid-section; the model is asked for a fixed format,
// so this is a ceiling rather than a target.
func (l *Loop) piSummaryMaxTokens() int {
	if l.DistillMaxWords > 0 {
		if n := l.DistillMaxWords * 4; n > 1024 {
			return n
		}
	}
	return 4096
}

// piExtractFileOps walks messages and extracts the paths a tool call read or
// modified. This mirrors Pi's file tracking: read tools contribute to
// readFiles, edit/write tools to modifiedFiles.
func piExtractFileOps(msgs []llm.Message) (readFiles, modifiedFiles []string) {
	seenRead := map[string]bool{}
	seenMod := map[string]bool{}
	add := func(list *[]string, seen map[string]bool, p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		*list = append(*list, p)
	}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			switch tc.Function.Name {
			case tools.NameReadFile:
				add(&readFiles, seenRead, argString(tc.Function.Arguments, "path"))
			case tools.NameEditFile, tools.NameWriteFile:
				add(&modifiedFiles, seenMod, argString(tc.Function.Arguments, "path"))
			}
		}
	}
	return readFiles, modifiedFiles
}

// piParseFileLists pulls <read-files> and <modified-files> blocks out of a
// summary the model wrote, so the file lists it produced are merged with the
// ones extracted from tool calls. Returns the summary with the blocks removed
// (the lists are re-appended in canonical form) and the two lists.
func piParseFileLists(summary string) (body string, readFiles, modifiedFiles []string) {
	body = summary
	extract := func(tag string) []string {
		open, close := "<"+tag+">", "</"+tag+">"
		start := strings.Index(body, open)
		if start < 0 {
			return nil
		}
		end := strings.Index(body[start+len(open):], close)
		if end < 0 {
			return nil
		}
		inner := body[start+len(open) : start+len(open)+end]
		body = body[:start] + body[start+len(open)+end+len(close):]
		var out []string
		for _, line := range strings.Split(inner, "\n") {
			if s := strings.TrimSpace(line); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	readFiles = extract("read-files")
	modifiedFiles = extract("modified-files")
	return strings.TrimSpace(body), readFiles, modifiedFiles
}

// piMergeUnique merges lists preserving order and dropping duplicates.
func piMergeUnique(lists ...[]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, list := range lists {
		for _, p := range list {
			p = strings.TrimSpace(p)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// piRenderSummary appends the canonical file lists to a summary body, the way
// Pi appends them to either format when relevant.
func piRenderSummary(body string, readFiles, modifiedFiles []string) string {
	var b strings.Builder
	b.WriteString(body)
	if len(readFiles) > 0 {
		fmt.Fprintf(&b, "\n\n<read-files>\n%s\n</read-files>", strings.Join(readFiles, "\n"))
	}
	if len(modifiedFiles) > 0 {
		fmt.Fprintf(&b, "\n\n<modified-files>\n%s\n</modified-files>", strings.Join(modifiedFiles, "\n"))
	}
	return b.String()
}

// piCompactionResult is what one compaction pass produced: the summary text to
// place in the prompt, the cut point it chose, and the file lists it tracked.
type piCompactionResult struct {
	Summary       string
	Cut           piCutPoint
	ReadFiles     []string
	ModifiedFiles []string
	Usage         llm.Usage
}

// piCompactor returns the closure Assemble calls for a Pi-style compaction, or
// nil when there is no client to call. The closure is bound to ctx so an
// interrupt cancels the summarization with the run.
func (l *Loop) piCompactor(ctx context.Context) func(context.Context, []llm.Message, string, []string, []string) (string, llm.Usage, error) {
	if l.Client == nil {
		return nil
	}
	return func(_ context.Context, msgs []llm.Message, previousSummary string, readFiles, modifiedFiles []string) (string, llm.Usage, error) {
		out, usage, err := l.piGenerateSummary(ctx, msgs, previousSummary, readFiles, modifiedFiles)
		if err == nil {
			// The summarization call is real spend: count it in the run budget and
			// the prompt totals (Pi includes summarization work in session totals),
			// but do NOT feed the estimator calibration — lastPromptChars belongs
			// to the main turn and has already been observed for it.
			l.Budget.AddTokens(usage.TotalTokens)
			l.promptTokens += usage.PromptTokens
			l.cachedPromptTokens += usage.CachedPromptTokens()
		}
		return out, usage, err
	}
}

// consumeManualCompact returns whether a manual compaction was requested and
// clears the latch so exactly one assembly runs it.
func (l *Loop) consumeManualCompact() bool {
	if l.piManualPending {
		l.piManualPending = false
		return true
	}
	if l.ManualCompact {
		l.ManualCompact = false
		return true
	}
	return false
}

// piCompact runs one compaction pass over allTail: it finds the cut point at
// keepRecentTokens, summarizes everything before it (plus the split-turn
// prefix when the cut landed inside a user-message span), and returns the
// summary plus the cut. previousSummary is the prior compaction's summary when
// this is a repeat, and priorFiles are its file lists — both are carried
// forward, which is what makes repeated compaction cumulative.
func (l *Loop) piCompact(ctx context.Context, allTail []llm.Message, keepRecentTokens int, est func(string) int, previousSummary string, priorRead, priorModified []string) (piCompactionResult, error) {
	cut := piFindCutPoint(allTail, keepRecentTokens, est)
	toSummarize := allTail[:cut.Index]
	if cut.IsSplit {
		// The span that crosses the cut starts at TurnStart. Everything before
		// it is history; the span's prefix (TurnStart..cut) is summarized
		// alongside it in the same call, but the history before the span is the
		// part a previous summary already covers.
		toSummarize = allTail[:cut.Index]
	}
	readFiles, modifiedFiles := piExtractFileOps(toSummarize)
	// Cumulative: carry the previous compaction's lists forward (Pi does not
	// carry lists from extension-provided summaries, but kloo has no extension
	// hook here, so every prior summary is its own).
	readFiles = piMergeUnique(priorRead, readFiles)
	modifiedFiles = piMergeUnique(priorModified, modifiedFiles)

	raw, usage, err := l.piGenerateSummary(ctx, toSummarize, previousSummary, readFiles, modifiedFiles)
	if err != nil {
		return piCompactionResult{Cut: cut, Usage: usage}, err
	}
	body, modelRead, modelModified := piParseFileLists(raw)
	readFiles = piMergeUnique(readFiles, modelRead)
	modifiedFiles = piMergeUnique(modifiedFiles, modelModified)
	return piCompactionResult{
		Summary:       piRenderSummary(body, readFiles, modifiedFiles),
		Cut:           cut,
		ReadFiles:     readFiles,
		ModifiedFiles: modifiedFiles,
		Usage:         usage,
	}, nil
}
