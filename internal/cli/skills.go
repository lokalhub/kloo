package cli

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/skills"
	"github.com/lokalhub/kloo/internal/trust"
)

// skillsIndexBudgetBytes caps the <available_skills> index pinned in the system
// prompt. The index is re-sent on EVERY turn and never compacted, so it is a
// fixed small slice (4 KiB) regardless of the window — name+description+path per
// skill is ~150 bytes, so ~25 skills fit before truncation.
const skillsIndexBudgetBytes = 4 * 1024

// loadSkills discovers skills for a run: the default locations plus the explicit
// cfg.Skills paths. Shared by skillsInstructions and the TUI /skills command so
// both see the same set. Project skills (<cwd>/.kloo/skills, .agents/skills) load
// only when the project is trusted.
func loadSkills(cwd string, cfg config.Config) ([]skills.Skill, []skills.Diagnostic) {
	trusted := projectTrusted(cwd, cfg)
	return skills.Load(skills.Options{
		Cwd:             cwd,
		SkillPaths:      cfg.Skills,
		IncludeDefaults: true,
		ProjectTrusted:  trusted,
	})
}

// projectTrusted reports whether the project at cwd may contribute project
// resources (skills, prompt templates) for this run. cfg.TrustProject (--trust /
// KLOO_TRUST_PROJECT) wins; otherwise the saved list in ~/.kloo/settings.json
// decides. A malformed settings file means "not trusted" — the caller surfaces
// the parse error (doctor, TUI notice) rather than silently trusting.
func projectTrusted(cwd string, cfg config.Config) bool {
	if cfg.TrustProject {
		return true
	}
	ok, _ := trust.Trusted("", cwd)
	return ok
}

// projectTrustSource names where the trust decision for cwd came from, for
// doctor: "flag" (--trust), "env" (KLOO_TRUST_PROJECT), "settings"
// (~/.kloo/settings.json), or "untrusted". cfg.TrustSource carries the flag/env
// rung; a false cfg.TrustProject falls through to the saved list.
func projectTrustSource(cwd string, cfg config.Config) string {
	if cfg.TrustProject {
		if cfg.TrustSource != "" {
			return cfg.TrustSource
		}
		return "flag"
	}
	if projectTrusted(cwd, cfg) {
		return "settings"
	}
	return "untrusted"
}

// persistProjectTrust saves cwd to the trusted list when this run was started
// with --trust / KLOO_TRUST_PROJECT. The help and docs promise the flag
// "remembers the directory in ~/.kloo/settings.json", so the entry paths call
// this once before dispatch; later runs from the same project (or any
// subdirectory) are trusted without the flag. Called only when cfg.TrustProject
// is true: an untrusted run never touches the settings file.
//
// A save failure is logged and the run continues — --trust still loads the
// project's resources for this run even if the settings file cannot be written.
func persistProjectTrust(cwd string, cfg config.Config, logf func(string, ...any)) {
	if !cfg.TrustProject {
		return
	}
	if _, err := trust.Trust("", cwd); err != nil {
		logIf(logf, "trust: could not save project trust to ~/.kloo/settings.json: %v", err)
	}
}

// projectHasResources reports whether the project at cwd contains any project
// skills or prompt templates — the things a trust decision gates. Used to decide
// whether a trust prompt/notice is worth showing at all: a project with no
// project resources looks identical whether trusted or not.
func projectHasResources(cwd string) bool {
	if hasFiles(filepath.Join(cwd, ".kloo", "skills")) {
		return true
	}
	if hasFiles(filepath.Join(cwd, ".kloo", "prompts")) {
		return true
	}
	for _, d := range ancestorAgentsDirsCLI(cwd) {
		if hasFiles(d) {
			return true
		}
	}
	return false
}

// ancestorAgentsDirsCLI mirrors skills.ancestorAgentsDirs for the trust check:
// <dir>/.agents/skills from cwd up to and including the repo root (or the
// filesystem root when there is no .git above).
func ancestorAgentsDirsCLI(cwd string) []string {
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

// hasFiles reports whether dir exists and holds at least one non-hidden entry.
func hasFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			return true
		}
	}
	return false
}

// trustProject saves cwd to the trusted list in ~/.kloo/settings.json. Returns
// the normalised key written.
func trustProject(cwd string) (string, error) {
	return trust.Trust("", cwd)
}

// skillsInstructions returns the system-prompt section advertising the loaded
// skills as an <available_skills> XML block, or "" when there are none — so with
// no skills anywhere the prompt is byte-identical to before. Modelled on
// agentsInstructions: logged, budget-capped, static for the session (placed after
// AGENTS.md and before anything volatile, so it stays in the cacheable prefix).
func skillsInstructions(cwd string, cfg config.Config, logf func(string, ...any)) string {
	loaded, diags := loadSkills(cwd, cfg)
	return skillsSection(loaded, diags, logf)
}

// loggedSkillsInstructions is skillsInstructions for a caller that ALREADY loaded
// the skills (the TUI hands the same set to the /skills command), so discovery
// runs once and both views agree.
func loggedSkillsInstructions(cwd string, cfg config.Config, loaded []skills.Skill, diags []skills.Diagnostic, logf func(string, ...any)) string {
	return skillsSection(loaded, diags, logf)
}

func skillsSection(loaded []skills.Skill, diags []skills.Diagnostic, logf func(string, ...any)) string {
	for _, d := range diags {
		logIf(logf, "skills: %s: %s", d.Kind, d.Message)
	}
	if len(loaded) == 0 {
		return ""
	}
	for _, s := range loaded {
		if s.DisableModelInvocation {
			logIf(logf, "skills: loaded %s — %s (disable-model-invocation; /skill:%s only)", s.Name, s.Description, s.Name)
			continue
		}
		logIf(logf, "skills: loaded %s — %s (%s)", s.Name, s.Description, s.FilePath)
	}
	block := skills.FormatForPrompt(loaded)
	if block == "" { // all skills hidden by disable-model-invocation
		return ""
	}
	if len(block) > skillsIndexBudgetBytes {
		block = block[:skillsIndexBudgetBytes] + "\n…[truncated]"
		logIf(logf, "skills: index truncated at %d bytes — raise the cap or shorten descriptions", skillsIndexBudgetBytes)
	}
	return "\n\n" + strings.TrimSpace(block) + "\n"
}

// skillReadDirs returns the directories of loaded skills that live OUTSIDE the
// workspace jail — a user skill in ~/.kloo/skills or a --skills path — so the
// workspace can allow READ-ONLY resolution into them. The <available_skills>
// index advertises each skill's absolute location and tells the model to load
// it with read_file; without this the jail rejected that read with
// "path escapes workspace root" and the model fell back to `cat` via the shell.
//
// Only each skill's own directory (BaseDir, and a standalone skill file's
// directory) is returned; the workspace drops entries already inside the jail.
// Write/edit tools never consult this list.
func skillReadDirs(loaded []skills.Skill) []string {
	dirs := make([]string, 0, len(loaded))
	for _, s := range loaded {
		if s.BaseDir != "" {
			dirs = append(dirs, s.BaseDir)
		}
	}
	return dirs
}

// skillsCount is the SkillsLoaded counter for agent.Report: how many skills were
// advertised in the system prompt (hidden ones excluded).
func skillsCount(skills []skills.Skill) int {
	n := 0
	for _, s := range skills {
		if !s.DisableModelInvocation {
			n++
		}
	}
	return n
}
