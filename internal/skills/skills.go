// Package skills loads Agent Skills (SKILL.md directories) from the places kloo
// looks and renders them for the system prompt and for /skill:<name> expansion.
//
// A skill is Markdown plus optional supporting files — NOT a tool. Only its
// name, description and absolute location go into the system prompt; the model
// loads the body with its normal read tool when a task matches, or the user
// forces it with /skill:<name>. The index is therefore static per session and
// lives in Loop.System (pinned, never compacted), while a loaded body is an
// ordinary tool result in the conversation tail.
//
// Domain-free: no CLI/TUI/config imports.
package skills

import (
	"os"
	"path/filepath"
	"strings"
)

// Skill is one loaded skill.
type Skill struct {
	Name        string
	Description string
	FilePath    string // absolute path to SKILL.md (or the standalone .md)
	BaseDir     string // dirname(FilePath) — relative refs resolve here
	Source      string // "user" | "project" | "path"
	// DisableModelInvocation hides the skill from <available_skills>; it is still
	// loadable by name via /skill:<name>.
	DisableModelInvocation bool
}

// Diagnostic is a non-fatal warning raised during discovery. Invalid fields are
// warnings, never fatal: one bad skill must not hide the others.
type Diagnostic struct {
	Path    string
	Message string
	Kind    string // "warning" | "collision"
}

// Options configures Load.
type Options struct {
	Cwd             string   // launch directory; project skills resolve relative to it
	Home            string   // user home for ~/.kloo/skills and ~/.agents/skills ("" ⇒ os.UserHomeDir)
	SkillPaths      []string // explicit paths (files or dirs) from --skills / KLOO_SKILLS / profile
	IncludeDefaults bool     // also scan the four built-in locations
	// ProjectTrusted permits project-located skills: <cwd>/.kloo/skills and the
	// .agents/skills directories up to the repo root. Default false: a cloned
	// repository must not be able to put instructions in the model's prompt until
	// the user trusts the project (--trust, or the TUI prompt). User skills and
	// explicit --skills paths are the user's own choice and are always loaded.
	ProjectTrusted bool
}

const (
	skillFileName   = "SKILL.md"
	maxDescription  = 1024
	maxNameLen      = 64
	standaloneMax   = 64 * 1024 // cap on a standalone .md read (it is a skill body)
	skillsIndexNote = "When a task matches a skill's description, read its `SKILL.md` at the " +
		"`location` shown, then follow it. Resolve relative paths against the skill's " +
		"directory (the parent of `SKILL.md`)."
)

// skipDirs are never scanned for skills. v1 skips this fixed list only — Pi also
// honours .gitignore/.ignore; that difference is deliberate (no gitignore parser).
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "dist": true, "build": true, "out": true,
	"target": true, "vendor": true, "www": true, ".angular": true,
}

// Load discovers skills from the default locations (when IncludeDefaults) and
// then from the explicit SkillPaths, in that order. First name wins; a later
// duplicate emits a "collision" diagnostic. Invalid frontmatter fields are
// "warning" diagnostics; a skill with no description is not loaded at all.
func Load(opts Options) ([]Skill, []Diagnostic) {
	cwd := opts.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	home := opts.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}

	type root struct {
		dir    string
		source string
	}
	var roots []root
	if opts.IncludeDefaults {
		// Order matches the plan: user kloo, project kloo, user agents, project
		// agents (ancestors from cwd up to the repo root).
		if home != "" {
			roots = append(roots, root{filepath.Join(home, ".kloo", "skills"), "user"})
			roots = append(roots, root{filepath.Join(home, ".agents", "skills"), "user"})
		}
		if opts.ProjectTrusted {
			roots = append(roots, root{filepath.Join(cwd, ".kloo", "skills"), "project"})
			for _, d := range ancestorAgentsDirs(cwd) {
				roots = append(roots, root{d, "project"})
			}
		}
	}

	seen := map[string]bool{}
	var out []Skill
	var diags []Diagnostic

	add := func(s Skill, d []Diagnostic) {
		diags = append(diags, d...)
		if s.Name == "" {
			return
		}
		if seen[s.Name] {
			diags = append(diags, Diagnostic{
				Path:    s.FilePath,
				Message: "skill name " + s.Name + " collides with an earlier skill; keeping the first",
				Kind:    "collision",
			})
			return
		}
		seen[s.Name] = true
		out = append(out, s)
	}

	for _, r := range roots {
		if fi, err := os.Stat(r.dir); err != nil || !fi.IsDir() {
			continue
		}
		walkSkillDir(r.dir, r.source, add, &diags)
	}
	for _, p := range opts.SkillPaths {
		p = expandPath(strings.TrimSpace(p), home, cwd)
		if p == "" {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			diags = append(diags, Diagnostic{Path: p, Message: "skills path not found", Kind: "warning"})
			continue
		}
		if fi.IsDir() {
			walkSkillDir(p, "path", add, &diags)
			continue
		}
		// A file: either a SKILL.md itself or a standalone .md with a description.
		s, d, ok := loadSkillFile(p, "path", true)
		if ok {
			add(s, d)
		} else {
			diags = append(diags, d...)
		}
	}
	return out, diags
}

