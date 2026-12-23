package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/configtest"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/lokalhub/kloo/internal/tools"
)

// gaugeRunner is a Runner that reports a fixed ContextGauge, so /context can be
// exercised without a live model.
type gaugeRunner struct {
	g  agent.ContextGauge
	ok bool
}

func (gaugeRunner) Start(context.Context, string, RuntimeConfig, Mode, []string, []string) {}

func (r gaugeRunner) ContextGauge() (agent.ContextGauge, bool) { return r.g, r.ok }

func (r gaugeRunner) MeasureResumed(context.Context) (agent.ContextGauge, bool) { return r.g, r.ok }

func (r gaugeRunner) RenameSession(string) (string, error) { return "", nil }

func (r gaugeRunner) SessionID() string { return "" }

func (r gaugeRunner) SessionLabel() string { return "" }

func (r gaugeRunner) ExportSession(string, session.ExportFormat) (string, error) {
	return "", nil
}

func (r gaugeRunner) CloneSession() (string, error) { return "", nil }

func (r gaugeRunner) ForkSession(int) (string, error) { return "", nil }

func (r gaugeRunner) ForkPoints() []session.ForkPoint { return nil }

func (r gaugeRunner) SessionTranscript() []session.DisplayItem { return nil }

func (r gaugeRunner) NewSession() (string, error) { return "", nil }

func (r gaugeRunner) SessionInfo() (SessionInfo, bool) { return SessionInfo{}, false }

func (r gaugeRunner) Tree() (*session.TreeNode, []*session.TreeNode) { return nil, nil }

func (r gaugeRunner) SwitchSession(string) (string, error) { return "", nil }

// typeAndEnter types a line into the input and presses Enter.
func typeAndEnter(m Model, line string) Model {
	m = apply(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(line)})
	return apply(m, tea.KeyMsg{Type: tea.KeyEnter})
}

func TestSlashModelTakesEffect(t *testing.T) {
	m := typeAndEnter(newSized(), "/model alt-model")
	if m.modelName != "alt-model" || m.status.model != "alt-model" {
		t.Errorf("/model alt-model did not switch state: model=%q status=%q", m.modelName, m.status.model)
	}
	if !contains(m.View(), "alt-model") {
		t.Errorf("status line should show alt-model:\n%s", m.View())
	}
}

// kloo is BYO-endpoint in task 00-03: /model <name> accepts any name and task
// 00-04 will wire alias/raw-id runtime validation.
func TestSlashModelAcceptsAnyName(t *testing.T) {
	m := typeAndEnter(newSized(), "/model deepseek/deepseek-v4-flash")
	if m.modelName != "deepseek/deepseek-v4-flash" || m.status.model != "deepseek/deepseek-v4-flash" {
		t.Errorf("/model should accept any name: model=%q status=%q", m.modelName, m.status.model)
	}
	if !contains(m.View(), "model: deepseek/deepseek-v4-flash") {
		t.Errorf("expected confirmation of the model switch:\n%s", m.View())
	}
}

type fakeModelLister struct {
	models []llm.ModelInfo
	err    error
}

func (f fakeModelLister) Models(context.Context) ([]llm.ModelInfo, error) {
	return f.models, f.err
}

func TestSlashModelsPrintsLiveModels(t *testing.T) {
	m := sized(New(Config{
		Model:     "test-model",
		MaxSteps:  40,
		MaxTokens: 8000,
		ModelList: fakeModelLister{models: []llm.ModelInfo{
			{ID: "openai/gpt-4.1-mini", ContextLength: 1047000},
		}},
	}), tw, th)

	m = typeAndEnter(m, "/models")
	v := m.View()
	for _, want := range []string{
		"models:",
		"openai/gpt-4.1-mini",
		"1047k ctx",
		"live",
	} {
		if !contains(v, want) {
			t.Errorf("/models output missing %q:\n%s", want, v)
		}
	}
}

