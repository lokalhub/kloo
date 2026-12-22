package cli

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/lokalhub/kloo/internal/agent"
	"github.com/lokalhub/kloo/internal/config"
)

// TestDoctorReportsPiCompact: `kloo doctor` surfaces whether the opt-in Pi-style
// compactor is in force and the thresholds it resolved to, in both JSON and human
// output. A feature toggled by config/env that the diagnostic cannot show is one
// users debug by guessing whether the flag took effect.
func TestDoctorReportsPiCompact(t *testing.T) {
	t.Setenv("KLOO_PI_COMPACT", "")
	t.Setenv("KLOO_COMPACT_RESERVE_TOKENS", "")
	t.Setenv("KLOO_COMPACT_KEEP_RECENT_TOKENS", "")
	// Restore the package-level agent state the other doctor tests rely on.
	t.Cleanup(func() { agent.SetPiCompaction(false, 0, 0) })

	t.Run("off by default", func(t *testing.T) {
		cfg := config.Config{Model: "m", Endpoint: "http://x/v1"}
		diag := buildResolvedConfigDiagnostic(cfg, "", "", lintOpts{Disabled: true})
		if diag.PiCompact.Enabled {
			t.Fatal("pi_compact must report off when not enabled")
		}
		if diag.PiCompact.ReserveTokens != 16384 || diag.PiCompact.KeepRecentTokens != 20000 {
			t.Fatalf("default thresholds = %+v, want 16384/20000", diag.PiCompact)
		}

		var hbuf bytes.Buffer
		writeDoctorHuman(&hbuf, diag)
		if !bytes.Contains(hbuf.Bytes(), []byte("pi_compact: OFF")) {
			t.Fatalf("human output missing pi_compact OFF line:\n%s", hbuf.String())
		}
	})

	t.Run("on with overrides", func(t *testing.T) {
		cfg := config.Config{
			Model:                   "m",
			Endpoint:                "http://x/v1",
			PiCompact:               true,
			CompactReserveTokens:    8000,
			CompactKeepRecentTokens: 4000,
		}
		diag := buildResolvedConfigDiagnostic(cfg, "", "", lintOpts{Disabled: true})
		if !diag.PiCompact.Enabled {
			t.Fatal("pi_compact must report on")
		}
		if diag.PiCompact.ReserveTokens != 8000 || diag.PiCompact.KeepRecentTokens != 4000 {
			t.Fatalf("overridden thresholds = %+v, want 8000/4000", diag.PiCompact)
		}

		var jbuf bytes.Buffer
		if err := writeDoctorJSON(&jbuf, diag); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(jbuf.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		pc, ok := m["pi_compact"].(map[string]any)
		if !ok || pc["enabled"] != true || pc["reserve_tokens"] != float64(8000) {
			t.Fatalf("json pi_compact = %v", m["pi_compact"])
		}

		var hbuf bytes.Buffer
		writeDoctorHuman(&hbuf, diag)
		if !bytes.Contains(hbuf.Bytes(), []byte("pi_compact: ON (reserve=8000 keep_recent=4000")) {
			t.Fatalf("human output missing pi_compact ON line:\n%s", hbuf.String())
		}
	})
}
