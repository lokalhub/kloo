package tui

import (
	"strings"
)

// activityKind selects the glyph/colour of a compact activity-log entry (C8). It
// mirrors the mock's ✓ done (green) / → running (accent) / ✗ fail (red) / dim info.
type activityKind int

const (
	actDone activityKind = iota // completed step (✓, green)
	actRun                      // in-progress / launched (→, accent)
	actFail                     // failed step (✗, red)
	actInfo                     // neutral note, e.g. a model-call retry (dim)
)

// activityEntry is one line of the compact active-run log.
type activityEntry struct {
	kind activityKind
	text string
}

// maxActivityLog bounds how many entries are retained; the log renders only the
// most recent activityLogVisible of these. Kept small — this is a live glance, not
// the transcript (which still records everything).
const (
	maxActivityLog     = 12
	activityLogVisible = 4
)

// pushActivity appends an entry to the rolling activity log (copy-on-write, capped),
// returning the updated model. Consecutive exact-duplicate entries are collapsed so
// a repeated identical tool call doesn't spam the glance log.
func (m Model) pushActivity(kind activityKind, text string) Model {
	text = strings.TrimSpace(text)
	if text == "" {
		return m
	}
	if n := len(m.activityLog); n > 0 && m.activityLog[n-1].kind == kind && m.activityLog[n-1].text == text {
		return m
	}
	next := make([]activityEntry, 0, len(m.activityLog)+1)
	next = append(next, m.activityLog...)
	next = append(next, activityEntry{kind: kind, text: text})
	if len(next) > maxActivityLog {
		next = next[len(next)-maxActivityLog:]
	}
	m.activityLog = next
	return m
}

// glyph returns the leading marker for an entry's kind.
func (e activityEntry) glyph() string {
	switch e.kind {
	case actDone:
		return glyphPass // ✓
	case actRun:
		return "→"
	case actFail:
		return glyphFail // ✗
	default:
		return "·"
	}
}

// styled renders the entry as "<glyph> <text>" in its kind's colour.
func (e activityEntry) styled() string {
	line := e.glyph() + " " + e.text
	switch e.kind {
	case actDone:
		return success.Render(line)
	case actRun:
		return accent.Render(line)
	case actFail:
		return danger.Render(line)
	default:
		return muted.Render(line)
	}
}

// summaryLine condenses finalized assistant prose to one line for the pinned
// "Latest assistant" region: collapse whitespace/newlines and keep the leading
// sentence-ish chunk. Empty in → empty out (region stays hidden).
func summaryLine(content string) string {
	s := strings.Join(strings.Fields(content), " ")
	return s
}

// latestAnchor returns the pinned "Latest:" anchor shown while a run is in flight.
//
// It is the USER'S latest message, not the agent's last thinking/prose line: the
// anchor answers "what am I waiting for?", and an assistant "I'll start by reading
// the brief…" is progress detail, not the request. The user's line is condensed to
// one line so a long request cannot eat the active-run region; empty when a run was
// started without a request (e.g. a test/model constructed mid-run), so the region
// stays hidden rather than showing a stale assistant line as the anchor.
func (m Model) latestAnchor() string {
	return strings.Join(strings.Fields(m.userRequest), " ")
}
