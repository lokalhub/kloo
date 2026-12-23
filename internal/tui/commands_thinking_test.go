package tui

import (
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/agent"
)

// /thinking sets the reasoning effort for subsequent runs (Pi parity): off (and
// none) map to "none", low/medium/high map to the level, and default clears the
// override. The last transcript item is the confirmation.
func TestSlashThinkingSetsLevel(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{"/thinking off", "none"},
		{"/thinking none", "none"},
		{"/thinking low", "low"},
		{"/thinking medium", "medium"},
		{"/thinking high", "high"},
	}
	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			m := typeAndEnter(newSized(), tc.line)
			if got := m.runtime.ReasoningEffort; got != tc.want {
				t.Errorf("ReasoningEffort = %q, want %q", got, tc.want)
			}
			if m.runtime.NoThink {
				t.Error("NoThink should be cleared when /thinking sets a level")
			}
			if m.running {
				t.Error("/thinking must not start a run")
			}
			last := m.transcript[len(m.transcript)-1].(infoItem).text
			if !strings.Contains(last, "thinking:") || !strings.Contains(last, "next run") {
				t.Errorf("confirmation missing level/next-run note: %q", last)
			}
		})
	}
}

// /thinking with no argument reports the current level and the valid options,
// and default clears an override back to the backend default.
func TestSlashThinkingReportAndReset(t *testing.T) {
	m := typeAndEnter(newSized(), "/thinking high")
	m = typeAndEnter(m, "/thinking")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "thinking: high") || !strings.Contains(got, "off|low|medium|high") {
		t.Errorf("/thinking with no arg should report the level and options: %q", got)
	}
	m = typeAndEnter(m, "/thinking default")
	if m.runtime.ReasoningEffort != "" {
		t.Errorf("default should clear ReasoningEffort, got %q", m.runtime.ReasoningEffort)
	}
	if txt := m.transcript[len(m.transcript)-1].(infoItem).text; !strings.Contains(txt, "thinking: default") {
		t.Errorf("default confirmation = %q", txt)
	}
}

// An unknown level is rejected without touching the current setting.
func TestSlashThinkingRejectsUnknownLevel(t *testing.T) {
	m := typeAndEnter(newSized(), "/thinking medium")
	m = typeAndEnter(m, "/thinking banana")
	if m.runtime.ReasoningEffort != "medium" {
		t.Errorf("invalid level must leave the setting alone, got %q", m.runtime.ReasoningEffort)
	}
	if txt := m.transcript[len(m.transcript)-1].(infoItem).text; !strings.Contains(txt, "invalid level") {
		t.Errorf("expected invalid-level notice, got %q", txt)
	}
}

// A launch --no-think (NoThinkLocked) is the hard off switch: /thinking refuses
// to override it and says so.
func TestSlashThinkingRespectsNoThinkLock(t *testing.T) {
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, NoThink: true, NoThinkLocked: true}), tw, th)
	m = typeAndEnter(m, "/thinking high")
	if m.runtime.ReasoningEffort != "" {
		t.Errorf("locked --no-think must not accept a level, got %q", m.runtime.ReasoningEffort)
	}
	if txt := m.transcript[len(m.transcript)-1].(infoItem).text; !strings.Contains(txt, "--no-think") {
		t.Errorf("expected a --no-think notice, got %q", txt)
	}
	if m.thinkingLabel() != "off" {
		t.Errorf("thinkingLabel = %q, want off", m.thinkingLabel())
	}
}

// The loop runner copies the runtime's ReasoningEffort onto the loop, like
// NoThink and the other runtime knobs.
func TestLoopRunnerAppliesReasoningEffort(t *testing.T) {
	loop := &agent.Loop{Client: &runtimeClient{}}
	r := &LoopRunner{loop: loop}
	r.applyRuntime(RuntimeConfig{Model: "m", ReasoningEffort: "low"})
	if loop.ReasoningEffort != "low" {
		t.Errorf("loop.ReasoningEffort = %q, want low", loop.ReasoningEffort)
	}
	r.applyRuntime(RuntimeConfig{Model: "m"})
	if loop.ReasoningEffort != "" {
		t.Errorf("cleared effort should reach the loop, got %q", loop.ReasoningEffort)
	}
}
