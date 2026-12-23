package tui

import "testing"

func TestOSC52Seq(t *testing.T) {
	// base64("hi") == "aGk="; the escape is ESC ] 52 ; c ; <b64> BEL.
	if got, want := osc52Seq("hi"), "\x1b]52;c;aGk=\a"; got != want {
		t.Errorf("osc52Seq = %q, want %q", got, want)
	}
}

func TestLastAssistantText(t *testing.T) {
	m := newSized()
	if got := m.lastAssistantText(); got != "" {
		t.Errorf("empty transcript should yield %q, got %q", "", got)
	}
	// Last assistant reply is returned, with tool-call JSON stripped (as displayed).
	m.transcript = append(m.transcript,
		userItem{text: "hi"},
		assistantItem{content: "first reply"},
		assistantItem{content: `second reply {"name":"read","arguments":{"path":"x"}}`},
	)
	if got := m.lastAssistantText(); got != "second reply" {
		t.Errorf("lastAssistantText = %q, want %q", got, "second reply")
	}
}

// The slash command is the twin of Ctrl+Y: same lastAssistantText source and the
// same copyToClipboard OSC 52 path, so the two can never diverge.
func TestSlashCopyCopiesLastAssistantReply(t *testing.T) {
	m := newSized()
	m.transcript = append(m.transcript,
		userItem{text: "hi"},
		assistantItem{content: "first reply"},
		assistantItem{content: "second reply"},
	)
	tm, cmd := m.runSlash("/copy")
	m = tm.(Model)
	if cmd == nil {
		t.Fatal("slash copy returned no command; expected the clipboard write")
	}
	msg := cmd()
	got, ok := msg.(clipboardMsg)
	if !ok {
		t.Fatalf("slash copy command produced %T, want clipboardMsg", msg)
	}
	if got.chars != len("second reply") {
		t.Errorf("slash copy copied %d chars, want %d (the last assistant reply)", got.chars, len("second reply"))
	}
	// Applying the clipboard message reports the copy, same as Ctrl+Y.
	m = apply(m, got)
	if txt := m.transcript[len(m.transcript)-1].(infoItem).text; txt != "copied 12 chars to clipboard" {
		t.Errorf("clipboard notice = %q, want %q", txt, "copied 12 chars to clipboard")
	}
}

// With no assistant reply yet, the command says so and issues no clipboard write.
func TestSlashCopyNothingToCopy(t *testing.T) {
	tm, cmd := newSized().runSlash("/copy")
	m := tm.(Model)
	if cmd != nil {
		t.Fatal("slash copy with nothing to copy must not write to the clipboard")
	}
	if txt := m.transcript[len(m.transcript)-1].(infoItem).text; txt != "nothing to copy yet" {
		t.Errorf("notice = %q, want %q", txt, "nothing to copy yet")
	}
}

// The command is listed in the slash menu as a no-arg command.
func TestSlashCopyInMenu(t *testing.T) {
	for _, c := range slashCommands {
		if c.name == "/copy" {
			if !c.noArg {
				t.Error("/copy should be a no-arg command (Enter executes it)")
			}
			return
		}
	}
	t.Fatal("/copy missing from slashCommands menu")
}
