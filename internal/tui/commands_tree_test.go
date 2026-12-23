package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/lokalhub/kloo/internal/tools"
)

// treeRunner is a fake Runner whose session model is a whole saved family, so
// /tree listing and navigation can be exercised without a real store.
type treeRunner struct {
	renameRunner
	all      []*session.Session
	cur      *session.Session
	switched []string
	swErr    error
}

func newTreeRunner() *treeRunner {
	t0 := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	root := &session.Session{ID: "root", Name: "root-name", Title: "root task", Runs: 3, Created: t0, Updated: t0,
		Transcript: []session.DisplayItem{{Kind: "user", Text: "root prompt"}, {Kind: "assistant", Text: "root answer"}}}
	clone := &session.Session{ID: "clone-a", Title: "root task", Runs: 3, Created: t0.Add(time.Minute), Updated: t0.Add(time.Minute),
		ParentID: "root", Transcript: []session.DisplayItem{{Kind: "user", Text: "clone prompt"}}}
	fork := &session.Session{ID: "fork-b", Name: "branch-b", Title: "root task", Runs: 2, Created: t0.Add(2 * time.Minute), Updated: t0.Add(2 * time.Minute),
		ParentID: "root", ForkAt: 2, Transcript: []session.DisplayItem{{Kind: "user", Text: "fork prompt"}}}
	grand := &session.Session{ID: "fork-c", Title: "root task", Runs: 1, Created: t0.Add(3 * time.Minute), Updated: t0.Add(3 * time.Minute),
		ParentID: "fork-b", ForkAt: 0, Transcript: []session.DisplayItem{{Kind: "user", Text: "grandchild prompt"}}}
	return &treeRunner{
		renameRunner: renameRunner{id: grand.ID},
		all:          []*session.Session{root, clone, fork, grand},
		cur:          grand,
	}
}

func (r *treeRunner) SessionID() string {
	if r.cur != nil {
		return r.cur.ID
	}
	return r.renameRunner.SessionID()
}

func (r *treeRunner) SessionLabel() string {
	if r.cur != nil {
		return r.cur.Label()
	}
	return r.renameRunner.SessionLabel()
}

func (r *treeRunner) SessionTranscript() []session.DisplayItem {
	if r.cur == nil {
		return nil
	}
	return append([]session.DisplayItem(nil), r.cur.Transcript...)
}

func (r *treeRunner) Tree() (*session.TreeNode, []*session.TreeNode) {
	rootID := ""
	if r.cur != nil {
		rootID = r.cur.ID
	}
	return session.Tree(r.all, rootID)
}

func (r *treeRunner) SwitchSession(nameOrID string) (string, error) {
	if r.swErr != nil {
		return r.SessionLabel(), r.swErr
	}
	for _, s := range r.all {
		if s.ID == nameOrID || (s.Name != "" && s.Name == nameOrID) {
			r.cur = s
			r.switched = append(r.switched, s.ID)
			r.id = s.ID
			return s.Label(), nil
		}
	}
	return r.SessionLabel(), errNotFound(nameOrID)
}

type errNotFound string

func (e errNotFound) Error() string { return "session: no session named or id'd " + string(e) }

func treeModel(r Runner) Model {
	return sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
}

func lastInfo(m Model) string {
	for i := len(m.transcript) - 1; i >= 0; i-- {
		if it, ok := m.transcript[i].(infoItem); ok {
			return it.text
		}
	}
	return ""
}

// /tree with no argument lists the lineage rooted at the topmost ancestor:
// every session is numbered depth-first, branches show their fork point or
// clone provenance, the current session is marked, and the lineage path from
// the root to the current session is printed. No run is started.
func TestSlashTreeListsLineage(t *testing.T) {
	r := newTreeRunner()
	m := treeModel(r)
	m = typeAndEnter(m, "/tree")
	got := lastInfo(m)
	for _, want := range []string{
		"session tree",
		"0  root-name", "3 run(s)", "root task",
		"1  └─ clone-a", "clone",
		"2  └─ branch-b", "forked at message 2",
		"3    └─ fork-c", "← current",
		"lineage: root-name → branch-b → fork-c",
	} {
		if want == "" {
			continue
		}
		if !strings.Contains(got, want) {
			t.Errorf("/tree output missing %q:\n%s", want, got)
		}
	}
	// The current marker belongs to fork-c only, not to the root.
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "← current") && !strings.Contains(line, "fork-c") {
			t.Errorf("current marker on wrong row: %q", line)
		}
	}
	if r.switched != nil {
		t.Errorf("/tree with no arg must not switch, switched = %v", r.switched)
	}
	if m.running {
		t.Error("/tree must not start a run")
	}
}

