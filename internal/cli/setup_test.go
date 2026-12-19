package cli

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/configtest"
)

func TestPromptSetupReadsEndpointAndOptionalKey(t *testing.T) {
	in := strings.NewReader("not a url\nhttps://example.test/v1\nsk-test\n")
	var out strings.Builder
	endpoint, key, err := promptSetup(in, &out)
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if endpoint != "https://example.test/v1" || key != "sk-test" {
		t.Fatalf("endpoint=%q key=%q", endpoint, key)
	}
	if !strings.Contains(out.String(), "http(s) URL") {
		t.Fatalf("invalid endpoint should be rejected in the prompt:\n%s", out.String())
	}
}

func TestPromptSetupEmptyEndpointCancels(t *testing.T) {
	_, _, err := promptSetup(strings.NewReader("\n"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("err = %v", err)
	}
}

func TestPromptSetupSkipsBlankKey(t *testing.T) {
	endpoint, key, err := promptSetup(strings.NewReader("http://127.0.0.1:8080/v1\n\n"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if endpoint != "http://127.0.0.1:8080/v1" || key != "" {
		t.Fatalf("endpoint=%q key=%q", endpoint, key)
	}
}

func TestNoProfileNonInteractiveDoesNotStartOrWrite(t *testing.T) {
	home, _ := configtest.IsolateProfileSearch(t)
	called := false
	deps := Deps{RunHeadless: func(cfg config.Config, task, verifyCmd string, lint lintOpts, out io.Writer) error {
		called = true
		return nil
	}}
	_, errOut, err := runCmd(t, deps, "do a thing")
	if err == nil || !strings.Contains(err.Error(), "no endpoint") {
		t.Fatalf("err = %v", err)
	}
	if called {
		t.Fatal("run started without an endpoint")
	}
	if strings.Contains(errOut.String(), "saved") {
		t.Fatalf("non-interactive run wrote a profile:\n%s", errOut.String())
	}
	if _, statErr := os.Stat(filepath.Join(home, ".kloo", "kloo.json")); !os.IsNotExist(statErr) {
		t.Fatalf("profile appeared: %v", statErr)
	}
}

func TestNoProfileInteractiveSavesAndReuses(t *testing.T) {
	home, _ := configtest.IsolateProfileSearch(t)
	var got config.Config
	asked := 0
	deps := Deps{
		Interactive: func() bool { return true },
		PromptSetup: func(in io.Reader, out io.Writer) (string, string, error) {
			asked++
			return "https://example.test/v1", "sk-test", nil
		},
		RunHeadless: func(cfg config.Config, task, verifyCmd string, lint lintOpts, out io.Writer) error {
			got = cfg
			return nil
		},
	}
	_, errOut, err := runCmd(t, deps, "say hi")
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if asked != 1 {
		t.Fatalf("asked %d times", asked)
	}
	if got.Endpoint != "https://example.test/v1" || got.APIKey != "sk-test" || got.Provider != config.SetupProviderName {
		t.Fatalf("cfg provider=%q endpoint=%q key=%q", got.Provider, got.Endpoint, got.APIKey)
	}
	path := filepath.Join(home, ".kloo", "kloo.json")
	if !strings.Contains(errOut.String(), "saved "+path) {
		t.Fatalf("stderr = %q", errOut.String())
	}
	if strings.Contains(errOut.String(), "sk-test") {
		t.Fatal("stderr included the API key")
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", st.Mode().Perm())
	}

	deps.PromptSetup = func(in io.Reader, out io.Writer) (string, string, error) {
		t.Fatal("second run asked again")
		return "", "", nil
	}
	_, _, err = runCmd(t, deps, "say hi again")
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got.Endpoint != "https://example.test/v1" || got.APIKey != "sk-test" {
		t.Fatalf("second run lost the profile: endpoint=%q key=%q", got.Endpoint, got.APIKey)
	}
}

func TestEndpointFlagSkipsSetupPrompt(t *testing.T) {
	configtest.IsolateProfileSearch(t)
	var got config.Config
	deps := Deps{
		Interactive: func() bool { return true },
		PromptSetup: func(in io.Reader, out io.Writer) (string, string, error) {
			t.Fatal("prompted even though --endpoint was set")
			return "", "", nil
		},
		RunHeadless: func(cfg config.Config, task, verifyCmd string, lint lintOpts, out io.Writer) error {
			got = cfg
			return nil
		},
	}
	if _, _, err := runCmd(t, deps, "--endpoint", "https://flag.test/v1", "task"); err != nil {
		t.Fatal(err)
	}
	if got.Endpoint != "https://flag.test/v1" {
		t.Fatalf("endpoint = %q", got.Endpoint)
	}
}

func TestBenchmarkDoesNotPromptForEndpoint(t *testing.T) {
	configtest.IsolateProfileSearch(t)
	deps := Deps{
		Interactive: func() bool { return true },
		PromptSetup: func(in io.Reader, out io.Writer) (string, string, error) {
			t.Fatal("benchmark prompted")
			return "", "", nil
		},
	}
	_, _, err := runCmd(t, deps, "--benchmark", "task")
	var ee exitError
	if err == nil || !errors.As(err, &ee) || ee.code != benchmarkExitConfigError {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "no endpoint") {
		t.Fatalf("err = %v", err)
	}
}

func TestProfileWithoutEndpointDoesNotAssumeLocalhost(t *testing.T) {
	home, _ := configtest.IsolateProfileSearch(t)
	path := filepath.Join(home, ".kloo", "kloo.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{\"defaultModel\":\"qwen\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	deps := Deps{RunHeadless: func(cfg config.Config, task, verifyCmd string, lint lintOpts, out io.Writer) error {
		called = true
		return nil
	}}
	_, _, err := runCmd(t, deps, "task")
	if err == nil || !strings.Contains(err.Error(), "no endpoint") {
		t.Fatalf("err = %v", err)
	}
	if called {
		t.Fatal("run started with an empty endpoint")
	}
}
