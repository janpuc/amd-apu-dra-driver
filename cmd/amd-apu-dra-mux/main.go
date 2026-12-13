package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"sigs.k8s.io/yaml"

	"github.com/janpuc/amd-apu-dra-driver/pkg/dra"
)

// MuxConfig defines one or more on-demand AI HTTP backends proxied by amd-apu-dra-mux.
type MuxConfig struct {
	ControllerURL string          `json:"controllerURL"`
	AdvertiseURL  string          `json:"advertiseURL"`
	Backends      []BackendConfig `json:"backends"`
}

// BackendConfig configures a single sleep-on-idle GPU HTTP service.
type BackendConfig struct {
	Name        string        `json:"name"`
	PathPrefix  string        `json:"pathPrefix"`
	UpstreamURL string        `json:"upstreamURL"`
	Priority    string        `json:"priority"`
	GTTMiB      uint64        `json:"gttMiB"`
	IdleTimeout time.Duration `json:"idleTimeout"`
	WakeTimeout time.Duration `json:"wakeTimeout"`
	SleepPath   string        `json:"sleepPath,omitempty"`
	SleepMethod string        `json:"sleepMethod,omitempty"`
	WakePath    string        `json:"wakePath,omitempty"`
	WakeMethod  string        `json:"wakeMethod,omitempty"`
	HealthPath  string        `json:"healthPath,omitempty"`
}

type backendState int

const (
	stateSleeping backendState = iota
	stateWaking
	stateActive
)

func (s backendState) String() string {
	switch s {
	case stateWaking:
		return "waking"
	case stateActive:
		return "active"
	default:
		return "sleeping"
	}
}

type managedBackend struct {
	cfg           BackendConfig
	upstream      *url.URL
	proxy         *httputil.ReverseProxy
	httpClient    *http.Client
	controllerURL string
	advertiseURL  string
	logger        *slog.Logger
	metrics       *muxMetrics

	mu         sync.Mutex
	state      backendState
	wakeCond   *sync.Cond
	inflight   int
	lastActive time.Time
	lastWakeEr error
}

type muxMetrics struct {
	backendState *prometheus.GaugeVec
	wakesTotal   *prometheus.CounterVec
	sleepsTotal  *prometheus.CounterVec
	reqsTotal    *prometheus.CounterVec
	wakeDuration *prometheus.HistogramVec
}

func newMuxMetrics(reg prometheus.Registerer) *muxMetrics {
	m := &muxMetrics{
		backendState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_mux_backend_state",
			Help: "Backend state: 0=sleeping, 1=waking, 2=active.",
		}, []string{"backend", "priority"}),
		wakesTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "amd_apu_dra_mux_wakes_total",
			Help: "Total backend wake transitions.",
		}, []string{"backend", "result"}),
		sleepsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "amd_apu_dra_mux_sleeps_total",
			Help: "Total backend sleep transitions.",
		}, []string{"backend", "reason"}),
		reqsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "amd_apu_dra_mux_requests_total",
			Help: "Total HTTP requests handled by amd-apu-dra-mux.",
		}, []string{"backend", "status"}),
		wakeDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "amd_apu_dra_mux_wake_duration_seconds",
			Help:    "Duration to acquire a GTT lease and wake an idle backend.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30},
		}, []string{"backend"}),
	}
	if reg != nil {
		reg.MustRegister(m.backendState, m.wakesTotal, m.sleepsTotal, m.reqsTotal, m.wakeDuration)
	}
	return m
}

func newManagedBackend(cfg BackendConfig, controllerURL, advertiseURL string, logger *slog.Logger, metrics *muxMetrics) (*managedBackend, error) {
	u, err := url.Parse(cfg.UpstreamURL)
	if err != nil {
		return nil, fmt.Errorf("parse upstreamURL %q: %w", cfg.UpstreamURL, err)
	}
	if cfg.Priority == "" {
		cfg.Priority = dra.PriorityBatch
	} else {
		cfg.Priority = dra.NormalizePriority(cfg.Priority)
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 5 * time.Minute
	}
	if cfg.WakeTimeout <= 0 {
		cfg.WakeTimeout = 30 * time.Second
	}
	if cfg.SleepMethod == "" {
		cfg.SleepMethod = http.MethodPost
	}
	if cfg.WakeMethod == "" {
		cfg.WakeMethod = http.MethodPost
	}

	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.FlushInterval = -1 // stream SSE and chunked responses immediately

	b := &managedBackend{
		cfg:           cfg,
		upstream:      u,
		proxy:         proxy,
		httpClient:    &http.Client{Timeout: 10 * time.Second},
		controllerURL: strings.TrimRight(controllerURL, "/"),
		advertiseURL:  strings.TrimRight(advertiseURL, "/"),
		logger:        logger,
		metrics:       metrics,
		state:         stateSleeping,
	}
	b.wakeCond = sync.NewCond(&b.mu)
	b.metrics.backendState.WithLabelValues(cfg.Name, cfg.Priority).Set(float64(stateSleeping))
	return b, nil
}

