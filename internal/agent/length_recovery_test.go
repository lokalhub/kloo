package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/llm/llmtest"
)

// lengthStopResp renders a finish_reason=length response with NO usable content
// and NO tool call — the shape runawayThinkingError treats as fatal.
//
// NOTE: the llm client folds a non-empty reasoning_content into Content
// (FinalizeReasoning), so a thinking blowout reaches the loop with Content set
// and the runaway error is decided by finish_reason=length alone. The reasoning
// is emitted raw in the JSON to reproduce the real wire shape.
func lengthStopResp(t *testing.T, reasoningChars, promptTokens, completionTokens int) string {
	t.Helper()
	resp := llm.ChatResponse{
		Choices: []llm.Choice{{
			Message:      llm.Message{Role: llm.RoleAssistant, ReasoningContent: strings.Repeat("x", reasoningChars)},
			FinishReason: "length",
		}},
		Usage: llm.Usage{
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
		},
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestLengthRecoveryOnByDefault: KLOO_LENGTH_RECOVERY is ON by default (Pi
// parity); =0 restores the old fatal path.
func TestLengthRecoveryOnByDefault(t *testing.T) {
	t.Setenv("KLOO_LENGTH_RECOVERY", "")
	if !lengthRecovery() {
		t.Fatal("length recovery must be ON by default (Pi parity)")
	}
	t.Setenv("KLOO_LENGTH_RECOVERY", "0")
	if lengthRecovery() {
		t.Fatal("KLOO_LENGTH_RECOVERY=0 must disable the recovery")
	}
}

// TestLengthRecoveryDisabledIsFatal: with the flag off (=0), a length stop with
// no usable content ends the run exactly as before — ErrNoUsableContent, no rail,
// no counter. This is the byte-identical negative control.
func TestLengthRecoveryDisabledIsFatal(t *testing.T) {
	t.Setenv("KLOO_LENGTH_RECOVERY", "0")
	// The empty-turn rail (KLOO_EMPTY_TURN_RECOVERY, ON by default) would otherwise
	// recover this same ErrNoUsableContent and keep the run alive. Disable it so the
	// assertion is about the length-stop path alone: with the flag off, a length
	// stop that survives the thinking-off retry is fatal, exactly as before.
	t.Setenv("KLOO_EMPTY_TURN_RECOVERY", "0")
	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: lengthStopResp(t, 0, 100, 10)},
		llmtest.Mock{Body: lengthStopResp(t, 0, 100, 10)}, // the thinking-off retry
		llmtest.Mock{Body: toolResp(t, 5, tcSpec{"finish", map[string]any{"summary": "done"}})},
	)
	loop, _ := newLoop(t, srv, nil, &stubBudget{tripAt: 50}, &stubChurn{})
	rep, err := loop.Run(context.Background(), "fix it")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason != ReasonError || rep.Err == nil || !strings.Contains(rep.Err.Error(), "no usable content") {
		t.Fatalf("reason=%q err=%v, want ReasonError with ErrNoUsableContent", rep.Reason, rep.Err)
	}
	if rep.LengthRecoveries != 0 {
		t.Errorf("LengthRecoveries = %d, want 0 with the flag off", rep.LengthRecoveries)
	}
	if n := rep.RailFires[string(RailLengthRecovery)]; n != 0 {
		t.Errorf("RailLengthRecovery fired %d times with the flag off", n)
	}
}

// TestLengthRecoveryRecoversOnce: with the flag on, a length stop with no tool
// call once, then a valid tool call, recovers — rail fired, counter 1, the run
// continues and the failed reply is NOT kept in the transcript.
func TestLengthRecoveryRecoversOnce(t *testing.T) {
	t.Setenv("KLOO_LENGTH_RECOVERY", "1")
	// act() first retries a runaway thinking turn ONCE with thinking disabled; the
	// recoverable length stop is the next line of defence when that retry ALSO
	// returns nothing usable. Script both failures, then the recovered turn.
	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: lengthStopResp(t, 3000, 100, 10)},                                    // the blowout
		llmtest.Mock{Body: lengthStopResp(t, 3000, 100, 10)},                                    // the thinking-off retry also blows out
		llmtest.Mock{Body: toolResp(t, 5, tcSpec{"read_file", map[string]any{"path": "a.go"}})}, // the recovered turn
		llmtest.Mock{Body: toolResp(t, 5, tcSpec{"finish", map[string]any{"summary": "done"}})}, // closing turn
	)
	loop, calls := newLoop(t, srv, nil, &stubBudget{tripAt: 50}, &stubChurn{})
	rep, err := loop.Run(context.Background(), "fix it")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason == ReasonError || rep.Reason == ReasonMalformedToolCall {
		t.Fatalf("reason = %q (%v): the length stop must recover, not end the run", rep.Reason, rep.Err)
	}
	if rep.LengthRecoveries != 1 {
		t.Errorf("LengthRecoveries = %d, want 1", rep.LengthRecoveries)
	}
	if n := rep.RailFires[string(RailLengthRecovery)]; n != 1 {
		t.Errorf("RailLengthRecovery fired %d times, want 1", n)
	}
	if len(*calls) == 0 {
		t.Error("the recovered tool call was never dispatched")
	}
	// The corrective reached the model: a later request carries the recovery nudge.
	foundCorrective := false
	for _, raw := range srv.ModelCalls() {
		if strings.Contains(string(raw), "cut off at the output limit") {
			foundCorrective = true
			break
		}
	}
	if !foundCorrective {
		t.Error("the length-recovery corrective was never sent to the model")
	}
	// The failed assistant reply (3000 x's) must have been dropped, not appended.
	for _, m := range rep.Transcript {
		if strings.Count(m.Content, "xxxx") > 0 {
			t.Fatal("the failed length-stop assistant reply leaked into the transcript")
		}
	}
}

