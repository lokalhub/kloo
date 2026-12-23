package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// headerLine returns the content line of the rendered header (between borders).
func headerLine(m Model) string {
	return strings.Split(m.View(), "\n")[1]
}

// TestHeaderReframeLeadsModelEffort (task 06): the header leads with
// `kloo • model • effort` + the live token total; step is present but demoted
// (appears after the lead), and the header never leads with step.
func TestHeaderReframeLeadsModelEffort(t *testing.T) {
	m := sized(New(Config{Version: "0.2.0", Model: "test-model", Effort: "medium", MaxSteps: 80, MaxTokens: 200000}), tw, th)
	m.verbose = true // the counters live under /verbose now; the quiet default has its own tests
	m = apply(m, progressMsg{Model: "test-model", Step: 18, MaxSteps: 80, Tokens: 14400, MaxTokens: 200000})
	h := headerLine(m)

	if !contains(h, "kloo v0.2.0  test-model · medium") {
		t.Errorf("header should lead with kloo • version • model • effort:\n%s", h)
	}
	if !contains(h, "14.4k/200k tok") || contains(h, "0/200k tok") {
		t.Errorf("header should show the live non-zero token total:\n%s", h)
	}
	if !contains(h, "step 18/80") {
		t.Errorf("step should still be present (demoted):\n%s", h)
	}
	if strings.Index(h, "kloo") > strings.Index(h, "step") {
		t.Errorf("model/effort must precede the demoted step:\n%s", h)
	}
	requireGolden(t, "header-reframe.golden", m.View())
}

// TestThinkingLineActivity (task 06): the thinking line carries the tool-derived
// activity phrase alongside the live token count.
func TestThinkingLineActivity(t *testing.T) {
	m := sized(New(Config{Model: "test-model", MaxSteps: 80, MaxTokens: 200000}), tw, th)
	m = apply(m,
		progressMsg{Tokens: 14400, MaxTokens: 200000},
		toolEventMsg{Name: "run_command", Command: "npm run build", ExitCode: 0},
	)
	m.running = true
	m.verb = "Percolating"
	m.runStart = time.Now()
	line := m.renderThinking()

	if !strings.Contains(line, "running npm run build") {
		t.Errorf("thinking line missing activity phrase: %q", line)
	}
	if !strings.Contains(line, "14.4k tok") || strings.Contains(line, "0 tok") {
		t.Errorf("thinking line missing live token count: %q", line)
	}
}

// TestThinkingLineCarriesLatestProse: when the agent has spoken, the thinking
// line shows its latest prose as progress detail (the "Latest:" anchor is the
// user's request). The prose replaces the tool-activity phrase — the phrase is
// cleared on each progressMsg, so it would be stale — and the metadata stays.
func TestThinkingLineCarriesLatestProse(t *testing.T) {
	cases := []struct {
		name    string
		msgs    []tea.Msg
		want    string
		notWant string
	}{
		{
			name: "prose replaces the stale activity phrase",
			msgs: []tea.Msg{
				toolEventMsg{Name: "run_command", Command: "npm run build", ExitCode: 0},
				progressMsg{Tokens: 14400, MaxTokens: 200000},
				streamDeltaMsg{Content: "Build passes."},
				streamDoneMsg{},
			},
			want:    "Build passes.",
			notWant: "running npm run build",
		},
		{
			name: "no prose falls back to the activity phrase",
			msgs: []tea.Msg{
				progressMsg{Tokens: 14400, MaxTokens: 200000},
				toolEventMsg{Name: "run_command", Command: "npm run build", ExitCode: 0},
			},
			want: "running npm run build",
		},
		{
			name: "whitespace and newlines in prose are collapsed",
			msgs: []tea.Msg{
				progressMsg{Tokens: 14400, MaxTokens: 200000},
				streamDeltaMsg{Content: "line one\n  line two\tthree"},
				streamDoneMsg{},
			},
			want: "line one line two three",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := sized(New(Config{Model: "test-model", MaxSteps: 80, MaxTokens: 200000}), tw, th)
			m = apply(m, tc.msgs...)
			m.running = true
			m.verb = "Percolating"
			m.spinFrame = 0
			m.runStart = time.Now().Add(-12 * time.Second)
			line := m.renderThinking()
			if !strings.Contains(line, tc.want) {
				t.Errorf("thinking line missing %q: %q", tc.want, line)
			}
			if tc.notWant != "" && strings.Contains(line, tc.notWant) {
				t.Errorf("thinking line should not carry %q: %q", tc.notWant, line)
			}
			for _, meta := range []string{"12s", "14.4k tok", "esc to interrupt"} {
				if !strings.Contains(line, meta) {
					t.Errorf("thinking line lost metadata %q: %q", meta, line)
				}
			}
		})
	}
}

