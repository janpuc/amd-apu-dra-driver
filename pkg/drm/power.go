package drm

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// DPMLevel names the amdgpu power_dpm_force_performance_level sysfs states used by the governor.
const (
	DPMLevelAuto = "auto"
	DPMLevelHigh = "high"
)

// PowerGovernor dynamically switches amdgpu DPM between auto and high based on live engine activity.
type PowerGovernor struct {
	mu          sync.Mutex
	sysClassDRM string
	cards       []string
	idleHold    time.Duration
	enabled     bool
	disabledErr error

	initialized bool
	prevCompute float64
	prevVCN     float64
	lastActive  time.Time
	current     string
}

// NewPowerGovernor creates a DPM governor for the given DRM card names (for example card0).
func NewPowerGovernor(sysClassDRM string, cards []string, idleHold time.Duration, enabled bool) *PowerGovernor {
	if sysClassDRM == "" {
		sysClassDRM = "/sys/class/drm"
	}
	if idleHold <= 0 {
		idleHold = 15 * time.Second
	}
	copied := append([]string(nil), cards...)
	return &PowerGovernor{
		sysClassDRM: sysClassDRM,
		cards:       copied,
		idleHold:    idleHold,
		enabled:     enabled && len(copied) > 0,
		current:     DPMLevelAuto,
	}
}

// Observe inspects cumulative compute and VCN engine seconds and switches DPM state when needed.
// Returns the active DPM level, whether the level changed, and any first-time sysfs error.
func (g *PowerGovernor) Observe(now time.Time, totalComputeSec, totalVCNSec float64) (string, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.enabled {
		return g.current, false, nil
	}

	if !g.initialized {
		g.initialized = true
		g.prevCompute = totalComputeSec
		g.prevVCN = totalVCNSec
		return g.current, false, nil
	}

	const eps = 1e-4
	active := totalComputeSec > g.prevCompute+eps || totalVCNSec > g.prevVCN+eps
	// If pods restarted and counters dropped while still nonzero, treat as new baseline without spuriously boosting.
	g.prevCompute = totalComputeSec
	g.prevVCN = totalVCNSec

	if active {
		g.lastActive = now
		if g.current != DPMLevelHigh {
			if err := g.writeAllLocked(DPMLevelHigh); err != nil {
				g.enabled = false
				g.disabledErr = err
				return g.current, false, err
			}
			g.current = DPMLevelHigh
			return g.current, true, nil
		}
		return g.current, false, nil
	}

	if g.current == DPMLevelHigh && now.Sub(g.lastActive) >= g.idleHold {
		if err := g.writeAllLocked(DPMLevelAuto); err != nil {
			g.enabled = false
			g.disabledErr = err
			return g.current, false, err
		}
		g.current = DPMLevelAuto
		return g.current, true, nil
	}

	return g.current, false, nil
}

// IsHigh returns true when the governor is currently holding cards in DPM high mode.
func (g *PowerGovernor) IsHigh() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.current == DPMLevelHigh
}

// Close restores managed cards to auto DPM on graceful daemon shutdown.
func (g *PowerGovernor) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled || g.current == DPMLevelAuto {
		return
	}
	_ = g.writeAllLocked(DPMLevelAuto)
	g.current = DPMLevelAuto
}

func (g *PowerGovernor) writeAllLocked(level string) error {
	for _, card := range g.cards {
		p := filepath.Join(g.sysClassDRM, card, "device", "power_dpm_force_performance_level")
		if err := os.WriteFile(p, []byte(level+"\n"), 0o644); err != nil {
			return fmt.Errorf("write %s=%s: %w", p, level, err)
		}
	}
	return nil
}