// Regression for PM's request_changes on PR-023: /tree from a sibling leaf
// (clone-a, a direct child of root with no descendants) still lists the whole
// family — branch-b and fork-c included and reachable by number — and marks
// the current session where it actually sits. The listing roots at the
// family's common ancestor, not at the current session's own chain.
func TestSlashTreeListsFamilyFromSiblingLeaf(t *testing.T) {
	r := newTreeRunner()
	// Move the current session to clone-a, a sibling leaf of branch-b.
	r.cur = r.all[1] // clone-a
	m := treeModel(r)
	m = typeAndEnter(m, "/tree")
	got := lastInfo(m)
	for _, want := range []string{
		"session tree",
		"0  root-name",
		"1  └─ clone-a", "← current",
		"2  └─ branch-b",
		"3    └─ fork-c",
		"lineage: root-name → clone-a",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("/tree from sibling leaf missing %q:\n%s", want, got)
		}
	}
	// The current marker is on clone-a only.
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "← current") && !strings.Contains(line, "clone-a") {
			t.Errorf("current marker on wrong row: %q", line)
		}
	}
	// The sibling branch is reachable by number: 2 is branch-b, 3 is fork-c.
	m = typeAndEnter(m, "/tree 3")
	if len(r.switched) != 1 || r.switched[0] != "fork-c" {
		t.Fatalf("switched = %v, want [fork-c] from sibling leaf", r.switched)
	}
	if !strings.Contains(lastInfo(m), "fork-c") {
		t.Errorf("/tree 3 from sibling leaf should switch to fork-c:\n%s", lastInfo(m))
	}
}

// /tree <n> switches to the session at depth-first position n: the runner
// loads it, the visible transcript is replaced with that session's, the
// status counters are reset, and the confirmation names both labels and the
// resume hint.
func TestSlashTreeSwitchesByNumber(t *testing.T) {
	r := newTreeRunner()
	m := treeModel(r)
	// Leave a stale context figure behind to prove the switch resets it.
	m.status.ctxUsed = 4000
	m = typeAndEnter(m, "/tree 1")
	if len(r.switched) != 1 || r.switched[0] != "clone-a" {
		t.Fatalf("switched = %v, want [clone-a]", r.switched)
	}
	got := lastInfo(m)
	for _, want := range []string{"session switched", "fork-c", "clone-a", "--resume clone-a"} {
		if !strings.Contains(got, want) {
			t.Errorf("/tree 1 output missing %q:\n%s", want, got)
		}
	}
	if m.status.ctxUsed != 0 {
		t.Errorf("status counters not reset on switch: ctxUsed = %d", m.status.ctxUsed)
	}
	var users []string
	for _, it := range m.transcript {
		if u, ok := it.(userItem); ok {
			users = append(users, u.text)
		}
	}
	if strings.Join(users, ",") != "clone prompt" {
		t.Errorf("transcript after switch user turns = %v, want the clone's", users)
	}
	if m.sessionLabel() != "clone-a" {
		t.Errorf("header label after switch = %q, want clone-a", m.sessionLabel())
	}
}

