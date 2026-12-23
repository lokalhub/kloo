package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/tools"
)

func writeSkill(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// trustedConfig is the config for tests that exercise discovery of PROJECT
// skills/prompts: without TrustProject the project's resources are withheld by
// design (project trust, see internal/trust).
func trustedConfig() config.Config { return config.Config{TrustProject: true} }

const testSkillBody = `---
name: pdf-tools
description: Extract text from PDFs.
---

# PDF tools

Run pdftotext.
`

// No skills anywhere ⇒ "" so the system prompt is byte-identical to before.
func TestSkillsInstructionsEmpty(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	if s := skillsInstructions(dir, config.Config{}, logf); s != "" {
		t.Fatalf("no skills should give empty, got %q", s)
	}
	if len(logs) != 0 {
		t.Fatalf("no skills should log nothing, got %v", logs)
	}
}

// A skill in <cwd>/.kloo/skills is discovered, logged, and returned as an
// <available_skills> block.
func TestSkillsInstructionsLoadsAndLogs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	writeSkill(t, filepath.Join(dir, ".kloo", "skills"), "pdf-tools", testSkillBody)

	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	s := skillsInstructions(dir, trustedConfig(), logf)
	if !strings.Contains(s, "<available_skills>") || !strings.Contains(s, "<name>pdf-tools</name>") {
		t.Fatalf("skill block missing:\n%s", s)
	}
	if !strings.Contains(s, filepath.Join(dir, ".kloo", "skills", "pdf-tools", "SKILL.md")) {
		t.Fatalf("absolute location missing:\n%s", s)
	}
	if !strings.Contains(s, "When a task matches a skill's description") {
		t.Fatalf("prescriptive index note missing:\n%s", s)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "skills: loaded pdf-tools") {
		t.Fatalf("load not logged: %v", logs)
	}
	if len(logs) != 1 {
		t.Fatalf("expected exactly one log line, got %v", logs)
	}
}

// Explicit cfg.Skills paths are honoured and warnings are logged.
func TestSkillsInstructionsExplicitPathAndWarnings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	extra := t.TempDir()
	writeSkill(t, extra, "pdf-tools", testSkillBody)
	// same name in a second explicit path → collision warning
	extra2 := t.TempDir()
	writeSkill(t, extra2, "pdf-tools", testSkillBody)

	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	cfg := config.Config{Skills: []string{extra, extra2}}
	s := skillsInstructions(dir, cfg, logf)
	if !strings.Contains(s, "<name>pdf-tools</name>") {
		t.Fatalf("explicit skill not loaded:\n%s", s)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "skills: collision") {
		t.Fatalf("collision not logged: %v", logs)
	}
}

// The index is capped at skillsIndexBudgetBytes and the truncation is logged.
func TestSkillsInstructionsBudget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	skillsDir := filepath.Join(dir, ".kloo", "skills")
	longDesc := strings.Repeat("x", 900)
	for i := 0; i < 12; i++ {
		name := "skill-" + string(rune('a'+i))
		writeSkill(t, skillsDir, name, "---\nname: "+name+"\ndescription: "+longDesc+"\n---\nbody\n")
	}
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	s := skillsInstructions(dir, trustedConfig(), logf)
	if len(s) > skillsIndexBudgetBytes+200 {
		t.Fatalf("index not capped: %d bytes", len(s))
	}
	if !strings.Contains(s, "[truncated]") {
		t.Fatalf("truncation marker missing")
	}
	if !strings.Contains(strings.Join(logs, "\n"), "index truncated") {
		t.Fatalf("truncation not logged: %v", logs)
	}
}

// A skill with disable-model-invocation is logged as hidden and not advertised.
func TestSkillsInstructionsHidesDisableModelInvocation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	writeSkill(t, filepath.Join(dir, ".kloo", "skills"), "secret", "---\nname: secret\ndescription: hidden one\ndisable-model-invocation: true\n---\nbody\n")
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	if s := skillsInstructions(dir, trustedConfig(), logf); s != "" {
		t.Fatalf("only hidden skills should give empty block, got %q", s)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "disable-model-invocation") {
		t.Fatalf("hidden skill not logged: %v", logs)
	}
}

// The skill index is placed AFTER the AGENTS.md block and before any volatile
// section, so it stays in the cacheable static prefix.
func TestSkillsSectionOrderAfterAgents(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Project rules here.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSkill(t, filepath.Join(dir, ".kloo", "skills"), "pdf-tools", testSkillBody)
	agents := agentsInstructions(dir, nil, 0, nil)
	skillsSec := skillsInstructions(dir, trustedConfig(), nil)
	// Compose the way headless/tui do.
	prompt := "base" + agents + skillsSec
	ai := strings.Index(prompt, "Project rules here.")
	si := strings.Index(prompt, "<available_skills>")
	if ai < 0 || si < 0 {
		t.Fatalf("both sections must be present (agents=%d skills=%d)", ai, si)
	}
	if si < ai {
		t.Fatalf("skills block (%d) must come after AGENTS.md (%d)", si, ai)
	}
}

// TestSkillReadDirsAllowsUserSkillBodyRead pins ISSUE-022 end-to-end at the
// wiring seam: a user-level skill lives outside the workspace jail, yet the
// model must be able to load its body with read_file (the index advertises the
// absolute location). skillReadDirs feeds Workspace.WithReadAllow, which lets
// the read resolve while keeping writes jailed.
func TestSkillReadDirsAllowsUserSkillBodyRead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	writeSkill(t, filepath.Join(home, ".agents", "skills"), "pdf-tools", testSkillBody)

	loaded, _ := loadSkills(cwd, config.Config{})
	if len(loaded) == 0 {
		t.Fatal("expected the user-level skill to load")
	}

	ws, err := tools.NewWorkspace(cwd)
	if err != nil {
		t.Fatal(err)
	}
	// Before the allowlist, the advertised location is an escape.
	loc := loaded[0].FilePath
	if _, err := tools.ReadFile(ws, loc); !errors.Is(err, tools.ErrPathEscape) {
		t.Fatalf("precondition: ReadFile(%s) should escape the jail, got %v", loc, err)
	}

	ws = ws.WithReadAllow(skillReadDirs(loaded)...)
	if got, err := tools.ReadFile(ws, loc); err != nil || !strings.Contains(got, "Run pdftotext") {
		t.Fatalf("ReadFile(%s) = %q, %v; want the skill body", loc, got, err)
	}
	// A supporting file in the skill directory is readable too.
	support := filepath.Join(loaded[0].BaseDir, "references", "formats.md")
	if err := os.MkdirAll(filepath.Dir(support), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(support, []byte("schema"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := tools.ReadFile(ws, support); err != nil || got != "schema" {
		t.Fatalf("ReadFile(%s) = %q, %v; want supporting file", support, got, err)
	}
	// Writes stay jailed even inside the allowed skill directory.
	if err := tools.WriteFile(ws, loc, "clobber"); !errors.Is(err, tools.ErrPathEscape) {
		t.Errorf("WriteFile(skill) should stay jailed, got %v", err)
	}
}
