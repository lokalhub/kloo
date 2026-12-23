package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/config"
)

// doctor reports what skill discovery found (name, source, path, hidden flag)
// and any warnings — in both JSON and human output.
func TestDoctorReportsSkills(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	t.Chdir(dir)
	writeSkill(t, dir+"/.kloo/skills", "pdf-tools", testSkillBody)
	writeSkill(t, dir+"/.kloo/skills", "secret", "---\nname: secret\ndescription: hidden\ndisable-model-invocation: true\n---\nbody\n")

	cfg := config.Config{Model: "m", Endpoint: "http://x/v1", TrustProject: true}
	diag := buildResolvedConfigDiagnostic(cfg, "", "", lintOpts{Disabled: true})
	if len(diag.Skills.Loaded) != 2 {
		t.Fatalf("doctor skills loaded = %d, want 2 (%+v)", len(diag.Skills.Loaded), diag.Skills)
	}
	var found bool
	for _, s := range diag.Skills.Loaded {
		if s.Name == "secret" && !s.Hidden {
			t.Error("secret skill should be reported hidden")
		}
		if s.Name == "pdf-tools" && s.Source == "project" && strings.HasSuffix(s.Path, "SKILL.md") {
			found = true
		}
	}
	if !found {
		t.Errorf("pdf-tools not reported with project source/path: %+v", diag.Skills.Loaded)
	}

	var jbuf bytes.Buffer
	if err := writeDoctorJSON(&jbuf, diag); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(jbuf.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	sk, ok := m["skills"].(map[string]any)
	if !ok {
		t.Fatalf("json skills block missing: %s", jbuf.String())
	}
	if len(sk["loaded"].([]any)) != 2 {
		t.Fatalf("json skills loaded = %v", sk["loaded"])
	}

	var hbuf bytes.Buffer
	writeDoctorHuman(&hbuf, diag)
	out := hbuf.String()
	if !strings.Contains(out, "skills: 2 loaded") || !strings.Contains(out, "pdf-tools (project)") {
		t.Errorf("human doctor output missing skills:\n%s", out)
	}
	if !strings.Contains(out, "[disable-model-invocation]") {
		t.Errorf("hidden flag not shown:\n%s", out)
	}
}
