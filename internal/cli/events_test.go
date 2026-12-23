package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/llm/llmtest"
)

// runEventsHeadless drives a real headless run in a temp workspace with
// Events enabled, returning the raw stdout (the JSONL stream) and the run error.
func runEventsHeadless(t *testing.T, script ...llmtest.Mock) (string, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "answer.txt"), []byte("wrong\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	srv := llmtest.Sequence(t, script...)
	cfg := config.Config{
		Endpoint: srv.URL + "/v1", Model: "test-model", ToolFormat: config.DefaultToolFormat,
		MaxSteps: 10, ChurnRounds: 10, MaxContextTokens: 8000, MaxTokens: 200000, MaxWallClockSeconds: 600,
		Events: true,
	}
	var out strings.Builder
	err := defaultRunHeadless(cfg, "write the answer", "true", lintOpts{}, &out)
	return out.String(), err
}

// streamEvents parses a JSONL stream into Event records, failing on any line
// that is not a complete JSON object — the core contract of --events: every
// line is one event, and no prose line is interleaved.
func streamEvents(t *testing.T, out string) []agent.Event {
	t.Helper()
	var evs []agent.Event
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e agent.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("line %d is not a JSON event: %v\nline: %q", i+1, err, line)
		}
		if e.Type == "" {
			t.Fatalf("line %d has no type: %q", i+1, line)
		}
		evs = append(evs, e)
	}
	return evs
}

func TestHeadlessEventsEmitsJSONLStream(t *testing.T) {
	// Turn 1: the model writes the file; turn 2: verify is green, the run ends.
	out, err := runEventsHeadless(t,
		llmtest.Mock{Body: writeAnswerStream(t, "right\n"), SSE: true},
		llmtest.Mock{Body: finishStream(t, "all done"), SSE: true},
	)
	if err != nil {
		t.Fatalf("headless events run failed: %v\n%s", err, out)
	}

	evs := streamEvents(t, out)
	if len(evs) < 4 {
		t.Fatalf("expected at least session/step/message/tool/result events, got %d:\n%s", len(evs), out)
	}
	if evs[0].Type != "session" {
		t.Fatalf("first event must be the session header, got %q", evs[0].Type)
	}
	if evs[0].Model != "test-model" || evs[0].Task != "write the answer" || evs[0].Ctx != 8000 {
		t.Errorf("session header wrong: %+v", evs[0])
	}
	last := evs[len(evs)-1]
	if last.Type != "result" || last.Result == nil {
		t.Fatalf("last event must be the result, got %+v", last)
	}
	if last.Result.Reason != string(agent.ReasonSuccess) || !last.Result.Success {
		t.Errorf("result event wrong: %+v", last.Result)
	}

	// Every type the run should have produced is present, in a plausible order.
	seen := map[string]int{}
	for _, e := range evs {
		seen[e.Type]++
	}
	for _, want := range []string{"session", "step", "message", "tool_call", "tool_result", "result"} {
		if seen[want] == 0 {
			t.Errorf("stream missing %q events:\n%s", want, out)
		}
	}
	// The assistant message event carries the settled turn content.
	var gotAssistant bool
	for _, e := range evs {
		if e.Type == "message" && e.Role == "assistant" && strings.Contains(e.Content, "done") {
			gotAssistant = true
		}
	}
	if !gotAssistant {
		t.Errorf("no assistant message event carrying the final reply:\n%s", out)
	}
	// tool_call precedes tool_result for the write.
	var callIdx, resultIdx = -1, -1
	for i, e := range evs {
		if e.Type == "tool_call" && e.Tool == "write_file" && callIdx == -1 {
			callIdx = i
		}
		if e.Type == "tool_result" && e.Tool == "write_file" && resultIdx == -1 {
			resultIdx = i
		}
	}
	if callIdx == -1 || resultIdx == -1 || resultIdx < callIdx {
		t.Errorf("tool_call (%d) must precede tool_result (%d):\n%s", callIdx, resultIdx, out)
	}
}

// TestHeadlessEventsAndJSONCoexist pins the documented independence of --events
// and --json: the JSONL event stream AND the KLOO_RESULT_JSON summary line both
// reach stdout (the summary is NOT swallowed by the event stream's io.Discard).
// Tester FAILED PR-017 on this: printRunSummaryJSON wrote to the discarded out.
func TestHeadlessEventsAndJSONCoexist(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "answer.txt"), []byte("wrong\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: writeAnswerStream(t, "right\n"), SSE: true},
		llmtest.Mock{Body: finishStream(t, "all done"), SSE: true},
	)
	cfg := config.Config{
		Endpoint: srv.URL + "/v1", Model: "test-model", ToolFormat: config.DefaultToolFormat,
		MaxSteps: 10, ChurnRounds: 10, MaxContextTokens: 8000, MaxTokens: 200000, MaxWallClockSeconds: 600,
		Events: true, JSONSummary: true,
	}
	var out strings.Builder
	if err := defaultRunHeadless(cfg, "write the answer", "true", lintOpts{}, &out); err != nil {
		t.Fatalf("headless events+json run failed: %v\n%s", err, out.String())
	}
	got := out.String()

	// Every non-summary line is a JSON event, and the summary line is present.
	var summaryLine string
	for _, line := range strings.Split(got, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		if strings.HasPrefix(trim, "KLOO_RESULT_JSON ") {
			summaryLine = strings.TrimPrefix(trim, "KLOO_RESULT_JSON ")
			continue
		}
		var e agent.Event
		if err := json.Unmarshal([]byte(trim), &e); err != nil || e.Type == "" {
			t.Fatalf("unexpected non-event line in --events --json output: %q", trim)
		}
	}
	if summaryLine == "" {
		t.Fatalf("--events dropped the KLOO_RESULT_JSON line (--events and --json must be independent):\n%s", got)
	}
	var s runSummary
	if err := json.Unmarshal([]byte(summaryLine), &s); err != nil {
		t.Fatalf("KLOO_RESULT_JSON invalid: %v\n%s", err, summaryLine)
	}
	if s.Model != "test-model" || !s.Success || s.Reason != string(agent.ReasonSuccess) {
		t.Fatalf("summary line wrong: %+v", s)
	}
	// The result event is still present too (strip the summary line first).
	var eventOnly strings.Builder
	for _, line := range strings.Split(got, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "KLOO_RESULT_JSON ") {
			eventOnly.WriteString(line + "\n")
		}
	}
	evs := streamEvents(t, eventOnly.String())
	last := evs[len(evs)-1]
	if last.Type != "result" || last.Result == nil || !last.Result.Success {
		t.Fatalf("result event wrong with --json on: %+v", last)
	}
}

