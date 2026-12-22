package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/llm/llmtest"
)

// The skill INDEX (name/description/location) is concatenated into Loop.System by
// the CLI, exactly like AGENTS.md. This pins the invariant from PLAN.md: the index
// is rebuilt into message 0 every turn, so compaction never drops it — and it is
// never in the conversation, where compaction could reach it. A skill BODY loaded
// by the model via read_file is ordinary conversation and may be summarised; that
// is the intended difference.
func TestSkillIndexSurvivesCompaction(t *testing.T) {
	// The structural fold is what this pins; an ambient KLOO_PI_COMPACT=1 in the
	// developer's shell would switch the trigger to Pi's reserve-token model and
	// the run would never compact here (same reason compaction_test.go pins it).
	t.Setenv("KLOO_PI_COMPACT", "")
	const marker = "<available_skills>"
	const nFiles = 14
	root := bigRepo(t, nFiles, 3200)
	srv := llmtest.Sequence(t, dodScript(t, nFiles)...)
	loop := dodLoop(t, root, srv, NewWorkingMemory())
	loop.System = "you are kloo, fix the failing check\n\n<available_skills>\n  <skill>\n    <name>pdf-tools</name>\n    <description>Extract text from PDFs.</description>\n    <location>/abs/pdf-tools/SKILL.md</location>\n  </skill>\n</available_skills>"

	rep, err := loop.Run(context.Background(), "make the failing check pass by reading the files first")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Compactions == 0 {
		t.Fatalf("the run never compacted, so this proves nothing about compaction (%s)", rep.String())
	}

	reqs := srv.Requests()
	var turns, withMarker, inSystem, inConversation int
	for _, raw := range reqs {
		if len(raw) == 0 {
			continue // the bodyless /models catalog probe
		}
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("unmarshal request: %v", err)
		}
		turns++
		for _, m := range body.Messages {
			if !strings.Contains(m.Content, marker) {
				continue
			}
			withMarker++
			if m.Role == "system" {
				inSystem++
			} else {
				inConversation++
			}
			break
		}
	}
	if turns == 0 {
		t.Fatal("captured no model calls")
	}
	if withMarker != turns {
		t.Errorf("skill index present in %d of %d turns, want all of them (%d compactions)",
			withMarker, turns, rep.Compactions)
	}
	if inSystem != turns {
		t.Errorf("skill index carried outside the system message on %d turns — it belongs in the "+
			"stable prefix, or compaction can reach it", turns-inSystem)
	}
	if inConversation != 0 {
		t.Errorf("skill index appeared in the conversation on %d turns — it must live in System only", inConversation)
	}
	t.Logf("%d turns, %d compactions, skill index in the system block on all %d", turns, rep.Compactions, inSystem)
}
