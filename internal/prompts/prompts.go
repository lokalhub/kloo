// Package prompts loads Markdown prompt templates — Pi-style "/name" slash
// commands — and expands them with argument substitutions.
//
// A template is a single .md file in a prompts directory: an optional YAML-ish
// frontmatter block (description, argument-hint) and a body. Typing /<name> [args]
// in the TUI substitutes $1, $2, $@, $ARGUMENTS and ${N:-default} in the body and
// submits the result as an ordinary user message. Templates are NOT sent to the
// model until invoked: unlike skills, there is no system-prompt index.
//
// Domain-free: no CLI/TUI/config imports.
package prompts

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Prompt is one loaded template.
type Prompt struct {
	Name         string // command name (the file's base name, no .md)
	Description  string // frontmatter description (shown in the slash menu)
	ArgumentHint string // frontmatter argument-hint (shown after the name in the menu)
	FilePath     string // absolute path to the .md file
	Body         string // template body with frontmatter stripped (not yet expanded)
	Source       string // "user" | "project" | "path"
}

// Diagnostic is a non-fatal warning raised during discovery. One bad template
// must not hide the others.
type Diagnostic struct {
	Path    string
	Message string
	Kind    string // "warning" | "collision"
}

// Options configures Load.
type Options struct {
	Cwd             string   // launch directory; project prompts resolve relative to it
	Home            string   // user home for ~/.kloo/prompts ("" ⇒ os.UserHomeDir)
	PromptPaths     []string // explicit paths (files or dirs) from --prompts / KLOO_PROMPTS / profile
	IncludeDefaults bool     // also scan ~/.kloo/prompts and <cwd>/.kloo/prompts
	// ProjectTrusted permits <cwd>/.kloo/prompts. Default false: a project prompt
	// template becomes a slash command whose body is submitted to the model, so a
	// cloned repository does not get to define commands until the user trusts it
	// (--trust, or the TUI prompt). User templates and explicit --prompts paths
	// are always loaded.
	ProjectTrusted bool
}

const (
	maxTemplateBytes = 64 * 1024 // cap on a single template file read
	maxNameLen       = 64
)

// skipDirs are never scanned for templates.
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "dist": true, "build": true, "out": true,
	"target": true, "vendor": true, "www": true, ".angular": true,
}

// Load discovers templates from the default locations (when IncludeDefaults) and
// then from the explicit PromptPaths, in that order. First name wins; a later
// duplicate emits a "collision" diagnostic. Files whose name is not a valid
// command name are skipped with a warning.
func Load(opts Options) ([]Prompt, []Diagnostic) {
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
		// User beats project: a ~/.kloo/prompts template overrides a same-named
		// project one, mirroring skills.
		if home != "" {
			roots = append(roots, root{filepath.Join(home, ".kloo", "prompts"), "user"})
		}
		if opts.ProjectTrusted {
			roots = append(roots, root{filepath.Join(cwd, ".kloo", "prompts"), "project"})
		}
	}

	seen := map[string]bool{}
	var out []Prompt
	var diags []Diagnostic

	add := func(p Prompt, d []Diagnostic) {
		diags = append(diags, d...)
		if p.Name == "" {
			return
		}
		if seen[p.Name] {
			diags = append(diags, Diagnostic{
				Path:    p.FilePath,
				Message: "prompt name " + p.Name + " collides with an earlier prompt; keeping the first",
				Kind:    "collision",
			})
			return
		}
		seen[p.Name] = true
		out = append(out, p)
	}

	for _, r := range roots {
		if fi, err := os.Stat(r.dir); err != nil || !fi.IsDir() {
			continue
		}
		walkPromptDir(r.dir, r.source, add, &diags)
	}
	for _, p := range opts.PromptPaths {
		p = expandPath(strings.TrimSpace(p), home, cwd)
		if p == "" {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			diags = append(diags, Diagnostic{Path: p, Message: "prompts path not found", Kind: "warning"})
			continue
		}
		if fi.IsDir() {
			walkPromptDir(p, "path", add, &diags)
			continue
		}
		if pr, d, ok := loadPromptFile(p, "path"); ok {
			add(pr, d)
		} else {
			diags = append(diags, d...)
		}
	}
	return out, diags
}

// walkPromptDir scans dir for *.md templates. Subdirectories are not recursed:
// unlike skills, a prompt template is a flat file, and a name like
// "sub/name" is not a valid slash command.
func walkPromptDir(dir, source string, add func(Prompt, []Diagnostic), diags *[]Diagnostic) {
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
		if err != nil || fi.IsDir() {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(name), ".md") {
			continue
		}
		if pr, d, ok := loadPromptFile(full, source); ok {
			add(pr, d)
		} else {
			*diags = append(*diags, d...)
		}
	}
}

// loadPromptFile reads one .md file: its command name is the base name without
// the extension. Frontmatter is optional; description and argument-hint are
// read when present. A body that is empty after stripping frontmatter is still
// loaded (the user asked for that command), but flagged.
func loadPromptFile(path, source string) (Prompt, []Diagnostic, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Prompt{}, nil, false
	}
	if len(data) > maxTemplateBytes {
		data = data[:maxTemplateBytes]
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	base := filepath.Base(abs)
	name := strings.TrimSuffix(base, filepath.Ext(base))
	if !validName(name) {
		return Prompt{}, []Diagnostic{{
			Path:    abs,
			Message: "invalid prompt name " + name + " (lowercase a-z0-9 and -, max 64, no leading/trailing or consecutive hyphens); file skipped",
			Kind:    "warning",
		}}, false
	}
	fm, body, _ := parseFrontmatter(string(data))
	return Prompt{
		Name:         name,
		Description:  strings.TrimSpace(fm["description"]),
		ArgumentHint: strings.TrimSpace(fm["argument-hint"]),
		FilePath:     abs,
		Body:         strings.TrimRight(body, "\r\n"),
		Source:       source,
	}, nil, true
}

