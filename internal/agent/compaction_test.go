package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/tools"
)

// ── Pi-style compaction tests ─────────────────────────────────────────────────
//
// These pin the properties the Pi compaction model (docs/compaction.md) brings
// that kloo's structural fold did not have: an absolute reserve-token trigger,
// a keepRecentTokens cut point that never lands on a tool result, a structured
// summary request that serializes the conversation as text, cumulative file
// tracking across repeated compactions, and fail-open behavior when the
// summarization call fails.

// piTestTail builds a transcript of n (assistant call, user observation) pairs
// with ~tokensEach tokens per message, so the token math is predictable.
func piTestTail(n, tokensEach int) []llm.Message {
	msgs := make([]llm.Message, 0, n*2)
	for i := 0; i < n; i++ {
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, Content: fmt.Sprintf("assistant turn %d %s", i, strings.Repeat("a ", tokensEach))},
			llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf("observation %d %s", i, strings.Repeat("o ", tokensEach))},
		)
	}
	return msgs
}

func TestPiShouldCompactThreshold(t *testing.T) {
	// contextTokens > contextWindow - reserveTokens.
	cases := []struct {
		name    string
		context int
		window  int
		reserve int
		want    bool
	}{
		{"under threshold", 8000, 32768, 16384, false},
		{"at threshold", 16384, 32768, 16384, false},
		{"above threshold", 16385, 32768, 16384, true},
		{"zero window", 100, 0, 16384, false},
		{"tiny window always compacts", 100, 1000, 16384, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := piShouldCompact(tc.context, tc.window, tc.reserve); got != tc.want {
				t.Errorf("piShouldCompact(%d, %d, %d) = %v, want %v", tc.context, tc.window, tc.reserve, got, tc.want)
			}
		})
	}
}

func TestPiFindCutPointKeepsRecentTokens(t *testing.T) {
	msgs := piTestTail(20, 100) // ~200 tokens per pair, 4000 total
	est := func(s string) int { return len(s) / 4 }

	cp := piFindCutPoint(msgs, 1000, est)
	if cp.Index <= 0 || cp.Index >= len(msgs) {
		t.Fatalf("cut = %d, want a boundary inside the transcript", cp.Index)
	}
	kept := tokensOfWith(msgs[cp.Index:], est)
	if kept > 1000 {
		t.Errorf("kept tail = %d tokens, want <= 1000", kept)
	}
	// The cut must be a valid cut point (never a tool result).
	if !piIsCutPoint(msgs[cp.Index]) {
		t.Errorf("cut landed on a non-cut-point message: role=%q", msgs[cp.Index].Role)
	}
}

func TestPiCutPointNeverLandsOnToolResult(t *testing.T) {
	// A transcript whose messages around the budget boundary are tool results.
	msgs := []llm.Message{
		{Role: llm.RoleAssistant, Content: "read the file", ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: tools.NameReadFile, Arguments: `{"path":"a.go"}`}}}},
		{Role: llm.RoleTool, ToolCallID: "1", Content: strings.Repeat("line ", 400)},
		{Role: llm.RoleAssistant, Content: "edited", ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: tools.NameEditFile, Arguments: `{"path":"a.go","diff":"-a\n+b"}`}}}},
		{Role: llm.RoleTool, ToolCallID: "2", Content: "ok"},
	}
	est := func(s string) int { return len(s) / 4 }
	for keep := 1; keep < 2000; keep += 137 {
		cp := piFindCutPoint(msgs, keep, est)
		if cp.Index < len(msgs) && !piIsCutPoint(msgs[cp.Index]) {
			t.Fatalf("keep=%d: cut landed on tool result at %d", keep, cp.Index)
		}
	}
}

