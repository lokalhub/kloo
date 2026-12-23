package tui

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/prompts"
	"github.com/lokalhub/kloo/internal/skills"
	"github.com/lokalhub/kloo/internal/tools"
)

// reloadRecorder is a Runner that records the skills handed to ReloadContext, so
// a test can prove /reload refreshed the loop's <available_skills> index (not
// just the TUI's own /skills list).
type reloadRecorder struct {
	taskRecorder
	reloaded  bool
	lastCount int
}

func (r *reloadRecorder) ReloadContext(loaded []skills.Skill, _ []skills.Diagnostic) {
	r.reloaded = true
	r.lastCount = len(loaded)
}

// /reload re-discovers skills and prompt templates and adopts them wholesale:
// the new skill and prompt become visible to /skills and the slash menu, and a
// skill that vanished from disk is gone from the list. The closure returns the
// fresh lists — exactly what a restart would have discovered.
func TestSlashReloadRefreshesSkillsAndPrompts(t *testing.T) {
	// Launch-time state: one skill, one prompt.
	oldSkill := skills.Skill{Name: "old-skill", Description: "gone after reload", Source: "project"}
	oldPrompt := prompts.Prompt{Name: "old-prompt", Description: "gone too", Source: "project"}
	// What a fresh discovery finds now: a DIFFERENT skill and prompt.
	newSkill := skills.Skill{Name: "new-skill", Description: "added since launch", Source: "project"}
	newPrompt := prompts.Prompt{Name: "new-prompt", Description: "added since launch", Source: "project"}

	calls := 0
	m := sized(New(Config{
		Model:   "m",
		Skills:  []skills.Skill{oldSkill},
		Prompts: []prompts.Prompt{oldPrompt},
		ReloadContext: func() (ReloadContextResult, error) {
			calls++
			return ReloadContextResult{
				Runtime:    RuntimeConfig{Provider: "prov", Model: "new-model", ContextTokens: 64000},
				Summary:    "provider=prov model=new-model endpoint=http://x ctx=64000",
				Skills:     []skills.Skill{newSkill},
				Prompts:    []prompts.Prompt{newPrompt},
				SkillDiag:  nil,
				PromptDiag: nil,
			}, nil
		},
	}), tw, th)

	m = typeAndEnter(m, "/reload")
	if calls != 1 {
		t.Fatalf("reload closure called %d times, want 1", calls)
	}
	if len(m.skills) != 1 || m.skills[0].Name != "new-skill" {
		t.Errorf("skills after /reload = %+v, want only new-skill", m.skills)
	}
	if len(m.prompts) != 1 || m.prompts[0].Name != "new-prompt" {
		t.Errorf("prompts after /reload = %+v, want only new-prompt", m.prompts)
	}
	// The runtime is adopted too — model/provider/context for the next run.
	if m.runtime.Model != "new-model" || m.status.model != "new-model" {
		t.Errorf("runtime model not refreshed: runtime=%q status=%q", m.runtime.Model, m.status.model)
	}
	if m.runtime.Provider != "prov" || m.status.provider != "prov" {
		t.Errorf("runtime provider not refreshed: runtime=%q status=%q", m.runtime.Provider, m.status.provider)
	}
	if m.runtime.ContextTokens != 64000 {
		t.Errorf("runtime context not refreshed: %d", m.runtime.ContextTokens)
	}
	// The confirmation names the counts and the redacted runtime summary.
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	for _, want := range []string{"reloaded: 1 skill(s), 1 prompt(s)", "model=new-model", "ctx=64000"} {
		if !strings.Contains(got, want) {
			t.Errorf("/reload output missing %q:\n%s", want, got)
		}
	}
	// /skills and /prompts now list the reloaded set, not the launch-time one.
	m = typeAndEnter(m, "/skills")
	if got := m.transcript[len(m.transcript)-1].(infoItem).text; !strings.Contains(got, "new-skill") || strings.Contains(got, "old-skill") {
		t.Errorf("/skills after /reload shows the wrong set:\n%s", got)
	}
	m = typeAndEnter(m, "/prompts")
	if got := m.transcript[len(m.transcript)-1].(infoItem).text; !strings.Contains(got, "/new-prompt") || strings.Contains(got, "old-prompt") {
		t.Errorf("/prompts after /reload shows the wrong set:\n%s", got)
	}
}

