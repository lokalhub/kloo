package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/llm/llmtest"
)

// proseSSE scripts a streaming prose reply (no tool call).
func proseSSE(t *testing.T, text string) string {
	t.Helper()
	b, _ := json.Marshal(text)
	chunk := `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":` + string(b) + `},"finish_reason":null}]}` + "\n\n"
	done := `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"total_tokens":5}}` + "\n\n"
	return chunk + done + "data: [DONE]\n\n"
}

// toolSSE scripts a streaming native tool call.
func toolSSE(t *testing.T, name string, args map[string]any) string {
	t.Helper()
	ab, _ := json.Marshal(args)
	argStr, _ := json.Marshal(string(ab))
	call := `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"` + name + `","arguments":` + string(argStr) + `}}]},"finish_reason":null}]}` + "\n\n"
	done := `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"total_tokens":5}}` + "\n\n"
	return call + done + "data: [DONE]\n\n"
}

// TestDuplicateProseAnswerShownOnce is the ISSUE-026 regression: a model asked
// to check a repo reads a file, then answers in prose with no tool call, and
// repeats the SAME answer when nudged. Before the fix, the answer was streamed
// and appended once per retry/nudge (~5 times): act() re-prompted clean prose
// with the malformed-tool-call corrective, and the promise/confirm/no-edit
// rails each nudged again. Now the clean prose reply reaches ErrNoToolCall on
// the first prose turn, and the duplicate-answer guard stops after the one-shot
// rails are spent — the answer is shown once, not five times.
func TestDuplicateProseAnswerShownOnce(t *testing.T) {
	const answer = "Here is what I found: the repo has 3 packages and the build passes."
	p := func() llmtest.Mock { return llmtest.Mock{Body: proseSSE(t, answer), SSE: true} }
	read := func() llmtest.Mock {
		return llmtest.Mock{Body: toolSSE(t, "read_file", map[string]any{"path": "a.go"}), SSE: true}
	}
	seq := []llmtest.Mock{read()}
	for i := 0; i < 40; i++ { // far more prose turns than the rails can spend
		seq = append(seq, p())
	}
	srv := llmtest.Sequence(t, seq...)
	loop, _ := newLoop(t, srv, &stubVerifier{results: []VerifyResult{passResult()}}, &stubBudget{tripAt: 50}, &stubChurn{})
	loop.LLMRetries = 0
	var deltas []string
	loop.OnDelta = func(c string) { deltas = append(deltas, c) }

	rep, err := loop.Run(context.Background(), "check this repo and tell me what you found")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason != ReasonAnswered {
		t.Fatalf("reason = %q, want answered", rep.Reason)
	}
	// The answer is streamed once for the first prose reply, plus at most one
	// per one-shot rail that is still owed a shot (confirm-finish here). It must
	// NOT be the ~5x repeat the bug produced.
	if len(deltas) > 2 {
		t.Fatalf("answer streamed %d times, want ≤2 (once + one confirm-finish nudge):\n%s", len(deltas), strings.Join(deltas, "\n"))
	}
	if len(deltas) == 0 || deltas[0] != answer {
		t.Fatalf("first streamed answer = %q, want %q", first(deltas), answer)
	}
	// The run stopped well short of the model's prose supply — no spin.
	if n := len(srv.ModelCalls()); n > 4 {
		t.Fatalf("model called %d times, want ≤4 (read + prose + one nudge + stop): %d", n, n)
	}
	// The assistant transcript carries the answer once (the duplicate nudge
	// reply is not appended twice).
	var seen int
	for _, m := range rep.Transcript {
		if m.Role == llm.RoleAssistant && strings.TrimSpace(m.Content) == answer {
			seen++
		}
	}
	if seen > 1 {
		t.Fatalf("assistant answer appears %d times in the transcript, want 1", seen)
	}
}

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// TestCleanProseNotRetriedWithMalformedCorrective: a clean prose reply is a
// conversational answer, not a malformed tool call. act() must not re-prompt it
// with the adapter's "respond with exactly ONE tool_call" corrective (the old
// path that re-streamed the same answer up to maxMalformedRecoveries times).
func TestCleanProseNotRetriedWithMalformedCorrective(t *testing.T) {
	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: proseResp(t, "Here is what I found: everything is fine.")},
	)
	loop, _ := newLoop(t, srv, nil, &stubBudget{tripAt: 100}, &stubChurn{})
	loop.LLMRetries = 0

	rep, err := loop.Run(context.Background(), "check the repo")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason != ReasonAnswered {
		t.Fatalf("reason = %q, want answered", rep.Reason)
	}
	if n := len(srv.ModelCalls()); n != 1 {
		t.Fatalf("model called %d times, want 1 (no malformed-corrective re-prompt for clean prose)", n)
	}
	for _, m := range rep.Transcript {
		if strings.Contains(m.Content, "single valid tool call") {
			t.Fatalf("malformed-tool-call corrective was sent for a clean prose reply:\n%s", m.Content)
		}
	}
}

// TestDuplicateProseStopsBeforeExhaustingNudgeBudget: once a rail has had its
// one shot and the model just repeats the same answer, the loop must stop and
// accept it as answered rather than nudging again.
func TestDuplicateProseStopsBeforeExhaustingNudgeBudget(t *testing.T) {
	const answer = "Let me check the config and report back."
	p := func() llmtest.Mock { return llmtest.Mock{Body: proseSSE(t, answer), SSE: true} }
	seq := make([]llmtest.Mock, 0, 20)
	for i := 0; i < 20; i++ {
		seq = append(seq, p())
	}
	srv := llmtest.Sequence(t, seq...)
	loop, _ := newLoop(t, srv, &stubVerifier{results: []VerifyResult{passResult()}}, &stubBudget{tripAt: 100}, &stubChurn{})
	loop.LLMRetries = 0
	loop.PromiseNudgeLimit = 3
	loop.OnDelta = func(string) {} // stream path: the SSE mocks only decode through Stream

	rep, err := loop.Run(context.Background(), "simulate this locally")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason != ReasonAnswered {
		t.Fatalf("reason = %q, want answered", rep.Reason)
	}
	t.Logf("model calls=%d rails=%v", len(srv.ModelCalls()), rep.RailFires)
	// With the duplicate guard, the repeated answer must not spend the full
	// promise nudge budget (3) plus the confirm-finish nudge (1) = 4 prose turns.
	if n := len(srv.ModelCalls()); n > 4 {
		t.Fatalf("model called %d times for a repeated answer, want ≤4 (rails must not re-fire on a duplicate): rails=%v", n, rep.RailFires)
	}
}
