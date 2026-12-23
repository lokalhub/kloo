package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lokalhub/kloo/internal/session"
)

func seedExportSession(t *testing.T, dir, id, name string, updated time.Time) {
	t.Helper()
	st := session.NewStore(dir)
	sess := &session.Session{
		ID:      id,
		Title:   "rework tabs",
		Model:   "qwen2.5-coder",
		Runs:    1,
		Created: updated,
		Updated: updated,
		Transcript: []session.DisplayItem{
			{Kind: "user", Text: "fix the tabs"},
			{Kind: "assistant", Text: "done"},
		},
	}
	if err := st.Save(sess); err != nil {
		t.Fatal(err)
	}
	if name != "" {
		if err := st.SetName(sess, name); err != nil {
			t.Fatal(err)
		}
	}
}

// `kloo export` with no name exports the most recently updated session as
// JSONL to the default .kloo/exports path and prints the path.
func TestExportCmdDefaultNewestJSONL(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	seedExportSession(t, dir, "20260622-120000", "", ts())
	seedExportSession(t, dir, "20260622-130000", "kloo-lokal", ts().Add(time.Hour))

	var out bytes.Buffer
	cmd := NewRootCmd(Deps{Out: &out, Getenv: func(string) string { return "" }})
	cmd.SetArgs([]string{"export"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("export: %v", err)
	}
	wantPath := filepath.Join(dir, ".kloo", "exports", "kloo-lokal.jsonl")
	if !strings.Contains(out.String(), wantPath) {
		t.Errorf("export output missing default path %q:\n%s", wantPath, out.String())
	}
	data, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("export not written: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want header + 2 items:\n%s", len(lines), data)
	}
	var header struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil {
		t.Fatalf("header not JSON: %v", err)
	}
	if header.Kind != "session" || header.ID != "20260622-130000" || header.Name != "kloo-lokal" {
		t.Errorf("header = %+v", header)
	}
	if !strings.Contains(lines[1], "fix the tabs") {
		t.Errorf("first item missing prompt:\n%s", data)
	}
}

// `kloo export <name> --out out.html` resolves by /rename name and writes HTML
// inferred from the extension.
func TestExportCmdByNameToHTML(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	seedExportSession(t, dir, "20260622-130000", "kloo-lokal", ts())

	outPath := filepath.Join(t.TempDir(), "session.html")
	var out bytes.Buffer
	cmd := NewRootCmd(Deps{Out: &out, Getenv: func(string) string { return "" }})
	cmd.SetArgs([]string{"export", "kloo-lokal", "--out", outPath})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("export: %v", err)
	}
	if !strings.Contains(out.String(), "exported html: "+outPath) {
		t.Errorf("output = %q, want html + path", out.String())
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("html export not written: %v", err)
	}
	if !strings.HasPrefix(string(data), "<!doctype html>") || !strings.Contains(string(data), `class="item user"`) {
		t.Errorf("not the expected HTML:\n%s", data)
	}
}

// --format overrides the --out extension (and works with no --out, writing the
// default .html path).
func TestExportCmdFormatOverridesExtension(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	seedExportSession(t, dir, "20260622-130000", "", ts())

	var out bytes.Buffer
	cmd := NewRootCmd(Deps{Out: &out, Getenv: func(string) string { return "" }})
	cmd.SetArgs([]string{"export", "--format", "html"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("export --format html: %v", err)
	}
	wantPath := filepath.Join(dir, ".kloo", "exports", "20260622-130000.html")
	data, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("default html path not written: %v", err)
	}
	if !strings.HasPrefix(string(data), "<!doctype html>") {
		t.Errorf("--format html did not write HTML:\n%s", data)
	}

	// Explicit --format jsonl wins over a .html extension.
	weird := filepath.Join(t.TempDir(), "named.html")
	cmd = NewRootCmd(Deps{Out: &out, Getenv: func(string) string { return "" }})
	cmd.SetArgs([]string{"export", "--format", "jsonl", "--out", weird})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("export --format jsonl: %v", err)
	}
	data, _ = os.ReadFile(weird)
	if !strings.Contains(string(data), `"kind":"session"`) {
		t.Errorf("--format jsonl should win over .html extension:\n%s", data)
	}
}

// Errors: unknown format, unknown session, and no sessions at all are clear
// errors — never an empty file.
func TestExportCmdErrors(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	var out bytes.Buffer
	run := func(args ...string) error {
		cmd := NewRootCmd(Deps{Out: &out, Getenv: func(string) string { return "" }})
		cmd.SetArgs(args)
		return cmd.Execute()
	}
	if err := run("export"); err == nil || !strings.Contains(err.Error(), "no saved sessions") {
		t.Errorf("export with no sessions: %v, want a no-saved-sessions error", err)
	}
	seedExportSession(t, dir, "20260622-130000", "kloo-lokal", ts())
	if err := run("export", "nope"); err == nil {
		t.Error("export unknown session should error")
	}
	if err := run("export", "--format", "pdf"); err == nil || !strings.Contains(err.Error(), "unknown export format") {
		t.Errorf("export --format pdf: %v, want unknown-format error", err)
	}
}