func TestSlashModelsWhenLiveFetchFails(t *testing.T) {
	m := sized(New(Config{
		Model:     "test-model",
		MaxSteps:  40,
		MaxTokens: 8000,
		ModelList: fakeModelLister{err: errors.New("upstream down")},
	}), tw, th)

	m = typeAndEnter(m, "/models")
	v := m.View()
	if !contains(v, "live models unavailable: upstream down") {
		t.Errorf("/models should show live-fetch warning:\n%s", v)
	}
	if !contains(v, "no models available") {
		t.Errorf("/models with no live models should say so:\n%s", v)
	}
}

func TestBareSlashModelOpensPickerOverlay(t *testing.T) {
	m := sized(New(Config{
		Model:     "test-model",
		MaxSteps:  40,
		MaxTokens: 8000,
		ModelList: fakeModelLister{models: []llm.ModelInfo{
			{ID: "openai/gpt-4.1-mini", ContextLength: 1047000},
		}},
	}), tw, th)

	m = typeAndEnter(m, "/model")
	if m.picker == nil {
		t.Fatal("bare /model did not open picker")
	}
	v := m.View()
	for _, want := range []string{
		"Select model for next run",
		"type to filter",
		"openai/gpt-4.1-mini",
		"1047k ctx",
		"provider current",
		"live",
		"Enter select",
		"Esc cancel",
	} {
		if !contains(v, want) {
			t.Errorf("picker render missing %q:\n%s", want, v)
		}
	}
	requireGolden(t, "model-picker.golden", v)
}

func TestModelPickerTypingFiltersAndDoesNotEditTaskInput(t *testing.T) {
	m := sized(New(Config{
		Model:     "test-model",
		MaxSteps:  40,
		MaxTokens: 8000,
		ModelList: fakeModelLister{models: []llm.ModelInfo{
			{ID: "alpha-model", ContextLength: 1000},
			{ID: "beta-model", ContextLength: 2000},
		}},
	}), tw, th)
	m = typeAndEnter(m, "/model")
	m = apply(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("beta")})

	if m.input.Value() != "" {
		t.Fatalf("picker typing should not update task input, got %q", m.input.Value())
	}
	if m.picker == nil || m.picker.filter != "beta" {
		t.Fatalf("picker filter = %#v", m.picker)
	}
	v := m.View()
	if !contains(v, "filter: beta") || !contains(v, "beta-model") {
		t.Errorf("picker should show filtered beta row:\n%s", v)
	}
	if contains(v, "alpha-model") {
		t.Errorf("picker should hide non-matching row after filter:\n%s", v)
	}
}

func TestModelPickerUpDownEnterSelectsItem(t *testing.T) {
	m := sized(New(Config{
		Model:     "test-model",
		MaxSteps:  40,
		MaxTokens: 8000,
		ModelList: fakeModelLister{models: []llm.ModelInfo{
			{ID: "alpha-model", ContextLength: 1000},
			{ID: "beta-model", ContextLength: 2000},
		}},
	}), tw, th)
	m = typeAndEnter(m, "/model")
	m = apply(m, tea.KeyMsg{Type: tea.KeyDown})
	if got := m.picker.list.SelectedItem().(modelPickerItem).ID; got != "beta-model" {
		t.Fatalf("down selected %q, want beta-model", got)
	}
	m = apply(m, tea.KeyMsg{Type: tea.KeyUp})
	if got := m.picker.list.SelectedItem().(modelPickerItem).ID; got != "alpha-model" {
		t.Fatalf("up selected %q, want alpha-model", got)
	}
	m = apply(m, tea.KeyMsg{Type: tea.KeyDown}, tea.KeyMsg{Type: tea.KeyEnter})
	if m.picker != nil {
		t.Fatal("enter should close picker")
	}
	if m.modelName != "beta-model" || m.status.model != "beta-model" {
		t.Errorf("enter should select highlighted model, got model=%q status=%q", m.modelName, m.status.model)
	}
	if !contains(m.View(), "model: beta-model") {
		t.Errorf("selection should route to /model confirmation:\n%s", m.View())
	}
}

