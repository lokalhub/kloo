package cli

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/tools"
)

// The /reload rebuilder (tuiSystemPrompt called with a nil logf) must NOT write
// to stderr: it runs while the bubbletea TUI owns the terminal, and the launch
// path's "skills: loaded …" log lines land on top of the rendered screen and
// corrupt the input box outline (seen live: /reload shattered the input box).
//
// This pins the contract at the function boundary: with a nil logf no discovery
// line is written anywhere (os.Stderr captured), while the launch-time logf
// still receives them.
func TestTuiSystemPromptNilLogfWritesNothingToStderr(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("HOME", t.TempDir()) // keep the user-level skill dirs empty
	writeProjectSkill(t, cwd, "pdf-tools", "---\nname: pdf-tools\ndescription: Extract text from PDFs.\n---\n\nRun pdftotext.\n")
	writeProjectSkill(t, cwd, "other-tool", "---\nname: other-tool\ndescription: Another skill.\n---\n\nBody.\n")

	cfg := trustedConfig()
	ws, err := tools.NewWorkspace(cwd)
	if err != nil {
		t.Fatalf("workspace: %v", err)
	}
	loaded, diags := loadSkills(cwd, cfg)
	if len(loaded) == 0 {
		t.Fatal("test setup: expected at least one project skill")
	}

	// Capture os.Stderr around the silent (reload) call.
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	got := tuiSystemPrompt(cwd, ws, cfg, loaded, diags, nil)
	_ = w.Close()
	os.Stderr = orig
	out, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatalf("read stderr: %v", err)
	}

	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("tuiSystemPrompt with nil logf wrote to stderr (corrupts the live TUI):\n%s", out)
	}
	if !strings.Contains(got, "pdf-tools") {
		t.Errorf("system prompt should still advertise the skills, got:\n%s", got)
	}

	// The launch path's logf must still receive the discovery lines.
	var logged []string
	tuiSystemPrompt(cwd, ws, cfg, loaded, diags, func(format string, args ...any) {
		logged = append(logged, strings.TrimSpace(format))
	})
	if len(logged) == 0 {
		t.Error("launch-time logf received no skill discovery lines")
	}
}