func (b *managedBackend) ensureAwake(ctx context.Context) error {
	b.mu.Lock()
	for {
		switch b.state {
		case stateActive:
			b.inflight++
			b.lastActive = time.Now()
			b.mu.Unlock()
			return nil
		case stateWaking:
			b.wakeCond.Wait()
			if b.state == stateSleeping && b.lastWakeEr != nil {
				err := b.lastWakeEr
				b.mu.Unlock()
				return err
			}
		case stateSleeping:
			b.state = stateWaking
			b.lastWakeEr = nil
			b.metrics.backendState.WithLabelValues(b.cfg.Name, b.cfg.Priority).Set(float64(stateWaking))
			b.mu.Unlock()

			start := time.Now()
			err := b.performWake(ctx)
			elapsed := time.Since(start)

			b.mu.Lock()
			if err != nil {
				b.state = stateSleeping
				b.lastWakeEr = err
				b.metrics.backendState.WithLabelValues(b.cfg.Name, b.cfg.Priority).Set(float64(stateSleeping))
				b.metrics.wakesTotal.WithLabelValues(b.cfg.Name, "error").Inc()
				b.wakeCond.Broadcast()
				b.mu.Unlock()
				return err
			}
			b.state = stateActive
			b.inflight++
			b.lastActive = time.Now()
			b.metrics.backendState.WithLabelValues(b.cfg.Name, b.cfg.Priority).Set(float64(stateActive))
			b.metrics.wakesTotal.WithLabelValues(b.cfg.Name, "ok").Inc()
			b.metrics.wakeDuration.WithLabelValues(b.cfg.Name).Observe(elapsed.Seconds())
			b.wakeCond.Broadcast()
			b.mu.Unlock()
			return nil
		}
	}
}

func (b *managedBackend) finishRequest() {
	b.mu.Lock()
	if b.inflight > 0 {
		b.inflight--
	}
	b.lastActive = time.Now()
	b.mu.Unlock()
}

func (b *managedBackend) performWake(ctx context.Context) error {
	wakeCtx, cancel := context.WithTimeout(ctx, b.cfg.WakeTimeout)
	defer cancel()

	// 1. Acquire GTT lease from amd-apu-dra-controller if configured.
	if b.controllerURL != "" && b.cfg.GTTMiB > 0 {
		if err := b.acquireLease(wakeCtx); err != nil {
			return fmt.Errorf("acquire GTT lease for %s: %w", b.cfg.Name, err)
		}
	}

	// 2. Call explicit wake endpoint if configured.
	if b.cfg.WakePath != "" {
		wakeURL := strings.TrimRight(b.cfg.UpstreamURL, "/") + b.cfg.WakePath
		req, err := http.NewRequestWithContext(wakeCtx, b.cfg.WakeMethod, wakeURL, nil)
		if err != nil {
			_ = b.releaseLease(context.Background())
			return err
		}
		resp, err := b.httpClient.Do(req)
		if err != nil {
			_ = b.releaseLease(context.Background())
			return fmt.Errorf("wake hook %s: %w", wakeURL, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 400 {
			_ = b.releaseLease(context.Background())
			return fmt.Errorf("wake hook %s returned %d", wakeURL, resp.StatusCode)
		}
	}

	// 3. Poll health endpoint until ready if configured.
	if b.cfg.HealthPath != "" {
		healthURL := strings.TrimRight(b.cfg.UpstreamURL, "/") + b.cfg.HealthPath
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			req, _ := http.NewRequestWithContext(wakeCtx, http.MethodGet, healthURL, nil)
			resp, err := b.httpClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return nil
				}
			}
			select {
			case <-wakeCtx.Done():
				_ = b.releaseLease(context.Background())
				return fmt.Errorf("health check %s timed out: %w", healthURL, wakeCtx.Err())
			case <-ticker.C:
			}
		}
	}

	return nil
}