func TestModelPickerEscCancelsAndLeavesModelUnchanged(t *testing.T) {
	m := sized(New(Config{
		Model:     "test-model",
		MaxSteps:  40,
		MaxTokens: 8000,
		ModelList: fakeModelLister{models: []llm.ModelInfo{
			{ID: "alpha-model", ContextLength: 1000},
			{ID: "beta-model", ContextLength: 2000},
		}},
	}), tw, th)
	m = typeAndEnter(m, "/model")
	m = apply(m, tea.KeyMsg{Type: tea.KeyDown}, tea.KeyMsg{Type: tea.KeyEsc})
	if m.picker != nil {
		t.Fatal("esc should close picker")
	}
	if m.modelName != "test-model" || m.status.model != "test-model" {
		t.Errorf("cancel should leave model unchanged, got model=%q status=%q", m.modelName, m.status.model)
	}
	if !contains(m.View(), "model picker cancelled") {
		t.Errorf("cancel should be visible:\n%s", m.View())
	}
}

func TestSlashModelRawIDKeepsEndpointAndUsesLiveContext(t *testing.T) {
	m := sized(New(Config{
		Model:         "test-model",
		Endpoint:      "http://local/v1",
		APIKey:        "local-key",
		ContextTokens: 8000,
		ToolFormat:    "native",
		ModelList: fakeModelLister{models: []llm.ModelInfo{
			{ID: "raw-model-id", ContextLength: 32768},
		}},
	}), tw, th)

	m = typeAndEnter(m, "/model raw-model-id")
	if m.runtime.Endpoint != "http://local/v1" || m.runtime.APIKey != "local-key" {
		t.Errorf("raw id switch should keep endpoint/key: %+v", m.runtime)
	}
	if m.runtime.Model != "raw-model-id" || m.runtime.ContextTokens != 32768 {
		t.Errorf("raw id switch should update model/context: %+v", m.runtime)
	}
}

func TestSlashModelRawIDWarnsWhenLiveListMisses(t *testing.T) {
	m := sized(New(Config{
		Model:         "test-model",
		Endpoint:      "http://local/v1",
		ContextTokens: 8000,
		ModelList: fakeModelLister{models: []llm.ModelInfo{
			{ID: "other-model", ContextLength: 32768},
		}},
	}), tw, th)

	m = typeAndEnter(m, "/model unknown-model")
	if m.runtime.Model != "unknown-model" {
		t.Errorf("raw miss should still switch model: %+v", m.runtime)
	}
	if !contains(m.View(), "warning: model unknown-model not found in live model list; switching anyway") {
		t.Errorf("raw miss should show warning:\n%s", m.View())
	}
}

func TestSlashModelRawIDWarnsWhenLiveListIsEmpty(t *testing.T) {
	m := sized(New(Config{
		Model:         "test-model",
		Endpoint:      "http://local/v1",
		ContextTokens: 8000,
		ModelList:     fakeModelLister{models: []llm.ModelInfo{}},
	}), tw, th)

	m = typeAndEnter(m, "/model unknown-model")
	if m.runtime.Model != "unknown-model" {
		t.Errorf("raw miss should still switch model: %+v", m.runtime)
	}
	if !contains(m.View(), "warning: model unknown-model not found in live model list; switching anyway") {
		t.Errorf("empty live list miss should show warning:\n%s", m.View())
	}
}

func TestSlashModeTakesEffect(t *testing.T) {
	m := typeAndEnter(newSized(), "/mode approve-each")
	if m.mode != ModeApproveEach {
		t.Errorf("/mode approve-each did not set the dial, got %q", m.mode)
	}
	if !contains(m.View(), "approve-each") {
		t.Errorf("status line should show approve-each:\n%s", m.View())
	}
}

