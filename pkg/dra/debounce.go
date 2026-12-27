package dra

import "time"

// SliceDebouncer suppresses ResourceSlice flapping while keeping pressure reactions immediate.
type SliceDebouncer struct {
	MinDeltaBytes  int64
	SharpDropBytes int64
	ShrinkHold     time.Duration
	GrowHold       time.Duration
	MinInterval    time.Duration

	initialized  bool
	lastGTT      int64
	lastTaint    bool
	lastPublish  time.Time
	pendingDir   int
	pendingSince time.Time
}

// NewSliceDebouncer constructs a debouncer with asymmetric shrink/grow hysteresis defaults.
func NewSliceDebouncer(minInterval time.Duration) *SliceDebouncer {
	if minInterval <= 0 {
		minInterval = 30 * time.Second
	}
	return &SliceDebouncer{
		MinDeltaBytes:  128 * MiB,
		SharpDropBytes: 256 * MiB,
		ShrinkHold:     15 * time.Second,
		GrowHold:       minInterval,
		MinInterval:    minInterval,
	}
}

// ShouldPublish returns true when the new ResourceSlice capacity should be written to the API server.
func (d *SliceDebouncer) ShouldPublish(now time.Time, newGTT int64, newTaint bool, force bool) bool {
	if force || !d.initialized {
		return true
	}
	if newTaint != d.lastTaint {
		return true
	}

	diff := newGTT - d.lastGTT
	absDiff := diff
	if absDiff < 0 {
		absDiff = -absDiff
	}
	if absDiff < d.MinDeltaBytes {
		d.pendingDir = 0
		d.pendingSince = time.Time{}
		return false
	}

	// Sharp memory drops publish immediately so the scheduler does not overcommit.
	if diff <= -d.SharpDropBytes {
		return true
	}

	dir := 1
	if diff < 0 {
		dir = -1
	}
	if d.pendingDir != dir {
		d.pendingDir = dir
		d.pendingSince = now
		return false
	}

	if dir < 0 {
		return now.Sub(d.pendingSince) >= d.ShrinkHold
	}
	return now.Sub(d.pendingSince) >= d.GrowHold && now.Sub(d.lastPublish) >= d.MinInterval
}

// RecordPublished updates the debouncer state after a successful ResourceSlice publish.
func (d *SliceDebouncer) RecordPublished(now time.Time, gtt int64, taint bool) {
	d.initialized = true
	d.lastGTT = gtt
	d.lastTaint = taint
	d.lastPublish = now
	d.pendingDir = 0
	d.pendingSince = time.Time{}
}
