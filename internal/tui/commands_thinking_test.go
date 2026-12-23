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
			// Start from an unlocked no-think baseline (e.g. a profile noThink:true
			// or --no-think without the explicit lock) so the clear is observable.
			m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, NoThink: true}), tw, th)
			m = typeAndEnter(m, tc.line)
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

// /thinking on and /thinking default must NOT clear a launch/profile NoThink:
// it is the baseline, not an override to discard. (A profile noThink:true sets
// NoThink without NoThinkExplicit, so NoThinkLocked is false.)
func TestSlashThinkingDefaultKeepsLaunchNoThink(t *testing.T) {
	for _, arg := range []string{"/thinking default", "/thinking on", "/thinking reset"} {
		t.Run(arg, func(t *testing.T) {
			m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, NoThink: true}), tw, th)
			m = typeAndEnter(m, arg)
			if !m.runtime.NoThink {
				t.Errorf("%s cleared the launch/profile NoThink baseline", arg)
			}
			if m.runtime.ReasoningEffort != "" {
				t.Errorf("%s set ReasoningEffort = %q, want empty", arg, m.runtime.ReasoningEffort)
			}
			if m.thinkingLabel() != "off" {
				t.Errorf("thinkingLabel = %q, want off", m.thinkingLabel())
			}
		})
	}
}

// A profile noThink:true sets NoThink without NoThinkExplicit, so NoThinkLocked
// is false: /thinking default must return to that baseline (thinking stays off),
// not silently turn thinking on behind the profile's back.
func TestSlashThinkingDefaultReturnsToProfileNoThinkBaseline(t *testing.T) {
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, NoThink: true}), tw, th)
	if m.runtime.NoThinkLocked {
		t.Fatal("test setup: profile noThink should not be locked")
	}
	m = typeAndEnter(m, "/thinking high")
	if m.runtime.ReasoningEffort != "high" || m.runtime.NoThink {
		t.Fatalf("/thinking high should enable thinking: effort=%q NoThink=%v", m.runtime.ReasoningEffort, m.runtime.NoThink)
	}
	m = typeAndEnter(m, "/thinking default")
	if m.runtime.ReasoningEffort != "" {
		t.Errorf("default should clear the effort override, got %q", m.runtime.ReasoningEffort)
	}
	if !m.runtime.NoThink {
		t.Error("default must return to the profile's noThink baseline (thinking stays off)")
	}
	if m.thinkingLabel() != "off" {
		t.Errorf("thinkingLabel = %q, want off after returning to the noThink baseline", m.thinkingLabel())
	}
}

// /reload and /profile build a fresh RuntimeConfig without ReasoningEffort; the
// session's /thinking level must survive them.
func TestSlashThinkingSurvivesReloadAndProfile(t *testing.T) {
	m := sized(New(Config{
		Model: "m",
		ReloadContext: func() (ReloadContextResult, error) {
			return ReloadContextResult{Runtime: RuntimeConfig{Provider: "p", Model: "m2", ContextTokens: 64000}}, nil
		},
		ReloadProfile: func(path string) (RuntimeConfig, string, error) {
			return RuntimeConfig{Provider: "p2", Model: "m3", ContextTokens: 64000}, "loaded", nil
		},
	}), tw, th)
	m = typeAndEnter(m, "/thinking high")
	m = typeAndEnter(m, "/reload")
	if m.runtime.ReasoningEffort != "high" {
		t.Errorf("/reload dropped the /thinking level: %q", m.runtime.ReasoningEffort)
	}
	m = typeAndEnter(m, "/profile other.json")
	if m.runtime.ReasoningEffort != "high" {
		t.Errorf("/profile dropped the /thinking level: %q", m.runtime.ReasoningEffort)
	}
	if m.thinkingLabel() != "high" {
		t.Errorf("thinkingLabel = %q, want high", m.thinkingLabel())
	}
}

// An explicit in-session level wins over a reloaded config's noThink baseline:
// /thinking high then /reload or /profile against a profile with noThink:true
// must keep the level (effort high, NoThink false, label high), not silently
// discard it — only /thinking default returns to the baseline.
func TestSlashThinkingLevelWinsOverReloadedNoThinkBaseline(t *testing.T) {
	for _, via := range []string{"/reload", "/profile other.json"} {
		t.Run(via, func(t *testing.T) {
			m := sized(New(Config{
				Model: "m",
				ReloadContext: func() (ReloadContextResult, error) {
					return ReloadContextResult{Runtime: RuntimeConfig{Provider: "p", Model: "m2", ContextTokens: 64000, NoThink: true}}, nil
				},
				ReloadProfile: func(path string) (RuntimeConfig, string, error) {
					return RuntimeConfig{Provider: "p2", Model: "m3", ContextTokens: 64000, NoThink: true}, "loaded", nil
				},
			}), tw, th)
			m = typeAndEnter(m, "/thinking high")
			m = typeAndEnter(m, via)
			if m.runtime.ReasoningEffort != "high" {
				t.Errorf("%s changed the /thinking level: %q", via, m.runtime.ReasoningEffort)
			}
			if m.runtime.NoThink {
				t.Errorf("%s let the reloaded noThink baseline override the explicit level", via)
			}
			if got := m.thinkingLabel(); got != "high" {
				t.Errorf("thinkingLabel = %q, want high", got)
			}
			// Returning to default goes back to the reloaded baseline (off).
			m = typeAndEnter(m, "/thinking default")
			if m.runtime.ReasoningEffort != "" || !m.runtime.NoThink || m.thinkingLabel() != "off" {
				t.Errorf("default after reloaded noThink: effort=%q NoThink=%v label=%q, want \"\"/true/off",
					m.runtime.ReasoningEffort, m.runtime.NoThink, m.thinkingLabel())
			}
		})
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