func TestPiSerializeConversation(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "fix the bug"},
		{Role: llm.RoleAssistant, Content: "reading", ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: tools.NameReadFile, Arguments: `{"path":"a.go"}`}}}},
		{Role: llm.RoleTool, Content: strings.Repeat("x", 3000)},
		{Role: llm.RoleAssistant, Content: "done"},
	}
	out := piSerializeConversation(msgs)
	for _, want := range []string{"[User]: fix the bug", "[Assistant]: reading", "[Assistant tool calls]: read_file(", "[Tool result]:", "[Assistant]: done"} {
		if !strings.Contains(out, want) {
			t.Errorf("serialized conversation missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "characters truncated") {
		t.Errorf("long tool result was not truncated: %s", out[:min(len(out), 300)])
	}
}

func TestPiExtractFileOps(t *testing.T) {
	args := func(p string) string { b, _ := json.Marshal(map[string]string{"path": p}); return string(b) }
	msgs := []llm.Message{
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{Function: llm.FunctionCall{Name: tools.NameReadFile, Arguments: args("a.go")}},
			{Function: llm.FunctionCall{Name: tools.NameReadFile, Arguments: args("b.go")}},
			{Function: llm.FunctionCall{Name: tools.NameReadFile, Arguments: args("a.go")}},
			{Function: llm.FunctionCall{Name: tools.NameEditFile, Arguments: args("c.go")}},
			{Function: llm.FunctionCall{Name: tools.NameWriteFile, Arguments: args("d.go")}},
		}},
	}
	read, modified := piExtractFileOps(msgs)
	if got := strings.Join(read, ","); got != "a.go,b.go" {
		t.Errorf("read files = %q, want a.go,b.go", got)
	}
	if got := strings.Join(modified, ","); got != "c.go,d.go" {
		t.Errorf("modified files = %q, want c.go,d.go", got)
	}
}

func TestPiParseFileLists(t *testing.T) {
	summary := "## Goal\nDo the thing\n\n<read-files>\na.go\nb.go\n</read-files>\n\n<modified-files>\nc.go\n</modified-files>"
	body, read, modified := piParseFileLists(summary)
	if !strings.Contains(body, "## Goal") {
		t.Errorf("body lost the summary text: %q", body)
	}
	if strings.Contains(body, "<read-files>") {
		t.Errorf("file blocks were not removed from the body: %q", body)
	}
	if strings.Join(read, ",") != "a.go,b.go" {
		t.Errorf("read = %v", read)
	}
	if strings.Join(modified, ",") != "c.go" {
		t.Errorf("modified = %v", modified)
	}
}

func TestPiRenderSummary(t *testing.T) {
	out := piRenderSummary("## Goal\nDo it", []string{"a.go"}, []string{"b.go"})
	if !strings.Contains(out, "<read-files>\na.go\n</read-files>") {
		t.Errorf("missing read-files block:\n%s", out)
	}
	if !strings.Contains(out, "<modified-files>\nb.go\n</modified-files>") {
		t.Errorf("missing modified-files block:\n%s", out)
	}
}

