package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func parseEvents(t *testing.T, s string) []Event {
	t.Helper()
	var evs []Event
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("event line is not valid JSON: %v\nline: %q", err, line)
		}
		evs = append(evs, e)
	}
	return evs
}

func TestEventWriterEmitsJSONLSequence(t *testing.T) {
	var buf bytes.Buffer
	w := NewEventWriter(&buf)
	w.SetClock(func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) })

	w.Session("kloo 1.0", "m", "http://e/v1", "fix the test", 8000)
	w.Step(1, 10, 100, 1000)
	w.Message("assistant", "let me look", "thinking")
	w.ToolCall("read_file", map[string]any{"path": "a.go"})
	w.ToolResult("read_file", "package a", "", 0, false, nil)
	w.ToolResult("run_command", "", "boom", 1, false, errors.New("exit 1"))
	w.Retry(1, 2, errors.New("timeout"), 1500*time.Millisecond)
	w.Subagent(3, ReasonSuccess, nil)
	w.Result(EventResult{Reason: "success", Success: true, Steps: 4, Tokens: 200, Elapsed: 1.5})

	evs := parseEvents(t, buf.String())
	wantTypes := []string{"session", "step", "message", "tool_call", "tool_result", "tool_result", "retry", "subagent", "result"}
	if len(evs) != len(wantTypes) {
		t.Fatalf("got %d events, want %d:\n%s", len(evs), len(wantTypes), buf.String())
	}
	for i, want := range wantTypes {
		if evs[i].Type != want {
			t.Errorf("event %d type = %q, want %q", i, evs[i].Type, want)
		}
		if evs[i].Time.IsZero() {
			t.Errorf("event %d has no timestamp", i)
		}
	}
	// Header carries the run identity.
	if evs[0].Model != "m" || evs[0].Endpoint != "http://e/v1" || evs[0].Task != "fix the test" || evs[0].Ctx != 8000 || evs[0].Version != "kloo 1.0" {
		t.Errorf("session header wrong: %+v", evs[0])
	}
	// Step event carries the current step on the following records too.
	if evs[1].Step != 1 || evs[1].MaxSteps != 10 || evs[1].Tokens != 100 || evs[1].MaxTokens != 1000 {
		t.Errorf("step event wrong: %+v", evs[1])
	}
	if evs[2].Role != "assistant" || evs[2].Content != "let me look" || evs[2].Reasoning != "thinking" || evs[2].Step != 1 {
		t.Errorf("message event wrong: %+v", evs[2])
	}
	if evs[3].Tool != "read_file" || evs[3].Args["path"] != "a.go" {
		t.Errorf("tool_call event wrong: %+v", evs[3])
	}
	if evs[4].Output != "package a" || evs[4].Error != "" || evs[4].Exit != 0 {
		t.Errorf("tool_result event wrong: %+v", evs[4])
	}
	if evs[5].Stderr != "boom" || evs[5].Exit != 1 || evs[5].Error != "exit 1" {
		t.Errorf("failed tool_result event wrong: %+v", evs[5])
	}
	if evs[6].Attempt != 1 || evs[6].Max != 2 || evs[6].WaitMS != 1500 || evs[6].Error != "timeout" {
		t.Errorf("retry event wrong: %+v", evs[6])
	}
	if evs[7].Steps != 3 || evs[7].Reason != "success" {
		t.Errorf("subagent event wrong: %+v", evs[7])
	}
	if evs[8].Result == nil || evs[8].Result.Reason != "success" || !evs[8].Result.Success || evs[8].Result.Tokens != 200 {
		t.Errorf("result event wrong: %+v", evs[8].Result)
	}
}

func TestEventWriterNilIsNoop(t *testing.T) {
	var w *EventWriter
	// Every helper must tolerate a nil receiver: callers wire hooks that guard
	// with `if events != nil`, but a missed guard must not panic a run.
	w.Session("v", "m", "e", "t", 1)
	w.Message("assistant", "x", "")
	w.Step(1, 1, 1, 1)
	w.ToolCall("t", nil)
	w.ToolResult("t", "", "", 0, false, nil)
	w.Retry(1, 1, nil, 0)
	w.Subagent(1, ReasonSuccess, nil)
	w.Result(EventResult{})
}

func TestEventWriterNilOutIsNoop(t *testing.T) {
	w := NewEventWriter(nil)
	w.Session("v", "m", "e", "t", 1)
	w.Result(EventResult{Reason: "x"})
}

// The event stream must be valid JSONL with no blank or partial lines even when
// the content contains newlines and quotes.
func TestEventWriterEscapesMultilineContent(t *testing.T) {
	var buf bytes.Buffer
	w := NewEventWriter(&buf)
	w.Message("assistant", "line one\nline \"two\"\n", "")
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("multiline content split into %d lines, want 1:\n%s", len(lines), buf.String())
	}
	evs := parseEvents(t, buf.String())
	if evs[0].Content != "line one\nline \"two\"\n" {
		t.Errorf("content round-trip wrong: %q", evs[0].Content)
	}
}
