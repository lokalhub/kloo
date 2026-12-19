package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/llm"
	"github.com/lokalhub/kloo/internal/tools"
	"github.com/spf13/cobra"
)

type probeCheck struct {
	OK          bool   `json:"ok"`
	FailureCode string `json:"failure_code,omitempty"`
	Message     string `json:"message,omitempty"`
}

type probeChecks struct {
	ToolCall probeCheck `json:"tool_call"`
	FileEdit probeCheck `json:"file_edit"`
	JSONOnly probeCheck `json:"json_only"`
}

// probeContext reports the per-step window kloo will actually use against what
// the endpoint advertises for this model. `advertised` is 0 whenever the
// listing does not carry a context length — the case where kloo silently keeps
// its own `--ctx` and over-compacts on a much larger server. Reporting it is the
// whole point: the mismatch is otherwise invisible until a run behaves oddly.
type probeContext struct {
	Configured int    `json:"configured"`
	Advertised int    `json:"advertised"`
	Source     string `json:"source"`
	Message    string `json:"message,omitempty"`
}

// modelLister is the /v1/models seam, kept narrow so the check is unit-testable
// without an endpoint (mirrors the TUI's ModelLister).
type modelLister interface {
	Models(ctx context.Context) ([]llm.ModelInfo, error)
}

type probeResult struct {
	Model              string       `json:"model"`
	Endpoint           string       `json:"endpoint"`
	ToolFormat         string       `json:"tool_format"`
	Context            probeContext `json:"context"`
	OK                 bool         `json:"ok"`
	Checks             probeChecks  `json:"checks"`
	TempWorkspace      string       `json:"temp_workspace,omitempty"`
	TempWorkspaceClean bool         `json:"temp_workspace_removed"`
}

func newProbeCmd(deps *Deps) *cobra.Command {
	values := configFlagValues{}
	cmd := &cobra.Command{
		Use:           "probe",
		Short:         "Run cheap model capability checks in a temporary workspace",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			flags, err := buildConfigFlagsFromCommand(cmd, values)
			if err != nil {
				return err
			}
			cfg, err := config.Resolve(flags, deps.Getenv, values.Profile)
			if err != nil {
				return err
			}
			if strings.TrimSpace(cfg.Endpoint) == "" {
				return errProfileHasNoEndpoint()
			}
			useDetectedEndpoint(cmd.Context(), &cfg, deps.Err)
			res := runProbe(cmd.Context(), cfg)
			if values.JSON {
				if err := writeProbeJSON(deps.Out, res); err != nil {
					return err
				}
			} else {
				writeProbeHuman(deps.Out, res)
			}
			return nil
		},
	}
	addConfigFlags(cmd.Flags(), &values)
	return cmd
}

func runProbe(ctx context.Context, cfg config.Config) probeResult {
	res := probeResult{
		Model:      cfg.Model,
		Endpoint:   cfg.Endpoint,
		ToolFormat: cfg.ToolFormat,
	}
	root, err := os.MkdirTemp("", "kloo-probe-*")
	if err != nil {
		chk := probeFail("internal_error", err)
		res.Checks = probeChecks{ToolCall: chk, FileEdit: chk, JSONOnly: chk}
		return finishProbeResult(res)
	}
	res.TempWorkspace = root

	ws, err := tools.NewWorkspace(root)
	if err != nil {
		chk := probeFail("internal_error", err)
		res.Checks = probeChecks{ToolCall: chk, FileEdit: chk, JSONOnly: chk}
		return finishProbeResult(res)
	}
	if err := os.WriteFile(filepath.Join(root, "probe.txt"), []byte("before\n"), 0o644); err != nil {
		chk := probeFail("internal_error", err)
		res.Checks = probeChecks{ToolCall: chk, FileEdit: chk, JSONOnly: chk}
		return finishProbeResult(res)
	}

	adapter, err := tools.SelectAdapter(cfg.ToolFormat, tools.EndpointCaps{SupportsTools: true})
	if err != nil {
		chk := probeFail("config_error", err)
		res.Checks = probeChecks{ToolCall: chk, FileEdit: chk, JSONOnly: chk}
		return finishProbeResult(res)
	}
	res.ToolFormat = adapterName(adapter)
	reg := tools.DefaultRegistry(ws)
	client := llm.New(cfg.Endpoint, cfg.Model,
		llm.WithAPIKey(cfg.APIKey),
		llm.WithTimeout(cfg.LLMColdLoadTimeout),
		llm.WithStreamIdleTimeout(cfg.LLMStreamIdleTimeout),
	)

	res.Checks.ToolCall = probeToolCall(ctx, cfg, client, adapter, reg)
	res.Checks.FileEdit = probeFileEdit(ctx, cfg, client, adapter, reg, ws)
	res.Checks.JSONOnly = probeJSONOnly(ctx, cfg, client)
	// Last on purpose: the capability checks are what probe is for, and an
	// informational listing call must not delay or disturb them.
	res.Context = probeContextWindow(ctx, cfg, client)
	return finishProbeResult(res)
}