// Without --events the output is the human log — no JSON event lines.
func TestHeadlessWithoutEventsKeepsHumanOutput(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "answer.txt"), []byte("wrong\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	srv := llmtest.Sequence(t,
		llmtest.Mock{Body: writeAnswerStream(t, "right\n"), SSE: true},
		llmtest.Mock{Body: finishStream(t, "all done"), SSE: true},
	)
	cfg := config.Config{
		Endpoint: srv.URL + "/v1", Model: "test-model", ToolFormat: config.DefaultToolFormat,
		MaxSteps: 10, ChurnRounds: 10, MaxContextTokens: 8000, MaxTokens: 200000, MaxWallClockSeconds: 600,
	}
	var out strings.Builder
	if err := defaultRunHeadless(cfg, "write the answer", "true", lintOpts{}, &out); err != nil {
		t.Fatalf("headless run failed: %v\n%s", err, out.String())
	}
	got := out.String()
	if !strings.Contains(got, "kloo task run") || !strings.Contains(got, "run stopped") {
		t.Errorf("human output missing its lines:\n%s", got)
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), `{"type":"`) {
			t.Errorf("event line leaked into the human log: %q", line)
		}
	}
}

// --events must not leave the human startup/step/report lines in the stream,
// whatever the run's verdict.
func TestHeadlessEventsInterleavesNoProse(t *testing.T) {
	out, _ := runEventsHeadless(t,
		llmtest.Mock{Body: writeAnswerStream(t, "right\n"), SSE: true},
		llmtest.Mock{Body: finishStream(t, "all done"), SSE: true},
	)
	// Whatever the verdict, every non-empty line is an event.
	streamEvents(t, out)
	for _, bad := range []string{"kloo task run", "── step", "run stopped", "  → ", "task:"} {
		if strings.Contains(out, bad) {
			t.Errorf("human log line %q leaked into the event stream:\n%s", bad, out)
		}
	}
}

// eventResult flattens the summary the same way --json does, so a stream
// consumer and a KLOO_RESULT_JSON consumer see the same verdict.
func TestEventResultMirrorsRunSummary(t *testing.T) {
	rep := &agent.Report{Reason: agent.ReasonSuccess, Steps: 3, TokensUsed: 120, Summary: "all done"}
	s := buildRunSummary(config.Config{Model: "m", Endpoint: "http://e/v1", MaxContextTokens: 100}, "", rep, 2e9, nil)
	r := eventResult(s, rep)
	if r.Reason != "success" || !r.Success || r.Steps != 3 || r.Tokens != 120 || r.Elapsed != 2 || r.Summary != "all done" {
		t.Fatalf("event result wrong: %+v", r)
	}
	if r.FailureCode != s.FailureCode || r.Error != s.Error {
		t.Fatalf("event result disagrees with summary: %+v vs %+v", r, s)
	}
}

// The CLI flag path: --events and --mode json both reach config.Events, and
// --mode auto|manual leaves it off.
func TestEventsFlagWiring(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"--events", []string{"--events", "task"}, true},
		{"--mode json", []string{"--mode", "json", "task"}, true},
		{"--mode auto", []string{"--mode", "auto", "task"}, false},
		{"--mode manual", []string{"--mode", "manual", "task"}, false},
		{"default", []string{"task"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got config.Config
			_, _, err := runCmd(t, Deps{
				RunHeadless: func(cfg config.Config, task, verifyCmd string, lint lintOpts, out io.Writer) error {
					got = cfg
					return nil
				},
			}, append([]string{"--endpoint", "http://host:9000/v1"}, tc.args...)...)
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if got.Events != tc.want {
				t.Errorf("cfg.Events = %v, want %v (args %v)", got.Events, tc.want, tc.args)
			}
		})
	}
}

// finishStream scripts a streaming finish tool call (the model declaring done).
func finishStream(t *testing.T, summary string) string {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"summary": summary})
	chunk := func(v any) string {
		b, _ := json.Marshal(v)
		return "data: " + string(b) + "\n\n"
	}
	call := chunk(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
		"role": "assistant", "content": summary, "tool_calls": []any{map[string]any{"index": 0, "id": "c2", "type": "function",
			"function": map[string]any{"name": "finish", "arguments": string(args)}}},
	}, "finish_reason": nil}}})
	done := chunk(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
		"usage": map[string]any{"total_tokens": 40}})
	return call + done + "data: [DONE]\n\n"
}