// TestLengthRecoverySecondStopIsFatal: the recovery is bounded to ONE per run.
// A second length stop is fatal exactly as before, with the original message.
func TestLengthRecoverySecondStopIsFatal(t *testing.T) {
	t.Setenv("KLOO_LENGTH_RECOVERY", "1")
	// Disable the empty-turn rail so the second length stop is fatal on the
	// length-recovery bound itself, not on the empty-turn budget.
	t.Setenv("KLOO_EMPTY_TURN_RECOVERY", "0")
	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: lengthStopResp(t, 3000, 100, 10)}, // first blowout
		llmtest.Mock{Body: lengthStopResp(t, 3000, 100, 10)}, // thinking-off retry also blows out → recovered
		llmtest.Mock{Body: lengthStopResp(t, 3000, 100, 10)}, // second blowout after recovery: fatal
		llmtest.Mock{Body: lengthStopResp(t, 3000, 100, 10)}, // its thinking-off retry: fatal
	)
	loop, _ := newLoop(t, srv, nil, &stubBudget{tripAt: 50}, &stubChurn{})
	rep, err := loop.Run(context.Background(), "fix it")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason != ReasonError || rep.Err == nil || !strings.Contains(rep.Err.Error(), "no usable content") {
		t.Fatalf("second length stop: reason=%q err=%v, want fatal ErrNoUsableContent", rep.Reason, rep.Err)
	}
	if rep.LengthRecoveries != 1 {
		t.Errorf("LengthRecoveries = %d, want 1 (one recovery, then fatal)", rep.LengthRecoveries)
	}
	if n := rep.RailFires[string(RailLengthRecovery)]; n != 1 {
		t.Errorf("RailLengthRecovery fired %d times, want 1", n)
	}
}

