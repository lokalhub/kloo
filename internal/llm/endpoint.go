package llm

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"
)

// endpointProbeTimeout bounds the /models check used to decide whether an
// endpoint already is the OpenAI base or needs a /v1 prefix. It is short on
// purpose: this runs before a chat call, and a dead server must not sit here
// for the full completion deadline.
const endpointProbeTimeout = 3 * time.Second

// NormalizeBase returns the OpenAI-compatible base for endpoint.
//
// Callers pass whatever the user configured. A value that already ends in /v1
// is kept with no request. Otherwise kloo GETs /models on that base and, only
// when that is not an API, on base/v1. The /v1 form is used when it answers
// like an API and the bare base does not — the case of a host pasted without
// the /v1 path, which otherwise serves an HTML login page at /chat/completions.
// When neither candidate answers, the configured base is returned unchanged so
// a down server is reported by the real call instead of being rewritten.
func NormalizeBase(ctx context.Context, endpoint, apiKey string) (string, bool) {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if base == "" || strings.HasSuffix(base, "/v1") {
		return base, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if modelsIsAPI(ctx, base, apiKey) {
		return base, false
	}
	withV1 := base + "/v1"
	if modelsIsAPI(ctx, withV1, apiKey) {
		return withV1, true
	}
	return base, false
}

// modelsIsAPI reports whether GET base/models looks like an OpenAI-compatible
// route. A JSON body (or a JSON content type) at 2xx, 401, or 403 counts: a
// hosted catalog often answers 401 until the key is accepted, and that is
// still the API. HTML, a 404, and a transport error do not — those are how a
// missing /v1 shows up (a login page, or no such route).
func modelsIsAPI(ctx context.Context, base, apiKey string) bool {
	ctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := (&http.Client{Timeout: endpointProbeTimeout}).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if !jsonResponse(resp.Header.Get("Content-Type"), body) {
		return false
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true
	}
	return resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
}

func jsonResponse(contentType string, body []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "json") {
		return true
	}
	s := strings.TrimSpace(string(body))
	return strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[")
}
