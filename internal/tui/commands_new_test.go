package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/lokalhub/kloo/internal/tools"
)

var errTestNew = errors.New("could not start a new session")

// /new starts a fresh session through the runner, tells the user the new label
// and how to get the old session back, and clears the visible conversation
// back to the splash — the transcript holds no prior turns and the header
// follows the new session's id.
func TestSlashNewStartsFreshSession(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)

	// Seed the visible transcript with a prior turn so there is something to clear.
	m = m.appendItem(userItem{text: "first task"})

	m = typeAndEnter(m, "/new")
	// forkRunner embeds renameRunner whose NewSession the real command calls;
	// the embedded fake mints "new-session-id" and clears the name.
	if r.newCalls != 1 {
		t.Fatalf("NewSession called %d times, want 1", r.newCalls)
	}
	// The session is a fresh one: no transcript, no carry, no parent.
	if r.sess.ID == "20260622-130000" || r.sess.ParentID != "" {
		t.Errorf("new session = %+v, want a fresh id with no parent", r.sess)
	}
	if len(r.sess.Transcript) != 0 || len(r.sess.Messages) != 0 {
		t.Errorf("new session must be empty: transcript=%d messages=%d", len(r.sess.Transcript), len(r.sess.Messages))
	}
	// The visible transcript is cleared: no old user turn lingers.
	for _, it := range m.transcript {
		if u, ok := it.(userItem); ok && u.text == "first task" {
			t.Errorf("/new left the previous user turn in the transcript: %+v", u)
		}
	}
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	for _, want := range []string{"new session:", r.sess.ID, "was kloo-lokal", "--resume kloo-lokal"} {
		if !strings.Contains(got, want) {
			t.Errorf("/new output missing %q:\n%s", want, got)
		}
	}
	// The header shows the new session's id, not the old name (the info line
	// below still names the old label, so check the header alone).
	if hdr := m.renderHeader(); !contains(hdr, r.sess.ID) || contains(hdr, "kloo-lokal") {
		t.Errorf("header should show the new session id, not the old label:\n%s", hdr)
	}
	if m.running {
		t.Error("/new must not start a run")
	}
}

// /new refuses while a run is active: the run owns the shared Loop's hooks and
// a second conversation must not race it. The session is left alone.
func TestSlashNewRefusedWhileRunning(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m.running = true
	m = typeAndEnter(m, "/new")
	if r.newCalls != 0 {
		t.Fatalf("NewSession called %d times while running, want 0", r.newCalls)
	}
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "still active") || !strings.Contains(got, "Esc") {
		t.Errorf("/new while running should say so and point at Esc: %q", got)
	}
	if r.sess.ID != "20260622-130000" {
		t.Errorf("session changed while running: %q", r.sess.ID)
	}
}

// /new with no runner attached is a clear notice, not a panic.
func TestSlashNewNoRunner(t *testing.T) {
	m := typeAndEnter(newSized(), "/new")
	if !contains(m.View(), "no session attached") {
		t.Errorf("/new with no runner should say so:\n%s", m.View())
	}
}

// A failed NewSession reports the cause and leaves the current session alone.
func TestSlashNewFailureKeepsSession(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "keep-me", newErr: errTestNew}, sess: forkSampleSession()}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/new")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "/new: ") || !strings.Contains(got, "still kloo-lokal") {
		t.Errorf("/new failure should explain and show the kept session: %q", got)
	}
}

// /new is in the slash-command catalogue and filters by prefix, and Enter on it
// in the inline menu runs it immediately (it takes no argument).
func TestSlashNewInMenuAndEnterRuns(t *testing.T) {
	names := map[string]bool{}
	for _, c := range slashCommands {
		names[c.name] = true
	}
	if !names["/new"] {
		t.Fatalf("/new missing from slashCommands: %v", names)
	}
	m := typeRunes(newSized(), "/ne")
	if got := menuNames(m); len(got) != 1 || got[0] != "/new" {
		t.Fatalf("/ne should filter to /new, got %v", got)
	}

	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m = sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeRunes(m, "/new")
	m = apply(m, tea.KeyMsg{Type: tea.KeyEnter})
	if r.newCalls != 1 {
		t.Fatalf("Enter on /new in the menu did not run it (calls=%d)", r.newCalls)
	}
	if m.running {
		t.Fatal("/new must not start a run")
	}
}

