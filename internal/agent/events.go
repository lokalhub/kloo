package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// Event is one line of the machine-readable event stream (--events / --mode json).
// The stream is JSONL: a session header line, then per-turn / per-tool /
// per-message events, then a final result line. A consumer reads lines
// independently — no line depends on state from another.
//
// The stream is a VIEW of the loop's existing hooks, not a second loop: every
// event is emitted from a hook the TUI already uses, so the two cannot drift.
// Like those hooks, events are observational only and never change a decision.
type Event struct {
	// Type is the stable event name: session | step | message | tool_call |
	// tool_result | retry | subagent | result. Consumers switch on it.
	Type string `json:"type"`
	// Time is the wall-clock time the event was emitted (RFC3339Nano, UTC).
	Time time.Time `json:"time"`
	// Step is the 1-based loop step the event belongs to (0 when not per-step,
	// e.g. the session header).
	Step int `json:"step,omitempty"`

	// Session header (Type "session").
	Version  string `json:"version,omitempty"`
	Model    string `json:"model,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Task     string `json:"task,omitempty"`
	Ctx      int    `json:"ctx,omitempty"`

	// Message events (Type "message"): role is "assistant" | "user" | "tool".
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
	// Reasoning is the thinking model's chain of thought when the backend
	// exposes it separately (never folded into content).
	Reasoning string `json:"reasoning,omitempty"`

	// Step progress (Type "step"). Steps is the delegated child's step count
	// on a "subagent" event.
	Steps     int `json:"steps,omitempty"`
	MaxSteps  int `json:"max_steps,omitempty"`
	Tokens    int `json:"tokens,omitempty"`
	MaxTokens int `json:"max_tokens,omitempty"`

	// Tool events (Types "tool_call" and "tool_result").
	Tool     string         `json:"tool,omitempty"`
	Args     map[string]any `json:"args,omitempty"`
	Output   string         `json:"output,omitempty"`
	Stderr   string         `json:"stderr,omitempty"`
	Exit     int            `json:"exit_code,omitempty"`
	TimedOut bool           `json:"timed_out,omitempty"`
	Error    string         `json:"error,omitempty"`

	// Retry events (Type "retry").
	Attempt int `json:"attempt,omitempty"`
	Max     int `json:"max_retries,omitempty"`
	WaitMS  int `json:"wait_ms,omitempty"`

	// Subagent events (Type "subagent").
	Reason string `json:"reason,omitempty"`

	// Result (Type "result"): the run summary, flattened under its own key so
	// the result event is self-contained and does not collide with the fields
	// above.
	Result *EventResult `json:"result,omitempty"`
}

// EventResult is the terminal result payload carried by the "result" event.
type EventResult struct {
	Reason      string  `json:"reason"`
	Success     bool    `json:"success"`
	Steps       int     `json:"steps"`
	Tokens      int     `json:"tokens"`
	Elapsed     float64 `json:"elapsed_seconds"`
	Summary     string  `json:"summary,omitempty"`
	FailureCode string  `json:"failure_code,omitempty"`
	Error       string  `json:"error,omitempty"`
}

// EventWriter emits Event records as JSONL to an io.Writer. Each Emit writes
// one complete line and is safe to call from any goroutine.
type EventWriter struct {
	out   io.Writer
	mu    chan struct{} // 1-buffered lock; a channel so no sync import churn
	clock func() time.Time
	step  int
}

// NewEventWriter returns a JSONL event writer over out. A nil clock means
// time.Now. The caller owns out and must not interleave other writes while the
// stream is active.
func NewEventWriter(out io.Writer) *EventWriter {
	mu := make(chan struct{}, 1)
	mu <- struct{}{}
	return &EventWriter{out: out, mu: mu, clock: time.Now}
}

// SetClock overrides the timestamp source (tests).
func (w *EventWriter) SetClock(fn func() time.Time) {
	if w != nil && fn != nil {
		w.clock = fn
	}
}

// SetStep records the current loop step for subsequent events.
func (w *EventWriter) SetStep(step int) {
	if w != nil {
		w.step = step
	}
}

// Emit writes one event, filling in the time and the current step when the
// caller left them zero. A marshal or write error is swallowed: an event
// stream must never end a run.
func (w *EventWriter) Emit(e Event) {
	if w == nil || w.out == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = w.clock().UTC()
	}
	if e.Step == 0 {
		e.Step = w.step
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	<-w.mu
	defer func() { w.mu <- struct{}{} }()
	_, _ = w.out.Write(append(b, '\n'))
}

// Session emits the stream header line.
func (w *EventWriter) Session(version, model, endpoint, task string, ctxTokens int) {
	w.Emit(Event{Type: "session", Version: version, Model: model, Endpoint: endpoint, Task: task, Ctx: ctxTokens})
}

// Message emits an assistant or user message event.
func (w *EventWriter) Message(role, content, reasoning string) {
	w.Emit(Event{Type: "message", Role: role, Content: content, Reasoning: reasoning})
}

// Step emits a per-turn progress snapshot.
func (w *EventWriter) Step(step, maxSteps, tokens, maxTokens int) {
	if w == nil {
		return
	}
	w.step = step
	w.Emit(Event{Type: "step", Step: step, MaxSteps: maxSteps, Tokens: tokens, MaxTokens: maxTokens})
}

// ToolCall emits the assistant's tool call before dispatch.
func (w *EventWriter) ToolCall(name string, args map[string]any) {
	w.Emit(Event{Type: "tool_call", Tool: name, Args: args})
}

// ToolResult emits the outcome of a dispatched tool call. A non-zero exit or a
// timeout is a failure of the call even when the tool returned no Go error
// (run_command captures a non-zero exit in Result, not in err), so it sets
// Error too — otherwise a failed command is indistinguishable from a clean one.
func (w *EventWriter) ToolResult(name, output, stderr string, exitCode int, timedOut bool, err error) {
	e := Event{Type: "tool_result", Tool: name, Output: output, Stderr: stderr, Exit: exitCode, TimedOut: timedOut}
	switch {
	case err != nil:
		e.Error = err.Error()
	case timedOut:
		e.Error = "tool timed out"
	case exitCode != 0:
		e.Error = fmt.Sprintf("exit code %d", exitCode)
	}
	w.Emit(e)
}

// Retry emits a transient model-call retry notice.
func (w *EventWriter) Retry(attempt, max int, err error, wait time.Duration) {
	e := Event{Type: "retry", Attempt: attempt, Max: max, WaitMS: int(wait / time.Millisecond)}
	if err != nil {
		e.Error = err.Error()
	}
	w.Emit(e)
}

// Subagent emits a delegated child's completion.
func (w *EventWriter) Subagent(steps int, reason Reason, err error) {
	e := Event{Type: "subagent", Steps: steps, Reason: string(reason)}
	if err != nil {
		e.Error = err.Error()
	}
	w.Emit(e)
}

// Result emits the terminal result line. Always the last line of the stream.
func (w *EventWriter) Result(r EventResult) {
	w.Emit(Event{Type: "result", Result: &r})
}