// /tree parent steps one level up the lineage; /tree child steps down into
// the first child; /tree <id> and /tree <name> select a session directly.
func TestSlashTreeNavigatesParentChildAndName(t *testing.T) {
	r := newTreeRunner()
	m := treeModel(r)

	m = typeAndEnter(m, "/tree parent")
	if len(r.switched) != 1 || r.switched[0] != "fork-b" {
		t.Fatalf("parent: switched = %v, want [fork-b]", r.switched)
	}
	if !strings.Contains(lastInfo(m), "branch-b") {
		t.Errorf("parent switch should report the branch-b label:\n%s", lastInfo(m))
	}

	// From branch-b, child steps down into fork-c.
	m = typeAndEnter(m, "/tree child")
	if len(r.switched) != 2 || r.switched[1] != "fork-c" {
		t.Fatalf("child: switched = %v, want fork-c second", r.switched)
	}

	// By name: branch-b is fork-b's /rename name.
	m = typeAndEnter(m, "/tree branch-b")
	if len(r.switched) != 3 || r.switched[2] != "fork-b" {
		t.Fatalf("by name: switched = %v, want fork-b third", r.switched)
	}

	// By id: root.
	m = typeAndEnter(m, "/tree root")
	if len(r.switched) != 4 || r.switched[3] != "root" {
		t.Fatalf("by id: switched = %v, want root fourth", r.switched)
	}
	// Now at the root: parent has nowhere to go, and child reaches clone-a.
	m = typeAndEnter(m, "/tree parent")
	if !strings.Contains(lastInfo(m), "root — no parent") {
		t.Errorf("/tree parent at root = %q", lastInfo(m))
	}
	if len(r.switched) != 4 {
		t.Errorf("/tree parent at root must not switch, switched = %v", r.switched)
	}
	m = typeAndEnter(m, "/tree child")
	if len(r.switched) != 5 || r.switched[4] != "clone-a" {
		t.Errorf("child from root: switched = %v, want clone-a", r.switched)
	}
}

// /tree on a session that is already current says so and does not call the
// runner; an unknown number, name or a failing switch leaves the session in
// place and reports the error.
func TestSlashTreeValidationAndErrors(t *testing.T) {
	r := newTreeRunner()
	m := treeModel(r)
	m = typeAndEnter(m, "/tree 3")
	if len(r.switched) != 0 {
		t.Errorf("/tree on the current session must not switch, switched = %v", r.switched)
	}
	if !strings.Contains(lastInfo(m), "already fork-c") {
		t.Errorf("/tree on current = %q", lastInfo(m))
	}

	m = typeAndEnter(m, "/tree 99")
	if got := lastInfo(m); !strings.Contains(got, "no session 99") || !strings.Contains(got, "valid: 0..3") {
		t.Errorf("/tree 99 = %q", got)
	}
	m = typeAndEnter(m, "/tree nope")
	if got := lastInfo(m); !strings.Contains(got, `no session "nope"`) {
		t.Errorf("/tree nope = %q", got)
	}

	r.swErr = errNotFound("x")
	m = typeAndEnter(m, "/tree 0")
	if got := lastInfo(m); !strings.Contains(got, "session is still fork-c") {
		t.Errorf("failed switch should keep the current session:\n%s", got)
	}
	if r.cur.ID != "fork-c" {
		t.Errorf("failed switch moved the session to %q", r.cur.ID)
	}
}

// /tree without a runner or without saved sessions is a clear notice, and a
// switch is refused while a run is active (the same rule /new follows).
func TestSlashTreeNoRunnerNoSessionsAndRunning(t *testing.T) {
	m := typeAndEnter(newSized(), "/tree")
	if !contains(lastInfo(m), "no session attached") {
		t.Errorf("/tree without a runner should say so: %q", lastInfo(m))
	}
	empty := &treeRunner{renameRunner: renameRunner{id: "x"}}
	m = treeModel(empty)
	m = typeAndEnter(m, "/tree")
	if !contains(lastInfo(m), "no saved sessions yet") {
		t.Errorf("/tree with no saved sessions should say so: %q", lastInfo(m))
	}

	r := newTreeRunner()
	m = treeModel(r)
	m.running = true
	m = typeAndEnter(m, "/tree 1")
	if !contains(lastInfo(m), "a run is still active") {
		t.Errorf("/tree <n> while running should refuse: %q", lastInfo(m))
	}
	if len(r.switched) != 0 {
		t.Errorf("/tree <n> while running must not switch, switched = %v", r.switched)
	}
}

// /tree is in the slash-command catalogue and filters by prefix.
func TestSlashTreeInMenu(t *testing.T) {
	names := map[string]bool{}
	for _, c := range slashCommands {
		names[c.name] = true
	}
	if !names["/tree"] {
		t.Fatalf("/tree missing from slashCommands: %v", names)
	}
	m := typeRunes(newSized(), "/tr")
	if got := menuNames(m); len(got) != 1 || got[0] != "/tree" {
		t.Fatalf("/tr should filter to /tree, got %v", got)
	}
}

