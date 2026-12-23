package trust

import (
	"os"
	"path/filepath"
	"testing"
)

// A missing settings file means "nothing trusted", not an error.
func TestLoadMissingSettingsIsEmpty(t *testing.T) {
	home := t.TempDir()
	s, err := Load(home)
	if err != nil {
		t.Fatalf("missing settings should not error: %v", err)
	}
	if len(s.TrustedProjects) != 0 {
		t.Fatalf("trusted = %v, want empty", s.TrustedProjects)
	}
	if ok, err := Trusted(home, t.TempDir()); err != nil || ok {
		t.Fatalf("Trusted = %v, %v; want false, nil", ok, err)
	}
}

// A malformed settings file is an error and NEVER reads as trusted — a corrupt
// trust list must not grant trust.
func TestLoadMalformedIsErrorAndNotTrusted(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".kloo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(home), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home); err == nil {
		t.Fatal("malformed settings should error")
	}
	ok, err := Trusted(home, "/some/project")
	if err == nil || ok {
		t.Fatalf("Trusted = %v, %v; want false + error", ok, err)
	}
}

// Trust persists the normalised absolute path; Trusted then reports true for the
// project and every directory below it, and false for a sibling or parent.
func TestTrustPersistsAndCoversSubdirectories(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	sub := filepath.Join(root, "apps", "x")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	key, err := Trust(home, root)
	if err != nil {
		t.Fatal(err)
	}
	if key != Normalize(root) {
		t.Fatalf("key = %q, want %q", key, Normalize(root))
	}
	s, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.TrustedProjects) != 1 || s.TrustedProjects[0] != key {
		t.Fatalf("saved trusted = %v, want [%s]", s.TrustedProjects, key)
	}
	cases := []struct {
		name string
		dir  string
		want bool
	}{
		{"project root", root, true},
		{"subdirectory", sub, true},
		{"relative path into project", root + "/./apps/../apps/x", true},
		{"parent of trusted project", filepath.Dir(root), false},
		{"sibling", t.TempDir(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := Trusted(home, tc.dir)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.want {
				t.Fatalf("Trusted(%q) = %v, want %v", tc.dir, ok, tc.want)
			}
		})
	}
}

// Trusting a project twice does not duplicate it; Untrust removes it and the
// project stops being trusted.
func TestTrustIdempotentAndUntrust(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	if _, err := Trust(home, root); err != nil {
		t.Fatal(err)
	}
	if _, err := Trust(home, root); err != nil {
		t.Fatal(err)
	}
	s, _ := Load(home)
	if len(s.TrustedProjects) != 1 {
		t.Fatalf("trust twice produced %v, want one entry", s.TrustedProjects)
	}
	if err := Untrust(home, root); err != nil {
		t.Fatal(err)
	}
	if ok, _ := Trusted(home, root); ok {
		t.Fatal("untrusted project still reported trusted")
	}
}

// A symlinked path is normalised to its real location: trusting the real path
// trusts a checkout reached through a symlink.
func TestTrustResolvesSymlinks(t *testing.T) {
	home := t.TempDir()
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := Trust(home, link); err != nil {
		t.Fatal(err)
	}
	if ok, _ := Trusted(home, real); !ok {
		t.Fatalf("real path %q not trusted after trusting its symlink", real)
	}
	s, _ := Load(home)
	if s.TrustedProjects[0] != Normalize(real) {
		t.Fatalf("saved %q, want the resolved real path %q", s.TrustedProjects[0], Normalize(real))
	}
}

// Save preserves keys it does not own in the shared settings file, and the file
// is written with 0600 permissions.
func TestSavePreservesOtherKeysAndMode(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".kloo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(home), []byte(`{"theme":"dark","trustedProjects":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if _, err := Trust(home, root); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(Path(home))
	if err != nil {
		t.Fatal(err)
	}
	if !contains(string(data), `"theme"`) || !contains(string(data), `"dark"`) {
		t.Fatalf("unrelated settings key lost: %s", data)
	}
	fi, err := os.Stat(Path(home))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("settings mode = %o, want 600", fi.Mode().Perm())
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
