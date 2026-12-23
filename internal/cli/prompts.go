package cli

import (
	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/prompts"
)

// loadPrompts discovers prompt templates for a run: ~/.kloo/prompts and
// <cwd>/.kloo/prompts plus the explicit cfg.Prompts paths. Shared by the TUI
// (slash commands + slash menu) and doctor.
func loadPrompts(cwd string, cfg config.Config) ([]prompts.Prompt, []prompts.Diagnostic) {
	return prompts.Load(prompts.Options{
		Cwd:             cwd,
		PromptPaths:     cfg.Prompts,
		IncludeDefaults: true,
		ProjectTrusted:  projectTrusted(cwd, cfg),
	})
}
