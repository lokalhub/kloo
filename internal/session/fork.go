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

// TreeNode is one session in the lineage tree a workspace's sessions form:
// the saved metadata (id, label, fork point) plus the children branched or
// cloned from it. It is what /tree renders — the parent/child shape that
// ParentID/ForkAt record — with the tree rooted at the family's common
// ancestor across all saved sessions.
type TreeNode struct {
	ID       string
	Name     string
	Label    string // the /rename name when set, else the id
	Title    string
	Runs     int
	ParentID string // the session this one was branched/cloned from ("" for a root)
	ForkAt   int    // index into the PARENT's transcript where this branch starts (0 = start/clone)
	Current  bool
	// Children are the sessions whose ParentID is this node's ID, oldest first.
	Children []*TreeNode
}

// Tree builds the lineage tree of all saved sessions and returns the root
// node of the family the current session (curID) belongs to, plus the path
// from that root down to the current session (empty when curID is not among
// the sessions). The current session is marked on its node.
//
// The root is the family's common ancestor across ALL sessions, not just the
// topmost ancestor of curID: when the family has a single root (the normal
// case) that root is the one shared by every branch, so /tree from any leaf
// or sibling branch lists the whole family. Sibling branches are therefore
// always reachable by number, never hidden because the current session sits
// on another branch.
//
// A session whose parent is not in the store (deleted or hand-edited) is
// treated as a root; a parent cycle (a corrupt or hand-edited file) is broken
// by refusing the attachment that would close it, so a bad file can never
// loop. The listing still prefers the root that reaches the current session:
// when several roots exist (a cycle or an orphan next to a real tree), the
// first root whose subtree contains curID is used, and only when none does
// does it fall back to the first root — so a corrupt neighbour never hides the
// family the current session is in.
func Tree(all []*Session, curID string) (*TreeNode, []*TreeNode) {
	byID := make(map[string]*TreeNode, len(all))
	nodes := make([]*TreeNode, 0, len(all))
	for _, s := range all {
		if s == nil {
			continue
		}
		n := &TreeNode{
			ID: s.ID, Name: s.Name, Label: s.Label(), Title: s.Title,
			Runs: s.Runs, ParentID: s.ParentID, ForkAt: s.ForkAt, Current: s.ID == curID,
		}
		byID[s.ID] = n
		nodes = append(nodes, n)
	}
	// Refuse only the attachments that would close a cycle: walking up from
	// the parent must not reach this node. A mutual pair (a↔b) has no valid
	// root, so both links are refused and each stays a root of its own rather
	// than looping. attached records the links that were actually made, so a
	// refused link does not make either node look like someone's child.
	attached := make(map[*TreeNode]bool, len(nodes))
	for _, n := range nodes {
		parent := byID[n.ParentID]
		if parent == nil || parent == n {
			continue
		}
		if reaches(parent, n, byID) {
			continue
		}
		parent.Children = append(parent.Children, n)
		attached[n] = true
	}
	// The roots are the nodes with no parent link in the tree: the families
	// that have no saved ancestor (a lone root session, an orphan, a broken
	// cycle). The family's common ancestor across ALL sessions is the first
	// root in store order (oldest first — Store.All sorts by Created then ID),
	// so the listing is deterministic and the whole family is always shown
	// from any branch. Prefer a root whose subtree contains the current
	// session so a corrupt neighbour (an orphan or cycle root that sorts
	// first) cannot hide the family the current session is actually in.
	var roots []*TreeNode
	for _, n := range nodes {
		if !attached[n] {
			roots = append(roots, n)
		}
	}
	if len(roots) == 0 {
		return nil, nil
	}
	cur := byID[curID]
	root := roots[0]
	var path []*TreeNode
	if cur != nil {
		for _, r := range roots {
			if p := findPath(r, cur); len(p) > 0 {
				root, path = r, p
				break
			}
		}
	}
	return root, path
}

// reaches reports whether target is reachable from start by following the
// parent links (used to refuse an attachment that would close a cycle).
func reaches(start, target *TreeNode, byID map[string]*TreeNode) bool {
	seen := map[*TreeNode]bool{}
	for n := start; n != nil && !seen[n]; n = byID[n.ParentID] {
		if n == target {
			return true
		}
		seen[n] = true
	}
	return false
}

// findPath returns the chain root → target in the tree, or nil if target is
// not under root.
func findPath(root, target *TreeNode) []*TreeNode {
	if root == nil || target == nil {
		return nil
	}
	var path []*TreeNode
	var walk func(n *TreeNode) bool
	walk = func(n *TreeNode) bool {
		path = append(path, n)
		if n == target {
			return true
		}
		for _, c := range n.Children {
			if walk(c) {
				return true
			}
		}
		path = path[:len(path)-1]
		return false
	}
	if walk(root) {
		return path
	}
	return nil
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
