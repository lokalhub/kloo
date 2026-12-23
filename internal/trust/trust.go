// Package trust decides whether the project in the current directory may
// contribute resources — project skills (<cwd>/.kloo/skills, .agents/skills) and
// prompt templates (<cwd>/.kloo/prompts).
//
// Pi parity: Pi asks before loading project resources and remembers the answer
// in a trusted list. A project skill or prompt is text the model will read and
// act on, so opening kloo in a cloned repository must not silently advertise
// that repository's instructions. The decision is persisted in
// ~/.kloo/settings.json:
//
//	{ "trustedProjects": ["/abs/path/to/project", ...] }
//
// One path covers the project root and everything under it: trusting a repo
// trusts the subdirectories kloo is launched from. The file is separate from the
// profile (kloo.json / profiles.json) on purpose — trust is a property of the
// machine/user, not of a model configuration, and a profile checked into a
// repository must never be able to grant it.
//
// Domain-free: stdlib only.
package trust

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SettingsDirName / SettingsFileName locate the per-user settings file under
// the home directory: ~/.kloo/settings.json.
const (
	SettingsDirName  = ".kloo"
	SettingsFileName = "settings.json"
)

// Settings is the on-disk shape of ~/.kloo/settings.json: a JSON object with a
// "trustedProjects" list of absolute project paths. Only that key is written;
// the file is trust-only for now.
type Settings struct {
	TrustedProjects []string `json:"trustedProjects"`
}

// Path returns the settings file path for a home directory.
func Path(home string) string {
	return filepath.Join(home, SettingsDirName, SettingsFileName)
}

// homeDir resolves home with the os.UserHomeDir fallback the rest of kloo uses.
func homeDir(home string) (string, error) {
	if home != "" {
		return home, nil
	}
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return "", errors.New("cannot determine home directory")
	}
	return h, nil
}

// Normalize turns a project path into the canonical key stored in the trusted
// list: absolute, cleaned, symlinks resolved when the path exists. A project is
// compared by its real location, so /tmp/x and /private/tmp/x (macOS) — or a
// symlinked checkout — are the same project.
func Normalize(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return filepath.Clean(abs)
}

// Load reads ~/.kloo/settings.json. A missing file is not an error: it returns
// the zero Settings (nothing trusted). A malformed file IS an error — the caller
// treats an unreadable trust list as "nothing trusted" and says why, never as
// "trust everything".
func Load(home string) (Settings, error) {
	h, err := homeDir(home)
	if err != nil {
		return Settings{}, err
	}
	data, err := os.ReadFile(Path(h))
	if err != nil {
		if os.IsNotExist(err) {
			return Settings{}, nil
		}
		return Settings{}, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return Settings{}, nil
	}
	var s Settings
	if err := json.Unmarshal(data, &s); err != nil {
		return Settings{}, fmt.Errorf("parse %s: %w", Path(h), err)
	}
	return s, nil
}

// rawObject returns the settings file as a generic JSON object so Save can
// preserve keys it does not own (a future setting sharing the file).
func rawObject(home string) (map[string]json.RawMessage, error) {
	h, err := homeDir(home)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(Path(h))
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]json.RawMessage{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", Path(h), err)
	}
	return m, nil
}

// Save writes settings to ~/.kloo/settings.json atomically (temp file + rename)
// with 0600 permissions, creating ~/.kloo if needed. The trusted list is
// normalised and de-duplicated on the way out; other keys already in the file
// are preserved.
func Save(home string, s Settings) error {
	h, err := homeDir(home)
	if err != nil {
		return err
	}
	list := normalizeList(s.TrustedProjects)
	if list == nil {
		list = []string{}
	}
	raw, err := rawObject(h)
	if err != nil {
		return err
	}
	listJSON, err := json.Marshal(list)
	if err != nil {
		return err
	}
	raw["trustedProjects"] = listJSON
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := Path(h)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".settings-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// Trust adds a project path to the trusted list and saves it. It returns the
// normalised key that was added. Trusting an already-trusted path is a no-op.
func Trust(home, project string) (string, error) {
	key := Normalize(project)
	if key == "" {
		return "", errors.New("empty project path")
	}
	s, err := Load(home)
	if err != nil {
		return "", err
	}
	for _, p := range s.TrustedProjects {
		if Normalize(p) == key {
			return key, nil
		}
	}
	s.TrustedProjects = append(s.TrustedProjects, key)
	if err := Save(home, s); err != nil {
		return "", err
	}
	return key, nil
}

// Untrust removes a project path from the trusted list and saves it.
func Untrust(home, project string) error {
	key := Normalize(project)
	if key == "" {
		return errors.New("empty project path")
	}
	s, err := Load(home)
	if err != nil {
		return err
	}
	kept := s.TrustedProjects[:0]
	for _, p := range s.TrustedProjects {
		if Normalize(p) != key {
			kept = append(kept, p)
		}
	}
	s.TrustedProjects = kept
	return Save(home, s)
}

// IsTrusted reports whether dir — or any ancestor of it — is in the trusted
// list. A trusted project root therefore covers every directory below it.
func IsTrusted(s Settings, dir string) bool {
	target := Normalize(dir)
	if target == "" {
		return false
	}
	for _, p := range s.TrustedProjects {
		key := Normalize(p)
		if key == "" {
			continue
		}
		if target == key || isUnder(target, key) {
			return true
		}
	}
	return false
}

// Trusted reports whether dir is trusted according to ~/.kloo/settings.json.
// A missing or malformed settings file means "not trusted" (and an error for the
// malformed case, so the caller can say so).
func Trusted(home, dir string) (bool, error) {
	s, err := Load(home)
	if err != nil {
		return false, err
	}
	return IsTrusted(s, dir), nil
}

// isUnder reports whether path is strictly inside root (both normalised).
func isUnder(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// normalizeList normalises, de-duplicates and sorts a trusted list, dropping
// empty entries. nil stays nil (caller decides whether to write []).
func normalizeList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range in {
		k := Normalize(p)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
