package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestMuxWakeProxyAndIdleSleepWithControllerLeases(t *testing.T) {
	var wakeCalls, sleepCalls, leaseAcquires, leaseReleases atomic.Int32
	var isAwake atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wake":
			wakeCalls.Add(1)
			isAwake.Store(true)
			w.WriteHeader(http.StatusOK)
		case "/sleep":
			sleepCalls.Add(1)
			isAwake.Store(false)
			w.WriteHeader(http.StatusOK)
		case "/health":
			if isAwake.Load() {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/leases/acquire":
			leaseAcquires.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"granted":true}`))
		case "/api/v1/leases/release":
			leaseReleases.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"released":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer controller.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ms, err := newMuxServer(MuxConfig{
		ControllerURL: controller.URL,
		Backends: []BackendConfig{
			{
				Name:        "whisper",
				PathPrefix:  "/",
				UpstreamURL: upstream.URL,
				Priority:    "batch",
				GTTMiB:      512,
				IdleTimeout: 50 * time.Millisecond,
				WakeTimeout: 2 * time.Second,
				WakePath:    "/wake",
				SleepPath:   "/sleep",
				HealthPath:  "/health",
			},
		},
	}, logger)
	if err != nil {
		t.Fatal(err)
	}

	muxHTTP := httptest.NewServer(ms.handler())
	defer muxHTTP.Close()

	// First request acquires lease, wakes backend, verifies health, and proxies response.
	resp, err := http.Get(muxHTTP.URL + "/v1/embeddings")
	if err != nil {
		t.Fatalf("GET through mux failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("unexpected proxied response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if leaseAcquires.Load() != 1 || wakeCalls.Load() != 1 {
		t.Fatalf("expected 1 lease acquire and 1 wake call, got lease=%d wake=%d", leaseAcquires.Load(), wakeCalls.Load())
	}

	// Idle reaper sleeps backend and releases GTT lease.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ms.runIdleReaper(ctx, 20*time.Millisecond)

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if sleepCalls.Load() >= 1 && leaseReleases.Load() >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if sleepCalls.Load() != 1 || leaseReleases.Load() != 1 {
		t.Fatalf("expected idle sleep and lease release, got sleep=%d release=%d", sleepCalls.Load(), leaseReleases.Load())
	}

	// Verify /_mux/status reports sleeping.
	stResp, err := http.Get(muxHTTP.URL + "/_mux/status")
	if err != nil {
		t.Fatal(err)
	}
	var statuses []map[string]any
	_ = json.NewDecoder(stResp.Body).Decode(&statuses)
	_ = stResp.Body.Close()
	if len(statuses) != 1 || statuses[0]["state"] != "sleeping" {
		t.Fatalf("expected sleeping status, got %+v", statuses)
	}
}
