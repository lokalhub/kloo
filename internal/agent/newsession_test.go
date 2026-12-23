package agent

import (
	"testing"

	"github.com/lokalhub/kloo/internal/llm"
)

// ResetForNewSession clears the CONVERSATION state a reused Loop carries between
// runs — the carried SessionHistory, the last assembled prompt's gauge and the
// manual-compaction latch — while leaving the loop's configuration (System,
// Model, Registry, Memory, ...) untouched. /new relies on it: the TUI keeps one
// Loop for the whole process, and a task submitted after /new must be the first
// turn of a new conversation, not seeded with the old one's history.
func TestResetForNewSessionClearsConversationStateOnly(t *testing.T) {
	l := &Loop{
		System:          "you are kloo",
		Model:           "fixture-model",
		SessionHistory:  []llm.Message{{Role: llm.RoleUser, Content: "old turn"}},
		ManualCompact:   true,
		piManualPending: true,
		lastGauge:       ContextGauge{Used: 1234, Usable: 8000},
	}
	l.ResetForNewSession()
	if len(l.SessionHistory) != 0 {
		t.Errorf("SessionHistory after reset = %+v, want empty", l.SessionHistory)
	}
	if l.ManualCompact || l.piManualPending {
		t.Errorf("compaction latch after reset = %v/%v, want false/false", l.ManualCompact, l.piManualPending)
	}
	if g := l.ContextGauge(); g.Used != 0 || g.Usable != 0 {
		t.Errorf("ContextGauge after reset = %+v, want zero", g)
	}
	if l.System != "you are kloo" || l.Model != "fixture-model" {
		t.Errorf("reset must not touch configuration: system=%q model=%q", l.System, l.Model)
	}

	// Nil loop is a no-op, not a panic (a runner without a loop).
	var nilLoop *Loop
	nilLoop.ResetForNewSession()
}
