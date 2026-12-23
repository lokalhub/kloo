package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/prompts"
)

const tuiPromptBody = `---
description: Review a pull request
argument-hint: "<pr-number>"
---

Review PR #$1. Focus: ${2:-the whole diff}.
`

// /<name> [args] expands the template body with the argument substitutions and
// submits the result as the user message; the runner receives the expanded text.
func TestSlashPromptExpandsAndSubmits(t *testing.T) {
	ps, diags := prompts.Load(prompts.Options{
		Cwd:         t.TempDir(),
		PromptPaths: []string{writePromptFile(t, "review.md", tuiPromptBody)},
	})
	if len(ps) != 1 || len(diags) != 0 {
		t.Fatalf("prompt not loaded: %+v diags=%v", ps, diags)
	}
	rec := &taskRecorder{tasks: make(chan string, 1)}
	m := sized(New(Config{Model: "m", Runner: rec, Prompts: ps}), tw, th)

	m = typeAndEnter(m, "/review 42 security")
	if !m.running {
		t.Fatalf("expected a run to start:\n%s", m.View())
	}
	user := m.transcript[len(m.transcript)-1].(userItem)
	if user.text != "Review PR #42. Focus: security." {
		t.Errorf("submitted user text = %q", user.text)
	}
	// submitTask launches the runner inside the tea.Cmd it returns; typeAndEnter
	// drops the cmd, so drive the runner directly with the task it would send.
	rec.Start(context.Background(), user.text, m.runtime, m.mode, nil, nil)
	if task := <-rec.tasks; task != "Review PR #42. Focus: security." {
		t.Errorf("runner task = %q", task)
	}
}

func TestSlashPromptDefaultArgument(t *testing.T) {
	ps, _ := prompts.Load(prompts.Options{
		Cwd:         t.TempDir(),
		PromptPaths: []string{writePromptFile(t, "review.md", tuiPromptBody)},
	})
	m := sized(New(Config{Model: "m", Prompts: ps}), tw, th)
	m = typeAndEnter(m, "/review 7")
	user := m.transcript[len(m.transcript)-1].(userItem)
	if user.text != "Review PR #7. Focus: the whole diff." {
		t.Errorf("default substitution not applied: %q", user.text)
	}
}

// An unknown /command still produces the unknown-command message and submits
// nothing, even with prompts loaded.
func TestSlashPromptUnknownStillUnknown(t *testing.T) {
	ps, _ := prompts.Load(prompts.Options{
		Cwd:         t.TempDir(),
		PromptPaths: []string{writePromptFile(t, "review.md", tuiPromptBody)},
	})
	m := sized(New(Config{Model: "m", Prompts: ps}), tw, th)
	m = typeAndEnter(m, "/nope arg")
	if m.running {
		t.Fatal("unknown command must not start a run")
	}
	if got := m.transcript[len(m.transcript)-1].(infoItem).text; !strings.Contains(got, "unknown command: /nope") {
		t.Errorf("got %q", got)
	}
}

// A template named like a built-in command must not shadow it.
func TestSlashPromptDoesNotShadowBuiltin(t *testing.T) {
	ps, _ := prompts.Load(prompts.Options{
		Cwd:         t.TempDir(),
		PromptPaths: []string{writePromptFile(t, "skills.md", "PROMPT BODY SHOULD NOT RUN")},
	})
	m := sized(New(Config{Model: "m", Prompts: ps}), tw, th)
	m = typeAndEnter(m, "/skills")
	if m.running {
		t.Fatal("/skills must dispatch the built-in list, not a prompt template")
	}
	if got := m.transcript[len(m.transcript)-1].(infoItem).text; !strings.Contains(got, "skills:") {
		t.Errorf("built-in /skills did not run: %q", got)
	}
}

// Loaded prompts appear in the slash menu after the built-ins, with their
// argument hint and description.
func TestSlashMenuIncludesPromptTemplates(t *testing.T) {
	ps, _ := prompts.Load(prompts.Options{
		Cwd:         t.TempDir(),
		PromptPaths: []string{writePromptFile(t, "review.md", tuiPromptBody)},
	})
	m := newSizedWith(Config{Prompts: ps})
	m = typeRunes(m, "/rev")
	got := menuNames(m)
	if len(got) != 1 || got[0] != "/review" {
		t.Fatalf("/rev should filter to the review prompt, got %v", got)
	}
	if desc := m.menu.items[0].desc; !strings.Contains(desc, "<pr-number>") || !strings.Contains(desc, "Review a pull request") {
		t.Errorf("menu desc = %q, want argument-hint + description", desc)
	}
}

// /help lists the built-in commands and the loaded prompt templates.
func TestSlashHelpListsCommandsAndPrompts(t *testing.T) {
	ps, _ := prompts.Load(prompts.Options{
		Cwd:         t.TempDir(),
		PromptPaths: []string{writePromptFile(t, "review.md", tuiPromptBody)},
	})
	m := sized(New(Config{Model: "m", Prompts: ps}), tw, th)
	m = typeAndEnter(m, "/help")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "/skills") || !strings.Contains(got, "/help") {
		t.Errorf("/help missing built-in commands:\n%s", got)
	}
	if !strings.Contains(got, "/review <pr-number> — Review a pull request") {
		t.Errorf("/help missing the prompt template:\n%s", got)
	}
}

// /prompts lists the loaded templates with source and path.
func TestSlashPromptsListsLoaded(t *testing.T) {
	ps, _ := prompts.Load(prompts.Options{
		Cwd:         t.TempDir(),
		PromptPaths: []string{writePromptFile(t, "review.md", tuiPromptBody)},
	})
	m := sized(New(Config{Model: "m", Prompts: ps}), tw, th)
	m = typeAndEnter(m, "/prompts")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "prompts: 1 loaded") || !strings.Contains(got, "/review (path)") {
		t.Errorf("/prompts output wrong:\n%s", got)
	}
	if !strings.Contains(got, "review.md") {
		t.Errorf("/prompts missing the file path:\n%s", got)
	}
}

// writePromptFile writes a template into a temp dir and returns its path.
func writePromptFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// newSizedWith is newSized with an explicit Config (e.g. prompt templates).
func newSizedWith(cfg Config) Model {
	if cfg.Model == "" {
		cfg.Model = "m"
	}
	return sized(New(cfg), tw, th)
}
