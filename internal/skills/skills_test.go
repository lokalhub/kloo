package skills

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

const sampleSkill = `---
name: pdf-tools
description: Extract text and tables from PDF files.
---

# PDF tools

Use pdftotext.
`

func hasDiag(diags []Diagnostic, kind, substr string) bool {
	for _, d := range diags {
		if d.Kind == kind && strings.Contains(d.Message, substr) {
			return true
		}
	}
	return false
}

func names(skills []Skill) []string {
	out := make([]string, len(skills))
	for i, s := range skills {
		out[i] = s.Name
	}
	return out
}

func TestLoadDiscovery(t *testing.T) {
	cases := []struct {
		name string
		// files maps relative path → content, created under a temp cwd.
		files      map[string]string
		wantNames  []string
		wantDiag   bool
		diagKind   string
		diagSubstr string
	}{
		{
			name:      "dir with SKILL.md loads",
			files:     map[string]string{"skills/pdf/SKILL.md": sampleSkill},
			wantNames: []string{"pdf-tools"},
		},
		{
			name:      "nested dir with SKILL.md loads",
			files:     map[string]string{"skills/a/b/c/SKILL.md": sampleSkill},
			wantNames: []string{"pdf-tools"},
		},
		{
			name:      "SKILL.md dir is a root and not recursed further",
			files:     map[string]string{"skills/pdf/SKILL.md": sampleSkill, "skills/pdf/inner/SKILL.md": strings.Replace(sampleSkill, "pdf-tools", "inner-skill", 1)},
			wantNames: []string{"pdf-tools"},
		},
		{
			name:      "standalone md with description loads",
			files:     map[string]string{"skills/notes.md": sampleSkill},
			wantNames: []string{"pdf-tools"},
		},
		{
			name:      "standalone md without description is not loaded",
			files:     map[string]string{"skills/notes.md": "# just notes\n"},
			wantNames: nil,
		},
		{
			name:      "SKILL.md missing description is not loaded with warning",
			files:     map[string]string{"skills/pdf/SKILL.md": "---\nname: pdf-tools\n---\nbody\n"},
			wantNames: nil, wantDiag: true, diagKind: "warning", diagSubstr: "missing description",
		},
		{
			name:      "invalid name warns but still loads",
			files:     map[string]string{"skills/pdf/SKILL.md": strings.Replace(sampleSkill, "pdf-tools", "PDF_Tools", 1)},
			wantNames: []string{"PDF_Tools"}, wantDiag: true, diagKind: "warning", diagSubstr: "invalid skill name",
		},
		{
			name:      "name collision first wins and emits collision diagnostic",
			files:     map[string]string{"skills/a/SKILL.md": sampleSkill, "skills/b/SKILL.md": sampleSkill},
			wantNames: []string{"pdf-tools"}, wantDiag: true, diagKind: "collision", diagSubstr: "collides",
		},
		{
			name:      "dot-dir and node_modules are skipped",
			files:     map[string]string{"skills/.hidden/SKILL.md": strings.Replace(sampleSkill, "pdf-tools", "hidden-skill", 1), "skills/node_modules/x/SKILL.md": strings.Replace(sampleSkill, "pdf-tools", "dep-skill", 1), "skills/ok/SKILL.md": sampleSkill},
			wantNames: []string{"pdf-tools"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			for rel, content := range tc.files {
				writeFile(t, filepath.Join(cwd, rel), content)
			}
			got, diags := Load(Options{Cwd: cwd, SkillPaths: []string{filepath.Join(cwd, "skills")}})
			gn := names(got)
			if len(gn) != len(tc.wantNames) {
				t.Fatalf("names = %v, want %v (diags=%v)", gn, tc.wantNames, diags)
			}
			for i := range gn {
				if gn[i] != tc.wantNames[i] {
					t.Fatalf("names = %v, want %v", gn, tc.wantNames)
				}
			}
			if tc.wantDiag && !hasDiag(diags, tc.diagKind, tc.diagSubstr) {
				t.Fatalf("expected %s diagnostic containing %q, got %v", tc.diagKind, tc.diagSubstr, diags)
			}
			if !tc.wantDiag && len(diags) != 0 {
				t.Fatalf("unexpected diagnostics: %v", diags)
			}
		})
	}
}

func TestLoadDefaultsLocationsAndCollisionOrder(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	// user skill in ~/.kloo/skills
	writeFile(t, filepath.Join(home, ".kloo", "skills", "user-a", "SKILL.md"),
		strings.Replace(sampleSkill, "pdf-tools", "user-a", 1))
	// same name in project .kloo/skills — user wins, collision reported
	writeFile(t, filepath.Join(cwd, ".kloo", "skills", "user-a", "SKILL.md"),
		strings.Replace(sampleSkill, "pdf-tools", "user-a", 1))
	// project agents skill
	writeFile(t, filepath.Join(cwd, ".agents", "skills", "proj-b", "SKILL.md"),
		strings.Replace(sampleSkill, "pdf-tools", "proj-b", 1))

	got, diags := Load(Options{Cwd: cwd, Home: home, IncludeDefaults: true, ProjectTrusted: true})
	if len(got) != 2 || got[0].Name != "user-a" || got[1].Name != "proj-b" {
		t.Fatalf("got %v, want [user-a proj-b]", names(got))
	}
	if got[0].Source != "user" || got[1].Source != "project" {
		t.Fatalf("sources = %q,%q", got[0].Source, got[1].Source)
	}
	if !hasDiag(diags, "collision", "user-a") {
		t.Fatalf("expected collision diagnostic, got %v", diags)
	}
}

