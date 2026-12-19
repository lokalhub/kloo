package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/lokalhub/kloo/internal/config"
)

// prepareProfile writes a profile when this run has no endpoint and no profile
// to read one from. It returns the path it wrote, or "" when the caller should
// keep the profile path it already had.
//
// A terminal run asks, then saves the answer, so the next launch has a profile
// and does not ask again. Anything that cannot ask — no TTY, or --benchmark,
// which is a machine reading stdout — gets an error instead of a guessed
// localhost. An endpoint or provider already set by flag or env is an answer;
// setup does not talk over it.
func prepareProfile(deps *Deps, in io.Reader, explicit string, endpointGiven, providerGiven, benchmark bool) (string, error) {
	if endpointGiven || providerGiven {
		return "", nil
	}
	found, err := profileExists(explicit)
	if err != nil {
		return "", err
	}
	if found {
		return "", nil
	}
	if benchmark || !deps.interactive() {
		return "", errNeedsEndpointSetup()
	}
	endpoint, apiKey, err := deps.PromptSetup(in, deps.Err)
	if err != nil {
		return "", err
	}
	// Save the base the server actually serves, so the next launch already
	// ends in /v1 when that is where /models lives. A server that does not
	// answer is stored as typed.
	probed := config.Config{Endpoint: endpoint, APIKey: apiKey}
	useDetectedEndpoint(context.Background(), &probed, deps.Err)
	endpoint = probed.Endpoint
	path := explicit
	if path == "" {
		path, err = config.UserProfilePath()
		if err != nil {
			return "", err
		}
	}
	if err := config.WriteSetupProfile(path, endpoint, apiKey); err != nil {
		return "", err
	}
	fmt.Fprintf(deps.Err, "saved %s\n", path)
	return path, nil
}

func profileExists(explicit string) (bool, error) {
	if explicit != "" {
		st, err := os.Stat(explicit)
		if err == nil {
			return !st.IsDir(), nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	wd, err := os.Getwd()
	if err != nil {
		wd = ""
	}
	found, _ := config.FindProfile(wd)
	return found != "", nil
}

func errNeedsEndpointSetup() error {
	return fmt.Errorf("no endpoint configured and no profile found: pass --endpoint, set %s, or run kloo in a terminal to save one", config.EnvEndpoint)
}

func errProfileHasNoEndpoint() error {
	return fmt.Errorf("no endpoint configured: pass --endpoint, set %s, or set a provider endpoint in the profile", config.EnvEndpoint)
}

// promptSetup asks for the endpoint and an optional API key. The endpoint is
// read one byte at a time: a buffered reader would pull the following line
// into its buffer, and the API key would never reach ReadPassword.
func promptSetup(in io.Reader, out io.Writer) (string, string, error) {
	fmt.Fprintln(out, "No kloo profile found.")
	fmt.Fprintln(out, "Enter an OpenAI-compatible endpoint. A missing /v1 is added when the server needs it. The API key is optional and is saved with it.")
	var endpoint string
	for {
		fmt.Fprint(out, "Endpoint: ")
		line, err := readLineRaw(in)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", "", errSetupCancelled
			}
			return "", "", err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return "", "", errSetupCancelled
		}
		if err := config.ValidEndpoint(line); err != nil {
			fmt.Fprintln(out, err.Error())
			continue
		}
		endpoint = line
		break
	}
	fmt.Fprint(out, "API key (optional, press enter to skip): ")
	key, err := readSecret(in, out)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return "", "", errSetupCancelled
		}
		return "", "", err
	}
	return endpoint, strings.TrimSpace(key), nil
}

var errSetupCancelled = errors.New("setup cancelled")

func readLineRaw(in io.Reader) (string, error) {
	var b []byte
	tmp := make([]byte, 1)
	for {
		n, err := in.Read(tmp)
		if n == 1 {
			if tmp[0] == '\n' {
				break
			}
			b = append(b, tmp[0])
		}
		if err != nil {
			if len(b) > 0 && errors.Is(err, io.EOF) {
				break
			}
			return "", err
		}
	}
	return strings.TrimRight(string(b), "\r"), nil
}

func readSecret(in io.Reader, out io.Writer) (string, error) {
	if f, ok := in.(*os.File); ok && term.IsTerminal(f.Fd()) {
		b, err := term.ReadPassword(f.Fd())
		fmt.Fprintln(out)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	return readLineRaw(in)
}

// stdinIsTerminal is the production Interactive check. Tests replace it so a
// developer running go test from a TTY cannot hang a case that expects the
// non-interactive error.
func stdinIsTerminal() bool {
	return term.IsTerminal(os.Stdin.Fd())
}
