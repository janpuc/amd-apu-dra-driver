package drm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPowerGovernorLifecycle(t *testing.T) {
	root := t.TempDir()
	devDir := filepath.Join(root, "card0", "device")
	if err := os.MkdirAll(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dpmFile := filepath.Join(devDir, "power_dpm_force_performance_level")
	if err := os.WriteFile(dpmFile, []byte("auto\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	gov := NewPowerGovernor(root, []string{"card0"}, 15*time.Second, true)
	t0 := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)

	// Baseline tick does not boost.
	lvl, changed, err := gov.Observe(t0, 10.0, 2.0)
	if err != nil || changed || lvl != DPMLevelAuto {
		t.Fatalf("baseline: got (%s, %v, %v), want (auto, false, nil)", lvl, changed, err)
	}

	// Compute activity triggers high.
	lvl, changed, err = gov.Observe(t0.Add(5*time.Second), 10.2, 2.0)
	if err != nil || !changed || lvl != DPMLevelHigh {
		t.Fatalf("boost: got (%s, %v, %v), want (high, true, nil)", lvl, changed, err)
	}
	raw, _ := os.ReadFile(dpmFile)
	if strings.TrimSpace(string(raw)) != "high" {
		t.Fatalf("sysfs file = %q, want high", string(raw))
	}

	// Idle for 10s (< 15s hold) stays high.
	lvl, changed, err = gov.Observe(t0.Add(15*time.Second), 10.2, 2.0)
	if err != nil || changed || lvl != DPMLevelHigh {
		t.Fatalf("within hold: got (%s, %v, %v), want (high, false, nil)", lvl, changed, err)
	}

	// Idle for 15s returns to auto.
	lvl, changed, err = gov.Observe(t0.Add(20*time.Second), 10.2, 2.0)
	if err != nil || !changed || lvl != DPMLevelAuto {
		t.Fatalf("after hold: got (%s, %v, %v), want (auto, true, nil)", lvl, changed, err)
	}
	raw, _ = os.ReadFile(dpmFile)
	if strings.TrimSpace(string(raw)) != "auto" {
		t.Fatalf("sysfs file = %q, want auto", string(raw))
	}

	// VCN activity boosts and Close restores auto.
	lvl, changed, err = gov.Observe(t0.Add(25*time.Second), 10.2, 2.5)
	if err != nil || !changed || lvl != DPMLevelHigh {
		t.Fatalf("vcn boost: got (%s, %v, %v), want (high, true, nil)", lvl, changed, err)
	}
	gov.Close()
	raw, _ = os.ReadFile(dpmFile)
	if strings.TrimSpace(string(raw)) != "auto" {
		t.Fatalf("after Close sysfs file = %q, want auto", string(raw))
	}
}