// TestPiCompactionRepeatedStartsFromPreviousCut: a second compaction must not
// re-summarize the messages that survived the first, and the previous summary
// is passed as context so the model extends rather than repeats it.
func TestPiCompactionRepeatedStartsFromPreviousCut(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "1")
	t.Setenv("KLOO_COMPACT_KEEP_RECENT_TOKENS", "500")
	t.Setenv("KLOO_COMPACT_RESERVE_TOKENS", "100")
	var calls int
	var summaries []string
	in := MemoryInput{
		Task:         "fix the bug",
		Convo:        append([]llm.Message{{Role: llm.RoleUser, Content: "fix the bug"}}, piTestTail(200, 100)...),
		WindowTokens: 8000,
		Compact: func(_ context.Context, msgs []llm.Message, previous string, read, modified []string) (string, llm.Usage, error) {
			calls++
			summaries = append(summaries, previous)
			return fmt.Sprintf("## Goal\nfix the bug\n\n<read-files>\nfile%d.go\n</read-files>", calls), llm.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}, nil
		},
	}
	w := NewWorkingMemory()
	if _, err := w.Assemble(in); err != nil {
		t.Fatalf("Assemble 1: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls after first assemble = %d, want 1", calls)
	}
	firstFolded := w.piFolded

	// Append more conversation and assemble again: the second call must pass the
	// previous summary and start from the previous cut.
	in.Convo = append(in.Convo, piTestTail(200, 100)...)
	if _, err := w.Assemble(in); err != nil {
		t.Fatalf("Assemble 2: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls after second assemble = %d, want 2", calls)
	}
	if summaries[1] == "" {
		t.Error("second compaction did not receive the previous summary")
	}
	if w.piFolded <= firstFolded {
		t.Errorf("cut did not advance: %d -> %d", firstFolded, w.piFolded)
	}
	if w.compactions != 2 {
		t.Errorf("compactions = %d, want 2", w.compactions)
	}
	if w.piUsage.TotalTokens != 300 {
		t.Errorf("summarization usage not accumulated: %+v", w.piUsage)
	}
}

// TestPiCompactionSummarizerReceivesTheTask: the task is pinned separately and
// is NOT part of allTail, so the summarization span must have it prepended.
// Measured in a live run: without it the summarizer was handed two tool
// messages and wrote "no user request is present" — the summary lost the goal.
func TestPiCompactionSummarizerReceivesTheTask(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "1")
	t.Setenv("KLOO_COMPACT_KEEP_RECENT_TOKENS", "500")
	t.Setenv("KLOO_COMPACT_RESERVE_TOKENS", "100")
	var got []llm.Message
	in := MemoryInput{
		Task:         "fix the failing test in main.go",
		Convo:        append([]llm.Message{{Role: llm.RoleUser, Content: "fix the failing test in main.go"}}, piTestTail(200, 100)...),
		WindowTokens: 8000,
		Compact: func(_ context.Context, msgs []llm.Message, _ string, _, _ []string) (string, llm.Usage, error) {
			got = append([]llm.Message(nil), msgs...)
			return "## Goal\nfix it", llm.Usage{}, nil
		},
	}
	w := NewWorkingMemory()
	if _, err := w.Assemble(in); err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("compactor was never called")
	}
	if got[0].Role != llm.RoleUser || got[0].Content != "fix the failing test in main.go" {
		t.Errorf("summarizer did not receive the task first: first message = %q %q", got[0].Role, got[0].Content)
	}
}

// TestPiCompactionFailsOpen: a failed summarization call must not fail the
// assembly and must leave the previous state (summary/cut) untouched.
func TestPiCompactionFailsOpen(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "1")
	t.Setenv("KLOO_COMPACT_KEEP_RECENT_TOKENS", "500")
	t.Setenv("KLOO_COMPACT_RESERVE_TOKENS", "100")
	in := MemoryInput{
		Task:         "fix the bug",
		Convo:        append([]llm.Message{{Role: llm.RoleUser, Content: "fix the bug"}}, piTestTail(40, 100)...),
		WindowTokens: 8000,
		Compact: func(context.Context, []llm.Message, string, []string, []string) (string, llm.Usage, error) {
			return "", llm.Usage{}, fmt.Errorf("endpoint down")
		},
	}
	w := NewWorkingMemory()
	out, err := w.Assemble(in)
	if err != nil {
		t.Fatalf("Assemble returned an error on a failed summarization: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("Assemble returned no messages")
	}
	if w.compactions != 0 {
		t.Errorf("compactions = %d, want 0 after a failed summarization", w.compactions)
	}
}

