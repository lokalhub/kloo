package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lokalhub/kloo/internal/llm/llmtest"
)

// A tool-free prose reply (ErrNoToolCall -> ReasonAnswered) must fire OnMessage:
// before this hook the reply ended the turn before the settled-turn OnMessage,
// so --events recorded the question and no answer.
func TestOnMessageFiresForProseOnlyAnswer(t *testing.T) {
	const answer = "The answer is 42."
	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: proseSSE(t, answer), SSE: true},
		llmtest.Mock{Body: proseSSE(t, answer), SSE: true},
	)
	loop, _ := newLoop(t, srv, &stubVerifier{results: []VerifyResult{passResult()}}, &stubBudget{tripAt: 50}, &stubChurn{})
	loop.LLMRetries = 0
	loop.OnDelta = func(string) {}
	var msgs []string
	loop.OnMessage = func(content, _ string) { msgs = append(msgs, content) }

	rep, err := loop.Run(context.Background(), "what is the answer?")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason != ReasonAnswered {
		t.Fatalf("reason = %q, want answered", rep.Reason)
	}
	if len(msgs) == 0 || !strings.Contains(msgs[0], answer) {
		t.Fatalf("OnMessage did not carry the prose answer: %q", msgs)
	}
}

// The chat gate's conversational reply never enters the main turn loop; it must
// still reach OnMessage so the answer is in the stream.
func TestOnMessageFiresForChatGateReply(t *testing.T) {
	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: proseResp(t, "Hi! How can I help?")},
		llmtest.Mock{Body: toolResp(t, 5, tcSpec{"finish", map[string]any{"summary": "done"}})},
	)
	loop, _ := newLoop(t, srv, &stubVerifier{results: []VerifyResult{passResult()}}, &stubBudget{tripAt: 50}, &stubChurn{})
	loop.LLMRetries = 0
	loop.ChatSystem = "classify the message: TASK or a reply"
	var msgs []string
	loop.OnMessage = func(content, _ string) { msgs = append(msgs, content) }

	rep, err := loop.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason != ReasonAnswered {
		t.Fatalf("reason = %q, want answered", rep.Reason)
	}
	if len(msgs) != 1 || msgs[0] != "Hi! How can I help?" {
		t.Fatalf("OnMessage = %q, want the gate reply once", msgs)
	}
}

// The streaming path sets OnDelta, so complete() takes the Stream branch. A
// transient failure BEFORE any token is emitted is retried, and the retry must
// fire OnRetry (and therefore the --events retry event).
func TestOnRetryFiresOnStreamingPath(t *testing.T) {
	srv := llmtest.Sequence(t,
		llmtest.Mock{Status: 503, Body: `{"error":"model is loading"}`},
		llmtest.Mock{Body: proseSSE(t, "done"), SSE: true},
		llmtest.Mock{Body: proseSSE(t, "done"), SSE: true},
	)
	loop, _ := newLoop(t, srv, &stubVerifier{results: []VerifyResult{passResult()}}, &stubBudget{tripAt: 50}, &stubChurn{})
	loop.RetryBaseDelay = time.Millisecond
	loop.OnDelta = func(string) {} // streaming path, like headless
	var got []int
	loop.OnRetry = func(attempt, max int, err error, wait time.Duration) {
		got = append(got, attempt)
		if err == nil {
			t.Error("retry event carried no error")
		}
	}

	if _, err := loop.Run(context.Background(), "hello"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("OnRetry attempts = %v, want [1]", got)
	}
}

// A streaming failure AFTER tokens were emitted is not retried (it would
// duplicate the visible output), but it must still be reported once via OnRetry
// with no wait — otherwise a streamed failure is silent in --events.
func TestOnRetryReportsStreamedFailureWithoutRetry(t *testing.T) {
	// A truncated stream: some content is emitted, then EOF without [DONE] —
	// ErrStreamIncomplete, the case the emitted guard exists for.
	truncated := `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":null}]}` + "\n\n"
	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: truncated, SSE: true},
		llmtest.Mock{Body: proseSSE(t, "done"), SSE: true},
	)
	loop, _ := newLoop(t, srv, &stubVerifier{results: []VerifyResult{passResult()}}, &stubBudget{tripAt: 50}, &stubChurn{})
	loop.RetryBaseDelay = time.Millisecond
	loop.OnDelta = func(string) {}
	var calls int
	var wait time.Duration
	loop.OnRetry = func(attempt, max int, err error, w time.Duration) {
		calls++
		wait = w
	}

	rep, err := loop.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason != ReasonError {
		t.Fatalf("reason = %q, want error", rep.Reason)
	}
	if calls != 1 || wait != 0 {
		t.Fatalf("OnRetry calls=%d wait=%v, want 1 call with zero wait", calls, wait)
	}
	if n := len(srv.ModelCalls()); n != 1 {
		t.Fatalf("model calls = %d, want 1 (no retry after emitted tokens)", n)
	}
}