// A failed reload (malformed profile, unreadable config) leaves the current
// skills, prompts and runtime untouched and says why — a bad config file must
// never cost the user their session.
func TestSlashReloadFailureKeepsCurrentState(t *testing.T) {
	oldSkill := skills.Skill{Name: "kept", Description: "still here", Source: "project"}
	m := sized(New(Config{
		Model:  "original-model",
		Skills: []skills.Skill{oldSkill},
		ReloadContext: func() (ReloadContextResult, error) {
			return ReloadContextResult{}, errors.New("profile parse error: unexpected end of JSON")
		},
	}), tw, th)

	m = typeAndEnter(m, "/reload")
	if len(m.skills) != 1 || m.skills[0].Name != "kept" {
		t.Errorf("skills changed on a failed reload: %+v", m.skills)
	}
	if m.runtime.Model != "original-model" || m.status.model != "original-model" {
		t.Errorf("runtime changed on a failed reload: %q", m.runtime.Model)
	}
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "/reload: could not reload") || !strings.Contains(got, "profile parse error") {
		t.Errorf("failure output = %q, want cause + rollback note", got)
	}
	if !strings.Contains(got, "keeping the current skills, prompts and config") {
		t.Errorf("failure output should say state was kept:\n%s", got)
	}
}

// Without a wired closure (unit tests, or a launch path that could not discover
// skills) /reload is a clear no-op — it never silently pretends to have reloaded.
func TestSlashReloadUnavailableWithoutClosure(t *testing.T) {
	m := sized(New(Config{Model: "m"}), tw, th)
	m = typeAndEnter(m, "/reload")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "/reload is not available") {
		t.Errorf("unavailable output = %q", got)
	}
}

// /reload reaches the loop through the runner seam: the <available_skills>
// index in the system prompt is refreshed, not just the TUI's own list. A runner
// without the seam still gets the TUI-side refresh.
func TestSlashReloadRefreshesRunnerSystemPrompt(t *testing.T) {
	rec := &reloadRecorder{}
	newSkill := skills.Skill{Name: "fresh", Description: "added", Source: "project"}
	m := sized(New(Config{
		Model:  "m",
		Runner: rec,
		ReloadContext: func() (ReloadContextResult, error) {
			return ReloadContextResult{Skills: []skills.Skill{newSkill}}, nil
		},
	}), tw, th)

	m = typeAndEnter(m, "/reload")
	if !rec.reloaded {
		t.Fatal("runner ReloadContext was not called — the loop's skills index stayed stale")
	}
	if rec.lastCount != 1 {
		t.Errorf("runner got %d skills, want 1", rec.lastCount)
	}
}

// A runner that does NOT implement the reload seam must not break /reload: the
// TUI lists refresh and the command still reports success.
func TestSlashReloadWithoutRunnerSeamStillRefreshesLists(t *testing.T) {
	rec := &taskRecorder{tasks: make(chan string, 1)} // no ReloadContext method
	m := sized(New(Config{
		Model:  "m",
		Runner: rec,
		ReloadContext: func() (ReloadContextResult, error) {
			return ReloadContextResult{Skills: []skills.Skill{{Name: "s", Description: "d"}}}, nil
		},
	}), tw, th)
	m = typeAndEnter(m, "/reload")
	if len(m.skills) != 1 || m.skills[0].Name != "s" {
		t.Errorf("skills not refreshed with a seam-less runner: %+v", m.skills)
	}
}