// End-to-end through the REAL LoopRunner + Store: /new mints a fresh id (no
// collision with the session just left), switches the runner to it, clears the
// carry and the loop's SessionHistory, and leaves the old session's file on
// disk untouched. The fresh session is not saved until its first run.
func TestLoopRunnerNewSessionRealStore(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(root)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	old := forkSampleSession()
	old.Created, old.Updated = now, now
	old.Messages = []llm.Message{{Role: llm.RoleUser, Content: "carried from the old session"}}
	if err := store.Save(old); err != nil {
		t.Fatal(err)
	}
	loop := &agent.Loop{System: "keep me", SessionHistory: old.Messages}
	// The previous session left a manual-compaction latch and a prompt gauge on
	// the loop; both describe the old conversation and must not survive /new.
	loop.ManualCompact = true
	r := NewLoopRunner(loop, ws, 0).WithSession(store, old)
	r.now = func() time.Time { return now } // same second as the old session: FreshID must avoid collision

	label, err := r.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if label == old.ID {
		t.Errorf("new session id collides with the old one: %q", label)
	}
	if r.SessionID() != label || r.SessionLabel() != label {
		t.Errorf("runner id/label = %q/%q, want %q", r.SessionID(), r.SessionLabel(), label)
	}
	if len(r.session) != 0 {
		t.Errorf("runner carry after /new = %+v, want empty", r.session)
	}
	if len(loop.SessionHistory) != 0 {
		t.Errorf("loop history after /new = %d, want empty", len(loop.SessionHistory))
	}
	if loop.System != "keep me" {
		t.Errorf("/new must not touch the loop's system prompt, got %q", loop.System)
	}
	if loop.ManualCompact {
		t.Error("/new must clear the manual-compaction latch (it belongs to the old conversation)")
	}
	if g := loop.ContextGauge(); g.Used != 0 || g.Usable != 0 {
		t.Errorf("/new must clear the last prompt gauge, got %+v", g)
	}
	// The old session's file is untouched and still resumable.
	loadedOld, err := store.Load(old.ID)
	if err != nil {
		t.Fatalf("old session should still load: %v", err)
	}
	if len(loadedOld.Transcript) != 6 || loadedOld.Name != "kloo-lokal" {
		t.Errorf("old session was modified by /new: %+v", loadedOld)
	}
	// The fresh session is not written until its first run (no clutter).
	if _, err := store.Load(label); err == nil {
		t.Errorf("a fresh session with no runs should not be saved yet: %q exists", label)
	}
}

// After /new the next run is the first turn of a new conversation: the model
// receives no prior-session recap, and the session file written by that run is
// the fresh one (the old session's file is still untouched).
func TestLoopRunnerNewSessionNextRunIsFresh(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "")
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	loop := &agent.Loop{
		Client:        proseClient{},
		Adapter:       tools.NativeFCAdapter{},
		Registry:      tools.NewRegistry(),
		Root:          root,
		ContextTokens: 8000,
		System:        "you are kloo",
		Budget:        agent.NewBudget(config.Config{MaxSteps: 5, MaxContextTokens: 8000}, nil),
		Churn:         agent.NewChurnDetector(3),
	}
	store := session.NewStore(root)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	old := forkSampleSession()
	old.Created, old.Updated = now, now
	if err := store.Save(old); err != nil {
		t.Fatal(err)
	}
	r := NewLoopRunner(loop, ws, 0).WithSession(store, old)
	r.now = func() time.Time { return now }
	r.setSend(func(tea.Msg) {})

	label, err := r.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	r.Start(context.Background(), "say hi", RuntimeConfig{ContextTokens: 8000, NewClient: func(string, string, string) llm.LLMClient { return proseClient{} }}, ModeAuto, nil, nil)

	// The run wrote the FRESH session, with only this run's turn in it.
	fresh, err := store.Load(label)
	if err != nil {
		t.Fatalf("fresh session should be saved after its first run: %v", err)
	}
	if len(fresh.Transcript) != 2 { // the prompt + the reply
		t.Errorf("fresh session transcript = %+v, want only this run's turn", fresh.Transcript)
	}
	if fresh.Runs != 1 {
		t.Errorf("fresh session runs = %d, want 1", fresh.Runs)
	}
	// The old session is still on disk with its six turns.
	loadedOld, err := store.Load(old.ID)
	if err != nil {
		t.Fatalf("old session should still load: %v", err)
	}
	if len(loadedOld.Transcript) != 6 {
		t.Errorf("old session was modified: %+v", loadedOld.Transcript)
	}
	// The loop's history carries only the new run's recap — never the old session's turns.
	for _, m := range loop.SessionHistory {
		if strings.Contains(m.Content, "second answer") || strings.Contains(m.Content, "kloo-lokal") {
			t.Errorf("loop history leaked the old session after /new: %q", m.Content)
		}
	}
}

