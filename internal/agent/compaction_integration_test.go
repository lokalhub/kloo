package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/tools"
)

// piFakeClient is a minimal LLMClient for the Pi compaction wiring test: it
// records every Complete call and returns a structured summary for the
// summarization request (identified by its system prompt).
type piFakeClient struct {
	calls   int
	summary string
}

func (c *piFakeClient) Complete(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	c.calls++
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem && strings.Contains(m.Content, "structured summary") {
			return llm.ChatResponse{
				Choices: []llm.Choice{{Message: llm.Message{Role: llm.RoleAssistant, Content: c.summary}}},
				Usage:   llm.Usage{PromptTokens: 100, CompletionTokens: 40, TotalTokens: 140},
			}, nil
		}
	}
	return llm.ChatResponse{}, nil
}

func (c *piFakeClient) Stream(_ context.Context, req llm.ChatRequest, _ func(llm.Delta) error) (llm.ChatResponse, error) {
	return c.Complete(context.Background(), req)
}

// TestPiCompactionWiredThroughBuildPrompt confirms the loop's buildPrompt passes
// the Compact callback to workingMemory and that a Pi compaction runs end to end
// (summarization call made, summary placed in the prompt).
func TestPiCompactionWiredThroughBuildPrompt(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "1")
	t.Setenv("KLOO_COMPACT_KEEP_RECENT_TOKENS", "200")
	t.Setenv("KLOO_COMPACT_RESERVE_TOKENS", "50")
	t.Setenv("KLOO_NO_MAP", "1")

	client := &piFakeClient{summary: "## Goal\nfix the failing check\n\n## Next Steps\n1. edit answer.txt"}
	ws, err := tools.NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	loop := &Loop{
		Client:        client,
		Adapter:       tools.NativeFCAdapter{},
		Registry:      tools.DefaultRegistry(ws),
		Budget:        NewBudget(config.Config{MaxSteps: 10, ChurnRounds: 10}, nil),
		Churn:         NewChurnDetector(10),
		ContextTokens: 2000,
		System:        "fix the failing check",
		Model:         "test-model",
		Memory:        NewWorkingMemory(),
	}
	// A transcript large enough to cross the Pi threshold.
	convo := []llm.Message{{Role: llm.RoleUser, Content: "make the check pass"}}
	convo = append(convo, piTestTail(200, 100)...)

	ps, _, err := loop.buildPrompt(context.Background(), "make the check pass", convo, VerifyResult{}, "")
	if err != nil {
		t.Fatalf("buildPrompt: %v", err)
	}
	if client.calls == 0 {
		t.Fatal("the Pi compaction summarization call was never made")
	}
	joined := ""
	for _, m := range ps.Msgs {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "## Goal") {
		t.Errorf("the structured summary did not reach the prompt:\n%s", joined[:min(len(joined), 400)])
	}
}
