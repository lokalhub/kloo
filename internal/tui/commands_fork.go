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
	m = m.replaceTranscript(m.runner.SessionTranscript())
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
	m = m.replaceTranscript(m.runner.SessionTranscript())
	msg := "session forked: " + old + " → " + label
	if preview != "" {
		msg += "\n  branch point: " + preview
	}
	msg += "\n  the original is unchanged; continue in the fork with:  kloo --resume " + label
	return m.appendItem(infoItem{text: msg})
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