// TestSilentContextOverflow: finish_reason=length with zero output and prompt
// usage at/near the window is a context overflow, not a thinking blowout.
func TestSilentContextOverflow(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp llm.ChatResponse
		want bool
	}{
		{
			name: "length, zero output, prompt at window",
			resp: llm.ChatResponse{
				Choices: []llm.Choice{{Message: llm.Message{Role: llm.RoleAssistant}, FinishReason: "length"}},
				Usage:   llm.Usage{PromptTokens: 131072, CompletionTokens: 0, TotalTokens: 131072},
			},
			want: true,
		},
		{
			name: "length, zero output, prompt near window (90%)",
			resp: llm.ChatResponse{
				Choices: []llm.Choice{{Message: llm.Message{Role: llm.RoleAssistant}, FinishReason: "length"}},
				Usage:   llm.Usage{PromptTokens: 120000, CompletionTokens: 0, TotalTokens: 120000},
			},
			want: true,
		},
		{
			name: "length, real reasoning, prompt at window — thinking blowout, not overflow",
			resp: llm.ChatResponse{
				Choices: []llm.Choice{{Message: llm.Message{Role: llm.RoleAssistant, ReasoningContent: strings.Repeat("x", 3000)}, FinishReason: "length"}},
				Usage:   llm.Usage{PromptTokens: 131072, CompletionTokens: 2000, TotalTokens: 133072},
			},
			want: false,
		},
		{
			name: "length, zero output, prompt half-empty — output cap, not overflow",
			resp: llm.ChatResponse{
				Choices: []llm.Choice{{Message: llm.Message{Role: llm.RoleAssistant}, FinishReason: "length"}},
				Usage:   llm.Usage{PromptTokens: 4000, CompletionTokens: 0, TotalTokens: 4000},
			},
			want: false,
		},
		{
			name: "stop finish, zero output — not a length stop",
			resp: llm.ChatResponse{
				Choices: []llm.Choice{{Message: llm.Message{Role: llm.RoleAssistant}, FinishReason: "stop"}},
				Usage:   llm.Usage{PromptTokens: 131072, CompletionTokens: 0, TotalTokens: 131072},
			},
			want: false,
		},
		{
			name: "length with a tool call — not an overflow",
			resp: llm.ChatResponse{
				Choices: []llm.Choice{{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c0", Type: "function", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"a.go"}`}}}}, FinishReason: "length"}},
				Usage:   llm.Usage{PromptTokens: 131072, CompletionTokens: 0, TotalTokens: 131072},
			},
			want: false,
		},
	} {
		if got := silentContextOverflow(tc.resp, 131072); got != tc.want {
			t.Errorf("%s: silentContextOverflow = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSilentOverflowShrinksAndRebuilds: a silent overflow makes complete() shrink
// the window and return errContextShrunk; the loop then rebuilds the step under
// the smaller window and continues (no fatal).
func TestSilentOverflowShrinksAndRebuilds(t *testing.T) {
	t.Setenv("KLOO_LENGTH_RECOVERY", "1")
	// 1st: silent overflow at a full window. 2nd: the rebuilt request succeeds.
	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: lengthStopResp(t, 0, 131072, 0)},
		llmtest.Mock{Body: toolResp(t, 5, tcSpec{"read_file", map[string]any{"path": "a.go"}})},
		llmtest.Mock{Body: toolResp(t, 5, tcSpec{"finish", map[string]any{"summary": "done"}})},
	)
	loop, calls := newLoop(t, srv, nil, &stubBudget{tripAt: 50}, &stubChurn{})
	loop.ContextTokens = 131072
	before := loop.ContextTokens
	rep, err := loop.Run(context.Background(), "fix it")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Reason == ReasonError {
		t.Fatalf("silent overflow ended the run as error: %v", rep.Err)
	}
	if loop.ContextTokens >= before {
		t.Errorf("window did not shrink: %d -> %d", before, loop.ContextTokens)
	}
	if len(*calls) == 0 {
		t.Error("the rebuilt step never dispatched a tool call")
	}
	if rep.LengthRecoveries != 0 {
		t.Errorf("LengthRecoveries = %d: the silent-overflow path is separate from length recovery", rep.LengthRecoveries)
	}
}