// TestThinkingLineProseClippedToWidth: a long prose line is clipped so the
// elapsed/token/hint metadata always stays on screen (the line is rendered
// through truncate(m.width), so an unbounded prose would cut the metadata off).
func TestThinkingLineProseClippedToWidth(t *testing.T) {
	long := strings.Repeat("the quick brown fox jumps over the lazy dog. ", 8)
	m := sized(New(Config{Model: "test-model", MaxSteps: 80, MaxTokens: 200000}), 100, th)
	m = apply(m, progressMsg{Tokens: 14400, MaxTokens: 200000}, streamDeltaMsg{Content: long}, streamDoneMsg{})
	m.running = true
	m.verb = "Cooking"
	m.runStart = time.Now().Add(-12 * time.Second)

	line := m.renderThinking()
	if w := lipgloss.Width(line); w > 100 {
		t.Errorf("thinking line is %d columns, want <= 100: %q", w, line)
	}
	for _, meta := range []string{"12s", "14.4k tok", "esc to interrupt"} {
		if !strings.Contains(line, meta) {
			t.Errorf("long prose pushed metadata %q off the line: %q", meta, line)
		}
	}
	if !strings.Contains(line, "…") {
		t.Errorf("long prose should be clipped with an ellipsis: %q", line)
	}
}

// TestThinkingProseBounded: the prose segment is rune-safe and capped.
func TestThinkingProseBounded(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"empty in empty out", "", 80, ""},
		{"zero room", "hello", 0, ""},
		{"short prose kept whole", "hello world", 80, "hello world"},
		{"collapses whitespace", "a\n b\t c", 80, "a b c"},
		{"clipped with ellipsis", "abcdefghij", 5, "abcd…"},
		{"one rune room", "abcdef", 1, "…"},
		{"multibyte clipped on a rune boundary", "héllo wörld", 5, "héll…"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := thinkingProse(tc.in, tc.max); got != tc.want {
				t.Errorf("thinkingProse(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
		})
	}
}

// TestActivityPhraseFromTools (task 06): the activity field is derived per tool.
func TestActivityPhraseFromTools(t *testing.T) {
	cases := []struct {
		msg  toolEventMsg
		want string
	}{
		{toolEventMsg{Name: "edit_file", Path: "src/app/app.ts"}, "editing src/app/app.ts"},
		{toolEventMsg{Name: "run_command", Command: "npm run build"}, "running npm run build"},
		{toolEventMsg{Name: "read_file", Summary: "app.go (42 lines)"}, "reading app.go (42 lines)"},
	}
	for _, tc := range cases {
		if got := activityPhrase(tc.msg); got != tc.want {
			t.Errorf("activityPhrase(%+v) = %q, want %q", tc.msg, got, tc.want)
		}
	}
}

// TestThinkingLineFrame (task 06, Product): a deterministic thinking-line frame
// with a frozen spinner glyph + elapsed, matching thinking-line.html at intent —
// verb + activity phrase + non-zero token total + esc-to-interrupt affordance.
// The frozen state (fixed verb/spinFrame, runStart 12s in the past → elapsed=12s)
// makes the golden stable the same way the static mock is.
func TestThinkingLineFrame(t *testing.T) {
	m := sized(New(Config{Model: "test-model", MaxSteps: 80, MaxTokens: 200000}), tw, th)
	m = apply(m,
		progressMsg{Tokens: 14400, MaxTokens: 200000},
		toolEventMsg{Name: "edit_file", Path: "src/app/app.ts", Search: "x", Replace: "y"},
	)
	m.running = true
	m.verb = "Moonwalking"
	m.spinFrame = 2                                // spinnerFrames[2] == "⠹" (matches the mock)
	m.runStart = time.Now().Add(-12 * time.Second) // elapsed renders as a stable 12s

	line := m.renderThinking()
	for _, want := range []string{"⠹ Moonwalking…", "editing src/app/app.ts", "12s", "14.4k tok", "esc to interrupt"} {
		if !strings.Contains(line, want) {
			t.Errorf("thinking-line frame missing %q: %q", want, line)
		}
	}
	requireGolden(t, "thinking-line.golden", line+"\n")
}

// TestActivityClearsOnReport (task 06): a finished run shows no stale phrase.
func TestActivityClearsOnReport(t *testing.T) {
	m := apply(tall(), toolEventMsg{Name: "run_command", Command: "npm run build", ExitCode: 0})
	if m.activity == "" {
		t.Fatal("activity should be set after a tool event")
	}
	m2 := apply(m, reportMsg{Reason: "success", Steps: 1})
	if m2.activity != "" {
		t.Errorf("activity should clear on report, got %q", m2.activity)
	}
}