// probeContextWindow compares the configured per-step window against the one the
// endpoint advertises for this model. It never fails the probe: an endpoint that
// does not serve /v1/models is common (and fine), so this is reported, not gated.
func probeContextWindow(ctx context.Context, cfg config.Config, lister modelLister) probeContext {
	out := probeContext{Configured: cfg.MaxContextTokens, Source: "unavailable"}
	models, err := lister.Models(ctx)
	if err != nil {
		out.Message = boundedString(err.Error(), 240)
		return out
	}
	for _, model := range models {
		if model.ID != cfg.Model {
			continue
		}
		if model.ContextLength <= 0 {
			out.Source = "not-advertised"
			out.Message = "endpoint lists this model but reports no context length; kloo keeps --ctx"
			return out
		}
		out.Advertised = model.ContextLength
		out.Source = "endpoint"
		if model.ContextLength > cfg.MaxContextTokens {
			out.Message = fmt.Sprintf(
				"endpoint advertises %d tokens; kloo is using %d — raise --ctx to use the full window",
				model.ContextLength, cfg.MaxContextTokens)
		}
		return out
	}
	out.Source = "not-listed"
	out.Message = "endpoint does not list this model id"
	return out
}

func finishProbeResult(res probeResult) probeResult {
	if res.TempWorkspace != "" {
		_ = os.RemoveAll(res.TempWorkspace)
		if _, err := os.Stat(res.TempWorkspace); errors.Is(err, os.ErrNotExist) {
			res.TempWorkspaceClean = true
		}
	}
	res.OK = res.Checks.ToolCall.OK && res.Checks.FileEdit.OK && res.Checks.JSONOnly.OK
	return res
}

func probeToolCall(ctx context.Context, cfg config.Config, client llm.LLMClient, adapter tools.ToolAdapter, reg *tools.Registry) probeCheck {
	call, err := probeOneToolCall(ctx, cfg, client, adapter, reg, "Call the list_dir tool exactly once with path \".\". Do not answer in prose.")
	if err != nil {
		return probeFail(classifyProbeError(err), err)
	}
	if call.Name != tools.NameListDir {
		return probeCheck{FailureCode: "tool_call_invalid", Message: "expected list_dir tool call, got " + call.Name}
	}
	if _, err := reg.Dispatch(ctx, call); err != nil {
		return probeFail(classifyProbeError(err), err)
	}
	return probeCheck{OK: true}
}

func probeFileEdit(ctx context.Context, cfg config.Config, client llm.LLMClient, adapter tools.ToolAdapter, reg *tools.Registry, ws tools.Workspace) probeCheck {
	prompt := "Edit probe.txt so the exact line \"before\" reads \"after\", using edit_file with a SEARCH/REPLACE block. You may read the file first. Do not answer in prose."
	call, err := probeEditCall(ctx, cfg, client, adapter, reg, prompt)
	if err != nil {
		return probeFail(classifyProbeError(err), err)
	}
	if call.Name != tools.NameEditFile && call.Name != tools.NameWriteFile {
		return probeCheck{FailureCode: "tool_call_invalid", Message: "expected edit_file or write_file tool call, got " + call.Name}
	}
	if _, err := reg.Dispatch(ctx, call); err != nil {
		return probeFail(classifyProbeError(err), err)
	}
	content, err := tools.ReadFile(ws, "probe.txt")
	if err != nil {
		return probeFail("edit_failed", err)
	}
	if !strings.Contains(content, "after") || strings.Contains(content, "before") {
		return probeCheck{FailureCode: "edit_failed", Message: "probe.txt did not contain the expected edit"}
	}
	return probeCheck{OK: true}
}

func probeJSONOnly(ctx context.Context, cfg config.Config, client llm.LLMClient) probeCheck {
	resp, err := client.Complete(ctx, llm.ChatRequest{
		Model:       cfg.Model,
		Temperature: cfg.Temperature,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "Return exactly one JSON object and no prose."},
			{Role: llm.RoleUser, Content: `Return exactly {"ok":true}.`},
		},
	})
	if err != nil {
		return probeFail(classifyProbeError(err), err)
	}
	msg := probeAssistantMessage(resp)
	if err := validateJSONOnly(msg.Content); err != nil {
		return probeFail("json_invalid", err)
	}
	return probeCheck{OK: true}
}

func probeOneToolCall(ctx context.Context, cfg config.Config, client llm.LLMClient, adapter tools.ToolAdapter, reg *tools.Registry, prompt string) (tools.Call, error) {
	req := adapter.BuildRequest(llm.ChatRequest{
		Model:       cfg.Model,
		Temperature: cfg.Temperature,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "You are kloo's capability probe. Follow the user's instruction with exactly one tool call."},
			{Role: llm.RoleUser, Content: prompt},
		},
	}, reg)
	resp, err := client.Complete(ctx, req)
	if err != nil {
		return tools.Call{}, err
	}
	return adapter.Parse(probeAssistantMessage(resp))
}

// probeMaxReadsBeforeEdit bounds how many read-only calls the edit check will
// tolerate before the edit itself. Reading a file before changing it is correct
// behaviour — insisting on a one-shot edit made probe report capable models as
// unfit — but a model that only ever reads must still fail the check.
const probeMaxReadsBeforeEdit = 2

