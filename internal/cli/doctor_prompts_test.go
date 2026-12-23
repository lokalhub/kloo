package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/config"
)

// doctor reports what prompt-template discovery found (name, source, path,
// description, argument-hint) in both JSON and human output.
func TestDoctorReportsPrompts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	t.Chdir(dir)
	pdir := filepath.Join(dir, ".kloo", "prompts")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdir, "review.md"),
		[]byte("---\ndescription: Review a pull request\nargument-hint: \"<pr-number>\"\n---\nReview PR #$1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{Model: "m", Endpoint: "http://x/v1", TrustProject: true}
	diag := buildResolvedConfigDiagnostic(cfg, "", "", lintOpts{Disabled: true})
	if len(diag.Prompts.Loaded) != 1 {
		t.Fatalf("doctor prompts loaded = %d, want 1 (%+v)", len(diag.Prompts.Loaded), diag.Prompts)
	}
	p := diag.Prompts.Loaded[0]
	if p.Name != "review" || p.Source != "project" || p.ArgumentHint != "<pr-number>" || p.Description != "Review a pull request" {
		t.Errorf("prompt diagnostic wrong: %+v", p)
	}

	var jbuf bytes.Buffer
	if err := writeDoctorJSON(&jbuf, diag); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(jbuf.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	pr, ok := m["prompts"].(map[string]any)
	if !ok {
		t.Fatalf("json prompts block missing: %s", jbuf.String())
	}
	if len(pr["loaded"].([]any)) != 1 {
		t.Fatalf("json prompts loaded = %v", pr["loaded"])
	}

	var hbuf bytes.Buffer
	writeDoctorHuman(&hbuf, diag)
	out := hbuf.String()
	if !strings.Contains(out, "prompts: 1 loaded") || !strings.Contains(out, "/review (project)") {
		t.Errorf("human doctor output missing prompts:\n%s", out)
	}
	if !strings.Contains(out, "<pr-number>") || !strings.Contains(out, "Review a pull request") {
		t.Errorf("human doctor output missing argument hint / description:\n%s", out)
	}
}
