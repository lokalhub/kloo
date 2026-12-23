package tui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/lokalhub/kloo/internal/session"
)

// slashClone duplicates the current session into a new independent session and
// switches to it (/clone). The original stays exactly as it was; the copy gets
// a fresh id (recorded as the parent's child) and the full conversation, so a
// user can try a different direction without risking the session they were in.
func (m Model) slashClone() Model {
	if m.runner == nil {
		return m.appendItem(infoItem{text: "/clone: no session attached — nothing to clone"})
	}
	old := m.sessionLabel()
	label, err := m.runner.CloneSession()
	if err != nil {
		return m.appendItem(infoItem{text: "/clone: " + oneLineErr(err)})
	}
	m.sessionName = label
	m = m.resetStatus().replaceTranscript(m.runner.SessionTranscript())
	return m.appendItem(infoItem{text: "session cloned: " + old + " → " + label +
		"\n  the original is unchanged; continue in the clone with:  kloo --resume " + label})
}

// slashFork branches the current session at an earlier user message (/fork).
// With no argument it lists the branch points (each with its position and a
// preview) so the user can pick one; with a number (1-based position in the
// list, or a transcript index that names a user item) it forks there. The new
// session keeps the transcript through that message and drops everything after
// it — a branch, not a copy — and becomes the current session. The parent is
// untouched.
func (m Model) slashFork(arg string) Model {
	arg = strings.TrimSpace(arg)
	if m.runner == nil {
		return m.appendItem(infoItem{text: "/fork: no session attached — nothing to fork"})
	}
	pts := m.runner.ForkPoints()
	if len(pts) == 0 {
		return m.appendItem(infoItem{text: "/fork: no user messages to branch from yet — run a task first"})
	}
	if arg == "" {
		var b strings.Builder
		b.WriteString("fork from which message?  /fork <n>   (n = position in this list)\n")
		for i, p := range pts {
			fmt.Fprintf(&b, "  %d  %s\n", i+1, p.Preview)
		}
		return m.appendItem(infoItem{text: strings.TrimRight(b.String(), "\n")})
	}
	at, err := resolveForkArg(arg, pts)
	if err != nil {
		return m.appendItem(infoItem{text: "/fork: " + err.Error()})
	}
	old := m.sessionLabel()
	label, err := m.runner.ForkSession(at)
	if err != nil {
		return m.appendItem(infoItem{text: "/fork: " + oneLineErr(err) + "\n  session is still " + old})
	}
	m.sessionName = label
	preview := ""
	for _, p := range pts {
		if p.Index == at {
			preview = p.Preview
			break
		}
	}
	m = m.resetStatus().replaceTranscript(m.runner.SessionTranscript())
	msg := "session forked: " + old + " → " + label
	if preview != "" {
		msg += "\n  branch point: " + preview
	}
	msg += "\n  the original is unchanged; continue in the fork with:  kloo --resume " + label
	return m.appendItem(infoItem{text: msg})
}

// slashNew starts a FRESH session without restarting kloo (/new — Pi parity;
// the in-session counterpart of `kloo --new`). The runner mints a new id and
// empties the transcript and the model-facing carry, the loop drops its carried
// history and prompt gauge, and the visible conversation is cleared back to the
// splash banner — so the next task is the first turn of a new conversation and
// the model is not seeded with the one just left. The session being left stays
// on disk untouched (resume it later with --resume <label>).
//
// A run in flight owns the shared Loop's hooks, so /new refuses while one is
// active rather than racing it; the user presses Esc first (the same rule a
// second task submission follows). With no runner attached it is a clear
// notice, not a panic.
func (m Model) slashNew() Model {
	if m.runner == nil {
		return m.appendItem(infoItem{text: "/new: no session attached — nothing to reset"})
	}
	if m.running || m.abandoned {
		return m.appendItem(infoItem{text: "/new: a run is still active — press Esc to interrupt it first, then /new"})
	}
	old := m.sessionLabel()
	label, err := m.runner.NewSession()
	if err != nil {
		return m.appendItem(infoItem{text: "/new: " + oneLineErr(err) + "\n  session is still " + old})
	}
	m.sessionName = label
	m = m.clearTranscript().resetStatus()
	msg := "new session: " + label
	if old != "" {
		msg += "  (was " + old + ")"
	}
	msg += "\n  starting fresh — the previous session is still saved; resume it with:  kloo --resume " + old
	return m.appendItem(infoItem{text: msg})
}

// clearTranscript empties the visible conversation for /new and shows the
// splash banner again, the same way a fresh launch opens. Unlike
// replaceTranscript (which re-renders a branch), there is nothing to replay:
// the new session has no turns yet. The banner is the boundary line so the
// screen visibly belongs to a new session rather than looking like a cleared
// buffer.
func (m Model) clearTranscript() Model {
	m.transcript = nil
	m.streamIdx = -1
	m.latestSummary = ""
	m.activityLog = nil
	m.userRequest = ""
	m.activity = ""
	if m.vpReady {
		m.vp.SetContent("")
		m.vp.GotoBottom()
	}
	return m.appendItem(infoItem{text: renderBrandBanner(m.version, localeSupportsUTF8(m.getenv))})
}

// resetStatus clears the per-conversation header figures (context gauge, step,
// token spend, compaction count) when /new, /clone or /fork switches to a
// different conversation. Those counters describe the session being left; left
// in place they keep rendering its pressureSegment ("compacting history",
// "context 92% full") and verbose step/tok/⟲N on the header of a conversation
// that has no turns yet. Model, provider, effort, maxSteps/maxTokens and mode
// are configuration, not conversation state, and are kept.
func (m Model) resetStatus() Model {
	m.status.step = 0
	m.status.tokens = 0
	m.status.compactions = 0
	m.status.ctxUsed = 0
	m.status.ctxUsable = 0
	m.status.ctxTrigger = 0
	m.status.ctxFree = 0
	m.status.ctxToCompact = 0
	return m
}

// replaceTranscript swaps the visible conversation for the session's display
// transcript after a /clone or /fork switched sessions. The TUI's transcript
// holds rendered blocks (user/assistant/tool); re-rendering the new session's
// items shows exactly what a resumed launch of that branch would show, instead
// of the parent's later turns lingering on screen. The switch is announced by
// the info line the caller appends afterwards, so the boundary is visible.
func (m Model) replaceTranscript(items []session.DisplayItem) Model {
	out := make([]item, 0, len(items))
	for _, d := range items {
		out = append(out, displayItemToTranscript(d))
	}
	m.transcript = out
	if m.vpReady {
		m.vp.SetContent(m.transcriptContent())
		m.vp.GotoBottom()
	}
	return m
}

// resolveForkArg maps a user-typed /fork argument to a transcript index in pts.
// The list is 1-based (position 1 = the first user message), which is what the
// list printed by /fork shows; a number that is a transcript index (as
// ForkPoints exposes) but not a 1-based position is still accepted when it
// names a user item, so both conventions work. Anything else is an error naming
// the valid range.
func resolveForkArg(arg string, pts []session.ForkPoint) (int, error) {
	n, err := strconv.Atoi(arg)
	if err != nil {
		return 0, fmt.Errorf("%q is not a branch point number (see /fork for the list)", arg)
	}
	// 1-based position first: the list printed by /fork is numbered 1..len.
	if n >= 1 && n <= len(pts) {
		return pts[n-1].Index, nil
	}
	// Fall back to a raw transcript index, if it names one of the user items.
	for _, p := range pts {
		if p.Index == n {
			return p.Index, nil
		}
	}
	return 0, fmt.Errorf("no branch point %d (valid: 1..%d — see /fork)", n, len(pts))
}