// A session saved by an older kloo has a display Transcript but an EMPTY
// Messages carry (transcriptAsHistory rebuilds the model-facing history from
// it). After /new that fallback must not resurrect the old conversation: the
// fresh session's transcript is empty, so the next run's carry is empty and
// the model gets no prior-session turns.
func TestLoopRunnerNewSessionClearsLegacyTranscriptCarry(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "")
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	loop := &agent.Loop{
		Client:        proseClient{},
		Adapter:       tools.NativeFCAdapter{},
		Registry:      tools.NewRegistry(),
		Root:          root,
		ContextTokens: 8000,
		System:        "you are kloo",
		Budget:        agent.NewBudget(config.Config{MaxSteps: 5, MaxContextTokens: 8000}, nil),
		Churn:         agent.NewChurnDetector(3),
	}
	store := session.NewStore(root)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	legacy := forkSampleSession()
	legacy.Created, legacy.Updated = now, now
	legacy.Messages = nil // legacy: transcript only, no model-facing carry
	if err := store.Save(legacy); err != nil {
		t.Fatal(err)
	}
	r := NewLoopRunner(loop, ws, 0).WithSession(store, legacy)
	r.now = func() time.Time { return now }
	r.setSend(func(tea.Msg) {})

	if _, err := r.NewSession(); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// The old session's transcript must not be reachable through the runner's
	// fallback any more.
	if got := r.transcriptAsHistory(); len(got) != 0 {
		t.Errorf("transcriptAsHistory after /new = %+v, want empty", got)
	}
	if _, ok := r.MeasureResumed(context.Background()); ok {
		t.Error("MeasureResumed after /new should report no carried history")
	}
	r.Start(context.Background(), "say hi", RuntimeConfig{ContextTokens: 8000, NewClient: func(string, string, string) llm.LLMClient { return proseClient{} }}, ModeAuto, nil, nil)
	for _, m := range loop.SessionHistory {
		if strings.Contains(m.Content, "second answer") || strings.Contains(m.Content, "first task") {
			t.Errorf("the run after /new carried the old session's transcript: %q", m.Content)
		}
	}
}

// After a run that filled the context window, /new must clear the header's
// per-conversation figures: the old session's pressure segment ("compacting
// history" / "context N% full") and the verbose step/tok/compactions counters
// belong to the conversation being left and must not sit on a fresh, empty one.
func TestSlashNewClearsStaleStatusFigures(t *testing.T) {
	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	seedStatus := func(m Model, step, tokens, compactions int) Model {
		m.verbose = true
		m = apply(m, contextMsg{Used: 98000, Usable: 100000, Trigger: 90000, Free: 2000, FreeToCompaction: -8000})
		m = apply(m, progressMsg{Step: step, MaxSteps: 40, Tokens: tokens, MaxTokens: 480000})
		return apply(m, memoryMsg{Compactions: compactions})
	}
	m = seedStatus(m, 18, 150000, 2)
	if got := m.status.pressureSegment(); got != "compacting history" {
		t.Fatalf("setup: pressureSegment = %q, want compacting history", got)
	}
	if hdr := m.renderHeader(); !strings.Contains(hdr, "step 18/40") || !strings.Contains(hdr, "\u27f22") {
		t.Fatalf("setup: verbose header should show the old run's figures:\n%s", hdr)
	}

	m = typeAndEnter(m, "/new")

	if got := m.status.pressureSegment(); got != "" {
		t.Errorf("after /new pressureSegment = %q, want empty (old session's context pressure)", got)
	}
	hdr := m.renderHeader()
	for _, stale := range []string{"compacting history", "context 98%", "step 18/40", "\u27f22", "150.0k", "98.0k", "ctx "} {
		if strings.Contains(hdr, stale) {
			t.Errorf("after /new header still shows stale figure %q:\n%s", stale, hdr)
		}
	}
	if !strings.Contains(hdr, "step 0/40") || !strings.Contains(hdr, "0/480k tok") {
		t.Errorf("after /new header should show a zeroed step/token counter, keeping maxSteps/maxTokens:\n%s", hdr)
	}
	// Configuration fields survive the reset (maxTokens is the run budget the
	// progress snapshot set, not conversation state).
	if m.status.model != "test-model" || m.status.maxSteps != 40 || m.status.maxTokens != 480000 {
		t.Errorf("resetStatus clobbered config fields: %+v", m.status)
	}
}

// /clone and /fork also switch conversations, so they drop the old session's
// context pressure and counters rather than carrying them onto the branch.
func TestCloneAndForkResetStaleStatusFigures(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "")
	seed := func(m Model) Model {
		m.verbose = true
		m = apply(m, contextMsg{Used: 98000, Usable: 100000, Trigger: 90000, Free: 2000, FreeToCompaction: -8000})
		m = apply(m, progressMsg{Step: 7, MaxSteps: 40, Tokens: 12000, MaxTokens: 480000})
		return apply(m, memoryMsg{Compactions: 1})
	}

	r := &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m := seed(sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th))
	m = m.slashClone()
	if m.status.pressureSegment() != "" || m.status.ctxUsed != 0 || m.status.step != 0 || m.status.tokens != 0 || m.status.compactions != 0 {
		t.Errorf("/clone left stale status: %+v", m.status)
	}

	r = &forkRunner{renameRunner: renameRunner{id: "20260622-130000"}, sess: forkSampleSession()}
	m = seed(sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th))
	m = m.slashFork("1")
	if m.status.pressureSegment() != "" || m.status.ctxUsed != 0 || m.status.step != 0 || m.status.tokens != 0 || m.status.compactions != 0 {
		t.Errorf("/fork left stale status: %+v", m.status)
	}
}