func (b *managedBackend) sleep(ctx context.Context, reason string) error {
	b.mu.Lock()
	if b.state != stateActive || b.inflight > 0 {
		b.mu.Unlock()
		return nil
	}
	b.state = stateSleeping
	b.metrics.backendState.WithLabelValues(b.cfg.Name, b.cfg.Priority).Set(float64(stateSleeping))
	b.mu.Unlock()

	if b.cfg.SleepPath != "" {
		sleepURL := strings.TrimRight(b.cfg.UpstreamURL, "/") + b.cfg.SleepPath
		req, err := http.NewRequestWithContext(ctx, b.cfg.SleepMethod, sleepURL, nil)
		if err == nil {
			if resp, err := b.httpClient.Do(req); err == nil {
				_ = resp.Body.Close()
			} else {
				b.logger.Warn("backend sleep hook failed", "backend", b.cfg.Name, "url", sleepURL, "err", err)
			}
		}
	}

	if b.controllerURL != "" && b.cfg.GTTMiB > 0 {
		_ = b.releaseLease(ctx)
	}
	b.metrics.sleepsTotal.WithLabelValues(b.cfg.Name, reason).Inc()
	b.logger.Info("slept backend and released GTT lease", "backend", b.cfg.Name, "reason", reason)
	return nil
}

func (b *managedBackend) acquireLease(ctx context.Context) error {
	cbURL := ""
	if b.advertiseURL != "" {
		cbURL = fmt.Sprintf("%s/_mux/sleep/%s", b.advertiseURL, b.cfg.Name)
	}
	payload := map[string]any{
		"backendName":      b.cfg.Name,
		"priority":         b.cfg.Priority,
		"gttBytes":         b.cfg.GTTMiB * dra.MiB,
		"sleepCallbackURL": cbURL,
		"ttlSeconds":       int((b.cfg.IdleTimeout + 2*time.Minute).Seconds()),
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.controllerURL+"/api/v1/leases/acquire", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var lr struct {
		Granted bool   `json:"granted"`
		Reason  string `json:"reason"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&lr)
	if resp.StatusCode != http.StatusOK || !lr.Granted {
		return fmt.Errorf("lease denied (%d): %s", resp.StatusCode, lr.Reason)
	}
	return nil
}

func (b *managedBackend) releaseLease(ctx context.Context) error {
	body, _ := json.Marshal(map[string]string{"backendName": b.cfg.Name})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.controllerURL+"/api/v1/leases/release", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (b *managedBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := b.ensureAwake(r.Context()); err != nil {
		b.metrics.reqsTotal.WithLabelValues(b.cfg.Name, "503").Inc()
		http.Error(w, fmt.Sprintf("backend %s unavailable: %v", b.cfg.Name, err), http.StatusServiceUnavailable)
		return
	}
	defer b.finishRequest()

	if b.cfg.PathPrefix != "" && b.cfg.PathPrefix != "/" {
		r.URL.Path = strings.TrimPrefix(r.URL.Path, strings.TrimRight(b.cfg.PathPrefix, "/"))
		if r.URL.Path == "" {
			r.URL.Path = "/"
		}
	}
	b.metrics.reqsTotal.WithLabelValues(b.cfg.Name, "200").Inc()
	b.proxy.ServeHTTP(w, r)
}

type muxServer struct {
	backends []*managedBackend
	byName   map[string]*managedBackend
	reg      *prometheus.Registry
	logger   *slog.Logger
}

func newMuxServer(cfg MuxConfig, logger *slog.Logger) (*muxServer, error) {
	reg := prometheus.NewRegistry()
	metrics := newMuxMetrics(reg)
	s := &muxServer{
		byName: make(map[string]*managedBackend, len(cfg.Backends)),
		reg:    reg,
		logger: logger,
	}
	for _, bcfg := range cfg.Backends {
		mb, err := newManagedBackend(bcfg, cfg.ControllerURL, cfg.AdvertiseURL, logger, metrics)
		if err != nil {
			return nil, err
		}
		s.backends = append(s.backends, mb)
		s.byName[bcfg.Name] = mb
	}
	return s, nil
}

func (s *muxServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(s.reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/_mux/status", func(w http.ResponseWriter, _ *http.Request) {
		type entry struct {
			Name       string `json:"name"`
			State      string `json:"state"`
			Priority   string `json:"priority"`
			GTTMiB     uint64 `json:"gttMiB"`
			Inflight   int    `json:"inflight"`
			PathPrefix string `json:"pathPrefix"`
		}
		var out []entry
		for _, b := range s.backends {
			b.mu.Lock()
			out = append(out, entry{
				Name:       b.cfg.Name,
				State:      b.state.String(),
				Priority:   b.cfg.Priority,
				GTTMiB:     b.cfg.GTTMiB,
				Inflight:   b.inflight,
				PathPrefix: b.cfg.PathPrefix,
			})
			b.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/_mux/sleep/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/_mux/sleep/")
		b, ok := s.byName[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = b.sleep(r.Context(), "preempted")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"slept":true}` + "\n"))
	})

	for _, b := range s.backends {
		prefix := b.cfg.PathPrefix
		if prefix == "" {
			prefix = "/"
		}
		mux.Handle(prefix, b)
	}
	return mux
}