func TestLoadAncestorAgentsSkills(t *testing.T) {
	root := t.TempDir()
	// mark root as repo root
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, ".agents", "skills", "repo-skill", "SKILL.md"),
		strings.Replace(sampleSkill, "pdf-tools", "repo-skill", 1))
	sub := filepath.Join(root, "apps", "x")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	got, _ := Load(Options{Cwd: sub, Home: t.TempDir(), IncludeDefaults: true, ProjectTrusted: true})
	if len(got) != 1 || got[0].Name != "repo-skill" || got[0].Source != "project" {
		t.Fatalf("got %v", got)
	}
}

func TestLoadSymlink(t *testing.T) {
	cwd := t.TempDir()
	real := filepath.Join(t.TempDir(), "real")
	writeFile(t, filepath.Join(real, "SKILL.md"), sampleSkill)
	if err := os.MkdirAll(filepath.Join(cwd, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(cwd, "skills", "linked")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	got, _ := Load(Options{Cwd: cwd, SkillPaths: []string{filepath.Join(cwd, "skills")}})
	if len(got) != 1 || got[0].Name != "pdf-tools" {
		t.Fatalf("symlinked skill not loaded: %v", got)
	}
}

func TestLoadExplicitFileAndMissingPath(t *testing.T) {
	cwd := t.TempDir()
	file := filepath.Join(cwd, "one.md")
	writeFile(t, file, sampleSkill)
	got, diags := Load(Options{Cwd: cwd, SkillPaths: []string{file, filepath.Join(cwd, "nope")}})
	if len(got) != 1 || got[0].Name != "pdf-tools" || got[0].Source != "path" {
		t.Fatalf("got %v", got)
	}
	if !hasDiag(diags, "warning", "not found") {
		t.Fatalf("expected missing-path warning, got %v", diags)
	}
}

func TestFrontmatterFields(t *testing.T) {
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, "skills", "x", "SKILL.md"),
		"---\nname: 'quoted-name'\ndescription: \"A quoted: description\"\ndisable-model-invocation: true\nallowed-tools:\n  - read\nmetadata:\n  author: someone\n---\nbody\n")
	got, diags := Load(Options{Cwd: cwd, SkillPaths: []string{filepath.Join(cwd, "skills")}})
	if len(got) != 1 {
		t.Fatalf("got %v, diags=%v", got, diags)
	}
	s := got[0]
	if s.Name != "quoted-name" || s.Description != "A quoted: description" || !s.DisableModelInvocation {
		t.Fatalf("unexpected skill: %+v", s)
	}
	if !filepath.IsAbs(s.FilePath) || s.BaseDir != filepath.Dir(s.FilePath) {
		t.Fatalf("paths not absolute: %+v", s)
	}
}

func TestFormatForPrompt(t *testing.T) {
	skills := []Skill{
		{Name: "pdf-tools", Description: "Extract <text> & tables.", FilePath: "/abs/pdf/SKILL.md"},
		{Name: "hidden", Description: "hidden", FilePath: "/abs/h/SKILL.md", DisableModelInvocation: true},
	}
	got := FormatForPrompt(skills)
	want := "<available_skills>\n  <skill>\n    <name>pdf-tools</name>\n    <description>Extract &lt;text&gt; &amp; tables.</description>\n    <location>/abs/pdf/SKILL.md</location>\n  </skill>\n</available_skills>\n" + skillsIndexNote
	if got != want {
		t.Fatalf("FormatForPrompt:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "hidden") {
		t.Fatalf("disable-model-invocation skill leaked into prompt")
	}
	if FormatForPrompt(nil) != "" {
		t.Fatalf("empty skills must produce empty block")
	}
	if FormatForPrompt([]Skill{skills[1]}) != "" {
		t.Fatalf("all-hidden skills must produce empty block")
	}
}

func TestExpand(t *testing.T) {
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, "skills", "pdf", "SKILL.md"), sampleSkill)
	skills, _ := Load(Options{Cwd: cwd, SkillPaths: []string{filepath.Join(cwd, "skills")}})
	loc := filepath.Join(cwd, "skills", "pdf", "SKILL.md")
	base := filepath.Join(cwd, "skills", "pdf")

	got, ok := Expand("pdf-tools", "read report.pdf", skills)
	if !ok {
		t.Fatal("Expand returned ok=false for known skill")
	}
	wantPrefix := `<skill name="pdf-tools" location="` + loc + `">` + "\nReferences are relative to " + base + ".\n\n# PDF tools"
	if !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("Expand prefix mismatch:\n%s\nwant prefix:\n%s", got, wantPrefix)
	}
	if strings.Contains(got, "---") || strings.Contains(got, "description:") {
		t.Fatalf("frontmatter not stripped:\n%s", got)
	}
	if !strings.HasSuffix(got, "</skill>\n\nread report.pdf") {
		t.Fatalf("args not appended:\n%s", got)
	}

	noArgs, ok := Expand("pdf-tools", "", skills)
	if !ok || strings.HasSuffix(noArgs, "\n\n") {
		t.Fatalf("no-args expand should not append args: %q", noArgs)
	}

	if _, ok := Expand("unknown", "", skills); ok {
		t.Fatal("unknown skill must return ok=false")
	}
}
