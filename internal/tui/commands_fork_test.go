package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/lokalhub/kloo/internal/tools"
)

// forkRunner is a fake Runner whose session model supports clone/fork, so the
// /clone and /fork commands can be exercised without a store.
type forkRunner struct {
	renameRunner
	sess  *session.Session
	calls int
	err   error
}

func (r *forkRunner) CloneSession() (string, error) {
	r.calls++
	if r.err != nil {
		return r.sessionLabelOrID(), r.err
	}
	child := session.CloneSessionWithID(r.sess, time.Date(2026, 6, 22, 14, 0, 0, 0, time.UTC), "clone-1")
	r.sess = child
	r.id = child.ID
	return child.Label(), nil
}

// SessionLabel/SessionID prefer the live session (the fake's renameRunner
// fields are only the initial label), so a clone/fork switch is reflected.
func (r *forkRunner) SessionLabel() string {
	if r.sess != nil {
		return r.sess.Label()
	}
	return r.renameRunner.SessionLabel()
}

func (r *forkRunner) SessionID() string {
	if r.sess != nil {
		return r.sess.ID
	}
	return r.renameRunner.SessionID()
}

func (r *forkRunner) ForkSession(at int) (string, error) {
	r.calls++
	if r.err != nil {
		return r.sessionLabelOrID(), r.err
	}
	child, err := session.ForkSessionWithID(r.sess, at, time.Date(2026, 6, 22, 14, 0, 0, 0, time.UTC), "fork-1")
	if err != nil {
		return r.sessionLabelOrID(), err
	}
	r.sess = child
	r.id = child.ID
	return child.Label(), nil
}

func (r *forkRunner) ForkPoints() []session.ForkPoint { return session.ForkPoints(r.sess) }

// NewSession switches the fake to a FRESH session (new id, empty transcript and
// carry) and records the call, so /new can be exercised alongside clone/fork.
func (r *forkRunner) NewSession() (string, error) {
	r.newCalls++
	if r.newErr != nil {
		return r.sessionLabelOrID(), r.newErr
	}
	fresh := session.NewSession(r.sess, time.Date(2026, 6, 22, 14, 0, 0, 0, time.UTC), "new-session-id")
	r.sess = fresh
	r.id = fresh.ID
	r.name = ""
	return fresh.Label(), nil
}

// SessionInfo reports the fake's current session, so /session can be exercised
// alongside the real runner.
func (r *forkRunner) SessionInfo() (SessionInfo, bool) {
	if r.sess == nil {
		return SessionInfo{}, false
	}
	s := r.sess
	return SessionInfo{
		ID: s.ID, Name: s.Name, Label: s.Label(), Title: s.Title, Model: s.Model, Provider: s.Provider,
		Runs: s.Runs, Messages: len(s.Messages), Transcript: len(s.Transcript), ParentID: s.ParentID,
		Created: formatSessionTime(s.Created), Updated: formatSessionTime(s.Updated),
	}, true
}

func (r *forkRunner) SessionTranscript() []session.DisplayItem {
	if r.sess == nil {
		return nil
	}
	return append([]session.DisplayItem(nil), r.sess.Transcript...)
}

func (r *forkRunner) sessionLabelOrID() string {
	if r.sess != nil {
		return r.sess.Label()
	}
	return r.id
}

func forkSampleSession() *session.Session {
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	return &session.Session{
		ID: "20260622-130000", Name: "kloo-lokal", Title: "rework tabs", Model: "m",
		Runs: 2, Created: now, Updated: now,
		Transcript: []session.DisplayItem{
			{Kind: "user", Text: "first task"},
			{Kind: "assistant", Text: "first answer"},
			{Kind: "tool", Text: "edited a.go"},
			{Kind: "user", Text: "second task"},
			{Kind: "assistant", Text: "second answer"},
			{Kind: "user", Text: "third task"},
		},
	}
}

// /clone duplicates the session, switches to the copy, and reports both labels
// with a --resume hint for the clone.
func TestSlashCloneDuplicatesSession(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/clone")
	if r.calls != 1 {
		t.Fatalf("CloneSession called %d times, want 1", r.calls)
	}
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	for _, want := range []string{"session cloned", "kloo-lokal", "clone-1", "--resume clone-1"} {
		if !strings.Contains(got, want) {
			t.Errorf("/clone output missing %q:\n%s", want, got)
		}
	}
	if r.sess.ID != "clone-1" || r.sess.ParentID != "20260622-130000" {
		t.Errorf("clone session = %+v, want id clone-1 parent 20260622-130000", r.sess)
	}
	if len(r.sess.Transcript) != 6 {
		t.Errorf("clone transcript len = %d, want 6 (full copy)", len(r.sess.Transcript))
	}
}