// A reload that surfaces discovery warnings says how many, so a skill or prompt
// that failed to parse is not silently missing from the list.
func TestSlashReloadReportsDiscoveryWarnings(t *testing.T) {
	m := sized(New(Config{
		Model: "m",
		ReloadContext: func() (ReloadContextResult, error) {
			return ReloadContextResult{
				SkillDiag:  []skills.Diagnostic{{Kind: "warning", Message: "bad frontmatter"}},
				PromptDiag: []prompts.Diagnostic{{Kind: "collision", Message: "name collides"}},
			}, nil
		},
	}), tw, th)
	m = typeAndEnter(m, "/reload")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "2 discovery warning(s)") {
		t.Errorf("warning count missing:\n%s", got)
	}
}

// /reload is in the slash menu and runs immediately on Enter (no argument).
func TestSlashMenuIncludesReload(t *testing.T) {
	var found *slashCommand
	for i := range slashCommands {
		if slashCommands[i].name == "/reload" {
			found = &slashCommands[i]
		}
	}
	if found == nil {
		t.Fatal("/reload missing from slashCommands menu")
	}
	if !found.noArg {
		t.Error("/reload should be a no-arg command so Enter runs it immediately")
	}
	m := newSized()
	m = typeRunes(m, "/rel")
	if got := menuNames(m); len(got) != 1 || got[0] != "/reload" {
		t.Fatalf("/rel should filter to /reload, got %v", got)
	}
}

// /reload works through the slash menu's Enter path too (exact match submits).
func TestSlashMenuEnterOnReloadRuns(t *testing.T) {
	called := false
	m := sized(New(Config{
		Model: "m",
		ReloadContext: func() (ReloadContextResult, error) {
			called = true
			return ReloadContextResult{}, nil
		},
	}), tw, th)
	m = typeRunes(m, "/reload")
	m = apply(m, tea.KeyMsg{Type: tea.KeyEnter})
	if !called {
		t.Fatal("Enter on /reload in the menu did not run the command")
	}
	if m.running {
		t.Fatal("/reload must not start a run")
	}
}

// LoopRunner.ReloadContext swaps the loop's base system prompt for the one the
// rebuilder produces from the freshly discovered skills, and updates the
// advertised-skills count — the next Start rebuilds Loop.System from the new
// base, so the model sees the reloaded <available_skills> index.
func TestLoopRunnerReloadContextRebuildsSystemPrompt(t *testing.T) {
	loop := &agent.Loop{System: "OLD-SYSTEM", SkillsLoaded: 0}
	r := NewLoopRunner(loop, tools.Workspace{}, 0)
	r.WithSystemRebuilder(
		func(loaded []skills.Skill, _ []skills.Diagnostic) string {
			names := make([]string, 0, len(loaded))
			for _, s := range loaded {
				names = append(names, s.Name)
			}
			return "NEW-SYSTEM " + strings.Join(names, ",")
		},
		func(loaded []skills.Skill) int { return len(loaded) },
	)
	if r.baseSystem != "OLD-SYSTEM" {
		t.Fatalf("baseSystem at launch = %q", r.baseSystem)
	}
	r.ReloadContext([]skills.Skill{{Name: "fresh", Description: "added"}}, nil)
	if r.baseSystem != "NEW-SYSTEM fresh" {
		t.Errorf("baseSystem after reload = %q, want the rebuilt prompt", r.baseSystem)
	}
	if loop.SkillsLoaded != 1 {
		t.Errorf("SkillsLoaded after reload = %d, want 1", loop.SkillsLoaded)
	}
}

// A LoopRunner without a rebuilder (no WithSystemRebuilder call) makes
// ReloadContext a no-op instead of panicking — the TUI lists still refresh.
func TestLoopRunnerReloadContextWithoutRebuilderIsNoop(t *testing.T) {
	loop := &agent.Loop{System: "KEEP"}
	r := NewLoopRunner(loop, tools.Workspace{}, 0)
	r.ReloadContext([]skills.Skill{{Name: "x"}}, nil)
	if r.baseSystem != "KEEP" {
		t.Errorf("baseSystem changed without a rebuilder: %q", r.baseSystem)
	}
}
