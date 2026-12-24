package tui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// TestUpArrowRecallsPreviousCommands: Up walks the composer history from the
// newest entry backwards; Down walks forward and, past the newest, restores
// what the user had typed. Both task prompts and slash commands are recorded.
func TestUpArrowRecallsPreviousCommands(t *testing.T) {
	m := sized(New(Config{Model: "m"}), tw, th)

	// Submit two tasks and a slash command through the normal path.
	for _, line := range []string{"first task", "second task", "/thinking high"} {
		m = typeRunes(m, line)
		m = apply(m, tea.KeyMsg{Type: tea.KeyEnter})
	}
	if len(m.history) != 3 {
		t.Fatalf("history = %v, want 3 entries", m.history)
	}

	// Up from the live input recalls the newest entry.
	m = apply(m, tea.KeyMsg{Type: tea.KeyUp})
	if got := m.input.Value(); got != "/thinking high" {
		t.Errorf("after 1st Up input = %q, want %q", got, "/thinking high")
	}
	m = apply(m, tea.KeyMsg{Type: tea.KeyUp})
	if got := m.input.Value(); got != "second task" {
		t.Errorf("after 2nd Up input = %q, want %q", got, "second task")
	}
	m = apply(m, tea.KeyMsg{Type: tea.KeyUp})
	if got := m.input.Value(); got != "first task" {
		t.Errorf("after 3rd Up input = %q, want %q", got, "first task")
	}
	// Up at the oldest entry stays there.
	m = apply(m, tea.KeyMsg{Type: tea.KeyUp})
	if got := m.input.Value(); got != "first task" {
		t.Errorf("Up past the oldest changed input to %q", got)
	}

	// Down walks forward again.
	m = apply(m, tea.KeyMsg{Type: tea.KeyDown})
	if got := m.input.Value(); got != "second task" {
		t.Errorf("after 1st Down input = %q, want %q", got, "second task")
	}
	m = apply(m, tea.KeyMsg{Type: tea.KeyDown})
	if got := m.input.Value(); got != "/thinking high" {
		t.Errorf("after 2nd Down input = %q, want %q", got, "/thinking high")
	}
	// Down past the newest restores the live draft.
	m = apply(m, tea.KeyMsg{Type: tea.KeyDown})
	if got := m.input.Value(); got != "" {
		t.Errorf("after Down past newest input = %q, want empty draft", got)
	}
}

// TestHistoryPreservesDraftWhileBrowsing: what you typed before pressing Up is
// kept and restored when you come back down past the newest entry.
func TestHistoryPreservesDraftWhileBrowsing(t *testing.T) {
	m := sized(New(Config{Model: "m"}), tw, th)
	m = typeRunes(m, "old task")
	m = apply(m, tea.KeyMsg{Type: tea.KeyEnter})
	m = typeRunes(m, "draft in progress")
	m = apply(m, tea.KeyMsg{Type: tea.KeyUp})
	if got := m.input.Value(); got != "old task" {
		t.Fatalf("Up did not recall history: %q", got)
	}
	m = apply(m, tea.KeyMsg{Type: tea.KeyDown})
	if got := m.input.Value(); got != "draft in progress" {
		t.Errorf("Down past newest did not restore draft: %q", got)
	}
}

// TestHistoryResetsOnTyping: editing a recalled entry leaves browsing mode so
// the next Up starts from the newest entry again.
func TestHistoryResetsOnTyping(t *testing.T) {
	m := sized(New(Config{Model: "m"}), tw, th)
	for _, line := range []string{"alpha", "beta"} {
		m = typeRunes(m, line)
		m = apply(m, tea.KeyMsg{Type: tea.KeyEnter})
	}
	m = apply(m, tea.KeyMsg{Type: tea.KeyUp})
	if got := m.input.Value(); got != "beta" {
		t.Fatalf("Up = %q, want beta", got)
	}
	// Type a character — edits the recalled line.
	m = apply(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("!")})
	if m.histIdx != -1 {
		t.Errorf("histIdx = %d after typing, want -1", m.histIdx)
	}
	// The next Up starts at the newest entry, not a stale index.
	m = apply(m, tea.KeyMsg{Type: tea.KeyUp})
	if got := m.input.Value(); got != "beta" {
		t.Errorf("Up after edit = %q, want beta", got)
	}
}

// TestHistoryEmptyIsNoOp: Up with no history leaves the input alone.
func TestHistoryEmptyIsNoOp(t *testing.T) {
	m := sized(New(Config{Model: "m"}), tw, th)
	m = typeRunes(m, "typing")
	m = apply(m, tea.KeyMsg{Type: tea.KeyUp})
	if got := m.input.Value(); got != "typing" {
		t.Errorf("Up with no history changed input to %q", got)
	}
}

// TestHistorySkipsConsecutiveDuplicates: submitting the same line twice in a
// row records it once (shell-like).
func TestHistorySkipsConsecutiveDuplicates(t *testing.T) {
	m := sized(New(Config{Model: "m"}), tw, th)
	for i := 0; i < 2; i++ {
		m = typeRunes(m, "same")
		m = apply(m, tea.KeyMsg{Type: tea.KeyEnter})
	}
	if len(m.history) != 1 {
		t.Errorf("history = %v, want 1 entry (duplicate collapsed)", m.history)
	}
}

// TestSlashMenuWinsOverHistory: while the slash menu is open, Up/Down move the
// highlighted command instead of walking history.
func TestSlashMenuWinsOverHistory(t *testing.T) {
	m := sized(New(Config{Model: "m"}), tw, th)
	m = typeRunes(m, "previous task")
	m = apply(m, tea.KeyMsg{Type: tea.KeyEnter})
	m = typeRunes(m, "/")
	if m.menu == nil {
		t.Fatal("slash menu should be open for '/'")
	}
	before := m.menu.index
	m = apply(m, tea.KeyMsg{Type: tea.KeyDown})
	if m.menu == nil || m.menu.index == before {
		t.Errorf("Down with menu open did not move the highlight (index %d -> %d)", before, m.menu.index)
	}
	if got := m.input.Value(); got != "/" {
		t.Errorf("Down with menu open changed input to %q", got)
	}
}