// /fork with no argument lists the branch points (numbered, with previews) and
// starts no fork.
func TestSlashForkNoArgListsBranchPoints(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/fork")
	if r.calls != 0 {
		t.Errorf("/fork with no arg must not fork, calls = %d", r.calls)
	}
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	for _, want := range []string{"fork from which message?", "1  first task", "2  second task", "3  third task"} {
		if !strings.Contains(got, want) {
			t.Errorf("/fork listing missing %q:\n%s", want, got)
		}
	}
}

// /fork 2 branches at the second user message (transcript index 3): the fork
// keeps the transcript through it, drops the later turns, records the parent
// and branch point, and becomes the current session.
func TestSlashForkAtPosition(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/fork 2")
	if r.calls != 1 {
		t.Fatalf("ForkSession called %d times, want 1", r.calls)
	}
	if r.sess.ID != "fork-1" || r.sess.ParentID != "20260622-130000" || r.sess.ForkAt != 3 {
		t.Errorf("fork session = %+v, want id fork-1 parent 20260622-130000 at 3", r.sess)
	}
	if len(r.sess.Transcript) != 4 {
		t.Errorf("fork transcript len = %d, want 4", len(r.sess.Transcript))
	}
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	for _, want := range []string{"session forked", "kloo-lokal", "fork-1", "branch point: second task", "--resume fork-1"} {
		if !strings.Contains(got, want) {
			t.Errorf("/fork output missing %q:\n%s", want, got)
		}
	}
	// The visible transcript was replaced with the fork's retained items (the
	// parent's later "second answer"/"third task" must not linger on screen).
	// The viewport holds the tail of the re-rendered branch; the transcript
	// itself holds exactly the retained items plus the confirmation line.
	v := m.View()
	if !contains(v, "second task") || !contains(v, "branch point: second task") {
		t.Errorf("fork view missing the retained branch point:\n%s", v)
	}
	if contains(v, "third task") || contains(v, "second answer") {
		t.Errorf("fork view still shows turns after the branch point:\n%s", v)
	}
	for _, it := range m.transcript {
		if u, ok := it.(userItem); ok && u.text == "third task" {
			t.Errorf("fork transcript still holds the parent's later turn: %+v", u)
		}
	}
}

// /clone re-renders the full copied conversation and the header follows the
// clone's id.
func TestSlashCloneUpdatesTranscriptAndHeader(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/clone")
	// The full copied conversation is re-rendered (the small test viewport
	// shows the tail; the transcript holds every item) and the header follows
	// the clone's id.
	var userTexts []string
	for _, it := range m.transcript {
		if u, ok := it.(userItem); ok {
			userTexts = append(userTexts, u.text)
		}
	}
	if strings.Join(userTexts, ",") != "first task,second task,third task" {
		t.Errorf("clone transcript user turns = %v, want the full copied conversation", userTexts)
	}
	v := m.View()
	for _, want := range []string{"third task", "clone-1"} {
		if !contains(v, want) {
			t.Errorf("clone view missing %q:\n%s", want, v)
		}
	}
}

// /fork accepts a raw transcript index too (the index ForkPoints exposes), and
// rejects a non-number or out-of-range value with a clear message, leaving the
// session unchanged.
func TestSlashForkArgValidation(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)

	m = typeAndEnter(m, "/fork nope")
	if r.calls != 0 {
		t.Error("/fork nope must not fork")
	}
	if got := m.transcript[len(m.transcript)-1].(infoItem).text; !strings.Contains(got, "not a branch point number") {
		t.Errorf("/fork nope output = %q", got)
	}

	m = typeAndEnter(m, "/fork 99")
	if r.calls != 0 {
		t.Error("/fork 99 must not fork")
	}
	if got := m.transcript[len(m.transcript)-1].(infoItem).text; !strings.Contains(got, "no branch point 99") || !strings.Contains(got, "valid: 1..3") {
		t.Errorf("/fork 99 output = %q", got)
	}

	// Transcript index 5 is the third user message (the 1-based list would map
	// 5 past the end, so this exercises the index fallback).
	m = typeAndEnter(m, "/fork 5")
	if r.calls != 1 || r.sess.ForkAt != 5 {
		t.Errorf("/fork 5: calls=%d forkAt=%d, want 1 and 5", r.calls, r.sess.ForkAt)
	}
}

