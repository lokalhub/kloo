package tui

import (
	"context"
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

// /session prints the current session's identity and statistics: id, name,
// title, model, run count, message/transcript counts and token usage.
func TestSlashSessionShowsInfoAndStats(t *testing.T) {
	s := forkSampleSession()
	s.Model = "qwen2.5-coder"
	s.Provider = "lokal"
	s.Messages = make([]llm.Message, 2)
	r := &forkRunner{renameRunner: renameRunner{id: s.ID}, sess: s}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	// The session's saved model/provider is the active runtime here (as on a
	// resumed session) — /session reads the active runtime first.
	m.runtime.Model = "qwen2.5-coder"
	m.runtime.Provider = "lokal"

	m = typeAndEnter(m, "/session")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	for _, want := range []string{
		"session: kloo-lokal",
		"id: 20260622-130000",
		"name: kloo-lokal",
		"title: rework tabs",
		"model: lokal/qwen2.5-coder",
		"runs: 2",
		"messages: 2",
		"transcript: 6",
		"tokens: none measured yet — no run has completed in this session",
		"created: 2026-06-22 13:00",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("/session output missing %q:\n%s", want, got)
		}
	}
	if m.running {
		t.Error("/session must not start a run")
	}
}

// A session with no /rename name shows the id as the label and omits the name
// line; the model falls back to the active model when the session has none.
func TestSlashSessionUnnamedSession(t *testing.T) {
	s := forkSampleSession()
	s.Name = ""
	s.Model = ""
	r := &forkRunner{renameRunner: renameRunner{id: s.ID}, sess: s}
	m := sized(New(Config{Model: "active-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)

	m = typeAndEnter(m, "/session")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "session: 20260622-130000") {
		t.Errorf("unnamed session should label by id:\n%s", got)
	}
	if strings.Contains(got, "  name: ") {
		t.Errorf("unnamed session should not print a name line:\n%s", got)
	}
	if !strings.Contains(got, "model: active-model") {
		t.Errorf("session without a model should fall back to the active one:\n%s", got)
	}
}

// /session with no runner attached, or a runner with no session, is a clear
// notice, not a panic.
func TestSlashSessionNoSession(t *testing.T) {
	m := typeAndEnter(newSized(), "/session")
	if !contains(m.transcript[len(m.transcript)-1].(infoItem).text, "no session attached") {
		t.Errorf("/session without a runner should say so")
	}
	r := &forkRunner{renameRunner: renameRunner{id: "x"}} // sess == nil
	m = sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/session")
	if !contains(m.transcript[len(m.transcript)-1].(infoItem).text, "no session attached") {
		t.Errorf("/session with no session should say so")
	}
}

// Through the REAL LoopRunner + Store: after a run, /session reports the run
// count, the carried messages and the tokens measured this launch.
func TestSlashSessionRealRunnerReportsTokens(t *testing.T) {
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
	s := forkSampleSession()
	s.Created, s.Updated = now, now
	if err := store.Save(s); err != nil {
		t.Fatal(err)
	}
	r := NewLoopRunner(loop, ws, 0).WithSession(store, s)
	r.now = func() time.Time { return now }
	r.setSend(func(tea.Msg) {})

	// Before any run this launch: no tokens measured.
	info, ok := r.SessionInfo()
	if !ok || info.HasTokens || info.TokensUsed != 0 || info.Runs != 2 {
		t.Fatalf("pre-run SessionInfo = %+v ok=%v, want runs=2 and no tokens", info, ok)
	}

	r.Start(context.Background(), "say hi", RuntimeConfig{ContextTokens: 8000, NewClient: func(string, string, string) llm.LLMClient { return proseClient{} }}, ModeAuto, nil, nil)

	info, ok = r.SessionInfo()
	if !ok {
		t.Fatal("SessionInfo should be ok after a run")
	}
	if info.Runs != 3 {
		t.Errorf("runs after one run = %d, want 3", info.Runs)
	}
	if info.Messages == 0 || info.Transcript <= 6 {
		t.Errorf("messages/transcript should grow after a run: %+v", info)
	}
	if !info.HasTokens || info.TokensUsed <= 0 {
		t.Errorf("tokens spent should be recorded after a run: %+v", info)
	}

	// The rendered command shows the measured tokens, not the "none" placeholder.
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/session")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "tokens: ") || strings.Contains(got, "none measured") {
		t.Errorf("/session after a run should show measured tokens:\n%s", got)
	}
}

// Token usage is per-session: a run in one session must not leak into the
// /session figures of the session /new, /clone or /fork switches to.
func TestSessionTokensResetOnSessionSwitch(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "")
	build := func() (*LoopRunner, *agent.Loop) {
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
		s := forkSampleSession()
		s.Created, s.Updated = now, now
		if err := store.Save(s); err != nil {
			t.Fatal(err)
		}
		r := NewLoopRunner(loop, ws, 0).WithSession(store, s)
		r.now = func() time.Time { return now }
		r.setSend(func(tea.Msg) {})
		return r, loop
	}
	const task = "say hi"
	run := func(r *LoopRunner) {
		r.Start(context.Background(), task, RuntimeConfig{ContextTokens: 8000, NewClient: func(string, string, string) llm.LLMClient { return proseClient{} }}, ModeAuto, nil, nil)
	}

	for _, tc := range []struct {
		name    string
		switch_ func(r *LoopRunner) (string, error)
	}{
		{"new", func(r *LoopRunner) (string, error) { return r.NewSession() }},
		{"clone", func(r *LoopRunner) (string, error) { return r.CloneSession() }},
		{"fork", func(r *LoopRunner) (string, error) { return r.ForkSession(0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := build()
			run(r)
			before, ok := r.SessionInfo()
			if !ok || !before.HasTokens || before.TokensUsed <= 0 {
				t.Fatalf("setup: tokens should be recorded after a run: %+v ok=%v", before, ok)
			}
			if _, err := tc.switch_(r); err != nil {
				t.Fatalf("switch: %v", err)
			}
			info, ok := r.SessionInfo()
			if !ok {
				t.Fatal("SessionInfo after switch should be ok")
			}
			if info.TokensUsed != 0 || info.HasTokens {
				t.Errorf("after /%s the new session inherited token spend: %+v (was %d)", tc.name, info, before.TokensUsed)
			}
			m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
			m = typeAndEnter(m, "/session")
			got := m.transcript[len(m.transcript)-1].(infoItem).text
			if !strings.Contains(got, "none measured yet") || strings.Contains(got, "used this session") {
				t.Errorf("after /%s /session should say none measured yet:\n%s", tc.name, got)
			}
		})
	}
}

// A run that reports 0 tokens is MEASURED zero, not "none measured": the
// hasTokens flag is set when a report is folded in, independent of the value.
func TestSessionMeasuredZeroTokensIsNotNone(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "")
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	loop := &agent.Loop{
		Client:        zeroTokenClient{},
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
	s := forkSampleSession()
	s.Created, s.Updated = now, now
	if err := store.Save(s); err != nil {
		t.Fatal(err)
	}
	r := NewLoopRunner(loop, ws, 0).WithSession(store, s)
	r.now = func() time.Time { return now }
	r.setSend(func(tea.Msg) {})
	r.Start(context.Background(), "say hi", RuntimeConfig{ContextTokens: 8000, NewClient: func(string, string, string) llm.LLMClient { return zeroTokenClient{} }}, ModeAuto, nil, nil)

	info, ok := r.SessionInfo()
	if !ok {
		t.Fatal("SessionInfo should be ok after a run")
	}
	if !info.HasTokens {
		t.Fatalf("a 0-token run should count as measured: %+v", info)
	}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/session")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if strings.Contains(got, "none measured") {
		t.Errorf("/session after a 0-token run must not say none measured:\n%s", got)
	}
	if !strings.Contains(got, "tokens: ") || !strings.Contains(got, "used this session") {
		t.Errorf("/session after a 0-token run should show a measured figure:\n%s", got)
	}
}

