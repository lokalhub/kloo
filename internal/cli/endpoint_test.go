package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lokalhub/kloo/internal/config"
	"github.com/lokalhub/kloo/internal/configtest"
)

// catalogBehindV1 is a host whose /models is an HTML login page and whose
// /v1/models is a JSON catalog that still wants a key. That is the shape of a
// pasted base URL that forgot /v1.
func catalogBehindV1(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!DOCTYPE html><html>Sign in</html>"))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"authentication required"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunUsesV1WhenBareHostIsNotTheAPI(t *testing.T) {
	configtest.IsolateProfileSearch(t)
	srv := catalogBehindV1(t)
	var got string
	deps := Deps{
		RunHeadless: func(cfg config.Config, task, verifyCmd string, lint lintOpts, out io.Writer) error {
			got = cfg.Endpoint
			return nil
		},
	}
	_, errOut, err := runCmd(t, deps, "--endpoint", srv.URL, "say hi")
	if err != nil {
		t.Fatal(err)
	}
	if got != srv.URL+"/v1" {
		t.Fatalf("endpoint = %q, want %s", got, srv.URL+"/v1")
	}
	if !strings.Contains(errOut.String(), "using "+srv.URL+"/v1") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestDoctorPrintsDetectedV1OnStderr(t *testing.T) {
	configtest.IsolateProfileSearch(t)
	srv := catalogBehindV1(t)
	out, errOut, err := runCmd(t, Deps{}, "doctor", "--endpoint", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "endpoint: "+srv.URL+"/v1") {
		t.Fatalf("doctor:\n%s", out.String())
	}
	if strings.Contains(out.String(), "does not serve") {
		t.Fatalf("detection notice leaked onto stdout:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "using "+srv.URL+"/v1") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestRunLeavesExplicitV1Alone(t *testing.T) {
	configtest.IsolateProfileSearch(t)
	var got string
	deps := Deps{
		RunHeadless: func(cfg config.Config, task, verifyCmd string, lint lintOpts, out io.Writer) error {
			got = cfg.Endpoint
			return nil
		},
	}
	_, errOut, err := runCmd(t, deps, "--endpoint", "http://127.0.0.1:1/v1", "say hi")
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://127.0.0.1:1/v1" {
		t.Fatalf("endpoint = %q", got)
	}
	if errOut.Len() != 0 {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestSetupSavesDetectedV1(t *testing.T) {
	home, _ := configtest.IsolateProfileSearch(t)
	srv := catalogBehindV1(t)
	var got string
	deps := Deps{
		Interactive: func() bool { return true },
		PromptSetup: func(in io.Reader, out io.Writer) (string, string, error) {
			return srv.URL, "sk-test", nil
		},
		RunHeadless: func(cfg config.Config, task, verifyCmd string, lint lintOpts, out io.Writer) error {
			got = cfg.Endpoint
			return nil
		},
	}
	_, errOut, err := runCmd(t, deps, "say hi")
	if err != nil {
		t.Fatal(err)
	}
	if got != srv.URL+"/v1" {
		t.Fatalf("endpoint = %q, want %s", got, srv.URL+"/v1")
	}
	if strings.Contains(errOut.String(), "sk-test") {
		t.Fatal("stderr included the API key")
	}
	data, err := os.ReadFile(filepath.Join(home, ".kloo", "kloo.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), srv.URL+"/v1") {
		t.Fatalf("profile did not store the /v1 base")
	}
}
