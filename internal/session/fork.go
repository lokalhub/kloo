package session

import (
	"fmt"
	"time"

	"github.com/lokalhub/kloo/internal/llm"
)

// ForkPoint is one selectable branch point: a user message in a session's
// transcript, with its transcript index and a short preview so a caller (the
// TUI's /fork picker, the CLI's `kloo fork --at`) can show and choose it.
type ForkPoint struct {
	Index   int    // index into the session's Transcript
	Preview string // the user message, collapsed to one bounded line
}

// ForkPoints returns the user messages in s.Transcript, oldest first, as
// branch points. /fork branches from one of these: the child keeps the
// transcript UP TO AND INCLUDING that message and drops everything after it,
// so the branch re-asks from that point. A session with no user messages has
// no branch points (a /clone copies the whole thing instead).
func ForkPoints(sess *Session) []ForkPoint {
	if sess == nil {
		return nil
	}
	var out []ForkPoint
	for i, it := range sess.Transcript {
		if it.Kind != "user" {
			continue
		}
		out = append(out, ForkPoint{Index: i, Preview: previewText(it.Text)})
	}
	return out
}

// previewText collapses a message to one bounded line for a picker row.
func previewText(s string) string {
	line := ""
	prevSpace := false
	for _, r := range s {
		switch r {
		case '\n', '\r', '\t':
			r = ' '
		}
		if r == ' ' {
			if prevSpace || line == "" {
				continue
			}
			prevSpace = true
			line += " "
			continue
		}
		prevSpace = false
		line += string(r)
	}
	runes := []rune(line)
	if len(runes) > 72 {
		return string(runes[:71]) + "…"
	}
	return line
}

// CloneSession makes an independent COPY of src: a new id, no name (the child
// must not collide with the parent's /rename name — SetName refuses that), the
// same title/model/verify/lint and the full transcript and messages. The parent
// is untouched. Returns the new session; it is NOT saved here — the caller
// decides when to persist (the TUI attaches it to the runner; the CLI writes it
// via Store.Save).
func CloneSession(src *Session, now time.Time) *Session {
	return CloneSessionWithID(src, now, NewID(now))
}

// CloneSessionWithID is CloneSession with a caller-chosen id (see FreshID: a
// store-aware caller passes Store.FreshID so the child cannot collide with the
// parent's file when both are created in the same second).
func CloneSessionWithID(src *Session, now time.Time, id string) *Session {
	if src == nil {
		return nil
	}
	child := &Session{
		ID:       id,
		Title:    src.Title,
		Model:    src.Model,
		Provider: src.Provider,
		Endpoint: src.Endpoint,
		Verify:   src.Verify,
		Lint:     src.Lint,
		Runs:     src.Runs,
		Created:  now,
		Updated:  now,
		ParentID: src.ID,
		ForkAt:   0,
	}
	child.Messages = append(child.Messages, src.Messages...)
	child.Transcript = append(child.Transcript, src.Transcript...)
	return child
}

// ForkSession branches src at a user message: the child keeps the transcript
// through that message (inclusive) and drops everything after it, so the
// conversation resumes from that point on a new branch. at is the transcript
// index of a user item (a ForkPoints Index) — not the user-message ordinal, so
// a caller can pass the picker's Index directly.
//
// The child's Runs and Messages are rebuilt from the retained transcript so the
// model-facing carry matches what is on screen: a fork that kept the parent's
// full Messages would silently feed the model the turns the user just branched
// away from. Returns an error when at is not a user message (branching from a
// tool/assistant line would split a turn) or is out of range.
func ForkSession(src *Session, at int, now time.Time) (*Session, error) {
	return ForkSessionWithID(src, at, now, NewID(now))
}

// ForkSessionWithID is ForkSession with a caller-chosen id (see FreshID).
func ForkSessionWithID(src *Session, at int, now time.Time, id string) (*Session, error) {
	if src == nil {
		return nil, fmt.Errorf("session: fork: no session")
	}
	if at < 0 || at >= len(src.Transcript) {
		return nil, fmt.Errorf("session: fork: index %d is outside the transcript (0..%d)", at, len(src.Transcript)-1)
	}
	if src.Transcript[at].Kind != "user" {
		return nil, fmt.Errorf("session: fork: item %d is a %q item, not a user message", at, src.Transcript[at].Kind)
	}
	child := &Session{
		ID:       id,
		Title:    src.Title,
		Model:    src.Model,
		Provider: src.Provider,
		Endpoint: src.Endpoint,
		Verify:   src.Verify,
		Lint:     src.Lint,
		Created:  now,
		Updated:  now,
		ParentID: src.ID,
		ForkAt:   at,
	}
	child.Transcript = append(child.Transcript, src.Transcript[:at+1]...)
	// Rebuild the model-facing carry from the retained transcript, one message
	// per retained item (user → user, assistant/tool → assistant), the same
	// mapping transcriptAsHistory uses on resume. Runs counts the user prompts
	// retained, so a fork of a 3-run session at run 2 reports 2 runs.
	child.Messages = messagesFromTranscript(child.Transcript)
	for _, it := range child.Transcript {
		if it.Kind == "user" {
			child.Runs++
		}
	}
	return child, nil
}

// NewSession makes a FRESH, empty session in the same workspace — the /new
// command: a new id (the store-aware caller passes FreshID so it cannot collide
// with the session just left behind), no transcript, no model-facing carry, no
// parent. The workspace-scoped settings that make a session a kloo session in
// this project — verify/lint and the model triple — are inherited from the
// session being left, so a fresh session does not silently lose the project's
// verify command or the model the user switched to. It is NOT saved here; the
// caller attaches it to the runner and the first run persists it (a /new with
// no run leaves no clutter, the same as a fresh launch).
func NewSession(src *Session, now time.Time, id string) *Session {
	sess := &Session{ID: id, Created: now, Updated: now}
	if src != nil {
		sess.Model = src.Model
		sess.Provider = src.Provider
		sess.Endpoint = src.Endpoint
		sess.Verify = src.Verify
		sess.Lint = src.Lint
	}
	return sess
}

// messagesFromTranscript maps display items to the model-facing carry: user
// items become user messages, assistant/tool items become assistant messages
// (a one-line tool summary is what the model saw as its own turn). Empty text
// is skipped. It mirrors the TUI's transcriptAsHistory so a forked session's
// carry is the same shape a resumed session would rebuild.
func messagesFromTranscript(items []DisplayItem) []llm.Message {
	out := make([]llm.Message, 0, len(items))
	for _, it := range items {
		if it.Text == "" {
			continue
		}
		role := "assistant"
		if it.Kind == "user" {
			role = "user"
		}
		out = append(out, llm.Message{Role: role, Content: it.Text})
	}
	return out
}