func TestSlashModeInvalid(t *testing.T) {
	m := typeAndEnter(newSized(), "/mode bananas")
	if m.mode != ModeAuto {
		t.Errorf("invalid mode should leave the dial unchanged, got %q", m.mode)
	}
	if !contains(m.View(), "invalid mode") {
		t.Errorf("expected a clear invalid-mode message:\n%s", m.View())
	}
}

func TestSlashAddTakesEffect(t *testing.T) {
	m := typeAndEnter(newSized(), "/add internal/app.go")
	if len(m.contextFiles) != 1 || m.contextFiles[0] != "internal/app.go" {
		t.Errorf("/add did not add to context: %v", m.contextFiles)
	}
	if !contains(m.View(), "added internal/app.go") {
		t.Errorf("expected an add confirmation:\n%s", m.View())
	}
}

func TestSlashAddMissingPath(t *testing.T) {
	m := typeAndEnter(newSized(), "/add")
	if len(m.contextFiles) != 0 {
		t.Errorf("/add with no path should not add anything")
	}
	if !contains(m.View(), "/add needs a path") {
		t.Errorf("expected a missing-path message:\n%s", m.View())
	}
}

// providerProfile writes a temporary profile with two providers and returns its path.
func providerProfile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "profiles.json")
	body := `{
		"providers": {
			"local":      {"endpoint": "http://127.0.0.1:8080/v1"},
			"openrouter": {"endpoint": "https://openrouter.ai/api/v1", "apiKey": "sk-or-test"}
		}
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	return path
}

// modelWithProfile builds a TUI model wired to a temp profile for /provider tests.
func modelWithProfile(t *testing.T) Model {
	t.Helper()
	return sized(New(Config{
		Model:       "test-model",
		MaxSteps:    40,
		ProfilePath: providerProfile(t),
		Getenv:      func(string) string { return "" },
	}), tw, th)
}

func TestSlashProviderListShowsAllProviders(t *testing.T) {
	m := modelWithProfile(t)
	m2 := typeAndEnter(m, "/provider")
	if !contains(m2.View(), "local") || !contains(m2.View(), "openrouter") {
		t.Errorf("/provider should list both providers, got:\n%s", m2.View())
	}
	if !contains(m2.View(), "http://127.0.0.1:8080/v1") {
		t.Errorf("/provider list should show endpoints, got:\n%s", m2.View())
	}
}

func TestSlashProviderSwitchUpdatesRuntimeEndpointAndKey(t *testing.T) {
	m := modelWithProfile(t)
	// initial provider is not set
	if m.runtime.Endpoint == "https://openrouter.ai/api/v1" {
		t.Fatal("precondition: runtime should not start on openrouter")
	}
	m2 := typeAndEnter(m, "/provider openrouter")
	if m2.runtime.Endpoint != "https://openrouter.ai/api/v1" {
		t.Errorf("runtime.Endpoint should be openrouter, got %q", m2.runtime.Endpoint)
	}
	if m2.runtime.Provider != "openrouter" {
		t.Errorf("runtime.Provider should be openrouter, got %q", m2.runtime.Provider)
	}
	if m2.runtime.APIKey != "sk-or-test" {
		t.Errorf("runtime.APIKey should be sk-or-test, got %q", m2.runtime.APIKey)
	}
	if !contains(m2.View(), "openrouter") {
		t.Errorf("/provider switch should confirm the new provider, got:\n%s", m2.View())
	}
}

func TestSlashProviderSwitchBack(t *testing.T) {
	m := modelWithProfile(t)
	m = typeAndEnter(m, "/provider openrouter")
	if m.runtime.Endpoint != "https://openrouter.ai/api/v1" {
		t.Fatalf("precondition: should be on openrouter after first switch")
	}
	m = typeAndEnter(m, "/provider local")
	if m.runtime.Endpoint != "http://127.0.0.1:8080/v1" {
		t.Errorf("switching back to local should update endpoint, got %q", m.runtime.Endpoint)
	}
	if m.runtime.APIKey != "" {
		t.Errorf("local has no apiKey, runtime.APIKey should be empty, got %q", m.runtime.APIKey)
	}
}

func TestSlashProviderUnknownNameShowsOptions(t *testing.T) {
	m := modelWithProfile(t)
	m2 := typeAndEnter(m, "/provider bogus")
	if !contains(m2.View(), "bogus") {
		t.Errorf("unknown provider should echo the bad name, got:\n%s", m2.View())
	}
	if !contains(m2.View(), "local") || !contains(m2.View(), "openrouter") {
		t.Errorf("unknown provider error should list available names, got:\n%s", m2.View())
	}
	// runtime must be unchanged
	if m2.runtime.Provider == "bogus" {
		t.Error("runtime.Provider must not be set to an unknown name")
	}
}

func TestSlashProviderNoProfileGraceful(t *testing.T) {
	// "no profile configured" has to be true of the MACHINE too, not just of the
	// model: the search chain would otherwise find the developer's own profile.
	configtest.IsolateProfileSearch(t)
	m := newSized() // no profilePath
	m2 := typeAndEnter(m, "/provider openrouter")
	if !contains(m2.View(), "provider") {
		t.Errorf("/provider with no profile should show a friendly message, got:\n%s", m2.View())
	}
	if m2.runtime.Provider == "openrouter" {
		t.Error("runtime.Provider must not change when no profile is configured")
	}
}

func TestSlashUnknown(t *testing.T) {
	m := typeAndEnter(newSized(), "/bogus")
	if !contains(m.View(), "unknown command: /bogus") {
		t.Errorf("unknown slash should produce a clear message:\n%s", m.View())
	}
	// State unchanged, nothing submitted as a task.
	if m.running {
		t.Errorf("unknown slash must not start a run")
	}
}

// TestNonSlashRoutesAsTask: a non-slash submission routes to the task path (a
// submitTaskMsg → userItem), not a slash handler.
func TestNonSlashRoutesAsTask(t *testing.T) {
	m := newSized()
	m = apply(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("make the tabs")})
	// Enter emits a submitTaskMsg cmd; simulate the message it produces.
	m = apply(m, submitTaskMsg{task: "make the tabs"})
	if !contains(m.View(), "▸ you: make the tabs") {
		t.Errorf("non-slash input should render as a user task:\n%s", m.View())
	}
}

// TestSlashContextRendersGauge: /context prints the window-occupancy breakdown
// from the runner's gauge — the same measurement `kloo context` renders on the CLI.
func TestSlashContextRendersGauge(t *testing.T) {
	m := sized(New(Config{
		Model: "test-model", MaxSteps: 40, MaxTokens: 8000,
		Runner: gaugeRunner{ok: true, g: agent.ContextGauge{
			Window: 131072, Usable: 104857, Trigger: 58617, Binding: "trigger-fraction",
			SystemTokens: 3000, SchemaTokens: 1200, RepoMapTokens: 9869, MapBudget: 9830,
			MapOverBudget: 39, MapOverBudgetPct: 0.40, MapPlacement: "pinned",
			PinnedHotTokens: 2000, HistoryTokens: 0,
			Used: 16069, Free: 88788, FreeToCompaction: 42548, Messages: 3,
		}},
	}), tw, th)

	m = typeAndEnter(m, "/context")
	v := m.View()
	for _, want := range []string{
		"context",
		"window 131k",
		"usable 105k",
		"compaction at 58.6k",
		"trigger-fraction binding",
		"system+schema",
		"repo map",
		"pinned/hot",
		"history",
		"used",
		"free",
		"before compaction",
	} {
		if !contains(v, want) {
			t.Errorf("/context output missing %q:\n%s", want, v)
		}
	}
}

// TestSlashContextBeforeAnyRun: with no assembled prompt the command says so
// rather than printing zeros as if they were data.
func TestSlashContextBeforeAnyRun(t *testing.T) {
	m := sized(New(Config{
		Model: "test-model", MaxSteps: 40, MaxTokens: 8000,
		Runner: gaugeRunner{ok: false},
	}), tw, th)
	m = typeAndEnter(m, "/context")
	if !contains(m.View(), "no prompt assembled yet") {
		t.Errorf("/context before a run should say so:\n%s", m.View())
	}
}

// TestSlashContextNoRunner: with no runner attached the command is a clear notice,
// not a panic.
func TestSlashContextNoRunner(t *testing.T) {
	m := typeAndEnter(newSized(), "/context")
	if !contains(m.View(), "no runner attached") {
		t.Errorf("/context with no runner should say so:\n%s", m.View())
	}
}

// renameRunner is a Runner whose session can be renamed, so /rename can be
// exercised without a live model or a real store. It models the REAL SetName
// semantics: the name is a label distinct from the id (the id is the file name
// and never changes), and SessionLabel returns name-else-id.
type renameRunner struct {
	gaugeRunner
	id       string
	name     string
	err      error
	newCalls int
	newErr   error
}

func (r *renameRunner) RenameSession(newName string) (string, error) {
	if r.err != nil {
		return r.SessionLabel(), r.err
	}
	r.name = newName
	return r.SessionLabel(), nil
}

func (r *renameRunner) SessionID() string { return r.id }

func (r *renameRunner) SessionLabel() string {
	if r.name != "" {
		return r.name
	}
	return r.id
}

// NewSession mints a fresh id (a new session, no name) so /new can be exercised
// without a store; the fake records the call count so a test can prove the
// command reached the runner exactly once.
func (r *renameRunner) NewSession() (string, error) {
	r.newCalls++
	if r.newErr != nil {
		return r.SessionLabel(), r.newErr
	}
	r.id = "new-session-id"
	r.name = ""
	return r.SessionLabel(), nil
}

// TestSlashRenameSetsSessionName: /rename <name> gives the session a name
// distinct from its id (the id stays the file name) and tells the user how to
// resume it under the new name.
func TestSlashRenameSetsSessionName(t *testing.T) {
	r := &renameRunner{id: "20260101-120000"}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/rename kloo-lokal")
	if r.name != "kloo-lokal" {
		t.Errorf("/rename should set the session name, got %q", r.name)
	}
	if r.id != "20260101-120000" {
		t.Errorf("/rename must not change the session id, got %q", r.id)
	}
	v := m.View()
	for _, want := range []string{"session renamed", "20260101-120000", "kloo-lokal", "--resume kloo-lokal"} {
		if !contains(v, want) {
			t.Errorf("/rename output missing %q:\n%s", want, v)
		}
	}
}

// TestSlashRenameRejectedKeepsOldName: a rejected name leaves the OLD name in
// effect and says so — a typo must never cost the user their conversation.
func TestSlashRenameRejectedKeepsOldName(t *testing.T) {
	r := &renameRunner{id: "keep-me", err: errors.New(`"bad name" is not a valid name`)}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/rename bad name")
	if r.SessionLabel() != "keep-me" {
		t.Errorf("a rejected rename must not change the label, got %q", r.SessionLabel())
	}
	v := m.View()
	if !contains(v, "not a valid name") || !contains(v, "still keep-me") {
		t.Errorf("/rename rejection should explain and show the kept name:\n%s", v)
	}
}

// TestSlashRenameNoArgShowsCurrent: with no argument the command reports the
// current name instead of guessing one.
func TestSlashRenameNoArgShowsCurrent(t *testing.T) {
	r := &renameRunner{id: "20260101-120000", name: "kloo-lokal"}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/rename")
	if !contains(m.View(), "session: kloo-lokal") {
		t.Errorf("/rename with no arg should show the current name:\n%s", m.View())
	}
}

// TestSlashRenameSameNameIsNoOp: renaming to the name already in effect is a
// no-op that says so, not a spurious "renamed A → A".
func TestSlashRenameSameNameIsNoOp(t *testing.T) {
	r := &renameRunner{id: "20260101-120000", name: "kloo-lokal"}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/rename kloo-lokal")
	if !contains(m.View(), "already named kloo-lokal") {
		t.Errorf("/rename to the same name should say already named:\n%s", m.View())
	}
}

// TestSlashRenameNoRunner: with no runner attached the command is a clear notice.
func TestSlashRenameNoRunner(t *testing.T) {
	m := typeAndEnter(newSized(), "/rename x")
	if !contains(m.View(), "no session attached") {
		t.Errorf("/rename with no runner should say so:\n%s", m.View())
	}
}

// TestHeaderShowsSessionName: the header carries the session label (the /rename
// name when set, else the id) so the user knows which conversation they are in.
func TestHeaderShowsSessionName(t *testing.T) {
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, SessionName: "kloo-lokal"}), tw, th)
	if !contains(m.View(), "kloo-lokal") {
		t.Errorf("header should show the session name:\n%s", m.View())
	}
	m2 := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000}), tw, th)
	if contains(m2.View(), "kloo ·") {
		t.Errorf("empty session name should not add a separator:\n%s", m2.View())
	}
}

// TestSlashRenameUpdatesHeader: after /rename the header shows the new name,
// read live from the runner (not a cached field), and the id is unchanged.
func TestSlashRenameUpdatesHeader(t *testing.T) {
	r := &renameRunner{id: "20260101-120000"}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/rename kloo-lokal")
	if !contains(m.View(), "kloo-lokal") {
		t.Errorf("header should show the new session name after /rename:\n%s", m.View())
	}
	if r.id != "20260101-120000" {
		t.Errorf("rename must keep the id, got %q", r.id)
	}
}

// TestHeaderReadsRunnerLive: the header label comes from the runner's live
// SessionLabel, so a rename made directly on the runner (not through /rename)
// is reflected, and a stale cached sessionName cannot shadow it.
func TestHeaderReadsRunnerLive(t *testing.T) {
	r := &renameRunner{id: "20260101-120000", name: "from-runner"}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r, SessionName: "stale-cache"}), tw, th)
	v := m.View()
	if !contains(v, "from-runner") {
		t.Errorf("header should show the runner's live label:\n%s", v)
	}
	if contains(v, "stale-cache") {
		t.Errorf("header should not show the stale cached name:\n%s", v)
	}
}

// TestSlashRenameRealRunnerNameDistinctFromID exercises the REAL path (LoopRunner
// + session.Store.SetName), not a fake: /rename sets a name while the session id
// (the file name) stays the same, the store persists the name, and the header
// shows the name (never a stale cache) while SessionID still returns the id.
func TestSlashRenameRealRunnerNameDistinctFromID(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(root)
	sess := &session.Session{ID: "20260101-120000", Title: "t", Created: time.Now(), Updated: time.Now()}
	if err := store.Save(sess); err != nil {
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
	r := NewLoopRunner(loop, ws, 0).WithSession(store, sess)
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/rename kloo-lokal")

	if r.SessionID() != "20260101-120000" {
		t.Errorf("rename must keep the session id (file name), got %q", r.SessionID())
	}
	if r.SessionLabel() != "kloo-lokal" {
		t.Errorf("SessionLabel = %q, want kloo-lokal", r.SessionLabel())
	}
	persisted, err := store.Load("20260101-120000")
	if err != nil {
		t.Fatalf("Load by id after rename: %v", err)
	}
	if persisted.Name != "kloo-lokal" {
		t.Errorf("persisted Name = %q, want kloo-lokal", persisted.Name)
	}
	v := m.View()
	if !contains(v, "kloo-lokal") {
		t.Errorf("header should show the name after /rename:\n%s", v)
	}
	if !contains(v, "session renamed") || !contains(v, "20260101-120000") {
		t.Errorf("/rename output should show the old id and the new label:\n%s", v)
	}
}
