package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// blockingRunner records that Start was called and how many times; it blocks
// until released so a second submission can be attempted while "running".
type blockingRunner struct {
	starts  int
	release chan struct{}
}

func (r *blockingRunner) Start(ctx context.Context, task string, runtime RuntimeConfig, mode Mode, files, images []string) {
	r.starts++
	<-r.release
}

func (r *blockingRunner) ContextGauge() (agent.ContextGauge, bool) {
	return agent.ContextGauge{}, false
}

func (r *blockingRunner) MeasureResumed(context.Context) (agent.ContextGauge, bool) {
	return agent.ContextGauge{}, false
}

func (r *blockingRunner) RenameSession(string) (string, error) { return "", nil }

func (r *blockingRunner) SessionID() string { return "" }

func (r *blockingRunner) SessionLabel() string { return "" }

func (r *blockingRunner) ExportSession(string, session.ExportFormat) (string, error) {
	return "", nil
}

func (r *blockingRunner) CloneSession() (string, error) { return "", nil }

func (r *blockingRunner) ForkSession(int) (string, error) { return "", nil }

func (r *blockingRunner) ForkPoints() []session.ForkPoint { return nil }

func (r *blockingRunner) SessionTranscript() []session.DisplayItem { return nil }

func (r *blockingRunner) NewSession() (string, error) { return "", nil }

func (r *blockingRunner) SessionInfo() (SessionInfo, bool) { return SessionInfo{}, false }

func (r *blockingRunner) Tree() (*session.TreeNode, []*session.TreeNode) { return nil, nil }

func (r *blockingRunner) SwitchSession(string) (string, error) { return "", nil }

// recordingRunner captures the model passed to Start (over a channel so the test
// can read it without racing the run goroutine).
type recordingRunner struct{ got chan string }

func (r *recordingRunner) Start(ctx context.Context, task string, runtime RuntimeConfig, mode Mode, files, images []string) {
	r.got <- runtime.Model
}

func (r *recordingRunner) ContextGauge() (agent.ContextGauge, bool) {
	return agent.ContextGauge{}, false
}

func (r *recordingRunner) MeasureResumed(context.Context) (agent.ContextGauge, bool) {
	return agent.ContextGauge{}, false
}

func (r *recordingRunner) RenameSession(string) (string, error) { return "", nil }

func (r *recordingRunner) SessionID() string { return "" }

func (r *recordingRunner) SessionLabel() string { return "" }

func (r *recordingRunner) ExportSession(string, session.ExportFormat) (string, error) {
	return "", nil
}

func (r *recordingRunner) CloneSession() (string, error) { return "", nil }

func (r *recordingRunner) ForkSession(int) (string, error) { return "", nil }

func (r *recordingRunner) ForkPoints() []session.ForkPoint { return nil }

func (r *recordingRunner) SessionTranscript() []session.DisplayItem { return nil }

func (r *recordingRunner) NewSession() (string, error) { return "", nil }

func (r *recordingRunner) SessionInfo() (SessionInfo, bool) { return SessionInfo{}, false }

func (r *recordingRunner) Tree() (*session.TreeNode, []*session.TreeNode) { return nil, nil }

func (r *recordingRunner) SwitchSession(string) (string, error) { return "", nil }

type runtimeClient struct {
	endpoint string
	model    string
	apiKey   string
}

