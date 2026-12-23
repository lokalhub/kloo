package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/trust"
	"github.com/lokalhub/kloo/internal/tui"
)

// isolateHome points HOME at a fresh temp dir so the real ~/.kloo/settings.json
// (and the user-level skill/prompt dirs) never leak into a test, and returns the
// home path.
func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

// writeProjectResources puts one project skill and one project prompt under
// cwd/.kloo, the two things the trust decision gates.
func writeProjectResources(t *testing.T, cwd string) {
	t.Helper()
	writeSkill(t, filepath.Join(cwd, ".kloo", "skills"), "proj-skill", "---\nname: proj-skill\ndescription: a project skill\n---\nbody\n")
	if err := os.MkdirAll(filepath.Join(cwd, ".kloo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".kloo", "prompts", "review.md"), []byte("---\ndescription: project review\n---\nreview $1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// An untrusted project's skills and prompts do not load; trusting it (flag, env,
// or saved settings) loads both. This is the core of ISSUE-021.
func TestUntrustedProjectWithholdsSkillsAndPrompts(t *testing.T) {
	isolateHome(t)
	cwd := t.TempDir()
	writeProjectResources(t, cwd)

	// Default: not trusted — both withheld.
	if got, _ := loadSkills(cwd, config.Config{}); len(got) != 0 {
		t.Fatalf("untrusted project skills = %v, want none", got)
	}
	if got, _ := loadPrompts(cwd, config.Config{}); len(got) != 0 {
		t.Fatalf("untrusted project prompts = %v, want none", got)
	}

	// --trust / KLOO_TRUST_PROJECT (resolved to cfg.TrustProject) loads them.
	trusted := config.Config{TrustProject: true}
	if got, _ := loadSkills(cwd, trusted); len(got) != 1 || got[0].Name != "proj-skill" || got[0].Source != "project" {
		t.Fatalf("trusted project skills = %v, want [proj-skill]", got)
	}
	if got, _ := loadPrompts(cwd, trusted); len(got) != 1 || got[0].Name != "review" || got[0].Source != "project" {
		t.Fatalf("trusted project prompts = %v, want [review]", got)
	}

	// A saved trust decision (the TUI prompt / `kloo trust`) loads them too.
	if _, err := trust.Trust("", cwd); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadSkills(cwd, config.Config{}); len(got) != 1 {
		t.Fatalf("saved-trusted project skills = %v, want 1", got)
	}
	if got, _ := loadPrompts(cwd, config.Config{}); len(got) != 1 {
		t.Fatalf("saved-trusted project prompts = %v, want 1", got)
	}
}

// A project subdirectory of a trusted repo is trusted too: the trust key covers
// everything under it, so launching from apps/x inside a trusted repo loads that
// subdirectory's project resources.
func TestSavedTrustCoversSubdirectory(t *testing.T) {
	isolateHome(t)
	root := t.TempDir()
	sub := filepath.Join(root, "apps", "x")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeProjectResources(t, sub)
	if _, err := trust.Trust("", root); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadSkills(sub, config.Config{}); len(got) != 1 {
		t.Fatalf("subdirectory of trusted root skills = %v, want 1", got)
	}
	if got, _ := loadPrompts(sub, config.Config{}); len(got) != 1 {
		t.Fatalf("subdirectory of trusted root prompts = %v, want 1", got)
	}
}

// A malformed ~/.kloo/settings.json reads as untrusted (never "trust
// everything"), and the error is reported rather than silently swallowed.
func TestMalformedSettingsIsUntrusted(t *testing.T) {
	home := isolateHome(t)
	if err := os.MkdirAll(filepath.Join(home, ".kloo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trust.Path(home), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	writeProjectResources(t, cwd)
	if got, _ := loadSkills(cwd, config.Config{}); len(got) != 0 {
		t.Fatalf("malformed settings must not trust project skills, got %v", got)
	}
	if got, _ := loadPrompts(cwd, config.Config{}); len(got) != 0 {
		t.Fatalf("malformed settings must not trust project prompts, got %v", got)
	}
}

// --trust reaches cfg.TrustProject through the real root command and PERSISTS
// the directory to ~/.kloo/settings.json: the help/docs promise --trust
// remembers the project, so a later run without the flag is still trusted.
func TestTrustFlagReachesConfig(t *testing.T) {
	home := isolateHome(t)
	proj := t.TempDir()
	t.Chdir(proj)
	var gotCfg config.Config
	deps := Deps{RunHeadless: func(cfg config.Config, _ string, _ string, _ lintOpts, _ io.Writer) error {
		gotCfg = cfg
		return nil
	}}
	if _, _, err := runCmd(t, deps, "--endpoint", "http://example.test/v1", "--trust", "do a thing"); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !gotCfg.TrustProject {
		t.Fatalf("--trust did not reach config.TrustProject: %+v", gotCfg)
	}
	if ok, _ := trust.Trusted(home, proj); !ok {
		t.Fatalf("--trust did not persist %s to %s", proj, trust.Path(home))
	}
}

// KLOO_TRUST_PROJECT=1 persists the directory the same way --trust does.
func TestTrustEnvPersists(t *testing.T) {
	home := isolateHome(t)
	proj := t.TempDir()
	t.Chdir(proj)
	deps := Deps{
		Getenv: func(k string) string {
			if k == config.EnvTrustProject {
				return "1"
			}
			return ""
		},
		RunHeadless: func(config.Config, string, string, lintOpts, io.Writer) error { return nil },
	}
	if _, _, err := runCmd(t, deps, "--endpoint", "http://example.test/v1", "do a thing"); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if ok, _ := trust.Trusted(home, proj); !ok {
		t.Fatalf("KLOO_TRUST_PROJECT=1 did not persist %s", proj)
	}
}

// Without --trust / KLOO_TRUST_PROJECT nothing is written to the settings file.
func TestNoTrustFlagDoesNotWriteSettings(t *testing.T) {
	home := isolateHome(t)
	proj := t.TempDir()
	t.Chdir(proj)
	deps := Deps{RunHeadless: func(config.Config, string, string, lintOpts, io.Writer) error { return nil }}
	if _, _, err := runCmd(t, deps, "--endpoint", "http://example.test/v1", "do a thing"); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if _, err := os.Stat(trust.Path(home)); !os.IsNotExist(err) {
		t.Fatalf("untrusted run wrote %s (err=%v)", trust.Path(home), err)
	}
}

// The TUI trust responder: y saves the project to ~/.kloo/settings.json; n is a
// no-op on disk — declining "leaves it untrusted for the session" and must not
// rewrite the shared settings file or strip an existing saved trust.
func TestTrustResponderDeclineDoesNotWrite(t *testing.T) {
	home := isolateHome(t)
	proj := t.TempDir()
	path := trust.Path(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	const sentinel = `{"theme":"dark","trustedProjects":[]}` + "\n"
	if err := os.WriteFile(path, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// The responder the CLI wires for the TUI prompt (see defaultLaunchTUI).
	respond := func(ok bool) (string, error) {
		if ok {
			return trustProject(proj)
		}
		return trust.Normalize(proj), nil
	}
	if _, err := respond(false); err != nil {
		t.Fatalf("decline returned error: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("declining the trust prompt rewrote settings:\nbefore=%q\nafter=%q", before, after)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("declining the trust prompt touched settings mtime: %v → %v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
	// y saves the trust.
	if _, err := respond(true); err != nil {
		t.Fatalf("trust returned error: %v", err)
	}
	if ok, _ := trust.Trusted(home, proj); !ok {
		t.Fatal("y did not save the trust")
	}
}

// `kloo trust [path]` and `kloo untrust [path]` persist to ~/.kloo/settings.json
// and flip the trust decision for the project.
func TestTrustCommandPersistsAndUntrustRemoves(t *testing.T) {
	isolateHome(t)
	proj := t.TempDir()

	out, _, err := runCmd(t, Deps{}, "trust", proj)
	if err != nil {
		t.Fatalf("trust: %v", err)
	}
	if !strings.Contains(out.String(), "trusted") || !strings.Contains(out.String(), trust.Normalize(proj)) {
		t.Fatalf("trust output = %q, want 'trusted <path>'", out.String())
	}
	if ok, _ := trust.Trusted("", proj); !ok {
		t.Fatal("trust command did not persist the project")
	}

	out, _, err = runCmd(t, Deps{}, "untrust", proj)
	if err != nil {
		t.Fatalf("untrust: %v", err)
	}
	if !strings.Contains(out.String(), "untrusted") {
		t.Fatalf("untrust output = %q", out.String())
	}
	if ok, _ := trust.Trusted("", proj); ok {
		t.Fatal("untrust command did not remove the project")
	}
}

// tuiTrustState: "" when the project has no resources; untrusted when it has
// resources and is not trusted; trusted when it has resources and is trusted
// (flag or saved settings). A trusted project with no resources announces
// nothing.
func TestTuiTrustState(t *testing.T) {
	isolateHome(t)
	empty := t.TempDir()
	proj := t.TempDir()
	writeProjectResources(t, proj)

	cases := []struct {
		name string
		cwd  string
		cfg  config.Config
		save bool
		want string
	}{
		{"no project resources", empty, config.Config{}, false, ""},
		{"no project resources, trusted flag", empty, config.Config{TrustProject: true}, false, ""},
		{"resources, untrusted", proj, config.Config{}, false, tui.TrustStateUntrusted},
		{"resources, --trust", proj, config.Config{TrustProject: true}, false, tui.TrustStateTrusted},
		{"resources, saved trust", proj, config.Config{}, true, tui.TrustStateTrusted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.save {
				if _, err := trust.Trust("", tc.cwd); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = trust.Untrust("", tc.cwd) })
			}
			if got := tuiTrustState(tc.cwd, tc.cfg); got != tc.want {
				t.Fatalf("tuiTrustState = %q, want %q", got, tc.want)
			}
		})
	}
}

// projectTrustSource names where the decision came from for doctor: flag beats
// env beats saved settings, and a false flag with a saved entry reports settings.
func TestProjectTrustSource(t *testing.T) {
	isolateHome(t)
	proj := t.TempDir()
	if got := projectTrustSource(proj, config.Config{}); got != "untrusted" {
		t.Fatalf("source = %q, want untrusted", got)
	}
	if got := projectTrustSource(proj, config.Config{TrustProject: true, TrustSource: "flag"}); got != "flag" {
		t.Fatalf("source = %q, want flag", got)
	}
	if got := projectTrustSource(proj, config.Config{TrustProject: true, TrustSource: "env"}); got != "env" {
		t.Fatalf("source = %q, want env", got)
	}
	if _, err := trust.Trust("", proj); err != nil {
		t.Fatal(err)
	}
	if got := projectTrustSource(proj, config.Config{}); got != "settings" {
		t.Fatalf("source = %q, want settings", got)
	}
}

// Doctor reports the trust decision and an actionable hint when project
// resources were withheld.
func TestDoctorReportsProjectTrust(t *testing.T) {
	isolateHome(t)
	proj := t.TempDir()
	writeProjectResources(t, proj)

	var buf bytes.Buffer
	writeProjectTrustDiagnostic(&buf, projectTrustDiagnostic{
		Trusted: false, Source: "untrusted", HasProject: true, Settings: trust.Path(os.Getenv("HOME")),
	})
	if !strings.Contains(buf.String(), "project_trust: trusted=false source=untrusted has_project_resources=true") {
		t.Fatalf("doctor trust line missing:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "NOT loaded") {
		t.Fatalf("doctor should hint that withheld project resources are not loaded:\n%s", buf.String())
	}

	buf.Reset()
	writeProjectTrustDiagnostic(&buf, projectTrustDiagnostic{Trusted: true, Source: "flag", HasProject: true})
	if strings.Contains(buf.String(), "NOT loaded") {
		t.Fatalf("trusted project must not show the withheld hint:\n%s", buf.String())
	}
}