// ancestorAgentsDirs returns <dir>/.agents/skills for cwd and each ancestor up to
// and including the repository root (the nearest ancestor containing .git), or
// just cwd when there is no repository root above it.
func ancestorAgentsDirs(cwd string) []string {
	var dirs []string
	cur := cwd
	for {
		dirs = append(dirs, filepath.Join(cur, ".agents", "skills"))
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return dirs
}

// walkSkillDir mirrors Pi's loadSkillsFromDir: a directory containing SKILL.md
// is a skill root and is not recursed further; otherwise its subdirectories are
// scanned and standalone .md children with a description are accepted.
func walkSkillDir(dir, source string, add func(Skill, []Diagnostic), diags *[]Diagnostic) {
	if fi, err := os.Stat(filepath.Join(dir, skillFileName)); err == nil && !fi.IsDir() {
		s, d, ok := loadSkillFile(filepath.Join(dir, skillFileName), source, false)
		if ok {
			add(s, d)
		} else {
			*diags = append(*diags, d...)
		}
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || skipDirs[name] {
			continue
		}
		full := filepath.Join(dir, name)
		fi, err := os.Stat(full) // follows symlinks
		if err != nil {
			continue
		}
		if fi.IsDir() {
			walkSkillDir(full, source, add, diags)
			continue
		}
		if strings.HasSuffix(strings.ToLower(name), ".md") {
			s, d, ok := loadSkillFile(full, source, true)
			if ok {
				add(s, d)
			}
		}
	}
}

// loadSkillFile reads one candidate file and parses its frontmatter. When
// requireDescription is true a missing description means "not a skill" (ok=false,
// no diagnostic) — that is the standalone .md rule. Invalid fields yield warnings
// but the skill is still loaded.
func loadSkillFile(path, source string, requireDescription bool) (Skill, []Diagnostic, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Skill{}, nil, false
	}
	if len(data) > standaloneMax && requireDescription {
		data = data[:standaloneMax]
	}
	fm, _, hasFM := parseFrontmatter(string(data))
	if requireDescription && !hasFM {
		return Skill{}, nil, false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}

	var diags []Diagnostic
	s := Skill{
		FilePath: abs,
		BaseDir:  filepath.Dir(abs),
		Source:   source,
	}

	name := strings.TrimSpace(fm["name"])
	desc := strings.TrimSpace(fm["description"])
	if desc == "" {
		if requireDescription {
			return Skill{}, nil, false
		}
		// A SKILL.md with no description is not loaded (PLAN.md rule 2).
		return Skill{}, []Diagnostic{{Path: abs, Message: "missing description; skill not loaded", Kind: "warning"}}, false
	}
	if len(desc) > maxDescription {
		diags = append(diags, Diagnostic{Path: abs, Message: "description exceeds 1024 characters; truncated", Kind: "warning"})
		desc = desc[:maxDescription]
	}
	if name == "" {
		// Fall back to the directory name (Pi does the same for SKILL.md dirs).
		if !requireDescription {
			name = filepath.Base(filepath.Dir(abs))
		}
	}
	if name == "" || !validName(name) {
		diags = append(diags, Diagnostic{Path: abs, Message: "invalid skill name " + name + " (lowercase a-z0-9-, max 64, no leading/trailing or consecutive hyphens)", Kind: "warning"})
	}
	if name == "" {
		return Skill{}, diags, false
	}
	s.Name = name
	s.Description = desc
	if v, ok := fm["disable-model-invocation"]; ok {
		s.DisableModelInvocation = strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return s, diags, true
}

// validName enforces the Agent Skills name rule: lowercase a-z0-9 and '-', at
// most 64 chars, no leading/trailing hyphen and no consecutive hyphens.
func validName(n string) bool {
	if n == "" || len(n) > maxNameLen {
		return false
	}
	if n[0] == '-' || n[len(n)-1] == '-' {
		return false
	}
	prevHyphen := false
	for i := 0; i < len(n); i++ {
		c := n[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			prevHyphen = false
		case c == '-':
			if prevHyphen {
				return false
			}
			prevHyphen = true
		default:
			return false
		}
	}
	return true
}

// parseFrontmatter splits a `---`-delimited YAML-subset block from the body.
// Supports flat `key: value` lines, single/double quoted values, and bare
// true/false. Nested YAML (metadata:, allowed-tools lists) is not interpreted:
// keys with an indented block are skipped until the next top-level key, and
// `allowed-tools` is parsed and ignored (Pi behaviour).
func parseFrontmatter(content string) (map[string]string, string, bool) {
	content = strings.TrimPrefix(content, "\ufeff")
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimSpace(strings.TrimSuffix(lines[0], "\r")) != "---" {
		return map[string]string{}, content, false
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(strings.TrimSuffix(lines[i], "\r")) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return map[string]string{}, content, false
	}
	fm := map[string]string{}
	skipIndented := false
	for _, raw := range lines[1:end] {
		ln := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(ln) == "" {
			continue
		}
		if strings.HasPrefix(ln, " ") || strings.HasPrefix(ln, "\t") {
			// Nested value (list or map) under the previous key — ignored.
			continue
		}
		if skipIndented {
			skipIndented = false
		}
		colon := strings.Index(ln, ":")
		if colon < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(ln[:colon]))
		val := strings.TrimSpace(ln[colon+1:])
		if val == "" {
			skipIndented = true
			continue
		}
		fm[key] = unquote(val)
	}
	body := strings.Join(lines[end+1:], "\n")
	body = strings.TrimLeft(body, "\r\n")
	return fm, body, true
}

