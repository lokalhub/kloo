package tui

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// keyRunes is the tea.KeyMsg a terminal sends for a typed character.
func keyRunes(s string) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

// An untrusted project with project resources shows the y/n question at launch
// and nothing is trusted yet.
func TestTrustPromptShownWhenUntrusted(t *testing.T) {
	m := sized(New(Config{Model: "m", Trust: TrustStateUntrusted, TrustProjectDir: "/repo"}), tw, th)
	if m.trustPrompt == nil {
		t.Fatal("untrusted project should raise a pending trust prompt")
	}
	view := m.View()
	if !contains(view, "trust this project?") || !contains(view, "/repo") {
		t.Errorf("trust prompt should name the project:\n%s", view)
	}
	if !contains(view, "[y] trust") || !contains(view, "[n] keep them unloaded") {
		t.Errorf("trust prompt should offer y/n:\n%s", view)
	}
}

// y saves the trust through the responder, clears the prompt, and tells the user
// to /reload.
func TestTrustPromptYTrustsAndSaves(t *testing.T) {
	var got []bool
	m := sized(New(Config{
		Model: "m", Trust: TrustStateUntrusted, TrustProjectDir: "/repo",
		TrustProject: func(ok bool) (string, error) {
			got = append(got, ok)
			return "/repo", nil
		},
	}), tw, th)
	m = apply(m, keyRunes("y"))
	if m.trustPrompt != nil {
		t.Error("after y the trust prompt should clear")
	}
	if len(got) != 1 || !got[0] {
		t.Fatalf("responder calls = %v, want [true]", got)
	}
	view := m.View()
	if !contains(view, "project trusted") || !contains(view, "/reload") {
		t.Errorf("y should confirm trust and point at /reload:\n%s", view)
	}
}

// n declines without saving, leaves the project untrusted, and points at the
// manual escape hatches.
func TestTrustPromptNDeclines(t *testing.T) {
	var got []bool
	m := sized(New(Config{
		Model: "m", Trust: TrustStateUntrusted, TrustProjectDir: "/repo",
		TrustProject: func(ok bool) (string, error) {
			got = append(got, ok)
			return "/repo", nil
		},
	}), tw, th)
	m = apply(m, keyRunes("n"))
	if m.trustPrompt != nil {
		t.Error("after n the trust prompt should clear")
	}
	if len(got) != 1 || got[0] {
		t.Fatalf("responder calls = %v, want [false]", got)
	}
	view := m.View()
	if !contains(view, "left untrusted") || !contains(view, "--trust") {
		t.Errorf("n should say the project stays untrusted and how to trust it:\n%s", view)
	}
}

// A failed save is reported, not swallowed.
func TestTrustPromptSaveErrorIsReported(t *testing.T) {
	m := sized(New(Config{
		Model: "m", Trust: TrustStateUntrusted, TrustProjectDir: "/repo",
		TrustProject: func(bool) (string, error) { return "", errors.New("settings file is read-only") },
	}), tw, th)
	m = apply(m, keyRunes("y"))
	view := m.View()
	if !contains(view, "could not save project trust") || !contains(view, "settings file is read-only") {
		t.Errorf("save error should be surfaced:\n%s", view)
	}
	if !contains(view, "--trust") {
		t.Errorf("save error should mention the --trust fallback:\n%s", view)
	}
}

// While the trust question is pending, other keys are consumed — typing does not
// leak into the input box.
func TestTrustPromptConsumesOtherKeys(t *testing.T) {
	m := sized(New(Config{Model: "m", Trust: TrustStateUntrusted, TrustProjectDir: "/repo"}), tw, th)
	m = apply(m, keyRunes("a"))
	if m.trustPrompt == nil {
		t.Fatal("a should not answer the trust prompt")
	}
	if m.input.Value() != "" {
		t.Errorf("typing while the trust prompt is pending leaked into the input: %q", m.input.Value())
	}
}

// A trusted project with resources shows the notice, not the question.
func TestTrustedStateShowsNotice(t *testing.T) {
	m := sized(New(Config{Model: "m", Trust: TrustStateTrusted, TrustProjectDir: "/repo"}), tw, th)
	if m.trustPrompt != nil {
		t.Fatal("trusted project must not raise the trust prompt")
	}
	if !contains(m.View(), "project trusted") {
		t.Errorf("trusted project should show a notice:\n%s", m.View())
	}
}

// With no trust state (no project resources) nothing is shown.
func TestNoTrustStateShowsNothing(t *testing.T) {
	m := sized(New(Config{Model: "m"}), tw, th)
	if m.trustPrompt != nil {
		t.Fatal("no trust state must not raise the trust prompt")
	}
	if contains(m.View(), "trust this project?") || contains(m.View(), "project trusted") {
		t.Errorf("no trust state should show no trust line:\n%s", m.View())
	}
}

// /reload re-asks when the project is still untrusted, and announces when the
// reload now loads the project's resources.
func TestReloadReasksTrustWhenStillUntrusted(t *testing.T) {
	asked := 0
	m := sized(New(Config{
		Model: "m", Trust: TrustStateUntrusted, TrustProjectDir: "/repo",
		TrustProject: func(bool) (string, error) { asked++; return "/repo", nil },
		ReloadContext: func() (ReloadContextResult, error) {
			return ReloadContextResult{Runtime: RuntimeConfig{Model: "m"}, Trust: TrustStateUntrusted}, nil
		},
	}), tw, th)
	// Decline the launch prompt, then /reload: the question comes back.
	m = apply(m, keyRunes("n"))
	m = typeAndEnter(m, "/reload")
	if m.trustPrompt == nil {
		t.Fatal("/reload with the project still untrusted should re-ask")
	}
	if !strings.Contains(m.View(), "trust this project?") {
		t.Errorf("re-asked prompt should render:\n%s", m.View())
	}
}

func TestReloadAnnouncesTrusted(t *testing.T) {
	m := sized(New(Config{
		Model: "m", Trust: TrustStateUntrusted, TrustProjectDir: "/repo",
		ReloadContext: func() (ReloadContextResult, error) {
			return ReloadContextResult{Runtime: RuntimeConfig{Model: "m"}, Trust: TrustStateTrusted}, nil
		},
	}), tw, th)
	// Decline the launch prompt first, so the only possible question after
	// /reload would be one the reload itself raised.
	m = apply(m, keyRunes("n"))
	m = typeAndEnter(m, "/reload")
	if m.trustPrompt != nil {
		t.Fatal("/reload with the project trusted should not ask")
	}
	if !contains(m.View(), "project trusted") {
		t.Errorf("/reload should announce that the project is now trusted:\n%s", m.View())
	}
}
