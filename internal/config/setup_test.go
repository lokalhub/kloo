package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidEndpoint(t *testing.T) {
	ok := []string{
		"http://127.0.0.1:8080/v1",
		"https://example.com/v1",
		"https://lokalai.example/v1/",
	}
	bad := []string{"", "localhost:8080", "ftp://example.com/v1", "https://", "/v1"}
	for _, s := range ok {
		if err := ValidEndpoint(s); err != nil {
			t.Errorf("ValidEndpoint(%q) = %v", s, err)
		}
	}
	for _, s := range bad {
		if err := ValidEndpoint(s); err == nil {
			t.Errorf("ValidEndpoint(%q) succeeded", s)
		}
	}
}

func TestWriteSetupProfileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".kloo", "kloo.json")
	if err := WriteSetupProfile(path, "https://example.test/v1", "sk-test"); err != nil {
		t.Fatalf("write: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", st.Mode().Perm())
	}
	cfg, err := Resolve(Flags{}, envFunc(nil), path)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if cfg.Provider != SetupProviderName || cfg.Endpoint != "https://example.test/v1" || cfg.APIKey != "sk-test" {
		t.Fatalf("resolved provider=%q endpoint=%q key=%q", cfg.Provider, cfg.Endpoint, cfg.APIKey)
	}

	if err := WriteSetupProfile(path, "https://other.test/v1", ""); err == nil {
		t.Fatal("second write should refuse to overwrite")
	}
	cfg, err = Resolve(Flags{}, envFunc(nil), path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint != "https://example.test/v1" {
		t.Fatalf("overwrite changed the endpoint to %q", cfg.Endpoint)
	}
}

func TestWriteSetupProfileOmitsEmptyKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kloo.json")
	if err := WriteSetupProfile(path, "http://127.0.0.1:8080/v1", "  "); err != nil {
		t.Fatal(err)
	}
	cfg, err := Resolve(Flags{}, envFunc(nil), path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint != "http://127.0.0.1:8080/v1" || cfg.APIKey != "" {
		t.Fatalf("endpoint=%q key=%q", cfg.Endpoint, cfg.APIKey)
	}
}
