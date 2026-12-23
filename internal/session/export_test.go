package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lokalhub/kloo/internal/llm"
)

func exportSample() *Session {
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	return &Session{
		ID:      "20260622-130000",
		Name:    "kloo-lokal",
		Title:   "rework tabs <script>",
		Model:   "qwen2.5-coder",
		Runs:    2,
		Created: now,
		Updated: now.Add(time.Hour),
		Transcript: []DisplayItem{
			{Kind: "user", Text: "fix the <b>tabs</b>"},
			{Kind: "assistant", Text: "Done: tabs & spacing fixed."},
			{Kind: "tool", Text: "edited src/tabs.ts"},
		},
	}
}

// ExportJSONL emits a session header line then one line per transcript item,
// each line independently valid JSON — that is what makes the file streamable.
func TestExportJSONLHeaderAndItems(t *testing.T) {
	data, err := ExportJSONL(exportSample())
	if err != nil {
		t.Fatalf("ExportJSONL: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d lines, want 4 (header + 3 items):\n%s", len(lines), data)
	}
	var header exportLine
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil {
		t.Fatalf("header line is not JSON: %v\n%s", err, lines[0])
	}
	if header.Kind != "session" || header.ID != "20260622-130000" || header.Name != "kloo-lokal" {
		t.Errorf("header = %+v", header)
	}
	if header.ItemCount != 3 || header.Model != "qwen2.5-coder" || header.Runs != 2 {
		t.Errorf("header metadata = %+v", header)
	}
	var roles []string
	for _, l := range lines[1:] {
		var it exportLine
		if err := json.Unmarshal([]byte(l), &it); err != nil {
			t.Fatalf("item line is not JSON: %v\n%s", err, l)
		}
		if it.Kind != "item" {
			t.Errorf("item kind = %q, want item", it.Kind)
		}
		roles = append(roles, it.Role)
	}
	if strings.Join(roles, ",") != "user,assistant,tool" {
		t.Errorf("roles = %v, want user,assistant,tool in order", roles)
	}
}

// A session with no display transcript (an older session) exports its
// model-facing messages carry instead of an empty file.
func TestExportJSONLFallsBackToMessages(t *testing.T) {
	s := &Session{ID: "legacy"}
	s.Messages = append(s.Messages,
		llm.Message{Role: llm.RoleUser, Content: "earlier question"},
		llm.Message{Role: llm.RoleAssistant, Content: "earlier answer"},
	)
	data, err := ExportJSONL(s)
	if err != nil {
		t.Fatalf("ExportJSONL: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want header + 2 messages:\n%s", len(lines), data)
	}
	if !strings.Contains(lines[1], "earlier question") || !strings.Contains(lines[2], "earlier answer") {
		t.Errorf("messages fallback missing:\n%s", data)
	}
}

// ExportHTML escapes every piece of session and message text and carries the
// role classes so the page is readable and safe to open.
func TestExportHTMLEscapesAndClassifies(t *testing.T) {
	data, err := ExportHTML(exportSample())
	if err != nil {
		t.Fatalf("ExportHTML: %v", err)
	}
	got := string(data)
	for _, want := range []string{"<!doctype html>", `<div class="item user">`, `<div class="item assistant">`, `<div class="item tool">`, "rework tabs &lt;script&gt;", "fix the &lt;b&gt;tabs&lt;/b&gt;"} {
		if !strings.Contains(got, want) {
			t.Errorf("HTML missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "<script>") || strings.Contains(got, "<b>tabs</b>") {
		t.Errorf("HTML did not escape raw markup:\n%s", got)
	}
	if strings.Contains(got, "<script src") || strings.Contains(got, "http://") || strings.Contains(got, "https://") {
		t.Errorf("HTML must be self-contained (no external assets):\n%s", got)
	}
}

// Format parsing: names and extensions map to the two formats; an unknown
// format is an error rather than a silent JSONL fallback.
func TestParseExportFormat(t *testing.T) {
	cases := []struct {
		in   string
		want ExportFormat
		ok   bool
	}{
		{"", FormatJSONL, true},
		{"jsonl", FormatJSONL, true},
		{"JSONL", FormatJSONL, true},
		{"json", FormatJSONL, true},
		{"html", FormatHTML, true},
		{"HTM", FormatHTML, true},
		{"pdf", "", false},
	}
	for _, c := range cases {
		got, err := ParseExportFormat(c.in)
		if c.ok && err != nil {
			t.Errorf("ParseExportFormat(%q) error: %v", c.in, err)
		}
		if !c.ok && err == nil {
			t.Errorf("ParseExportFormat(%q) should error", c.in)
		}
		if got != c.want {
			t.Errorf("ParseExportFormat(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for path, want := range map[string]ExportFormat{
		"out.jsonl": FormatJSONL,
		"out.json":  FormatJSONL,
		"out.html":  FormatHTML,
		"out.HTM":   FormatHTML,
		"out":       FormatJSONL,
	} {
		if got := FormatForPath(path); got != want {
			t.Errorf("FormatForPath(%q) = %q, want %q", path, got, want)
		}
	}
}

// WriteExport creates parent dirs, writes atomically and returns the absolute
// path; the file content matches the format.
func TestWriteExportCreatesDirsAndWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "deep", "out.jsonl")
	abs, err := WriteExport(path, exportSample(), FormatJSONL)
	if err != nil {
		t.Fatalf("WriteExport: %v", err)
	}
	if abs != path {
		t.Errorf("WriteExport returned %q, want %q", abs, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("export not written: %v", err)
	}
	if !strings.Contains(string(data), `"kind":"session"`) {
		t.Errorf("written file is not JSONL:\n%s", data)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temp file left behind after write")
	}
}

// A failed export (nil session / bad format / empty path) must not clobber an
// existing file at the destination.
func TestWriteExportFailureLeavesExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keep.jsonl")
	if err := os.WriteFile(path, []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteExport(path, exportSample(), ExportFormat("pdf")); err == nil {
		t.Error("unknown format should error")
	}
	if _, err := WriteExport("", exportSample(), FormatJSONL); err == nil {
		t.Error("empty path should error")
	}
	if _, err := WriteExport(path, nil, FormatJSONL); err == nil {
		t.Error("nil session should error")
	}
	data, _ := os.ReadFile(path)
	if string(data) != "ORIGINAL" {
		t.Errorf("failed export clobbered the existing file: %q", data)
	}
}

// The default export path lives under {workspace}/.kloo/exports/ (self-ignored
// from git), named by the session label with an extension matching the format.
func TestExportPathDefaultAndSanitize(t *testing.T) {
	sess := exportSample()
	got := ExportPath("/ws", sess, FormatJSONL)
	if got != filepath.Join("/ws", ".kloo", "exports", "kloo-lokal.jsonl") {
		t.Errorf("ExportPath jsonl = %q", got)
	}
	got = ExportPath("/ws", sess, FormatHTML)
	if got != filepath.Join("/ws", ".kloo", "exports", "kloo-lokal.html") {
		t.Errorf("ExportPath html = %q", got)
	}
	weird := &Session{ID: "id", Name: "../../etc/passwd"}
	got = ExportPath("/ws", weird, FormatJSONL)
	if strings.Contains(got, "..") || !strings.HasPrefix(got, filepath.Join("/ws", ".kloo", "exports")) {
		t.Errorf("ExportPath did not contain the label: %q", got)
	}
	if empty := sanitizeExportLabel("///"); empty != "session" {
		t.Errorf("sanitizeExportLabel(///) = %q, want session", empty)
	}
}
