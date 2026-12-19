package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// SetupProviderName is the provider first-run setup writes. A name is required
// because an endpoint and key only persist inside a providers entry, and
// defaultProvider is what makes the next run pick it up with no flags.
const SetupProviderName = "default"

// UserProfilePath is where first-run setup writes a profile when --profile was
// not passed: ~/.kloo/kloo.json, the first name the search looks for.
func UserProfilePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: home directory: %w", err)
	}
	return filepath.Join(home, ".kloo", profileFileNames[0]), nil
}

// ValidEndpoint reports whether s is an OpenAI-compatible base URL kloo can call.
// The scheme has to be http or https and the host has to be present. A URL
// that forgets /v1 is still accepted; the run adds it when /v1/models is the API.
func ValidEndpoint(s string) error {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("endpoint must be an http(s) URL, for example https://example.com/v1")
	}
	return nil
}

// WriteSetupProfile creates a minimal profile that selects one provider with the
// given endpoint and optional API key. It refuses to overwrite: setup only runs
// when no profile was found, and clobbering a file that appeared in between
// would throw away a config the user already has. The file is mode 0600 because
// the key is stored in it.
func WriteSetupProfile(path, endpoint, apiKey string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("config: profile path is empty")
	}
	endpoint = strings.TrimSpace(endpoint)
	if err := ValidEndpoint(endpoint); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	body := setupProfileFile{
		DefaultProvider: SetupProviderName,
		Providers: map[string]providerEntry{
			SetupProviderName: {
				Endpoint: endpoint,
				APIKey:   strings.TrimSpace(apiKey),
			},
		},
	}
	data, err := json.MarshalIndent(body, "", "  ")
	if err != nil {
		return fmt.Errorf("config: encode profile: %w", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("config: create profile dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("config: profile already exists: %s", path)
		}
		return fmt.Errorf("config: create profile: %w", err)
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return fmt.Errorf("config: write profile: %w", werr)
	}
	if cerr != nil {
		return fmt.Errorf("config: write profile: %w", cerr)
	}
	return nil
}

// setupProfileFile is the on-disk shape WriteSetupProfile emits. It is not the
// general profile schema — only the two keys a first run needs so the next
// Resolve selects this endpoint without a flag.
type setupProfileFile struct {
	DefaultProvider string                   `json:"defaultProvider"`
	Providers       map[string]providerEntry `json:"providers"`
}