func unquote(s string) string {
	if len(s) >= 2 {
		if s[0] == '"' && s[len(s)-1] == '"' {
			// Double-quoted: honour the common escapes.
			r := strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, "\n", `\t`, "\t")
			return r.Replace(s[1 : len(s)-1])
		}
		if s[0] == '\'' && s[len(s)-1] == '\'' {
			return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
		}
	}
	return s
}

func expandPath(p, home, cwd string) string {
	if p == "" {
		return ""
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") && home != "" {
		return filepath.Join(home, p[2:])
	}
	if !filepath.IsAbs(p) {
		return filepath.Join(cwd, p)
	}
	return filepath.Clean(p)
}

// xmlEscape escapes the three XML-significant characters.
func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

// FormatForPrompt returns the <available_skills> XML block for the system
// prompt, or "" when there are no skills (or all are hidden by
// disable-model-invocation). Only name, description and absolute location are
// included — the body is never injected here; the model reads it on demand.
func FormatForPrompt(skills []Skill) string {
	var b strings.Builder
	n := 0
	for _, s := range skills {
		if s.DisableModelInvocation {
			continue
		}
		if n == 0 {
			b.WriteString("<available_skills>\n")
		}
		n++
		b.WriteString("  <skill>\n")
		b.WriteString("    <name>" + xmlEscape(s.Name) + "</name>\n")
		b.WriteString("    <description>" + xmlEscape(s.Description) + "</description>\n")
		b.WriteString("    <location>" + xmlEscape(s.FilePath) + "</location>\n")
		b.WriteString("  </skill>\n")
	}
	if n == 0 {
		return ""
	}
	b.WriteString("</available_skills>\n")
	b.WriteString(skillsIndexNote)
	return b.String()
}

// Expand renders a /skill:<name> [args] expansion: the <skill name=...
// location=...> block with frontmatter stripped, followed by the args. ok is
// false for an unknown name (the caller passes the input through unchanged).
func Expand(name, args string, skills []Skill) (string, bool) {
	var s *Skill
	for i := range skills {
		if skills[i].Name == name {
			s = &skills[i]
			break
		}
	}
	if s == nil {
		return "", false
	}
	data, err := os.ReadFile(s.FilePath)
	if err != nil {
		return "", false
	}
	_, body, _ := parseFrontmatter(string(data))
	body = strings.TrimRight(body, "\r\n")
	var b strings.Builder
	b.WriteString(`<skill name="` + xmlEscape(s.Name) + `" location="` + xmlEscape(s.FilePath) + `">` + "\n")
	b.WriteString("References are relative to " + s.BaseDir + ".\n\n")
	b.WriteString(body)
	b.WriteString("\n</skill>")
	if a := strings.TrimSpace(args); a != "" {
		b.WriteString("\n\n" + a)
	}
	return b.String(), true
}

// Lookup returns the skill with the given name, if loaded.
func Lookup(name string, skills []Skill) (Skill, bool) {
	for _, s := range skills {
		if s.Name == name {
			return s, true
		}
	}
	return Skill{}, false
}
