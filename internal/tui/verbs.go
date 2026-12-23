package tui

import (
	"fmt"
	"math/rand"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// thinkingVerbs are the whimsical, rotating status words shown while a run is in
// flight (Claude-Code style). One is chosen at run start and rotated every few
// seconds so a long step doesn't feel frozen.
var thinkingVerbs = []string{
	"Cooking", "Percolating", "Noodling", "Conjuring", "Tinkering",
	"Marinating", "Scheming", "Brewing", "Spelunking", "Orchestrating",
	"Pondering", "Whirring", "Galloping", "Beaming", "Moonwalking",
	"Computing", "Wrangling", "Munging", "Hatching", "Riffing",
	"Synthesizing", "Finagling", "Plotting", "Simmering", "Tinkering",
}

// spinnerFrames is the braille spinner cycled each tick.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Thinking-line styles source their colour from the central palette (theme.go):
// the verb/spinner use the accent (pink), the metadata uses muted (dim grey).
var thinkingStyle = accent
var thinkingMeta = muted

// tickMsg drives the thinking-line animation (spinner + verb rotation).
type tickMsg struct{}

const (
	tickInterval  = 120 * time.Millisecond
	verbEveryTick = 25 // ~3s between verb changes (25 * 120ms)
)

// tickCmd schedules the next animation frame.
func tickCmd() tea.Cmd {
	return tea.Tick(tickInterval, func(time.Time) tea.Msg { return tickMsg{} })
}

// randomVerb picks a thinking verb (global rand is auto-seeded in Go 1.20+).
func randomVerb() string { return thinkingVerbs[rand.Intn(len(thinkingVerbs))] }

// handleTick advances the spinner and periodically rotates the verb, rescheduling
// itself only while a run is active (so the animation self-terminates on report).
func (m Model) handleTick(tickMsg) (tea.Model, tea.Cmd) {
	if !m.running {
		return m, nil
	}
	m.spinFrame = (m.spinFrame + 1) % len(spinnerFrames)
	m.tickCount++
	if m.tickCount%verbEveryTick == 0 {
		m.verb = randomVerb()
	}
	return m, tickCmd()
}

// renderThinking is the animated status line shown in place of the hint while a
// run is active, reframed (task 06) to carry a compact activity phrase:
// "⠹ Moonwalking…  editing src/app/app.ts · 12s · 14.4k tok · esc to interrupt".
// The activity phrase comes from the current tool (display-only); the token
// count is Phase 00's live value.
//
// When the agent has said something (the latest finalized assistant prose in
// m.latestSummary), that prose is shown on this line as progress detail: the
// "Latest:" anchor above the input belongs to the user's request, and the
// transcript may have scrolled the agent's last line out of view. The prose is
// used in place of the tool-activity phrase: a model call is in flight and there
// is no current tool, and the phrase would otherwise be a stale one from the
// previous tool (it is cleared on every progressMsg). The elapsed/token/hint
// segment stays so the line still answers "how long / how much" at a glance.
func (m Model) renderThinking() string {
	// Interrupt requested: the line stops pretending kloo is working on the task and
	// says what it is actually doing — waiting for the loop to unwind — with the two
	// keys that end the wait. The verb and spinner would read as "still working".
	if m.interrupting {
		waited := 0
		if !m.interruptAt.IsZero() {
			waited = int(time.Since(m.interruptAt).Seconds())
		}
		return warning.Render("■ interrupting…") + thinkingMeta.Render(fmt.Sprintf(
			"  stopping the run · %ds · esc again to drop it · ctrl-c quits kloo", waited))
	}
	verb := m.verb
	if verb == "" {
		verb = "Working"
	}
	elapsed := 0
	if !m.runStart.IsZero() {
		elapsed = int(time.Since(m.runStart).Seconds())
	}
	spin := spinnerFrames[m.spinFrame%len(spinnerFrames)]
	head := thinkingStyle.Render(fmt.Sprintf("%s %s…", spin, verb))

	// Lead segment: the agent's latest prose as progress detail when there is one,
	// else the tool-activity phrase. Never both: the line is already tight, and the
	// prose is the fresher signal once the model has spoken. The prose is clipped
	// to whatever width is left after the fixed metadata (elapsed, tokens, hint),
	// so the line never truncates the metadata away.
	fixed := []string{
		fmt.Sprintf("%ds", elapsed),
		fmt.Sprintf("%s tok", human(m.status.tokens)),
		"esc to interrupt",
	}
	lead := ""
	if m.latestSummary != "" {
		if room := thinkingProseRoom(m.width, verb, fixed); room > 0 {
			lead = thinkingProse(m.latestSummary, room)
		}
	} else if m.activity != "" {
		lead = m.activity
	}
	parts := make([]string, 0, 4)
	if lead != "" {
		parts = append(parts, lead)
	}
	parts = append(parts, fixed...)
	meta := thinkingMeta.Render("  " + strings.Join(parts, " · "))
	return head + meta
}

// thinkingProseMaxRunes bounds the assistant-prose segment on the thinking line
// even on wide terminals. The line also carries the verb, elapsed, tokens and
// hint; the prose is progress detail, not the anchor (which lives on "Latest:"),
// so a clipped segment is enough to see what the agent is doing.
const thinkingProseMaxRunes = 80

// thinkingProseRoom returns how many runes the assistant-prose segment may use so
// the whole thinking line fits in width. It subtracts the spinner+verb head, the
// two-space separator, the fixed metadata segments and their " · " joins. The
// result is clamped to thinkingProseMaxRunes. Returns 0 when width is unknown
// (unsized model) — callers then clip to thinkingProseMaxRunes.
func thinkingProseRoom(width int, verb string, fixed []string) int {
	if width <= 0 {
		return thinkingProseMaxRunes
	}
	// Head: spinner glyph (1 rune) + space + verb + "…" (1 rune).
	headRunes := 1 + 1 + len([]rune(verb)) + 1
	// Meta: two-space separator + fixed segments + " · " joins.
	metaRunes := 2 + len([]rune(strings.Join(fixed, " · ")))
	room := width - headRunes - metaRunes - len([]rune(" · ")) // one more join for the prose
	if room > thinkingProseMaxRunes {
		room = thinkingProseMaxRunes
	}
	if room < 0 {
		room = 0
	}
	return room
}

// thinkingProse condenses the latest assistant prose to one bounded segment for
// the thinking line: whitespace collapsed to single spaces and clipped to max
// runes with an ellipsis. Empty in → empty out.
func thinkingProse(content string, max int) string {
	s := summaryLine(content)
	if s == "" || max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(r[:max-1]) + "…"
}
