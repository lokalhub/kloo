package cli

import "github.com/lokalhub/kloo/internal/agent"

// eventResult flattens the run summary into the terminal "result" event. It is
// derived from the same runSummary the --json line prints, so a consumer of the
// stream and a consumer of KLOO_RESULT_JSON see the same verdict.
func eventResult(s runSummary, rep *agent.Report) agent.EventResult {
	r := agent.EventResult{
		Reason:      s.Reason,
		Success:     s.Success,
		Steps:       s.Steps,
		Tokens:      s.Tokens,
		Elapsed:     s.ElapsedSeconds,
		FailureCode: s.FailureCode,
		Error:       s.Error,
	}
	if rep != nil {
		r.Summary = rep.Summary
	}
	return r
}