func (c *runtimeClient) Complete(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (c *runtimeClient) Stream(context.Context, llm.ChatRequest, func(llm.Delta) error) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

type proseClient struct{}

func (proseClient) Complete(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{
		Choices: []llm.Choice{{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}},
		Usage:   llm.Usage{TotalTokens: 7},
	}, nil
}

func (proseClient) Stream(ctx context.Context, req llm.ChatRequest, onDelta func(llm.Delta) error) (llm.ChatResponse, error) {
	if onDelta != nil {
		if err := onDelta(llm.Delta{Role: llm.RoleAssistant, Content: "done"}); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return proseClient{}.Complete(ctx, req)
}

// TestSlashModelAppliesToNextRun guards the fix: /model must change the model the
// NEXT run actually uses, not just the header label. Previously the loop's model
// was fixed at launch, so /model was cosmetic and the run still called the launch
// model (which a multi-model endpoint like llama-swap rejects with "no router").
func TestSlashModelAppliesToNextRun(t *testing.T) {
	rec := &recordingRunner{got: make(chan string, 1)}
	m := sized(New(Config{Model: "local", MaxSteps: 40, MaxTokens: 8000, Runner: rec}), tw, th)

	m = typeAndEnter(m, "/model snappy")
	if m.modelName != "snappy" {
		t.Fatalf("/model snappy did not switch the model: %q", m.modelName)
	}

	tm, cmd := m.Update(submitTaskMsg{task: "go"})
	m = tm.(Model)
	if cmd == nil {
		t.Fatal("submit produced no command")
	}
	// Execute the batched commands so the run goroutine (go runner.Start) launches.
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, c := range batch {
			if c != nil {
				c()
			}
		}
	}

	select {
	case got := <-rec.got:
		if got != "snappy" {
			t.Errorf("run used model %q, want %q (the /model choice)", got, "snappy")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runner.Start was not invoked")
	}
}

func TestLoopRunnerAppliesRuntimeConfig(t *testing.T) {
	loop := &agent.Loop{
		Client:        &runtimeClient{},
		Adapter:       tools.NativeFCAdapter{},
		Model:         "old-model",
		ContextTokens: 8000,
		Temperature:   0.1,
	}
	r := &LoopRunner{loop: loop}

	r.applyRuntime(RuntimeConfig{
		Endpoint:      "https://example.test/v1",
		APIKey:        "runtime-key",
		Model:         "new-model",
		ContextTokens: 128000,
		Temperature:   0.35,
		ToolFormat:    "xml",
		NoThink:       true,
		NewClient: func(endpoint, model, apiKey string) llm.LLMClient {
			return &runtimeClient{endpoint: endpoint, model: model, apiKey: apiKey}
		},
	})

	if loop.Model != "new-model" || loop.ContextTokens != 128000 || loop.Temperature != 0.35 {
		t.Errorf("loop scalar runtime not applied: model=%q ctx=%d temp=%v", loop.Model, loop.ContextTokens, loop.Temperature)
	}
	client, ok := loop.Client.(*runtimeClient)
	if !ok {
		t.Fatalf("loop.Client = %T, want *runtimeClient", loop.Client)
	}
	if client.endpoint != "https://example.test/v1" || client.model != "new-model" || client.apiKey != "runtime-key" {
		t.Errorf("client factory args wrong: %+v", client)
	}
	if got := fmt.Sprintf("%T", loop.Adapter); got != "tools.XMLAdapter" {
		t.Errorf("adapter = %s, want tools.XMLAdapter", got)
	}
	if !loop.NoThink {
		t.Errorf("loop NoThink should be applied from runtime")
	}
	if loop.Endpoint != "https://example.test/v1" {
		t.Errorf("loop endpoint = %q, want runtime endpoint", loop.Endpoint)
	}
}

func TestLoopRunnerStatusWriterAndFailureNotice(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{MaxSteps: 5, MaxContextTokens: 8000, ChurnRounds: 3}
	loop := &agent.Loop{
		Client:        proseClient{},
		Adapter:       tools.NativeFCAdapter{},
		Registry:      tools.NewRegistry(),
		Budget:        agent.NewBudget(cfg, nil),
		Churn:         agent.NewChurnDetector(3),
		Root:          root,
		ContextTokens: 8000,
		System:        "you are kloo",
	}
	var msgs []tea.Msg
	var gotRuntime RuntimeConfig
	var gotRep *agent.Report
	r := NewLoopRunner(loop, ws, 0).WithStatusWriter(func(runtime RuntimeConfig, rep *agent.Report, elapsed time.Duration) error {
		gotRuntime = runtime
		gotRep = rep
		return errors.New("permission denied")
	})
	r.setSend(func(m tea.Msg) { msgs = append(msgs, m) })

	runtime := RuntimeConfig{
		Endpoint:      "https://example.test/v1",
		Model:         "new-model",
		ContextTokens: 16000,
		Temperature:   0.2,
		ToolFormat:    "native",
		NewClient: func(endpoint, model, apiKey string) llm.LLMClient {
			return proseClient{}
		},
	}
	r.Start(context.Background(), "answer", runtime, ModeAuto, nil, nil)

	if gotRuntime.Endpoint != runtime.Endpoint || gotRuntime.Model != runtime.Model {
		t.Fatalf("status writer got runtime %+v, want %+v", gotRuntime, runtime)
	}
	if gotRep == nil || gotRep.Reason != agent.ReasonAnswered {
		t.Fatalf("status writer got rep %+v, want answered report", gotRep)
	}
	var sawNotice, sawReport bool
	for _, msg := range msgs {
		switch m := msg.(type) {
		case noticeMsg:
			if strings.Contains(m.text, "status file write failed") && strings.Contains(m.text, "permission denied") {
				sawNotice = true
			}
		case reportMsg:
			sawReport = true
		}
	}
	if !sawNotice || !sawReport {
		t.Fatalf("messages should include status failure notice and terminal report, got %#v", msgs)
	}
}

func TestLoopRunnerRunHooksWrapTaskRun(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{MaxSteps: 5, MaxContextTokens: 8000, ChurnRounds: 3}
	loop := &agent.Loop{
		Client:        proseClient{},
		Adapter:       tools.NativeFCAdapter{},
		Registry:      tools.NewRegistry(),
		Budget:        agent.NewBudget(cfg, nil),
		Churn:         agent.NewChurnDetector(3),
		Root:          root,
		ContextTokens: 8000,
		System:        "you are kloo",
	}
	var beforeTask, afterTask string
	var afterRep *agent.Report
	var afterRuntime RuntimeConfig
	r := NewLoopRunner(loop, ws, 0).WithRunHooks(
		func(ctx context.Context, task string, runtime RuntimeConfig) string {
			beforeTask = task
			return "\n\nExternal memory recall:\nremember the prior decision"
		},
		func(ctx context.Context, task string, runtime RuntimeConfig, rep *agent.Report, elapsed time.Duration) {
			afterTask = task
			afterRuntime = runtime
			afterRep = rep
		},
	)
	r.setSend(func(tea.Msg) {})

	runtime := RuntimeConfig{
		Endpoint:      "https://example.test/v1",
		Model:         "new-model",
		ContextTokens: 16000,
		ToolFormat:    "native",
		NewClient: func(endpoint, model, apiKey string) llm.LLMClient {
			return proseClient{}
		},
	}
	r.Start(context.Background(), "answer with memory", runtime, ModeAuto, nil, nil)

	if beforeTask != "answer with memory" || afterTask != "answer with memory" {
		t.Fatalf("hooks saw tasks before=%q after=%q", beforeTask, afterTask)
	}
	if !strings.Contains(loop.System, "External memory recall") || !strings.Contains(loop.System, "prior decision") {
		t.Fatalf("before-run recall section was not injected into system prompt:\n%s", loop.System)
	}
	if afterRuntime.Endpoint != runtime.Endpoint || afterRuntime.Model != runtime.Model {
		t.Fatalf("after hook got runtime %+v, want %+v", afterRuntime, runtime)
	}
	if afterRep == nil || afterRep.Reason != agent.ReasonAnswered {
		t.Fatalf("after hook got rep %+v, want answered report", afterRep)
	}
}

// TestSubmitTaskRejectedWhileRunning: a non-slash submission while a run is
// active is ignored (with a message) — it must NOT launch a second run on the
// shared loop (the data-race / uncancelable-run bug).
func TestSubmitTaskRejectedWhileRunning(t *testing.T) {
	runner := &blockingRunner{release: make(chan struct{})}
	defer close(runner.release)

	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: runner}), tw, th)

	// First submission starts a run (m.running becomes true).
	tm, cmd := m.Update(submitTaskMsg{task: "first task"})
	m = tm.(Model)
	if cmd != nil {
		_ = cmd() // executes the goroutine launch (runner.Start in a goroutine)
	}
	if !m.running {
		t.Fatalf("first submission should mark the loop running")
	}

	// Second submission while running must be rejected, not launch another run.
	tm2, _ := m.Update(submitTaskMsg{task: "second task"})
	m2 := tm2.(Model)
	if !contains(m2.View(), "a run is already active") {
		t.Errorf("second submission while running should show the busy message:\n%s", m2.View())
	}
	if contains(m2.View(), "▸ you: second task") {
		t.Errorf("the rejected task must not be echoed as accepted")
	}
}

