package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hasDiag(diags []Diagnostic, kind, substr string) bool {
	for _, d := range diags {
		if d.Kind == kind && strings.Contains(d.Message, substr) {
			return true
		}
	}
	return false
}

const reviewTemplate = `---
description: Review a pull request
argument-hint: "<pr-number>"
---

Review PR #$1. Focus: ${2:-the whole diff}.
Arguments: $ARGUMENTS
`

func TestLoadFromDefaults(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".kloo", "prompts", "review.md"), reviewTemplate)
	writeFile(t, filepath.Join(cwd, ".kloo", "prompts", "commit.md"), "Write a commit message for $@")
	// Non-.md files and dotfiles are ignored.
	writeFile(t, filepath.Join(cwd, ".kloo", "prompts", "notes.txt"), "ignore me")
	writeFile(t, filepath.Join(cwd, ".kloo", "prompts", ".hidden.md"), "ignore me")

	got, diags := Load(Options{Cwd: cwd, Home: home, IncludeDefaults: true, ProjectTrusted: true})
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	if len(got) != 2 {
		t.Fatalf("loaded %d prompts, want 2: %+v", len(got), got)
	}
	byName := map[string]Prompt{}
	for _, p := range got {
		byName[p.Name] = p
	}
	r, ok := byName["review"]
	if !ok {
		t.Fatalf("review prompt missing: %+v", got)
	}
	if r.Source != "user" || r.Description != "Review a pull request" || r.ArgumentHint != "<pr-number>" {
		t.Errorf("review prompt metadata wrong: %+v", r)
	}
	if strings.Contains(r.Body, "description:") || !strings.HasPrefix(r.Body, "Review PR #$1.") {
		t.Errorf("frontmatter not stripped: %q", r.Body)
	}
	if c, ok := byName["commit"]; !ok || c.Source != "project" {
		t.Errorf("project prompt wrong: %+v", c)
	}
}

func TestUserBeatsProjectOnCollision(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".kloo", "prompts", "same.md"), "user body")
	writeFile(t, filepath.Join(cwd, ".kloo", "prompts", "same.md"), "project body")

	got, diags := Load(Options{Cwd: cwd, Home: home, IncludeDefaults: true, ProjectTrusted: true})
	if len(got) != 1 {
		t.Fatalf("got %d prompts, want 1: %+v", len(got), got)
	}
	if got[0].Body != "user body" || got[0].Source != "user" {
		t.Errorf("first (user) prompt should win: %+v", got[0])
	}
	if !hasDiag(diags, "collision", "same") {
		t.Errorf("expected collision diagnostic, got %v", diags)
	}
}

func TestExplicitPathsAndSources(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	extra := t.TempDir()
	writeFile(t, filepath.Join(extra, "deploy.md"), "Deploy $1 to $2")
	file := filepath.Join(cwd, "solo.md")
	writeFile(t, file, "Solo template")

	got, diags := Load(Options{
		Cwd:         cwd,
		Home:        home,
		PromptPaths: []string{extra, file, filepath.Join(cwd, "nope")},
	})
	if len(got) != 2 {
		t.Fatalf("got %v (diags %v)", got, diags)
	}
	for _, p := range got {
		if p.Source != "path" {
			t.Errorf("source = %q, want path", p.Source)
		}
	}
	if !hasDiag(diags, "warning", "not found") {
		t.Errorf("expected missing-path warning, got %v", diags)
	}
}

func TestInvalidNameSkipped(t *testing.T) {
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, ".kloo", "prompts", "Bad Name.md"), "nope")
	writeFile(t, filepath.Join(cwd, ".kloo", "prompts", "ok-name.md"), "ok")
	got, diags := Load(Options{Cwd: cwd, Home: t.TempDir(), IncludeDefaults: true, ProjectTrusted: true})
	if len(got) != 1 || got[0].Name != "ok-name" {
		t.Fatalf("got %+v, want only ok-name", got)
	}
	if !hasDiag(diags, "warning", "invalid prompt name") {
		t.Errorf("expected invalid-name warning, got %v", diags)
	}
}

func TestFrontmatterOptionalAndQuoted(t *testing.T) {
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, ".kloo", "prompts", "plain.md"), "no frontmatter here")
	writeFile(t, filepath.Join(cwd, ".kloo", "prompts", "quoted.md"),
		"---\ndescription: \"A: quoted desc\"\nargument-hint: '[file]'\nmetadata:\n  x: 1\n---\nbody\n")
	got, _ := Load(Options{Cwd: cwd, Home: t.TempDir(), IncludeDefaults: true, ProjectTrusted: true})
	m := map[string]Prompt{}
	for _, p := range got {
		m[p.Name] = p
	}
	if m["plain"].Body != "no frontmatter here" {
		t.Errorf("plain body wrong: %q", m["plain"].Body)
	}
	q := m["quoted"]
	if q.Description != "A: quoted desc" || q.ArgumentHint != "[file]" || q.Body != "body" {
		t.Errorf("quoted frontmatter wrong: %+v", q)
	}
}

func TestExpandPlaceholders(t *testing.T) {
	cases := []struct {
		name string
		body string
		args string
		want string
	}{
		{"positional", "A $1 B $2 C $3", "one two", "A one B two C $3"},
		{"raw arguments", "Args: $ARGUMENTS", "one two three", "Args: one two three"},
		{"raw at", "Args: $@", "a b", "Args: a b"},
		{"default when missing", "Focus: ${2:-whole diff}", "123", "Focus: whole diff"},
		{"default when given", "Focus: ${2:-whole diff}", "123 security", "Focus: security"},
		{"default when empty arg", "Focus: ${1:-fallback}", `""`, "Focus: fallback"},
		{"quoted phrase as one arg", "[$1] [$2]", `"two words" three`, "[two words] [three]"},
		{"no args leaves defaults", "x ${1:-y} $@", "", "x y "},
		{"single pass", "$1", "$2", "$2"},
		{"literal unknown var", "cost is $FOO and $5", "a", "cost is $FOO and $5"},
		{"dollar not a placeholder", "100$ total", "a", "100$ total"},
		{"dollar prefix of ARGUMENTS", "$ARGUMENTSX", "a", "$ARGUMENTSX"},
		{"raw args trimmed", "[$@]", "  a b  ", "[a b]"},
		{"braced raw default", "${@:-none}", "", "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExpandBody(tc.body, tc.args); got != tc.want {
				t.Errorf("ExpandBody(%q, %q) = %q, want %q", tc.body, tc.args, got, tc.want)
			}
		})
	}
}

func TestExpandTemplate(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	writeFile(t, filepath.Join(cwd, ".kloo", "prompts", "review.md"), reviewTemplate)
	got, _ := Load(Options{Cwd: cwd, Home: home, IncludeDefaults: true, ProjectTrusted: true})
	p, ok := Lookup("review", got)
	if !ok {
		t.Fatal("review not found")
	}
	expanded := Expand(p, "42")
	want := "Review PR #42. Focus: the whole diff.\nArguments: 42"
	if expanded != want {
		t.Errorf("Expand = %q, want %q", expanded, want)
	}
}

func TestSplitArgs(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"one two", []string{"one", "two"}},
		{`"two words" three`, []string{"two words", "three"}},
		{`'single quoted' x`, []string{"single quoted", "x"}},
		{`a\ b`, []string{`a\`, "b"}},
	}
	for _, tc := range cases {
		got := SplitArgs(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("SplitArgs(%q) = %q, want %q", tc.in, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("SplitArgs(%q)[%d] = %q, want %q", tc.in, i, got[i], tc.want[i])
			}
		}
	}
}
