package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/llm"
)

// useDetectedEndpoint rewrites cfg.Endpoint when the configured base does not
// serve /models and base/v1 does. An endpoint that already ends in /v1 is left
// alone, and so is one where neither form answers.
func useDetectedEndpoint(ctx context.Context, cfg *config.Config, out io.Writer) {
	if cfg == nil || cfg.Endpoint == "" {
		return
	}
	next, changed := llm.NormalizeBase(ctx, cfg.Endpoint, cfg.APIKey)
	if !changed {
		return
	}
	if out != nil {
		fmt.Fprintf(out, "endpoint: %s does not serve /models; using %s\n", cfg.Endpoint, next)
	}
	cfg.Endpoint = next
}