// TestPinnedSectionInjectsAddedFiles: /add-pinned files are read (jailed) and
// injected into the system prompt — so /add actually affects the loop's context.
func TestPinnedSectionInjectsAddedFiles(t *testing.T) {
	root := t.TempDir()
	canon, _ := filepath.EvalSymlinks(root)
	if err := os.WriteFile(filepath.Join(canon, "notes.txt"), []byte("IMPORTANT-PINNED-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := tools.NewWorkspace(canon)
	if err != nil {
		t.Fatal(err)
	}

	sec := pinnedSection(ws, []string{"notes.txt"})
	if !contains(sec, "notes.txt") || !contains(sec, "IMPORTANT-PINNED-CONTENT") {
		t.Errorf("pinned section should include the file name + content:\n%s", sec)
	}
	// No pins → empty.
	if pinnedSection(ws, nil) != "" {
		t.Errorf("no pinned files should yield an empty section")
	}
	// A path escaping the jail is reported, not read.
	esc := pinnedSection(ws, []string{"../escape.txt"})
	if !contains(esc, "unreadable") {
		t.Errorf("an escaping path should be noted as unreadable, got:\n%s", esc)
	}
}

// TestConfirmGateUnblocksOnCtxCancel: an approve-each gate returns false
// (rejected) when the run ctx is cancelled, so a held edit can never deadlock
// the loop goroutine even if the user never answers y/n.
func TestConfirmGateUnblocksOnCtxCancel(t *testing.T) {
	var got tea.Msg
	r := &LoopRunner{send: func(m tea.Msg) { got = m }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled → ctx.Done() is ready

	done := make(chan bool, 1)
	go func() {
		done <- r.confirmGate(ctx, tools.Call{Name: "edit_file", Args: map[string]any{"path": "a.ts", "diff": "x"}})
	}()
	select {
	case d := <-done:
		if d != false {
			t.Errorf("cancelled ctx should make the gate return false, got %v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("confirmGate did not unblock on ctx cancel → deadlock")
	}
	if _, ok := got.(confirmRequestMsg); !ok {
		t.Errorf("the gate should still send a confirmRequestMsg, got %T", got)
	}
}

// TestConfirmGateReturnsUserDecision: when the user answers, the gate returns it.
func TestConfirmGateReturnsUserDecision(t *testing.T) {
	respCh := make(chan func(bool), 1) // channel handoff avoids a shared-var race
	r := &LoopRunner{send: func(m tea.Msg) {
		if cr, ok := m.(confirmRequestMsg); ok {
			respCh <- cr.Respond
		}
	}}
	done := make(chan bool, 1)
	go func() {
		done <- r.confirmGate(context.Background(), tools.Call{Name: "edit_file", Args: map[string]any{"path": "a"}})
	}()

	var respond func(bool)
	select {
	case respond = <-respCh:
	case <-time.After(2 * time.Second):
		t.Fatal("gate never sent the confirm request")
	}
	respond(true)

	select {
	case d := <-done:
		if d != true {
			t.Errorf("gate should return the user's decision (true), got %v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gate did not return after the user answered")
	}
}

// ensure the Runner interface stays satisfied by *LoopRunner (compile guard).
var _ Runner = (*LoopRunner)(nil)

// TestReportSurfacesError guards the fix: an errored run must carry the actual
// failure into the report's Detail (rendered as the "reason:" line), not a bare
// "ERROR". Previously reportFor dropped rep.Err, so the TUI showed only "ERROR".
func TestReportSurfacesError(t *testing.T) {
	msg := reportFor(&agent.Report{
		Reason: agent.ReasonError,
		Err:    errors.New("llm: dial tcp 127.0.0.1:8080: connect: connection refused"),
	}, 8000)
	if msg.Reason != "error" {
		t.Fatalf("reason = %q, want error", msg.Reason)
	}
	if msg.Detail == "" || !contains(msg.Detail, "connection refused") {
		t.Errorf("error not surfaced into Detail: %q", msg.Detail)
	}
}

// TestHumanizeError: common run failures map to natural-language reasons with a
// hint; anything unrecognized passes through (still better than a bare "ERROR").
func TestHumanizeError(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"refused", "llm: dial tcp 127.0.0.1:8080: connect: connection refused", "Couldn't reach"},
		{"no-router", `llm: stream error: {"error":"no router for requested model"}`, "doesn't serve that model"},
		{"timeout", "llm: context deadline exceeded", "timed out"},
		{"tool-format", "llm: stream error chunk: output does not match the expected peg-native format", "tool call"},
		{"auth", "llm: 401 unauthorized", "Authentication failed"},
		// A parse failure and a prose reply are DIFFERENT problems, so they must not
		// share one message: the parse case has to name the format, and only the prose
		// case may say the model answered instead of acting.
		{"malformed-tool-call", "agent: tool call format unreadable after corrective re-prompts: bad json", "format kloo can't parse"},
		{"prose-no-tool-call", "agent: model replied without a tool call (conversational)", "answered in prose"},
		{"passthrough", "some weird unrecognized failure", "some weird unrecognized failure"},
	}
	for _, c := range cases {
		if got := humanizeError(errors.New(c.in)); !contains(got, c.want) {
			t.Errorf("%s: humanizeError(%q) = %q, want it to contain %q", c.name, c.in, got, c.want)
		}
	}
}

// TestReadonlyToolEventIsCompact: read_file/list_dir cards must summarise by path
// + a count, never dump the whole file/listing into the transcript.
func TestReadonlyToolEventIsCompact(t *testing.T) {
	bigFile := strings.Repeat("some file line\n", 50)
	rf := toolEvent(tools.Call{Name: "read_file", Args: map[string]any{"path": "src/app.ts"}}, tools.Result{Output: bigFile}, nil)
	if rf.Summary != "src/app.ts  · 50 lines" {
		t.Errorf("read_file summary = %q, want path + count", rf.Summary)
	}
	if contains(rf.Summary, "some file line") {
		t.Errorf("read_file summary dumped the file contents: %q", rf.Summary)
	}

	listing := ".angular/\nsrc/\npackage.json\n"
	ld := toolEvent(tools.Call{Name: "list_dir", Args: map[string]any{"path": "."}}, tools.Result{Output: listing}, nil)
	if ld.Summary != ".  · 3 entries" {
		t.Errorf("list_dir summary = %q, want path + entry count", ld.Summary)
	}

	// Single result uses the singular unit.
	one := toolEvent(tools.Call{Name: "read_file", Args: map[string]any{"path": "x"}}, tools.Result{Output: "only line"}, nil)
	if one.Summary != "x  · 1 line" {
		t.Errorf("single-line summary = %q, want singular", one.Summary)
	}
}

// TestSessionRecapCarriesError: the recap fed to the next submission carries the
// task, stop reason, error, and failing verify output. Crucially it is a USER-role
// context message, not an assistant turn — a small model parrots a replayed
// assistant note verbatim (the "kloo no longer works" regression).
func TestSessionRecapCarriesError(t *testing.T) {
	recap := sessionRecap("rework the tabs", &agent.Report{
		Reason: agent.ReasonError,
		Steps:  4,
		Err:    errors.New("verify: command not runnable"),
		FinalVerify: agent.VerifyResult{
			Command: "go test ./...", ExitCode: 1, Passed: false, Stderr: "no Go files in /app",
		},
	})
	if recap.Role != llm.RoleUser {
		t.Errorf("recap role = %q, want user (assistant-role notes get parroted)", recap.Role)
	}
	for _, want := range []string{"rework the tabs", "error", "command not runnable", "go test ./...", "exit=1", "no Go files"} {
		if !strings.Contains(recap.Content, want) {
			t.Errorf("recap missing %q:\n%s", want, recap.Content)
		}
	}
}

func TestSessionRecapIncludesReply(t *testing.T) {
	recap := sessionRecap("what does it do?", &agent.Report{
		Reason: agent.ReasonAnswered, Steps: 2,
		Transcript: []llm.Message{
			{Role: llm.RoleUser, Content: "what does it do?"},
			{Role: llm.RoleAssistant, Content: "It formats numbers as currency."},
		},
	})
	if !strings.Contains(recap.Content, "It formats numbers as currency.") {
		t.Errorf("recap should fold in kloo's reply:\n%s", recap.Content)
	}
}

// TestSessionRecapCarriesTheSubstantiveReply pins the fix for "what did you
// implement?" coming back as "I don't have the details": a rail-stopped run
// ends with a short "done" line, while the explanation it gave earlier was the
// real answer. The recap must carry that explanation, and the files the run
// changed, so a follow-up can answer from it the way Pi does from its history.
func TestSessionRecapCarriesTheSubstantiveReply(t *testing.T) {
	explanation := "All tests pass. Here's what I changed.\n\n## What was wrong\n\n" +
		"kloo's markdown renderer was a deliberately minimal styler that handled only **bold**, `code`, and a " +
		"handful of other constructs; fenced code blocks, numbered lists and blockquotes passed through as plain text."
	closing := "The tests are passing (`ok github.com/lokalhub/kloo/internal/tui`). The work is done."
	recap := sessionRecap("improve the markdown rendering", &agent.Report{
		Reason:       agent.ReasonUnverified,
		Steps:        28,
		ChangedPaths: []string{"internal/tui/markdown.go", "internal/tui/theme.go"},
		Transcript: []llm.Message{
			{Role: llm.RoleUser, Content: "improve the markdown rendering"},
			{Role: llm.RoleAssistant, Content: explanation},
			{Role: llm.RoleTool, Content: "ok github.com/lokalhub/kloo/internal/tui"},
			{Role: llm.RoleAssistant, Content: closing},
		},
	})
	if !strings.Contains(recap.Content, "What was wrong") {
		t.Errorf("recap lost the substantive explanation:\n%s", recap.Content)
	}
	if !strings.Contains(recap.Content, closing) {
		t.Errorf("recap lost the last line kloo said:\n%s", recap.Content)
	}
	if !strings.Contains(recap.Content, "internal/tui/markdown.go") || !strings.Contains(recap.Content, "internal/tui/theme.go") {
		t.Errorf("recap missing the files the run changed:\n%s", recap.Content)
	}
	// The explanation is the reply — not truncated to the old 240-char one-liner.
	if !strings.Contains(recap.Content, "fenced code blocks, numbered lists and blockquotes") {
		t.Errorf("recap truncated the explanation:\n%s", recap.Content)
	}
}

// TestRecapReplyShortOnly: with no substantive explanation in the transcript,
// the reply is just the last line — no synthetic "(last thing kloo said: …)"
// suffix that would only repeat it.
func TestRecapReplyShortOnly(t *testing.T) {
	got := recapReply([]llm.Message{
		{Role: llm.RoleUser, Content: "hi"},
		{Role: llm.RoleAssistant, Content: "Hello! How can I help?"},
	})
	if got != "Hello! How can I help?" {
		t.Errorf("recapReply = %q, want the short reply verbatim", got)
	}
}

// TestRecapReplyBoundsTheTotal: the explanation AND the closing-line suffix share
// one budget. A capped explanation plus a capped suffix used to run to ~2x the
// cap; the whole reply must stay inside recapReplyMaxChars.
func TestRecapReplyBoundsTheTotal(t *testing.T) {
	long := strings.Repeat("the explanation goes on and on. ", 60) // ~1900 chars
	closing := "The tests are passing. The work is done."          // short, but long enough to be shown
	got := recapReply([]llm.Message{
		{Role: llm.RoleAssistant, Content: long},
		{Role: llm.RoleAssistant, Content: closing},
	})
	if n := runeLen(got); n > recapReplyMaxChars {
		t.Errorf("recapReply length = %d, want <= %d:\n%s", n, recapReplyMaxChars, got)
	}
	if !strings.HasSuffix(got, ")") {
		t.Errorf("recapReply should keep the closing-line suffix:\n%s", got)
	}
}

// TestRecapReplyNoAssistantProse: a transcript of only tool/user messages yields
// "" — the recap omits the reply line rather than emitting a bare label.
func TestRecapReplyNoAssistantProse(t *testing.T) {
	if got := recapReply([]llm.Message{
		{Role: llm.RoleUser, Content: "do the thing"},
		{Role: llm.RoleTool, Content: "tool read_file result: ok"},
	}); got != "" {
		t.Errorf("recapReply = %q, want empty when there is no assistant prose", got)
	}
}

// TestSessionRecapNoChangedPaths: a run that changed nothing (an answered
// question) carries no "Files changed:" line — the recap should not imply edits.
func TestSessionRecapNoChangedPaths(t *testing.T) {
	recap := sessionRecap("what does it do?", &agent.Report{
		Reason: agent.ReasonAnswered, Steps: 2,
		Transcript: []llm.Message{
			{Role: llm.RoleAssistant, Content: "It formats numbers as currency."},
		},
	})
	if strings.Contains(recap.Content, "Files changed") {
		t.Errorf("recap should omit Files changed when nothing changed:\n%s", recap.Content)
	}
}

// TestRecapReplyMultiByteBounded: the cap is in runes, not bytes — a multi-byte
// explanation must be cut cleanly, never mid-rune.
func TestRecapReplyMultiByteBounded(t *testing.T) {
	long := strings.Repeat("é", recapReplyMaxChars*2)
	got := recapReply([]llm.Message{{Role: llm.RoleAssistant, Content: long}})
	if n := runeLen(got); n != recapReplyMaxChars {
		t.Errorf("rune length = %d, want %d", n, recapReplyMaxChars)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("truncated reply should end with an ellipsis")
	}
}

// TestCapSession keeps the most recent messages and never grows past the cap.
func TestCapSession(t *testing.T) {
	var s []llm.Message
	for i := 0; i < maxSessionMessages+50; i++ {
		s = append(s, llm.Message{Role: llm.RoleUser, Content: string(rune('a' + i%26))})
	}
	last := s[len(s)-1].Content
	capped := capSession(s)
	if len(capped) != maxSessionMessages {
		t.Errorf("len = %d, want %d", len(capped), maxSessionMessages)
	}
	if capped[len(capped)-1].Content != last {
		t.Errorf("cap dropped the newest message")
	}
}

// TestToolSummary renders compact one-line action summaries for the resume log.
func TestToolSummary(t *testing.T) {
	cases := []struct {
		name string
		call tools.Call
		res  tools.Result
		err  error
		want string
	}{
		{"run-ok", tools.Call{Name: "run_command", Args: map[string]any{"command": "npm run build"}}, tools.Result{ExitCode: 0}, nil, "ran: npm run build [exit 0]"},
		{"run-fail", tools.Call{Name: "run_command", Args: map[string]any{"command": "npm test"}}, tools.Result{ExitCode: 1}, nil, "ran: npm test [exit 1]"},
		{"run-err", tools.Call{Name: "run_command", Args: map[string]any{"command": "x"}}, tools.Result{}, errors.New("boom"), "ran: x [error]"},
		{"write", tools.Call{Name: "write_file", Args: map[string]any{"path": "home.page.html"}}, tools.Result{}, nil, "wrote home.page.html"},
		{"edit", tools.Call{Name: "edit_file", Args: map[string]any{"path": "app.ts"}}, tools.Result{}, nil, "edited app.ts"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := toolSummary(tc.call, tc.res, tc.err); got != tc.want {
				t.Errorf("toolSummary = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestNewReplaysHistory: a resumed session's saved display items become rendered
// transcript blocks (prompt/assistant/tool), with the banner as the boundary line.
func TestNewReplaysHistory(t *testing.T) {
	m := New(Config{
		Banner: "resumed session · 1 run",
		History: []session.DisplayItem{
			{Kind: "user", Text: "build the app"},
			{Kind: "assistant", Text: "scaffolding now"},
			{Kind: "tool", Text: "ran: npm run build [exit 0]"},
		},
	})
	if len(m.transcript) != 4 { // 3 history items + the banner
		t.Fatalf("transcript len = %d, want 4: %#v", len(m.transcript), m.transcript)
	}
	if u, ok := m.transcript[0].(userItem); !ok || u.text != "build the app" {
		t.Errorf("item 0 = %#v, want userItem 'build the app'", m.transcript[0])
	}
	if a, ok := m.transcript[1].(assistantItem); !ok || a.content != "scaffolding now" {
		t.Errorf("item 1 = %#v, want assistantItem 'scaffolding now'", m.transcript[1])
	}
	if info, ok := m.transcript[2].(infoItem); !ok || !strings.Contains(info.text, "npm run build") {
		t.Errorf("item 2 = %#v, want tool infoItem", m.transcript[2])
	}
}

var _ sendSetter = (*LoopRunner)(nil)
var _ tea.Msg = submitTaskMsg{}

// TestMeasureResumedReflectsCarriedHistory is the guard for the resume gap: on a
// freshly resumed session no run has assembled a prompt, so ContextGauge reports
// ok=false and /context used to say "nothing assembled" even though the prior
// conversation was loaded and would be re-sent. MeasureResumed must instead report
// a real occupancy from the carried SessionHistory, and must stay ok=false when
// there is no history (a fresh session) so /context still says "submit a task".
func TestMeasureResumedReflectsCarriedHistory(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatalf("workspace: %v", err)
	}
	loop := &agent.Loop{
		Adapter:       tools.NativeFCAdapter{},
		Registry:      tools.DefaultRegistry(ws),
		Root:          root,
		ContextTokens: 131072,
		Memory:        agent.NewWorkingMemory(),
		System:        "You are kloo. " + strings.Repeat("Follow the rules. ", 40),
		Model:         "fixture-model",
	}
	r := &LoopRunner{loop: loop}

	// Fresh session: no carried history ⇒ nothing to measure.
	if _, ok := r.MeasureResumed(context.Background()); ok {
		t.Fatal("MeasureResumed on a fresh session should report ok=false")
	}

	// Resumed session: seed the carry the way WithSession does — on the RUNNER, not
	// on the loop. Start only copies r.session into loop.SessionHistory when a run
	// begins, so before any task this launch the loop's field is still empty; that
	// is exactly the state /context sees on a fresh resume, and the one that used to
	// fall through to "no prompt assembled yet".
	r.session = []llm.Message{
		{Role: llm.RoleUser, Content: "earlier task: read the repo and summarise it"},
		{Role: llm.RoleAssistant, Content: "Outcome: read 6 files, summarised the layout."},
	}
	if len(loop.SessionHistory) != 0 {
		t.Fatal("precondition: loop.SessionHistory must be empty before a run")
	}
	g, ok := r.MeasureResumed(context.Background())
	if !ok {
		t.Fatal("MeasureResumed on a resumed session should report ok=true")
	}
	if g.Used <= 0 || g.HistoryTokens <= 0 {
		t.Errorf("resumed gauge should count carried history: used=%d history=%d", g.Used, g.HistoryTokens)
	}
}

// A session saved by an older kloo carries a human-facing Transcript but no
// model-facing Messages. The conversation is still loaded (the TUI replays it), so
// /context must measure it instead of reporting "no prompt assembled yet" — the
// exact symptom users hit on resume.
func TestMeasureResumedFallsBackToTranscript(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatalf("workspace: %v", err)
	}
	loop := &agent.Loop{
		Adapter:       tools.NativeFCAdapter{},
		Registry:      tools.DefaultRegistry(ws),
		Root:          root,
		ContextTokens: 131072,
		Memory:        agent.NewWorkingMemory(),
		System:        "You are kloo. " + strings.Repeat("Follow the rules. ", 40),
		Model:         "fixture-model",
	}
	r := &LoopRunner{loop: loop, sess: &session.Session{
		ID: "legacy",
		Transcript: []session.DisplayItem{
			{Kind: "user", Text: "earlier task: read the repo and summarise it"},
			{Kind: "assistant", Text: "Outcome: read 6 files, summarised the layout."},
			{Kind: "tool", Text: "read_file internal/tui/commands.go [ok]"},
		},
	}}
	g, ok := r.MeasureResumed(context.Background())
	if !ok {
		t.Fatal("MeasureResumed should measure a transcript-only session, not report nothing")
	}
	if g.Used <= 0 || g.HistoryTokens <= 0 {
		t.Errorf("transcript fallback should count carried history: used=%d history=%d", g.Used, g.HistoryTokens)
	}
	// Measurement must not write back: the session's model-facing carry stays empty
	// so the next run persists the recap it actually produced.
	if len(r.sess.Messages) != 0 {
		t.Errorf("measurement must not mutate the session: messages=%d", len(r.sess.Messages))
	}
}

// TestStartCarriesTranscriptWhenMessagesEmpty: a resumed session saved by an older
// kloo (or one whose runs produced no recap) has a human-facing Transcript but an
// empty model-facing Messages carry. Start must still seed the loop's
// SessionHistory from that transcript — otherwise the model started blind even
// though the conversation was replayed on screen.
func TestStartCarriesTranscriptWhenMessagesEmpty(t *testing.T) {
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
	}
	r := NewLoopRunner(loop, ws, 0)
	r.setSend(func(tea.Msg) {})
	sess := &session.Session{
		ID: "legacy",
		Transcript: []session.DisplayItem{
			{Kind: "user", Text: "earlier task: read the repo"},
			{Kind: "assistant", Text: "Outcome: summarised the layout."},
		},
	}
	r.WithSession(nil, sess) // no store: in-memory only
	r.Start(context.Background(), "follow up", RuntimeConfig{ContextTokens: 8000, NewClient: func(string, string, string) llm.LLMClient { return proseClient{} }}, ModeAuto, nil, nil)
	if len(loop.SessionHistory) == 0 {
		t.Fatal("Start should carry the transcript when the Messages carry is empty")
	}
	if loop.SessionHistory[0].Role != llm.RoleUser || !strings.Contains(loop.SessionHistory[0].Content, "earlier task") {
		t.Errorf("carried history should start with the prior user turn: %+v", loop.SessionHistory)
	}
}

// streamFailClient emits one delta and then fails with a retryable error.
type streamFailClient struct{ err error }

func (c streamFailClient) Complete(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, c.err
}

func (c streamFailClient) Stream(_ context.Context, _ llm.ChatRequest, onDelta func(llm.Delta) error) (llm.ChatResponse, error) {
	if onDelta != nil {
		if err := onDelta(llm.Delta{Role: llm.RoleAssistant, Content: "partial"}); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return llm.ChatResponse{}, c.err
}

// TestLoopRunnerPostTokenFailureIsNotShownAsRetrying: the loop reports a
// streamed failure after tokens were emitted via OnRetry with zero wait (it is
// NOT retried — retrying would duplicate the visible output). The TUI must not
// render "retrying model call 1/1 in 0s" for a call that will never happen.
func TestLoopRunnerPostTokenFailureIsNotShownAsRetrying(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{MaxSteps: 5, MaxContextTokens: 8000, ChurnRounds: 3}
	loop := &agent.Loop{
		Client:        streamFailClient{err: llm.ErrStreamIncomplete},
		Adapter:       tools.NativeFCAdapter{},
		Registry:      tools.NewRegistry(),
		Budget:        agent.NewBudget(cfg, nil),
		Churn:         agent.NewChurnDetector(3),
		Root:          root,
		ContextTokens: 8000,
		System:        "you are kloo",
		LLMRetries:    3,
	}
	var msgs []tea.Msg
	r := NewLoopRunner(loop, ws, 0)
	r.setSend(func(m tea.Msg) { msgs = append(msgs, m) })
	runtime := RuntimeConfig{
		Endpoint:      "https://example.test/v1",
		Model:         "test-model",
		ContextTokens: 8000,
		ToolFormat:    "native",
		NewClient: func(endpoint, model, apiKey string) llm.LLMClient {
			return streamFailClient{err: llm.ErrStreamIncomplete}
		},
	}
	r.Start(context.Background(), "hello", runtime, ModeAuto, nil, nil)

	var notices []string
	for _, m := range msgs {
		if n, ok := m.(noticeMsg); ok {
			notices = append(notices, n.text)
		}
	}
	if len(notices) == 0 {
		t.Fatal("expected a failure notice for the streamed failure")
	}
	for _, n := range notices {
		if strings.Contains(n, "retrying") {
			t.Errorf("a post-token failure that is not retried must not say 'retrying': %q", n)
		}
	}
	if !strings.Contains(notices[0], "model call failed") {
		t.Errorf("notice = %q, want a model-call-failed notice", notices[0])
	}
}