// validName enforces the slash-command name rule: lowercase a-z0-9 and '-', at
// most 64 chars, no leading/trailing hyphen and no consecutive hyphens. The same
// rule as skill names, so /<name> is unambiguous in the slash menu.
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
// Supports flat `key: value` lines and single/double quoted values; nested
// blocks (indented lines) are skipped. No frontmatter ⇒ the whole content is
// the body.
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
	for _, raw := range lines[1:end] {
		ln := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(ln) == "" {
			continue
		}
		if strings.HasPrefix(ln, " ") || strings.HasPrefix(ln, "\t") {
			continue // nested value under the previous key — ignored
		}
		colon := strings.Index(ln, ":")
		if colon < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(ln[:colon]))
		val := strings.TrimSpace(ln[colon+1:])
		if val == "" {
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

// SplitArgs splits a command argument string into positional arguments. A run of
// whitespace separates arguments; double quotes group a phrase (\" escapes a
// quote inside); single quotes group literally. Empty input yields nil. This is
// the quoting rule $1/$2 use; $@ keeps the raw argument string.
func SplitArgs(s string) []string {
	var out []string
	var cur strings.Builder
	inTok := false
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
			i++
		case c == '"':
			inTok = true
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				cur.WriteByte(s[i])
				i++
			}
			i++ // closing quote (or past end)
		case c == '\'':
			inTok = true
			i++
			for i < len(s) && s[i] != '\'' {
				cur.WriteByte(s[i])
				i++
			}
			i++
		default:
			inTok = true
			cur.WriteByte(c)
			i++
		}
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out
}

// Expand substitutes the template's argument placeholders with args:
//
//	$1, $2 …      positional argument (empty when not given)
//	$@            the raw argument string, verbatim
//	$ARGUMENTS    the raw argument string, verbatim
//	${1:-default} positional argument, or "default" when absent/empty
//	${@:-default} raw arguments, or "default" when empty
//
// An unknown placeholder ($FOO, $10 with no 10th arg) is left literal so a
// template containing a dollar amount or a shell variable survives unchanged.
// Substitution is a single pass: an argument that itself contains "$1" is not
// expanded again.
func Expand(p Prompt, args string) string {
	return ExpandBody(p.Body, args)
}

// ExpandBody is Expand on a raw template body (the loader has already stripped
// frontmatter from Prompt.Body; exposed for callers that hold the body alone).
func ExpandBody(body, args string) string {
	args = strings.TrimSpace(args)
	pos := SplitArgs(args)
	var b strings.Builder
	for i := 0; i < len(body); {
		if body[i] != '$' {
			b.WriteByte(body[i])
			i++
			continue
		}
		// ${...} form.
		if i+1 < len(body) && body[i+1] == '{' {
			end := strings.IndexByte(body[i+2:], '}')
			if end >= 0 {
				inner := body[i+2 : i+2+end]
				if repl, ok := expandBraced(inner, args, pos); ok {
					b.WriteString(repl)
					i += 2 + end + 1
					continue
				}
			}
			b.WriteByte('$')
			i++
			continue
		}
		// $@ — raw arguments.
		if i+1 < len(body) && body[i+1] == '@' {
			b.WriteString(args)
			i += 2
			continue
		}
		// $ARGUMENTS — raw arguments (word boundary: not followed by an
		// identifier character, so $ARGUMENTSX stays literal).
		if strings.HasPrefix(body[i+1:], "ARGUMENTS") {
			after := i + 1 + len("ARGUMENTS")
			if after >= len(body) || !isIdentChar(body[after]) {
				b.WriteString(args)
				i = after
				continue
			}
		}
		// $N — positional argument (all digits).
		j := i + 1
		for j < len(body) && body[j] >= '0' && body[j] <= '9' {
			j++
		}
		if j > i+1 {
			n := 0
			for _, c := range body[i+1 : j] {
				n = n*10 + int(c-'0')
			}
			if n >= 1 && n <= len(pos) {
				b.WriteString(pos[n-1])
			} else {
				b.WriteString(body[i:j]) // no such argument: leave literal
			}
			i = j
			continue
		}
		b.WriteByte('$')
		i++
	}
	return b.String()
}

// expandBraced handles the inside of ${...}: "N:-default" or "@:-default".
// ok=false leaves the text literal.
func expandBraced(inner, args string, pos []string) (string, bool) {
	key := inner
	def := ""
	hasDef := false
	if idx := strings.Index(inner, ":-"); idx >= 0 {
		key, def, hasDef = inner[:idx], inner[idx+2:], true
	}
	if key == "@" {
		if args != "" || !hasDef {
			return args, true
		}
		return def, true
	}
	n := 0
	if key == "" {
		return "", false
	}
	for _, c := range key {
		if c < '0' || c > '9' {
			return "", false
		}
		n = n*10 + int(c-'0')
	}
	if n < 1 {
		return "", false
	}
	val := ""
	if n <= len(pos) {
		val = pos[n-1]
	}
	if val == "" && hasDef {
		return def, true
	}
	return val, true
}

func isIdentChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

// Lookup returns the template with the given name, if loaded.
func Lookup(name string, prompts []Prompt) (Prompt, bool) {
	for _, p := range prompts {
		if p.Name == name {
			return p, true
		}
	}
	return Prompt{}, false
}

// Sorted returns a copy of prompts sorted by name (the slash menu's order).
func Sorted(prompts []Prompt) []Prompt {
	out := append([]Prompt(nil), prompts...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