// TestPiCompactionDisabledByDefault: without KLOO_PI_COMPACT=1 the structural
// path runs and the Compact callback is never called.
func TestPiCompactionDisabledByDefault(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "")
	t.Setenv("KLOO_COMPACT_KEEP_RECENT_TOKENS", "500")
	t.Setenv("KLOO_COMPACT_RESERVE_TOKENS", "100")
	called := false
	in := MemoryInput{
		Task:         "fix the bug",
		Convo:        append([]llm.Message{{Role: llm.RoleUser, Content: "fix the bug"}}, piTestTail(40, 100)...),
		WindowTokens: 8000,
		Compact: func(context.Context, []llm.Message, string, []string, []string) (string, llm.Usage, error) {
			called = true
			return "summary", llm.Usage{}, nil
		},
	}
	w := NewWorkingMemory()
	if _, err := w.Assemble(in); err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if called {
		t.Error("Compact was called while KLOO_PI_COMPACT is off")
	}
}

// TestPiManualCompactRunsUnderThreshold: /compact asks for compaction even when
// the projected prompt is under the trigger.
func TestPiManualCompactRunsUnderThreshold(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "1")
	called := false
	in := MemoryInput{
		Task:          "fix the bug",
		Convo:         append([]llm.Message{{Role: llm.RoleUser, Content: "fix the bug"}}, piTestTail(5, 10)...),
		WindowTokens:  100000,
		ManualCompact: true,
		Compact: func(context.Context, []llm.Message, string, []string, []string) (string, llm.Usage, error) {
			called = true
			return "## Goal\nfix the bug", llm.Usage{}, nil
		},
	}
	w := NewWorkingMemory()
	if _, err := w.Assemble(in); err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if !called {
		t.Error("ManualCompact did not run the compactor under the threshold")
	}
}

// TestPiCompactionCumulativeFiles: file lists from an earlier compaction are
// carried into the next summary even when the new span does not mention them.
func TestPiCompactionCumulativeFiles(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "1")
	t.Setenv("KLOO_COMPACT_KEEP_RECENT_TOKENS", "500")
	t.Setenv("KLOO_COMPACT_RESERVE_TOKENS", "100")
	args := func(p string) string { b, _ := json.Marshal(map[string]string{"path": p}); return string(b) }
	// First conversation: reads a.go and edits b.go.
	convo := []llm.Message{
		{Role: llm.RoleUser, Content: "fix the bug"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: tools.NameReadFile, Arguments: args("a.go")}}}},
		{Role: llm.RoleUser, Content: strings.Repeat("a.go dump ", 2000)},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: tools.NameEditFile, Arguments: args("b.go")}}}},
		{Role: llm.RoleUser, Content: "ok"},
	}
	// Pad the transcript so the edit call is in the summarized prefix (before the
	// kept tail), not in the kept tail.
	convo = append(convo, piTestTail(60, 100)...)
	in := MemoryInput{
		Task:         "fix the bug",
		Convo:        convo,
		WindowTokens: 4000,
		Compact: func(_ context.Context, _ []llm.Message, _ string, read, modified []string) (string, llm.Usage, error) {
			return "## Goal\nfix the bug", llm.Usage{}, nil
		},
	}
	w := NewWorkingMemory()
	if _, err := w.Assemble(in); err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if strings.Join(w.piReadFiles, ",") != "a.go" {
		t.Errorf("read files = %v, want [a.go]", w.piReadFiles)
	}
	if strings.Join(w.piModifiedFiles, ",") != "b.go" {
		t.Errorf("modified files = %v, want [b.go]", w.piModifiedFiles)
	}
	// Second conversation mentions no files; the lists must survive.
	in.Convo = append(in.Convo, piTestTail(150, 100)...)
	if _, err := w.Assemble(in); err != nil {
		t.Fatalf("Assemble 2: %v", err)
	}
	if strings.Join(w.piReadFiles, ",") != "a.go" {
		t.Errorf("read files lost on repeat: %v", w.piReadFiles)
	}
	if strings.Join(w.piModifiedFiles, ",") != "b.go" {
		t.Errorf("modified files lost on repeat: %v", w.piModifiedFiles)
	}
}
