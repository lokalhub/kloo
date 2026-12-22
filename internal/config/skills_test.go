package config

import (
	"reflect"
	"testing"
)

// No skills setting anywhere ⇒ nil (so the prompt is unchanged).
func TestSkillsDefaultsEmpty(t *testing.T) {
	cfg, err := Resolve(Flags{}, envFunc(nil), "")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(cfg.Skills) != 0 {
		t.Errorf("unconfigured skills = %v, want none", cfg.Skills)
	}
}

// Profile "skills" accepts an array or a comma-separated string.
func TestSkillsFromProfile(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{"array", `{"skills": ["~/a", "/b/c"]}`, []string{"~/a", "/b/c"}},
		{"string", `{"skills": "~/a, /b/c"}`, []string{"~/a", "/b/c"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeProfile(t, tc.body)
			cfg, err := Resolve(Flags{}, envFunc(nil), path)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if !reflect.DeepEqual(cfg.Skills, tc.want) {
				t.Errorf("skills = %v, want %v", cfg.Skills, tc.want)
			}
		})
	}
}

// KLOO_SKILLS overrides the profile; --skills overrides the env.
func TestSkillsPrecedence(t *testing.T) {
	path := writeProfile(t, `{"skills": ["/profile"]}`)

	cfg, err := Resolve(Flags{}, envFunc(map[string]string{EnvSkills: "/env/a, /env/b"}), path)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !reflect.DeepEqual(cfg.Skills, []string{"/env/a", "/env/b"}) {
		t.Errorf("env should beat profile: %v", cfg.Skills)
	}

	cfg, err = Resolve(Flags{Skills: []string{"/flag"}}, envFunc(map[string]string{EnvSkills: "/env/a"}), path)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !reflect.DeepEqual(cfg.Skills, []string{"/flag"}) {
		t.Errorf("flag should beat env: %v", cfg.Skills)
	}
}

// A malformed "skills" value (neither string nor array) is a profile parse error,
// not a silent no-op.
func TestSkillsMalformedProfile(t *testing.T) {
	path := writeProfile(t, `{"skills": 42}`)
	if _, err := Resolve(Flags{}, envFunc(nil), path); err == nil {
		t.Fatal("expected a parse error for a numeric skills key")
	}
}