// /fork and /clone with no runner attached are clear notices, not panics.
func TestSlashForkCloneNoRunner(t *testing.T) {
	m := typeAndEnter(newSized(), "/clone")
	if !contains(m.View(), "no session attached") {
		t.Errorf("/clone with no runner should say so:\n%s", m.View())
	}
	m = typeAndEnter(newSized(), "/fork 1")
	if !contains(m.View(), "no session attached") {
		t.Errorf("/fork with no runner should say so:\n%s", m.View())
	}
}

// A fork failure (no user messages yet) says so and leaves the session alone.
func TestSlashForkEmptyTranscript(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "empty"}, sess: &session.Session{ID: "empty"}}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/fork")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "no user messages to branch from") {
		t.Errorf("/fork on an empty session = %q", got)
	}
	if r.calls != 0 {
		t.Error("/fork on an empty session must not fork")
	}
}

// /clone and /fork are in the slash-command catalogue and filter by prefix.
func TestSlashCloneForkInMenu(t *testing.T) {
	names := map[string]bool{}
	for _, c := range slashCommands {
		names[c.name] = true
	}
	if !names["/clone"] || !names["/fork"] {
		t.Fatalf("/clone or /fork missing from slashCommands: %v", names)
	}
	m := typeRunes(newSized(), "/cl")
	if got := menuNames(m); len(got) != 1 || got[0] != "/clone" {
		t.Fatalf("/cl should filter to /clone, got %v", got)
	}
	m = typeRunes(newSized(), "/fo")
	if got := menuNames(m); len(got) != 1 || got[0] != "/fork" {
		t.Fatalf("/fo should filter to /fork, got %v", got)
	}
}

// End-to-end through the REAL LoopRunner + Store: /clone writes an independent
// child file (parent untouched), /fork writes a truncated branch, and the
// runner's live label and fork points follow the new session.
func TestLoopRunnerCloneAndForkRealStore(t *testing.T) {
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
	r.now = func() time.Time { return now } // same second as the parent: FreshID must avoid collision

	// /clone: fresh id, parent file untouched, child saved.
	cloneLabel, err := r.CloneSession()
	if err != nil {
		t.Fatalf("CloneSession: %v", err)
	}
	if cloneLabel == parent.ID {
		t.Errorf("clone id collides with parent: %q", cloneLabel)
	}
	loadedParent, err := store.Load(parent.ID)
	if err != nil {
		t.Fatalf("parent should still load: %v", err)
	}
	if len(loadedParent.Transcript) != 6 {
		t.Errorf("parent was modified by clone: %+v", loadedParent.Transcript)
	}
	loadedClone, err := store.Load(r.SessionID())
	if err != nil {
		t.Fatalf("clone should be saved: %v", err)
	}
	if loadedClone.ParentID != parent.ID || len(loadedClone.Transcript) != 6 {
		t.Errorf("saved clone = %+v", loadedClone)
	}

	// /fork from the clone at the second user message (index 3).
	cloneID := r.SessionID()
	pts := r.ForkPoints()
	if len(pts) != 3 {
		t.Fatalf("ForkPoints = %d, want 3", len(pts))
	}
	forkLabel, err := r.ForkSession(pts[1].Index)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if forkLabel == cloneID {
		t.Errorf("fork id should be fresh, got %q", forkLabel)
	}
	forked, err := store.Load(forkLabel)
	if err != nil {
		t.Fatalf("fork should be saved: %v", err)
	}
	if forked.ParentID != loadedClone.ID || forked.ForkAt != 3 || len(forked.Transcript) != 4 {
		t.Errorf("saved fork = parent %q at %d len %d", forked.ParentID, forked.ForkAt, len(forked.Transcript))
	}
	// The runner switched to the fork: its carry is the truncated one, so the
	// next run cannot feed the model the turns the user branched away from.
	if len(r.session) != 4 || r.session[3].Content != "second task" {
		t.Errorf("runner carry after fork = %+v, want the retained 4 messages", r.session)
	}
	if len(loop.SessionHistory) != 4 {
		t.Errorf("loop history after fork = %d, want 4", len(loop.SessionHistory))
	}
	if r.SessionID() != forkLabel || r.SessionLabel() != forkLabel {
		t.Errorf("runner id/label = %q/%q, want %q", r.SessionID(), r.SessionLabel(), forkLabel)
	}
}
