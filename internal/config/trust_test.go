package config

import "testing"

// Project trust is off by default: no flag, no env, no profile key ⇒ the
// project's skills and prompt templates stay unloaded.
func TestTrustProjectDefaultOff(t *testing.T) {
	cfg, err := Resolve(Flags{}, envFunc(nil), "")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if cfg.TrustProject {
		t.Error("TrustProject = true by default, want false")
	}
}

// KLOO_TRUST_PROJECT accepts the same truthy/falsey spellings as the other
// boolean env knobs; --trust wins over the env, and an explicit --trust=false
// (flags.TrustProject = &false) overrides a truthy env.
func TestTrustProjectEnvAndFlagPrecedence(t *testing.T) {
	cases := []struct {
		name string
		env  string
		flag *bool
		want bool
	}{
		{"env 1", "1", nil, true},
		{"env true", "true", nil, true},
		{"env yes", "yes", nil, true},
		{"env on", "on", nil, true},
		{"env 0", "0", nil, false},
		{"env false", "false", nil, false},
		{"env off", "off", nil, false},
		{"env empty", "", nil, false},
		{"env junk is not trust", "maybe", nil, false},
		{"flag true beats unset env", "", boolPtr(true), true},
		{"flag true beats env off", "0", boolPtr(true), true},
		{"flag false beats env on", "1", boolPtr(false), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Resolve(Flags{TrustProject: tc.flag}, envFunc(map[string]string{EnvTrustProject: tc.env}), "")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if cfg.TrustProject != tc.want {
				t.Errorf("TrustProject = %v, want %v (env=%q flag=%v)", cfg.TrustProject, tc.want, tc.env, tc.flag)
			}
		})
	}
}

func boolPtr(b bool) *bool { return &b }

// TrustSource names the rung that turned trust on: "flag" for --trust, "env"
// for a truthy KLOO_TRUST_PROJECT, "" otherwise (doctor reports it).
func TestTrustSource(t *testing.T) {
	cases := []struct {
		name string
		env  string
		flag *bool
		want string
	}{
		{"unset", "", nil, ""},
		{"env on", "1", nil, "env"},
		{"env off", "0", nil, ""},
		{"flag on", "", boolPtr(true), "flag"},
		{"flag on beats env", "1", boolPtr(true), "flag"},
		{"flag off beats env", "1", boolPtr(false), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Resolve(Flags{TrustProject: tc.flag}, envFunc(map[string]string{EnvTrustProject: tc.env}), "")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if cfg.TrustSource != tc.want {
				t.Errorf("TrustSource = %q, want %q", cfg.TrustSource, tc.want)
			}
		})
	}
}
