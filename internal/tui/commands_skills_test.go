package tui

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/session"
	"github.com/lokalhub/kloo/internal/skills"
)

// taskRecorder is a Runner that records the task text passed to Start.
type taskRecorder struct {
	tasks chan string
}

func (r *taskRecorder) Start(_ context.Context, task string, _ RuntimeConfig, _ Mode, _ []string, _ []string) {
	r.tasks <- task
}

func (r *taskRecorder) ContextGauge() (agent.ContextGauge, bool) { return agent.ContextGauge{}, false }

func (r *taskRecorder) MeasureResumed(context.Context) (agent.ContextGauge, bool) {
	return agent.ContextGauge{}, false
}

func (r *taskRecorder) RenameSession(string) (string, error) { return "", nil }

func (r *taskRecorder) SessionID() string { return "" }

func (r *taskRecorder) SessionLabel() string { return "" }

func (r *taskRecorder) ExportSession(string, session.ExportFormat) (string, error) {
	return "", nil
}

func (r *taskRecorder) CloneSession() (string, error) { return "", nil }

func (r *taskRecorder) ForkSession(int) (string, error) { return "", nil }

func (r *taskRecorder) ForkPoints() []session.ForkPoint { return nil }

func (r *taskRecorder) SessionTranscript() []session.DisplayItem { return nil }

func (r *taskRecorder) NewSession() (string, error) { return "", nil }

func (r *taskRecorder) SessionInfo() (SessionInfo, bool) { return SessionInfo{}, false }

func (r taskRecorder) Tree() (*session.TreeNode, []*session.TreeNode) { return nil, nil }

func (r taskRecorder) SwitchSession(string) (string, error) { return "", nil }

func writeTUISkill(t *testing.T, dir, name, content string) skills.Skill {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name, "SKILL.md")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, _ := skills.Load(skills.Options{Cwd: dir, SkillPaths: []string{dir}})
	for _, s := range loaded {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("skill %s not loaded from %s", name, dir)
	return skills.Skill{}
}

const tuiSkillBody = `---
name: pdf-tools
description: Extract text from PDFs.
---

# PDF tools

Run pdftotext.
`

// /skill:<name> [args] expands to the <skill ...> block + args and submits it as
// the user message; the runner receives the expanded text.
func TestSlashSkillExpandsAndSubmits(t *testing.T) {
	dir := t.TempDir()
	sk := writeTUISkill(t, dir, "pdf-tools", tuiSkillBody)
	rec := &taskRecorder{tasks: make(chan string, 1)}
	m := sized(New(Config{Model: "m", Runner: rec, Skills: []skills.Skill{sk}}), tw, th)

	m = typeAndEnter(m, "/skill:pdf-tools read report.pdf")
	if !m.running {
		t.Fatalf("expected a run to start:\n%s", m.View())
	}
	// submitTask launches the runner inside the tea.Cmd it returns; typeAndEnter
	// drops the cmd, so drive the runner directly with the task it would send.
	rec.Start(context.Background(), m.transcript[len(m.transcript)-1].(userItem).text, m.runtime, m.mode, nil, nil)
	task := <-rec.tasks
	if !contains(task, `<skill name="pdf-tools" location="`) {
		t.Errorf("task missing skill block header:\n%s", task)
	}
	if !contains(task, "# PDF tools") {
		t.Errorf("task missing skill body:\n%s", task)
	}
	if contains(task, "description: Extract") {
		t.Errorf("frontmatter not stripped:\n%s", task)
	}
	if !contains(task, "read report.pdf") {
		t.Errorf("args not appended:\n%s", task)
	}
}

// Unknown skill: clear message, nothing submitted, no run started.
func TestSlashSkillUnknown(t *testing.T) {
	m := sized(New(Config{Model: "m"}), tw, th)
	m = typeAndEnter(m, "/skill:nope do something")
	if m.running {
		t.Error("unknown skill must not start a run")
	}
	if !contains(m.View(), "unknown skill: nope") {
		t.Errorf("expected unknown-skill message:\n%s", m.View())
	}
	if !contains(m.View(), "/skills") {
		t.Errorf("message should point at /skills:\n%s", m.View())
	}
}

// /skill: with no name says how to use it.
func TestSlashSkillNoName(t *testing.T) {
	m := newSized()
	m = typeAndEnter(m, "/skill:")
	if !contains(m.View(), "/skill:<name>") {
		t.Errorf("expected usage message:\n%s", m.View())
	}
}

// /skills lists loaded skills (name, description, source, path) and warnings.
func TestSlashSkillsLists(t *testing.T) {
	dir := t.TempDir()
	sk := writeTUISkill(t, dir, "pdf-tools", tuiSkillBody)
	m := sized(New(Config{
		Model:      "m",
		Skills:     []skills.Skill{sk},
		SkillDiags: []skills.Diagnostic{{Kind: "warning", Path: "/x/SKILL.md", Message: "invalid skill name X"}},
	}), tw, th)
	m = typeAndEnter(m, "/skills")
	view := m.View()
	for _, want := range []string{"skills: 1 loaded", "pdf-tools", "Extract text from PDFs.", sk.FilePath, "warning: warning: invalid skill name X"} {
		if !contains(view, want) {
			t.Errorf("/skills output missing %q:\n%s", want, view)
		}
	}
}

// /skills with nothing loaded says where kloo looks.
func TestSlashSkillsNone(t *testing.T) {
	m := newSized()
	m = typeAndEnter(m, "/skills")
	if !contains(m.View(), "skills: none loaded") {
		t.Errorf("expected none-loaded message:\n%s", m.View())
	}
	if !contains(m.View(), "SKILL.md") {
		t.Errorf("expected hint about SKILL.md:\n%s", m.View())
	}
}

// /skills is in the slash-command menu.
func TestSlashMenuIncludesSkills(t *testing.T) {
	var found bool
	for _, c := range slashCommands {
		if c.name == "/skills" {
			found = true
		}
	}
	if !found {
		t.Error("/skills missing from slashCommands menu")
	}
}