// probeEditCall drives the edit check to the first non-read tool call: read_file
// and list_dir are dispatched and fed back as observations (the same plain-user
// form the loop uses, so it works in every tool dialect), anything else is
// returned for the caller to judge. Running out of patience returns the last
// read, which the caller then reports as the wrong tool.
func probeEditCall(ctx context.Context, cfg config.Config, client llm.LLMClient, adapter tools.ToolAdapter, reg *tools.Registry, prompt string) (tools.Call, error) {
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "You are kloo's capability probe. Make exactly one tool call per turn."},
		{Role: llm.RoleUser, Content: prompt},
	}
	for reads := 0; ; reads++ {
		req := adapter.BuildRequest(llm.ChatRequest{
			Model:       cfg.Model,
			Temperature: cfg.Temperature,
			Messages:    msgs,
		}, reg)
		resp, err := client.Complete(ctx, req)
		if err != nil {
			return tools.Call{}, err
		}
		assistant := probeAssistantMessage(resp)
		call, err := adapter.Parse(assistant)
		if err != nil {
			return tools.Call{}, err
		}
		if !isProbeReadOnlyTool(call.Name) || reads >= probeMaxReadsBeforeEdit {
			return call, nil
		}
		res, derr := reg.Dispatch(ctx, call)
		msgs = append(msgs, assistant, probeObservation(call, res, derr))
	}
}

func isProbeReadOnlyTool(name string) bool {
	return name == tools.NameReadFile || name == tools.NameListDir
}

func probeObservation(call tools.Call, res tools.Result, err error) llm.Message {
	if err != nil {
		return llm.Message{Role: llm.RoleUser, Content: "tool " + call.Name + " error: " + err.Error()}
	}
	return llm.Message{Role: llm.RoleUser, Content: "tool " + call.Name + " result:\n" + res.Output}
}

func probeAssistantMessage(resp llm.ChatResponse) llm.Message {
	if len(resp.Choices) == 0 {
		return llm.Message{Role: llm.RoleAssistant}
	}
	msg := resp.Choices[0].Message
	msg.FinalizeReasoning()
	return msg
}

func probeFail(code string, err error) probeCheck {
	return probeCheck{FailureCode: code, Message: boundedString(err.Error(), 240)}
}

func classifyProbeError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, tools.ErrMalformedToolCall), errors.Is(err, tools.ErrNoToolCall), errors.Is(err, tools.ErrMultipleToolCalls), errors.Is(err, tools.ErrUnknownTool), errors.Is(err, tools.ErrInvalidArgs):
		return "tool_call_invalid"
	case strings.Contains(err.Error(), "valid JSON only"):
		return "json_invalid"
	default:
		var apiErr *llm.APIError
		if errors.As(err, &apiErr) || strings.Contains(err.Error(), "llm:") {
			return "model_error"
		}
		return "tool_error"
	}
}

func adapterName(adapter tools.ToolAdapter) string {
	switch adapter.(type) {
	case tools.NativeFCAdapter:
		return "native"
	case tools.XMLAdapter:
		return "xml"
	default:
		return "unknown"
	}
}

func writeProbeJSON(out io.Writer, res probeResult) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	return enc.Encode(res)
}

func writeProbeHuman(out io.Writer, res probeResult) {
	fmt.Fprintln(out, "kloo probe")
	fmt.Fprintf(out, "model: %s\n", res.Model)
	fmt.Fprintf(out, "endpoint: %s\n", res.Endpoint)
	fmt.Fprintf(out, "tool_format: %s\n", res.ToolFormat)
	writeProbeContext(out, res.Context)
	writeProbeCheck(out, "tool_call", res.Checks.ToolCall)
	writeProbeCheck(out, "file_edit", res.Checks.FileEdit)
	writeProbeCheck(out, "json_only", res.Checks.JSONOnly)
	if res.TempWorkspace != "" {
		fmt.Fprintf(out, "temp_workspace: %s (removed=%t)\n", res.TempWorkspace, res.TempWorkspaceClean)
	}
	if res.OK {
		fmt.Fprintln(out, "overall: PASS")
	} else {
		fmt.Fprintln(out, "overall: FAIL")
	}
}

func writeProbeContext(out io.Writer, c probeContext) {
	if c.Advertised > 0 {
		fmt.Fprintf(out, "context: using %d, endpoint advertises %d\n", c.Configured, c.Advertised)
	} else {
		fmt.Fprintf(out, "context: using %d, endpoint advertises none (%s)\n", c.Configured, c.Source)
	}
	if c.Message != "" {
		fmt.Fprintf(out, "  %s\n", c.Message)
	}
}

func writeProbeCheck(out io.Writer, name string, check probeCheck) {
	if check.OK {
		fmt.Fprintf(out, "%s PASS\n", name)
		return
	}
	fmt.Fprintf(out, "%s FAIL failure_code=%s", name, check.FailureCode)
	if check.Message != "" {
		fmt.Fprintf(out, " message=%q", check.Message)
	}
	fmt.Fprintln(out)
}
