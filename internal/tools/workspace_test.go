package tools

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// newWS makes a Workspace rooted at a fresh temp dir (canonicalised).
func newWS(t *testing.T) (Workspace, string) {
	t.Helper()
	root := t.TempDir()
	// t.TempDir may itself sit under a symlink (e.g. macOS /var); canonicalise
	// so our expectations match Resolve's canonical root.
	canon, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	return ws, canon
}

func TestResolveInJail(t *testing.T) {
	ws, root := newWS(t)
	got, err := ws.Resolve("subdir/file.go")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	want := filepath.Join(root, "subdir", "file.go")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestResolveRejectsTraversal(t *testing.T) {
	ws, _ := newWS(t)
	for _, rel := range []string{"../outside.txt", "a/../../outside.txt", "../../etc/passwd"} {
		if _, err := ws.Resolve(rel); !errors.Is(err, ErrPathEscape) {
			t.Errorf("Resolve(%q): want ErrPathEscape, got %v", rel, err)
		}
	}
}

func TestResolveRejectsAbsoluteEscape(t *testing.T) {
	ws, _ := newWS(t)
	if _, err := ws.Resolve("/etc/passwd"); !errors.Is(err, ErrPathEscape) {
		t.Errorf("want ErrPathEscape for /etc/passwd, got %v", err)
	}
}

func TestResolveAllowsAbsoluteInsideRoot(t *testing.T) {
	ws, root := newWS(t)
	abs := filepath.Join(root, "nested", "ok.go")
	got, err := ws.Resolve(abs)
	if err != nil {
		t.Fatalf("absolute-inside-root should resolve, got %v", err)
	}
	if got != filepath.Clean(abs) {
		t.Errorf("got %q, want %q", got, abs)
	}
}

func TestResolveRejectsSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on windows")
	}
	ws, root := newWS(t)
	outside := t.TempDir() // a dir outside the workspace root
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// A path that traverses the escaping symlink must be rejected, and the
	// out-of-jail target must never be returned.
	if got, err := ws.Resolve("escape/secret.txt"); !errors.Is(err, ErrPathEscape) {
		t.Errorf("want ErrPathEscape via symlink, got path=%q err=%v", got, err)
	}
}

func TestResolveAllowsSymlinkInsideRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on windows")
	}
	ws, root := newWS(t)
	target := filepath.Join(root, "real")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := ws.Resolve("alias/inside.txt"); err != nil {
		t.Errorf("symlink pointing inside root should resolve, got %v", err)
	}
}

// --- Read allowlist (ISSUE-022): discovered skill locations outside the jail ---

// TestReadAllowPermitsSkillDirButNotWrites: a skill directory attached with
// WithReadAllow resolves for read tools (ResolveRead) — the SKILL.md the system
// prompt advertises — but the write path (Resolve / ResolveWrite) still rejects
// it, so a skill body can be read and never edited through the workspace.
func TestReadAllowPermitsSkillDirButNotWrites(t *testing.T) {
	ws, _ := newWS(t)
	skillDir := t.TempDir()
	skillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("---\nname: pdf-tools\ndescription: x\n---\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws = ws.WithReadAllow(skillDir)

	got, err := ws.ResolveRead(skillFile)
	if err != nil {
		t.Fatalf("ResolveRead(skill file) should be allowed, got %v", err)
	}
	if got != filepath.Clean(skillFile) {
		t.Errorf("ResolveRead = %q, want %q", got, filepath.Clean(skillFile))
	}
	// Supporting files inside the skill directory are readable too.
	if _, err := ws.ResolveRead(filepath.Join(skillDir, "scripts", "extract.py")); err != nil {
		t.Errorf("ResolveRead(skill supporting file) should be allowed, got %v", err)
	}

	// Writes stay jailed: the same path must be rejected by Resolve and ResolveWrite.
	if _, err := ws.Resolve(skillFile); !errors.Is(err, ErrPathEscape) {
		t.Errorf("Resolve(skill file) should still escape, got %v", err)
	}
	if _, err := ws.ResolveWrite(skillFile); !errors.Is(err, ErrPathEscape) {
		t.Errorf("ResolveWrite(skill file) should still escape, got %v", err)
	}
}

// TestReadAllowIsNotAGeneralWidening: only the attached directory (and its
// children) is readable — siblings, parents and arbitrary absolute paths remain
// rejected by ResolveRead.
func TestReadAllowIsNotAGeneralWidening(t *testing.T) {
	ws, _ := newWS(t)
	parent := t.TempDir()
	skillDir := filepath.Join(parent, "skills", "pdf-tools")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(parent, "secrets.txt")
	if err := os.WriteFile(sibling, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws = ws.WithReadAllow(skillDir)

	for _, p := range []string{sibling, parent, "/etc/passwd", filepath.Join(skillDir, "..", "secrets.txt")} {
		if _, err := ws.ResolveRead(p); !errors.Is(err, ErrPathEscape) {
			t.Errorf("ResolveRead(%q): want ErrPathEscape, got %v", p, err)
		}
	}
}

// TestReadAllowRejectsSymlinkOutOfSkillDir: a symlink inside an allowed skill
// directory pointing elsewhere is rejected — the allowlist bounds the symlink
// target just as the jail bounds a symlink escape from the workspace.
func TestReadAllowRejectsSymlinkOutOfSkillDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on windows")
	}
	ws, _ := newWS(t)
	skillDir := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(skillDir, "leak.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	ws = ws.WithReadAllow(skillDir)

	if _, err := ws.ResolveRead(filepath.Join(skillDir, "leak.txt")); !errors.Is(err, ErrPathEscape) {
		t.Errorf("ResolveRead(symlink out of skill dir): want ErrPathEscape, got %v", err)
	}
}

// TestReadAllowIgnoresRelativeAndMissing: WithReadAllow only accepts existing
// absolute directories; relative entries are ignored (never interpreted against
// the cwd) and missing ones are skipped, and the result stays empty.
func TestReadAllowIgnoresRelativeAndMissing(t *testing.T) {
	ws, _ := newWS(t)
	ws = ws.WithReadAllow("relative/skills", "/nonexistent/definitely/not/here")
	if got := ws.ReadAllow(); len(got) != 0 {
		t.Errorf("ReadAllow = %v, want empty", got)
	}
}

// TestReadFileThroughSkillAllow: the read_file tool itself reads a skill body
// outside the workspace when its directory is allowlisted, while write_file /
// edit_file on the same path are refused by the jail.
func TestReadFileThroughSkillAllow(t *testing.T) {
	ws, _ := newWS(t)
	skillDir := t.TempDir()
	skillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("skill body"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws = ws.WithReadAllow(skillDir)

	if got, err := ReadFile(ws, skillFile); err != nil || got != "skill body" {
		t.Fatalf("ReadFile(skill) = %q, %v; want skill body", got, err)
	}
	if err := WriteFile(ws, skillFile, "clobber"); !errors.Is(err, ErrPathEscape) {
		t.Errorf("WriteFile(skill) should be refused by the jail, got %v", err)
	}
	if err := EditFile(ws, skillFile, "<<<<<<< SEARCH\nskill body\n=======\nclobber\n>>>>>>> REPLACE"); !errors.Is(err, ErrPathEscape) {
		t.Errorf("EditFile(skill) should be refused by the jail, got %v", err)
	}
	if b, _ := os.ReadFile(skillFile); string(b) != "skill body" {
		t.Errorf("skill body changed despite jail: %q", b)
	}
}