// End-to-end through the REAL LoopRunner + Store: /clone and /fork build a
// family on disk, Tree() returns it rooted at the original, SwitchSession
// loads a related session (transcript + carry + label follow it), and the
// session switched away from is untouched.
func TestLoopRunnerTreeAndSwitchSessionRealStore(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(root)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	parent := forkSampleSession()
	parent.Created, parent.Updated = now, now
	if err := store.Save(parent); err != nil {
		t.Fatal(err)
	}
	loop := &agent.Loop{}
	r := NewLoopRunner(loop, ws, 0).WithSession(store, parent)
	r.now = func() time.Time { return now }

	cloneLabel, err := r.CloneSession()
	if err != nil {
		t.Fatalf("CloneSession: %v", err)
	}
	cloneID := r.SessionID()
	if _, err := r.ForkSession(r.ForkPoints()[1].Index); err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	forkID := r.SessionID()

	// Tree from the fork: rooted at the original, with both branches under it
	// and the fork marked current.
	tree, path := r.Tree()
	if tree == nil || tree.ID != parent.ID {
		t.Fatalf("Tree root = %+v, want %s", tree, parent.ID)
	}
	// The fork was made from the clone, so the family is root → clone → fork.
	if len(tree.Children) != 1 || tree.Children[0].ID != cloneID {
		t.Fatalf("Tree root children = %+v, want the clone", tree.Children)
	}
	if len(tree.Children[0].Children) != 1 || tree.Children[0].Children[0].ID != forkID {
		t.Fatalf("clone children = %+v, want the fork", tree.Children[0].Children)
	}
	if len(path) != 3 || path[1].ID != cloneID || path[2].ID != forkID || !path[2].Current || path[2].ForkAt != 3 {
		t.Fatalf("Tree path = %+v, want root → clone → current fork (ForkAt 3)", path)
	}

	// Switch to the clone by label: the runner's session, transcript and label
	// follow it; the fork file on disk is untouched.
	label, err := r.SwitchSession(cloneLabel)
	if err != nil {
		t.Fatalf("SwitchSession: %v", err)
	}
	if label != cloneLabel || r.SessionID() != cloneID {
		t.Errorf("SwitchSession → label %q id %q, want %q / %q", label, r.SessionID(), cloneLabel, cloneID)
	}
	if got := len(r.SessionTranscript()); got != 6 {
		t.Errorf("switched transcript len = %d, want 6 (the full clone)", got)
	}
	onDiskFork, err := store.Load(forkID)
	if err != nil {
		t.Fatalf("fork should still load: %v", err)
	}
	if len(onDiskFork.Transcript) != 4 {
		t.Errorf("fork file changed by switch: %+v", onDiskFork.Transcript)
	}

	// Tree from the clone now marks the clone current and is still rooted at
	// the original.
	tree, path = r.Tree()
	if tree.ID != parent.ID || len(path) != 2 || path[1].ID != cloneID || !path[1].Current {
		t.Errorf("Tree after switch: root %s path %+v, want root → clone current", tree.ID, path)
	}

	// Switching back to the fork by id restores its truncated transcript.
	if _, err := r.SwitchSession(forkID); err != nil {
		t.Fatalf("SwitchSession(forkID): %v", err)
	}
	if r.SessionID() != forkID || len(r.SessionTranscript()) != 4 {
		t.Errorf("switch back to fork: id %q transcript %d, want fork with 4 items", r.SessionID(), len(r.SessionTranscript()))
	}

	// An unknown session is an error and leaves the current session in place.
	if _, err := r.SwitchSession("does-not-exist"); err == nil {
		t.Error("SwitchSession(unknown) should error")
	}
	if r.SessionID() != forkID {
		t.Errorf("failed switch moved the session to %q", r.SessionID())
	}

	// A runner with no store cannot switch.
	bare := NewLoopRunner(&agent.Loop{}, ws, 0)
	if _, err := bare.SwitchSession(cloneLabel); err == nil {
		t.Error("SwitchSession without a store should error")
	}
}
