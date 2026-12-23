package config

import (
	"reflect"
	"testing"
)

// No prompts setting anywhere ⇒ nil (no templates beyond the default dirs).
func TestPromptsDefaultsEmpty(t *testing.T) {
	cfg, err := Resolve(Flags{}, envFunc(nil), "")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(cfg.Prompts) != 0 {
		t.Errorf("unconfigured prompts = %v, want none", cfg.Prompts)
	}
}

// Profile "prompts" accepts an array or a comma-separated string.
func TestPromptsFromProfile(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{"array", `{"prompts": ["~/p/a", "/b/c"]}`, []string{"~/p/a", "/b/c"}},
		{"string", `{"prompts": "~/p/a, /b/c"}`, []string{"~/p/a", "/b/c"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeProfile(t, tc.body)
			cfg, err := Resolve(Flags{}, envFunc(nil), path)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if !reflect.DeepEqual(cfg.Prompts, tc.want) {
				t.Errorf("prompts = %v, want %v", cfg.Prompts, tc.want)
			}
		})
	}
}

// KLOO_PROMPTS overrides the profile; --prompts overrides the env.
func TestPromptsPrecedence(t *testing.T) {
	path := writeProfile(t, `{"prompts": ["/profile"]}`)

	cfg, err := Resolve(Flags{}, envFunc(map[string]string{EnvPrompts: "/env/a, /env/b"}), path)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !reflect.DeepEqual(cfg.Prompts, []string{"/env/a", "/env/b"}) {
		t.Errorf("env should beat profile: %v", cfg.Prompts)
	}

	cfg, err = Resolve(Flags{Prompts: []string{"/flag"}}, envFunc(map[string]string{EnvPrompts: "/env/a"}), path)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !reflect.DeepEqual(cfg.Prompts, []string{"/flag"}) {
		t.Errorf("flag should beat env: %v", cfg.Prompts)
	}
}

// A malformed "prompts" value is a profile parse error, not a silent no-op.
func TestPromptsMalformedProfile(t *testing.T) {
	path := writeProfile(t, `{"prompts": 42}`)
	if _, err := Resolve(Flags{}, envFunc(nil), path); err == nil {
		t.Fatal("expected a parse error for a numeric prompts key")
	}
}
