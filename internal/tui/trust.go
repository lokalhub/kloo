package tui

import (
	tea "github.com/charmbracelet/bubbletea"
)

// Project trust (Pi parity): project-level skills and prompt templates — text a
// cloned repository can put in the model's context or turn into a slash command
// — are not loaded until the user trusts the project. The CLI resolves the
// decision at launch (--trust, KLOO_TRUST_PROJECT, or ~/.kloo/settings.json) and
// hands the TUI one of the TrustState values below; when the project is
// untrusted but has project resources, the TUI asks once, here, in the
// transcript: "trust this project? [y/n]". y saves the directory to
// ~/.kloo/settings.json (Config.TrustProject) and tells the user to /reload; n
// leaves it untrusted for the session.
const (
	// TrustStateUntrusted: the project has skills/prompts that were withheld
	// because the project is not trusted. The TUI shows the y/n prompt.
	TrustStateUntrusted = "untrusted"
	// TrustStateTrusted: the project is trusted and has project resources; a
	// one-line notice names what was loaded.
	TrustStateTrusted = "trusted"
)

// trustPromptState is the pending trust question (trust.go).
type trustPromptState struct {
	cwd     string
	respond func(bool) (string, error) // saves the decision; returns the saved path
}

// trustPromptItem is the transcript line asking the trust question.
type trustPromptItem struct {
	cwd string
}

func (i trustPromptItem) render(width int) string {
	return wrapLines("trust this project? project skills and prompt templates in "+i.cwd+
		" were not loaded.\n  [y] trust and save to ~/.kloo/settings.json   [n] keep them unloaded", width)
}

// startTrustPrompt shows the trust question and records the responder.
func (m Model) startTrustPrompt(cwd string, respond func(bool) (string, error)) Model {
	m = m.appendItem(trustPromptItem{cwd: cwd})
	m.trustPrompt = &trustPromptState{cwd: cwd, respond: respond}
	return m
}

// handleTrustPromptKey consumes y/n while the trust prompt is pending. Unlike
// the approve-each confirm (which blocks a run), this is a pure UI decision: y
// persists the trust through the responder and points the user at /reload.
func (m Model) handleTrustPromptKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y", "Y":
		st := m.trustPrompt
		m.trustPrompt = nil
		if st == nil {
			return m, nil
		}
		if st.respond == nil {
			return m.appendItem(infoItem{text: "project trusted — run /reload to load its skills and prompts"}), nil
		}
		path, err := st.respond(true)
		if err != nil {
			return m.appendItem(infoItem{text: "could not save project trust: " + oneLineErr(err) + " — use --trust for this run"}), nil
		}
		return m.appendItem(infoItem{text: "project trusted (" + path + ") — run /reload to load its skills and prompts"}), nil
	case "n", "N":
		st := m.trustPrompt
		m.trustPrompt = nil
		if st != nil && st.respond != nil {
			_, _ = st.respond(false)
		}
		return m.appendItem(infoItem{text: "project left untrusted — project skills and prompts stay unloaded (use --trust or `kloo trust` later)"}), nil
	}
	// Ignore other keys while the trust question is pending.
	return m, nil
}
