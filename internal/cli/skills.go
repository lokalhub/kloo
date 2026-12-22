package cli

import (
	"strings"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/skills"
)

// skillsIndexBudgetBytes caps the <available_skills> index pinned in the system
// prompt. The index is re-sent on EVERY turn and never compacted, so it is a
// fixed small slice (4 KiB) regardless of the window — name+description+path per
// skill is ~150 bytes, so ~25 skills fit before truncation.
const skillsIndexBudgetBytes = 4 * 1024

// loadSkills discovers skills for a run: the default locations plus the explicit
// cfg.Skills paths. Shared by skillsInstructions and the TUI /skills command so
// both see the same set.
func loadSkills(cwd string, cfg config.Config) ([]skills.Skill, []skills.Diagnostic) {
	return skills.Load(skills.Options{
		Cwd:             cwd,
		SkillPaths:      cfg.Skills,
		IncludeDefaults: true,
	})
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