// /session shows the ACTIVE runtime model: after /model switches mid-session
// (before the next run updates the session file's saved triple) the header
// and /session agree on the new model, not the stale saved one.
func TestSlashSessionShowsActiveModelAfterSwitch(t *testing.T) {
	s := forkSampleSession()
	s.Model = "old-model"
	s.Provider = "lokal"
	r := &forkRunner{renameRunner: renameRunner{id: s.ID}, sess: s}
	cfg := Config{Model: "old-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}
	m := sized(New(cfg), tw, th)
	m.runtime.Model = "old-model"
	m.runtime.Provider = "lokal"

	m = typeAndEnter(m, "/model new-model")
	m = typeAndEnter(m, "/session")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "model: new-model") {
		t.Errorf("/session should show the switched model after /model:\n%s", got)
	}
	if strings.Contains(got, "old-model") {
		t.Errorf("/session still shows the stale saved model after /model:\n%s", got)
	}
}

// /session is in the slash-command catalogue and Enter in the menu runs it.
func TestSlashSessionInMenuAndEnterRuns(t *testing.T) {
	m := typeRunes(newSized(), "/ses")
	if got := menuNames(m); len(got) != 1 || got[0] != "/session" {
		t.Fatalf("/ses should filter to /session, got %v", got)
	}
	s := forkSampleSession()
	r := &forkRunner{renameRunner: renameRunner{id: s.ID}, sess: s}
	m = sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeRunes(m, "/session")
	m = apply(m, tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(m.transcript[len(m.transcript)-1].(infoItem).text, "session: kloo-lokal") {
		t.Errorf("Enter on /session in the menu did not run it")
	}
}

// zeroTokenClient answers with a report whose usage is 0 — a run that completed
// without consuming tokens (instant error, cached reply).
type zeroTokenClient struct{}

func (zeroTokenClient) Complete(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{
		Choices: []llm.Choice{{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}},
		Usage:   llm.Usage{TotalTokens: 0},
	}, nil
}

func (z zeroTokenClient) Stream(ctx context.Context, req llm.ChatRequest, onDelta func(llm.Delta) error) (llm.ChatResponse, error) {
	if onDelta != nil {
		if err := onDelta(llm.Delta{Role: llm.RoleAssistant, Content: "done"}); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return z.Complete(ctx, req)
}
