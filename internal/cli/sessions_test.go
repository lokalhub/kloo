package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/session"
)

// TestSessionsCmdListsNameAndID: `kloo sessions` lists each saved session with its
// /rename name (when set) and its id, so a user can see what --resume accepts.
func TestSessionsCmdListsNameAndID(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	st := session.NewStore(dir)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	named := &session.Session{ID: "20260622-130000", Title: "rework tabs", Runs: 2, Created: now, Updated: now}
	if err := st.Save(named); err != nil {
		t.Fatal(err)
	}
	if err := st.SetName(named, "kloo-lokal"); err != nil {
		t.Fatal(err)
	}
	if err := st.Save(&session.Session{ID: "20260622-140000", Title: "plain one", Runs: 1, Created: now, Updated: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	cmd := NewRootCmd(Deps{Out: &out, Getenv: func(string) string { return "" }})
	cmd.SetArgs([]string{"sessions"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("sessions: %v", err)
	}
	got := out.String()
	for _, want := range []string{"20260622-130000", "name=kloo-lokal", "20260622-140000", "rework tabs"} {
		if !strings.Contains(got, want) {
			t.Errorf("sessions output missing %q:\n%s", want, got)
		}
	}
}

// TestSessionsCmdEmpty: with no saved sessions the command says so, not an error.
func TestSessionsCmdEmpty(t *testing.T) {
	t.Chdir(t.TempDir())
	var out bytes.Buffer
	cmd := NewRootCmd(Deps{Out: &out, Getenv: func(string) string { return "" }})
	cmd.SetArgs([]string{"sessions"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("sessions: %v", err)
	}
	if !strings.Contains(out.String(), "no saved sessions") {
		t.Errorf("empty sessions output = %q", out.String())
	}
}

// TestBareResumeListsSessions: `kloo --resume` with no value lists the saved
// sessions and launches nothing.
func TestBareResumeListsSessions(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	st := session.NewStore(dir)
	now := time.Date(2026, 6, 22, 13, 0, 0, 0, time.UTC)
	sess := &session.Session{ID: "20260622-130000", Title: "rework tabs", Runs: 1, Created: now, Updated: now}
	if err := st.Save(sess); err != nil {
		t.Fatal(err)
	}
	if err := st.SetName(sess, "kloo-lokal"); err != nil {
		t.Fatal(err)
	}
	launched := false
	var out bytes.Buffer
	cmd := NewRootCmd(Deps{
		Out:    &out,
		Getenv: func(string) string { return "" },
		LaunchTUI: func(config.Config, config.Flags, string, lintOpts, SessionOpts, string, func(string) string) error {
			launched = true
			return nil
		},
	})
	cmd.SetArgs([]string{"--endpoint", "http://example.test/v1", "--resume"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("bare --resume: %v", err)
	}
	if launched {
		t.Error("bare --resume must list sessions, not launch the TUI")
	}
	got := out.String()
	if !strings.Contains(got, "name=kloo-lokal") || !strings.Contains(got, "--resume <name-or-id>") {
		t.Errorf("bare --resume listing wrong:\n%s", got)
	}
}

// TestChooseSessionResumeByName: --resume resolves a /rename name as well as an id.
func TestChooseSessionResumeByName(t *testing.T) {
	st := session.NewStore(t.TempDir())
	now := ts()
	sess := &session.Session{ID: "20260622-130000", Title: "rework tabs", Runs: 1, Created: now, Updated: now}
	if err := st.Save(sess); err != nil {
		t.Fatal(err)
	}
	if err := st.SetName(sess, "kloo-lokal"); err != nil {
		t.Fatal(err)
	}
	got, banner, err := chooseSession(st, config.Config{}, "v", "lc", SessionOpts{ResumeID: "kloo-lokal"}, now)
	if err != nil {
		t.Fatalf("resume by name: %v", err)
	}
	if got.ID != "20260622-130000" || got.Name != "kloo-lokal" {
		t.Errorf("resume by name loaded %+v", got)
	}
	if banner == "" {
		t.Error("resume banner should be set")
	}
}

// TestResumeBannerShowsNameAndTitle: the resumed-session banner names which
// session was resumed — its /rename name (or id) plus its title.
func TestResumeBannerShowsNameAndTitle(t *testing.T) {
	s := &session.Session{ID: "20260622-130000", Name: "kloo-lokal", Title: "rework tabs", Runs: 2, Updated: ts()}
	got := resumeBanner(s)
	for _, want := range []string{"resumed session", "kloo-lokal", "rework tabs", "2 run(s)"} {
		if !strings.Contains(got, want) {
			t.Errorf("resumeBanner = %q, want %q", got, want)
		}
	}
	// An unnamed session falls back to its id, and the title is not duplicated
	// when it is the same as the label.
	plain := &session.Session{ID: "20260622-140000", Title: "plain", Runs: 1, Updated: ts()}
	if got := resumeBanner(plain); !strings.Contains(got, "20260622-140000") || !strings.Contains(got, "plain") {
		t.Errorf("unnamed banner = %q", got)
	}
}
