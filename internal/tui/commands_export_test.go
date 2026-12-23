package tui

import (
	"context"
	"encoding/json"
	"errors"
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

// exportRunner is a Runner whose ExportSession records the call and writes a
// real export through the session package, so /export can be exercised without
// a live model.
type exportRunner struct {
	renameRunner
	gotPath   string
	gotFormat session.ExportFormat
	calls     int
	err       error
	written   string
	dir       string
}

func (r *exportRunner) ExportSession(path string, format session.ExportFormat) (string, error) {
	r.calls++
	r.gotPath, r.gotFormat = path, format
	if r.err != nil {
		return "", r.err
	}
	r.written = path
	if r.written == "" {
		r.written = filepath.Join(r.dir, ".kloo", "exports", "session."+format.String())
	}
	return r.written, nil
}

// /export with no argument exports JSONL to the default path and prints it.
func TestSlashExportDefaultJSONL(t *testing.T) {
	dir := t.TempDir()
	r := &exportRunner{renameRunner: renameRunner{id: "20260622-130000"}, dir: dir}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)

	m = typeAndEnter(m, "/export")
	if r.calls != 1 {
		t.Fatalf("ExportSession called %d times, want 1", r.calls)
	}
	if r.gotPath != "" {
		t.Errorf("/export with no arg should pass empty path (default), got %q", r.gotPath)
	}
	if r.gotFormat != session.FormatJSONL {
		t.Errorf("default format = %q, want jsonl", r.gotFormat)
	}
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	for _, want := range []string{"exported jsonl:", filepath.Join(dir, ".kloo", "exports")} {
		if !strings.Contains(got, want) {
			t.Errorf("/export output missing %q:\n%s", want, got)
		}
	}
	if m.running {
		t.Error("/export must not start a run")
	}
}

// /export <path>.html infers HTML from the extension and passes the path through.
func TestSlashExportPathInfersHTML(t *testing.T) {
	r := &exportRunner{renameRunner: renameRunner{id: "20260622-130000"}}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	out := filepath.Join(t.TempDir(), "session.html")
	m = typeAndEnter(m, "/export "+out)
	if r.gotPath != out {
		t.Errorf("/export path = %q, want %q", r.gotPath, out)
	}
	if r.gotFormat != session.FormatHTML {
		t.Errorf("/export .html format = %q, want html", r.gotFormat)
	}
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "exported html: "+out) {
		t.Errorf("/export output = %q", got)
	}
}

// A failed export reports the cause and does not claim success.
func TestSlashExportFailureReportsCause(t *testing.T) {
	r := &exportRunner{renameRunner: renameRunner{id: "id"}, err: errors.New("permission denied: /root/out.jsonl")}
	m := sized(New(Config{Model: "test-model", MaxSteps: 40, MaxTokens: 8000, Runner: r}), tw, th)
	m = typeAndEnter(m, "/export /root/out.jsonl")
	got := m.transcript[len(m.transcript)-1].(infoItem).text
	if !strings.Contains(got, "/export: ") || !strings.Contains(got, "permission denied") {
		t.Errorf("/export failure = %q, want cause", got)
	}
	if strings.Contains(got, "exported") {
		t.Errorf("/export failure must not say exported: %q", got)
	}
}

// With no runner attached /export is a clear notice, not a panic.
func TestSlashExportNoRunner(t *testing.T) {
	m := typeAndEnter(newSized(), "/export")
	if !contains(m.View(), "no session attached") {
		t.Errorf("/export with no runner should say so:\n%s", m.View())
	}
}

// /export is in the slash-command catalogue (so the menu and /help show it).
func TestSlashExportInMenu(t *testing.T) {
	found := false
	for _, c := range slashCommands {
		if c.name == "/export" {
			found = true
		}
	}
	if !found {
		t.Fatal("/export missing from slashCommands menu")
	}
	m := typeRunes(newSized(), "/exp")
	if got := menuNames(m); len(got) != 1 || got[0] != "/export" {
		t.Fatalf("/exp should filter to /export, got %v", got)
	}
}

// LoopRunner.ExportSession writes the attached session's real transcript to the
// destination (JSONL and HTML), so /export end-to-end produces the file the
// user opens — not just a stub.
func TestLoopRunnerExportSessionWritesFile(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	sess := &session.Session{
		ID: "20260622-130000", Name: "kloo-lokal", Title: "rework tabs", Model: "m",
		Created: now, Updated: now,
		Transcript: []session.DisplayItem{
			{Kind: "user", Text: "fix the <tabs>"},
			{Kind: "assistant", Text: "done"},
		},
	}
	r := NewLoopRunner(&agent.Loop{}, ws, 0).WithSession(nil, sess)

	// Default path: {workspace}/.kloo/exports/<label>.jsonl
	written, err := r.ExportSession("", session.FormatJSONL)
	if err != nil {
		t.Fatalf("ExportSession jsonl: %v", err)
	}
	want := filepath.Join(root, ".kloo", "exports", "kloo-lokal.jsonl")
	if written != want {
		t.Errorf("default export path = %q, want %q", written, want)
	}
	data, err := os.ReadFile(written)
	if err != nil {
		t.Fatalf("export file missing: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("jsonl lines = %d, want 3:\n%s", len(lines), data)
	}
	var header struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil {
		t.Fatalf("header not JSON: %v", err)
	}
	if header.Kind != "session" || header.Name != "kloo-lokal" {
		t.Errorf("header = %+v", header)
	}

	// Explicit HTML path.
	htmlPath := filepath.Join(t.TempDir(), "out.html")
	if _, err := r.ExportSession(htmlPath, session.FormatHTML); err != nil {
		t.Fatalf("ExportSession html: %v", err)
	}
	hdata, err := os.ReadFile(htmlPath)
	if err != nil {
		t.Fatalf("html export missing: %v", err)
	}
	if !strings.HasPrefix(string(hdata), "<!doctype html>") || !strings.Contains(string(hdata), "fix the &lt;tabs&gt;") {
		t.Errorf("html export wrong:\n%s", hdata)
	}

	// No session attached: an error, not an empty file.
	bare := NewLoopRunner(&agent.Loop{}, ws, 0)
	if _, err := bare.ExportSession("", session.FormatJSONL); err == nil {
		t.Error("ExportSession with no session should error")
	}
}

// A run's output lands in the session transcript, and an export after it
// includes the run's user prompt and assistant reply.
func TestLoopRunnerExportAfterRunIncludesTranscript(t *testing.T) {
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
	sess := &session.Session{ID: "20260622-140000", Created: time.Now(), Updated: time.Now()}
	r := NewLoopRunner(loop, ws, 0).WithSession(store, sess)
	r.setSend(func(tea.Msg) {})
	r.Start(context.Background(), "say hi", RuntimeConfig{ContextTokens: 8000, NewClient: func(string, string, string) llm.LLMClient { return proseClient{} }}, ModeAuto, nil, nil)

	out := filepath.Join(t.TempDir(), "after.jsonl")
	if _, err := r.ExportSession(out, session.FormatJSONL); err != nil {
		t.Fatalf("ExportSession after run: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "say hi") {
		t.Errorf("export after run missing the user prompt:\n%s", data)
	}
}