func (s *muxServer) runIdleReaper(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			for _, b := range s.backends {
				b.mu.Lock()
				idle := b.state == stateActive && b.inflight == 0 && now.Sub(b.lastActive) >= b.cfg.IdleTimeout
				b.mu.Unlock()
				if idle {
					_ = b.sleep(ctx, "idle")
				}
			}
		}
	}
}

func main() {
	var (
		listenAddr    string
		configPath    string
		controllerURL string
		advertiseURL  string
		upstreamURL   string
		backendName   string
		priority      string
		gttMiB        uint64
		idleTimeout   time.Duration
		sleepPath     string
		wakePath      string
		healthPath    string
	)
	flag.StringVar(&listenAddr, "listen-addr", ":8090", "HTTP listen address")
	flag.StringVar(&configPath, "config", "", "Optional YAML/JSON config file with multiple backends")
	flag.StringVar(&controllerURL, "controller-url", os.Getenv("CONTROLLER_URL"), "amd-apu-dra-controller HTTP URL for GTT lease coordination")
	flag.StringVar(&advertiseURL, "advertise-url", os.Getenv("ADVERTISE_URL"), "Reachable base URL of this mux instance for preemption sleep callbacks")
	flag.StringVar(&upstreamURL, "upstream-url", os.Getenv("UPSTREAM_URL"), "Single-backend upstream URL when --config is not set")
	flag.StringVar(&backendName, "backend-name", envOrDefault("BACKEND_NAME", "default"), "Single-backend logical name")
	flag.StringVar(&priority, "priority", envOrDefault("BACKEND_PRIORITY", dra.PriorityBatch), "Single-backend priority tier (realtime, interactive, batch)")
	flag.Uint64Var(&gttMiB, "gtt-mib", 896, "Single-backend GTT lease size (MiB)")
	flag.DurationVar(&idleTimeout, "idle-timeout", 5*time.Minute, "Idle duration before sleeping backend and releasing GTT lease")
	flag.StringVar(&sleepPath, "sleep-path", os.Getenv("SLEEP_PATH"), "Optional upstream HTTP path to trigger sleep")
	flag.StringVar(&wakePath, "wake-path", os.Getenv("WAKE_PATH"), "Optional upstream HTTP path to trigger wake")
	flag.StringVar(&healthPath, "health-path", os.Getenv("HEALTH_PATH"), "Optional upstream HTTP health check path after wake")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	var cfg MuxConfig
	if configPath != "" {
		raw, err := os.ReadFile(configPath)
		if err != nil {
			logger.Error("read mux config failed", "path", configPath, "err", err)
			os.Exit(1)
		}
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			logger.Error("parse mux config failed", "path", configPath, "err", err)
			os.Exit(1)
		}
	} else {
		if upstreamURL == "" {
			logger.Error("either --config or --upstream-url must be provided")
			os.Exit(1)
		}
		cfg = MuxConfig{
			ControllerURL: controllerURL,
			AdvertiseURL:  advertiseURL,
			Backends: []BackendConfig{
				{
					Name:        backendName,
					PathPrefix:  "/",
					UpstreamURL: upstreamURL,
					Priority:    priority,
					GTTMiB:      gttMiB,
					IdleTimeout: idleTimeout,
					SleepPath:   sleepPath,
					WakePath:    wakePath,
					HealthPath:  healthPath,
				},
			},
		}
	}

	srv, err := newMuxServer(cfg, logger)
	if err != nil {
		logger.Error("initialize mux server failed", "err", err)
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	go srv.runIdleReaper(ctx, 5*time.Second)

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           srv.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		logger.Info("starting amd-apu-dra-mux", "addr", listenAddr, "backends", len(cfg.Backends))
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("mux HTTP server error", "err", err)
			cancel()
		}
	}()

	<-ctx.Done()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	_ = httpSrv.Shutdown(shutCtx)
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
