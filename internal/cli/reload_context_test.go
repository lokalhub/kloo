package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/trust"
	"github.com/lokalhub/kloo/internal/tui"
)

// writeProjectSkill drops a SKILL.md under <cwd>/.kloo/skills/<name>/SKILL.md
// (a project skill) so loadSkills finds it. Distinct from skills_test.go's
// writeSkill, which takes the skills dir itself.
func writeProjectSkill(t *testing.T, cwd, name, body string) {
	t.Helper()
	writeSkill(t, filepath.Join(cwd, ".kloo", "skills"), name, body)
}

// writePrompt drops a <name>.md under <cwd>/.kloo/prompts/.
func writePrompt(t *testing.T, cwd, name, body string) {
	t.Helper()
	dir := filepath.Join(cwd, ".kloo", "prompts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestBuildReloadContextRediscoversSkillsAndPrompts: the /reload closure finds a
// skill and a prompt template added AFTER launch, and drops one deleted since —
// the same result a fresh launch would discover.
func TestBuildReloadContextRediscoversSkillsAndPrompts(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("HOME", t.TempDir()) // keep the user-level skill/prompt dirs empty
	// Launch-time discovery: nothing yet.
	initialSkills, _ := loadSkills(cwd, trustedConfig())
	initialPrompts, _ := loadPrompts(cwd, trustedConfig())
	if len(initialSkills) != 0 || len(initialPrompts) != 0 {
		t.Fatalf("test setup: expected nothing at launch, got %d skills %d prompts", len(initialSkills), len(initialPrompts))
	}

	// The user drops a skill and a prompt while kloo is running.
	writeProjectSkill(t, cwd, "pdf-tools", "---\nname: pdf-tools\ndescription: Extract text from PDFs.\n---\n\nRun pdftotext.\n")
	writePrompt(t, cwd, "review", "---\ndescription: Review a PR\n---\n\nReview PR #$1.\n")

	trusted := true
	reload := buildReloadContext(cwd, config.Flags{TrustProject: &trusted}, func(string) string { return "" }, "", nil)
	res, err := reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(res.Skills) != 1 || res.Skills[0].Name != "pdf-tools" {
		t.Errorf("reload did not discover the new skill: %+v", res.Skills)
	}
	if len(res.Prompts) != 1 || res.Prompts[0].Name != "review" {
		t.Errorf("reload did not discover the new prompt: %+v", res.Prompts)
	}

	// Deleting the skill makes it disappear on the next reload (wholesale adopt,
	// not merge — the caller replaces its lists).
	if err := os.RemoveAll(filepath.Join(cwd, ".kloo", "skills", "pdf-tools")); err != nil {
		t.Fatal(err)
	}
	res, err = reload()
	if err != nil {
		t.Fatalf("second reload: %v", err)
	}
	if len(res.Skills) != 0 {
		t.Errorf("deleted skill still returned by reload: %+v", res.Skills)
	}
	if len(res.Prompts) != 1 {
		t.Errorf("prompt should survive the skill deletion: %+v", res.Prompts)
	}
}

// TestBuildReloadContextRefreshesTrust: /reload re-reads the trust decision, so a
// project trusted after launch (by the TUI prompt's y or `kloo trust`) loads its
// skills and prompts on the next /reload, and the result reports the new state.
func TestBuildReloadContextRefreshesTrust(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("HOME", t.TempDir()) // isolate from the real settings/skills
	writeProjectSkill(t, cwd, "pdf-tools", "---\nname: pdf-tools\ndescription: Extract text from PDFs.\n---\n\nRun pdftotext.\n")
	writePrompt(t, cwd, "review", "---\ndescription: Review a PR\n---\n\nReview PR #$1.\n")

	// Launch: untrusted. A plain --reload (no --trust) withholds both and says so.
	reload := buildReloadContext(cwd, config.Flags{}, func(string) string { return "" }, "", nil)
	res, err := reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(res.Skills) != 0 || len(res.Prompts) != 0 {
		t.Fatalf("untrusted project leaked resources on reload: %d skills, %d prompts", len(res.Skills), len(res.Prompts))
	}
	if res.Trust != tui.TrustStateUntrusted {
		t.Fatalf("reload Trust = %q, want untrusted", res.Trust)
	}

	// The user trusts the project; the next /reload picks it up without a restart.
	if _, err := trust.Trust("", cwd); err != nil {
		t.Fatal(err)
	}
	res, err = reload()
	if err != nil {
		t.Fatalf("reload after trust: %v", err)
	}
	if len(res.Skills) != 1 || len(res.Prompts) != 1 {
		t.Fatalf("newly trusted project resources not loaded on reload: %d skills, %d prompts", len(res.Skills), len(res.Prompts))
	}
	if res.Trust != tui.TrustStateTrusted {
		t.Fatalf("reload Trust = %q, want trusted", res.Trust)
	}
}

// TestBuildReloadContextResolvesProfile: /reload re-resolves the runtime from the
// CURRENT profile file, so editing profiles.json (or the env) and reloading
// takes effect on the next run — with the launch flags still winning.
func TestBuildReloadContextResolvesProfile(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	path := writeProfile(t, `{
		"providers": {"openrouter": {"endpoint": "https://openrouter.ai/api/v1", "apiKey": "${OR_KEY}"}},
		"qwen/qwen-next-coder": {"maxContextTokens": 128000, "temperature": 0.2, "toolFormat": "native"}
	}`)
	t.Setenv("OR_KEY", "sk-or-live")
	t.Setenv(config.EnvProvider, "openrouter")
	t.Setenv(config.EnvModel, "qwen/qwen-next-coder")
	factory := func(endpoint, model, apiKey string) llm.LLMClient { return llm.New(endpoint, model) }

	reload := buildReloadContext(cwd, config.Flags{}, os.Getenv, path, factory)
	res, err := reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if res.Runtime.Provider != "openrouter" || res.Runtime.Endpoint != "https://openrouter.ai/api/v1" {
		t.Errorf("provider/endpoint not resolved: %+v", res.Runtime)
	}
	if res.Runtime.APIKey != "sk-or-live" {
		t.Errorf("apiKey should expand from ${OR_KEY}, got %q", res.Runtime.APIKey)
	}
	if res.Runtime.Model != "qwen/qwen-next-coder" || res.Runtime.ContextTokens != 128000 {
		t.Errorf("model tuning not applied: %+v", res.Runtime)
	}
	if !res.Runtime.UseNewClient || res.Runtime.NewClient == nil {
		t.Error("reload must carry the client factory for the next run")
	}
	if strings.Contains(res.Summary, "sk-or-live") {
		t.Fatalf("summary leaked the API key: %q", res.Summary)
	}
	for _, want := range []string{"provider=openrouter", "model=qwen/qwen-next-coder", "ctx=128000"} {
		if !strings.Contains(res.Summary, want) {
			t.Errorf("summary missing %q: %q", want, res.Summary)
		}
	}
}

// TestBuildReloadContextPreservesLaunchFlags: an explicit --model still wins over
// the reloaded profile (flags > env > profile).
func TestBuildReloadContextPreservesLaunchFlags(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	path := writeProfile(t, `{"providers": {"local": {"endpoint": "http://127.0.0.1:8080/v1"}}}`)
	pinned := "pinned-by-flag"
	reload := buildReloadContext(cwd, config.Flags{Model: &pinned}, func(string) string { return "" }, path, nil)
	res, err := reload()
	if err != nil {
		t.Fatal(err)
	}
	if res.Runtime.Model != "pinned-by-flag" {
		t.Errorf("explicit --model should survive a /reload, got %q", res.Runtime.Model)
	}
}

// TestBuildReloadContextErrorLeavesNothingPartial: a malformed profile returns an
// error so the TUI keeps its previous runtime, skills and prompts intact.
func TestBuildReloadContextErrorLeavesNothingPartial(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	bad := writeProfile(t, `{ this is not valid json `)
	reload := buildReloadContext(cwd, config.Flags{}, func(string) string { return "" }, bad, nil)
	if _, err := reload(); err == nil {
		t.Fatal("expected an error for a malformed profile")
	}
}

// TestBuildReloadContextHonoursExtraSkillAndPromptPaths: the --skills / --prompts
// flags (carried in baseFlags) are re-applied on reload, so an explicit path
// added at launch is still discovered after a reload.
func TestBuildReloadContextHonoursExtraSkillAndPromptPaths(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	extra := t.TempDir()
	writeProjectSkill(t, extra, "deploy", "---\nname: deploy\ndescription: Deploy the app.\n---\n\nShip it.\n")
	writePrompt(t, extra, "ship", "---\ndescription: Ship\n---\n\nShip $1.\n")
	// Point --skills at the skill FILE and --prompts at the prompt FILE: an
	// explicit file path resolves regardless of cwd (a directory path is
	// scanned relative to the launch cwd, which is the cwd here).
	skillFile := filepath.Join(extra, ".kloo", "skills", "deploy", "SKILL.md")
	promptFile := filepath.Join(extra, ".kloo", "prompts", "ship.md")

	flags := config.Flags{Skills: []string{skillFile}, Prompts: []string{promptFile}}
	reload := buildReloadContext(cwd, flags, func(string) string { return "" }, "", nil)
	res, err := reload()
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skills) != 1 || res.Skills[0].Name != "deploy" {
		t.Errorf("--skills path not re-applied on reload: %+v", res.Skills)
	}
	if len(res.Prompts) != 1 || res.Prompts[0].Name != "ship" {
		t.Errorf("--prompts path not re-applied on reload: %+v", res.Prompts)
	}
}
