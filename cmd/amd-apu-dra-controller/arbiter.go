package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/janpuc/amd-apu-dra-driver/pkg/dra"
)

type nodeStatusResponse struct {
	NodeName          string `json:"nodeName"`
	MemTotalBytes     uint64 `json:"memTotalBytes"`
	MemAvailableBytes uint64 `json:"memAvailableBytes"`
	PSISomeAvg10      float64 `json:"psiSomeAvg10"`
	PSIFullAvg10      float64 `json:"psiFullAvg10"`
	Devices           []struct {
		Name               string `json:"name"`
		GTTTotalBytes      uint64 `json:"gttTotalBytes"`
		GTTUsedBytes       uint64 `json:"gttUsedBytes"`
		GTTAdvertisedBytes int64  `json:"gttAdvertisedBytes"`
	} `json:"devices"`
	Pods []struct {
		Namespace    string  `json:"namespace"`
		Name         string  `json:"name"`
		PodUID       string  `json:"podUID"`
		PodIP        string  `json:"podIP"`
		Priority     string  `json:"priority"`
		SleepURL     string  `json:"sleepURL"`
		SleepMethod  string  `json:"sleepMethod"`
		GTTUsedBytes uint64  `json:"gttUsedBytes"`
		VCNSeconds   float64 `json:"vcnSeconds"`
	} `json:"pods"`
}

// LeaseRequest is sent by amd-apu-dra-mux to acquire an on-demand GTT lease.
type LeaseRequest struct {
	BackendName      string `json:"backendName"`
	Priority         string `json:"priority"`
	GTTBytes         uint64 `json:"gttBytes"`
	SleepCallbackURL string `json:"sleepCallbackURL,omitempty"`
	TTLSeconds       int    `json:"ttlSeconds,omitempty"`
}

// LeaseEntry represents an active GTT lease managed by the controller.
type LeaseEntry struct {
	BackendName      string    `json:"backendName"`
	Priority         string    `json:"priority"`
	GTTBytes         uint64    `json:"gttBytes"`
	SleepCallbackURL string    `json:"sleepCallbackURL,omitempty"`
	AcquiredAt       time.Time `json:"acquiredAt"`
	ExpiresAt        time.Time `json:"expiresAt"`
}

// LeaseResponse is returned by /api/v1/leases/acquire.
type LeaseResponse struct {
	Granted   bool     `json:"granted"`
	Reason    string   `json:"reason,omitempty"`
	Preempted []string `json:"preempted,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
}

type arbiterConfig struct {
	Namespace            string
	NodeLabelSelector    string
	NodeMetricsPort      int
	PollInterval         time.Duration
	CriticalRAMBytes     uint64
	PSIThreshold         float64
	VCNGTTPressureRatio  float64
	SleepCooldown        time.Duration
	LeaseBudgetBytes     uint64
}

type priorityArbiter struct {
	logger     *slog.Logger
	kubeClient kubernetes.Interface
	cfg        arbiterConfig
	httpClient *http.Client

	sleepTriggers *prometheus.CounterVec
	activeLeases  prometheus.Gauge
	leasedBytes   prometheus.Gauge

	mu             sync.Mutex
	lastVCNSeconds map[string]float64
	lastSleepSent  map[string]time.Time
	leases         map[string]LeaseEntry
}

func newPriorityArbiter(logger *slog.Logger, kubeClient kubernetes.Interface, cfg arbiterConfig, reg prometheus.Registerer) *priorityArbiter {
	sleepCtr := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "amd_apu_dra_arbiter_sleep_triggers_total",
		Help: "Number of sleep hooks triggered by the priority arbiter under RAM, PSI, or VCN pressure.",
	}, []string{"node", "namespace", "pod", "reason"})
	leaseGauge := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "amd_apu_dra_controller_active_leases",
		Help: "Number of currently active on-demand GTT leases.",
	})
	leasedBytes := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "amd_apu_dra_controller_leased_gtt_bytes",
		Help: "Total GTT bytes currently reserved by active on-demand leases.",
	})
	if reg != nil {
		reg.MustRegister(sleepCtr, leaseGauge, leasedBytes)
	}
	return &priorityArbiter{
		logger:         logger,
		kubeClient:     kubeClient,
		cfg:            cfg,
		httpClient:     &http.Client{Timeout: 4 * time.Second},
		sleepTriggers:  sleepCtr,
		activeLeases:   leaseGauge,
		leasedBytes:    leasedBytes,
		lastVCNSeconds: make(map[string]float64),
		lastSleepSent:  make(map[string]time.Time),
		leases:         make(map[string]LeaseEntry),
	}
}

func (a *priorityArbiter) Run(ctx context.Context) {
	ticker := time.NewTicker(a.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.expireLeases()
			a.evaluateCluster(ctx)
		}
	}
}

func (a *priorityArbiter) evaluateCluster(ctx context.Context) {
	if a.kubeClient == nil {
		return
	}
	pods, err := a.kubeClient.CoreV1().Pods(a.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: a.cfg.NodeLabelSelector,
	})
	if err != nil {
		a.logger.Warn("arbiter failed to list node plugin pods", "err", err)
		return
	}

	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
			continue
		}
		url := fmt.Sprintf("http://%s:%d/api/v1/status", pod.Status.PodIP, a.cfg.NodeMetricsPort)
		snap, err := a.fetchNodeStatus(ctx, url)
		if err != nil {
			continue
		}
		a.evaluateNode(ctx, snap)
	}
}

func (a *priorityArbiter) fetchNodeStatus(ctx context.Context, url string) (nodeStatusResponse, error) {
	var snap nodeStatusResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return snap, err
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return snap, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return snap, fmt.Errorf("status %d", resp.StatusCode)
	}
	err = json.NewDecoder(resp.Body).Decode(&snap)
	return snap, err
}

func (a *priorityArbiter) evaluateNode(ctx context.Context, snap nodeStatusResponse) {
	criticalRAM := snap.MemTotalBytes > 0 && snap.MemAvailableBytes < a.cfg.CriticalRAMBytes
	highPSI := a.cfg.PSIThreshold > 0 && snap.PSISomeAvg10 >= a.cfg.PSIThreshold

	// Detect active realtime VCN activity via VCN engine time delta.
	vcnActive := false
	a.mu.Lock()
	for _, p := range snap.Pods {
		if dra.NormalizePriority(p.Priority) == dra.PriorityRealtime {
			prev, seen := a.lastVCNSeconds[p.PodUID]
			if seen && p.VCNSeconds > prev {
				vcnActive = true
			}
			a.lastVCNSeconds[p.PodUID] = p.VCNSeconds
		}
	}
	a.mu.Unlock()

	highGTT := false
	for _, d := range snap.Devices {
		if d.GTTTotalBytes > 0 && float64(d.GTTUsedBytes)/float64(d.GTTTotalBytes) >= a.cfg.VCNGTTPressureRatio {
			highGTT = true
		}
	}

	reason := ""
	maxRankToSleep := 0
	if criticalRAM || highPSI {
		reason = "ram_or_psi_pressure"
		maxRankToSleep = dra.PriorityRank(dra.PriorityInteractive)
	} else if vcnActive && highGTT {
		reason = "realtime_vcn_gtt_pressure"
		maxRankToSleep = dra.PriorityRank(dra.PriorityBatch)
	}
	if reason == "" {
		return
	}

	// Sort candidate pods by lowest priority first, then largest GTT footprint.
	type candidate struct {
		namespace   string
		name        string
		podUID      string
		priority    string
		rank        int
		gttUsed     uint64
		sleepURL    string
		sleepMethod string
	}
	var cands []candidate
	for _, p := range snap.Pods {
		if p.SleepURL == "" || p.GTTUsedBytes == 0 {
			continue
		}
		rank := dra.PriorityRank(p.Priority)
		if rank > maxRankToSleep {
			continue
		}
		cands = append(cands, candidate{
			namespace:   p.Namespace,
			name:        p.Name,
			podUID:      p.PodUID,
			priority:    p.Priority,
			rank:        rank,
			gttUsed:     p.GTTUsedBytes,
			sleepURL:    p.SleepURL,
			sleepMethod: p.SleepMethod,
		})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].rank != cands[j].rank {
			return cands[i].rank < cands[j].rank
		}
		return cands[i].gttUsed > cands[j].gttUsed
	})

	for _, c := range cands {
		a.mu.Lock()
		last := a.lastSleepSent[c.podUID]
		if time.Since(last) < a.cfg.SleepCooldown {
			a.mu.Unlock()
			continue
		}
		a.lastSleepSent[c.podUID] = time.Now()
		a.mu.Unlock()

		method := strings.ToUpper(strings.TrimSpace(c.sleepMethod))
		if method == "" {
			method = http.MethodPost
		}
		req, err := http.NewRequestWithContext(ctx, method, c.sleepURL, nil)
		if err != nil {
			continue
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := a.httpClient.Do(req)
		if err != nil {
			a.logger.Warn("sleep hook failed", "node", snap.NodeName, "pod", c.namespace+"/"+c.name, "url", c.sleepURL, "err", err)
			continue
		}
		_ = resp.Body.Close()
		a.sleepTriggers.WithLabelValues(snap.NodeName, c.namespace, c.name, reason).Inc()
		a.logger.Info("triggered priority sleep hook",
			"node", snap.NodeName,
			"pod", c.namespace+"/"+c.name,
			"priority", c.priority,
			"reason", reason,
			"gttUsedMiB", c.gttUsed/dra.MiB,
			"status", resp.StatusCode,
		)
	}
}

func (a *priorityArbiter) handleAcquireLease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req LeaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.BackendName == "" || req.GTTBytes == 0 {
		http.Error(w, "backendName and gttBytes are required", http.StatusBadRequest)
		return
	}
	req.Priority = dra.NormalizePriority(req.Priority)
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}

	resp := a.acquireLease(r.Context(), req, ttl)
	w.Header().Set("Content-Type", "application/json")
	if !resp.Granted {
		w.WriteHeader(http.StatusConflict)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (a *priorityArbiter) acquireLease(ctx context.Context, req LeaseRequest, ttl time.Duration) LeaseResponse {
	a.mu.Lock()
	a.expireLeasesLocked()

	now := time.Now().UTC()
	// Renew existing lease in place.
	if existing, ok := a.leases[req.BackendName]; ok {
		existing.ExpiresAt = now.Add(ttl)
		existing.GTTBytes = req.GTTBytes
		existing.Priority = req.Priority
		if req.SleepCallbackURL != "" {
			existing.SleepCallbackURL = req.SleepCallbackURL
		}
		a.leases[req.BackendName] = existing
		a.updateLeaseMetricsLocked()
		a.mu.Unlock()
		return LeaseResponse{Granted: true, ExpiresAt: existing.ExpiresAt}
	}

	used := a.totalLeasedLocked()
	budget := a.cfg.LeaseBudgetBytes
	var toPreempt []LeaseEntry

	if budget > 0 && used+req.GTTBytes > budget {
		// Find lower-priority leases to preempt.
		reqRank := dra.PriorityRank(req.Priority)
		var lower []LeaseEntry
		for _, le := range a.leases {
			if dra.PriorityRank(le.Priority) < reqRank {
				lower = append(lower, le)
			}
		}
		sort.Slice(lower, func(i, j int) bool {
			ri, rj := dra.PriorityRank(lower[i].Priority), dra.PriorityRank(lower[j].Priority)
			if ri != rj {
				return ri < rj
			}
			return lower[i].AcquiredAt.Before(lower[j].AcquiredAt)
		})

		reclaimed := uint64(0)
		for _, le := range lower {
			toPreempt = append(toPreempt, le)
			reclaimed += le.GTTBytes
			if used-reclaimed+req.GTTBytes <= budget {
				break
			}
		}
		if used-reclaimed+req.GTTBytes > budget {
			a.mu.Unlock()
			return LeaseResponse{
				Granted: false,
				Reason:  fmt.Sprintf("insufficient GTT lease budget: need %d MiB, available %d MiB", req.GTTBytes/dra.MiB, (budget-used)/dra.MiB),
			}
		}
		for _, le := range toPreempt {
			delete(a.leases, le.BackendName)
		}
	}

	entry := LeaseEntry{
		BackendName:      req.BackendName,
		Priority:         req.Priority,
		GTTBytes:         req.GTTBytes,
		SleepCallbackURL: req.SleepCallbackURL,
		AcquiredAt:       now,
		ExpiresAt:        now.Add(ttl),
	}
	a.leases[req.BackendName] = entry
	a.updateLeaseMetricsLocked()
	a.mu.Unlock()

	var preemptedNames []string
	for _, le := range toPreempt {
		preemptedNames = append(preemptedNames, le.BackendName)
		if le.SleepCallbackURL != "" {
			cbReq, err := http.NewRequestWithContext(ctx, http.MethodPost, le.SleepCallbackURL, nil)
			if err == nil {
				cbReq.Header.Set("Content-Type", "application/json")
				if cbResp, err := a.httpClient.Do(cbReq); err == nil {
					_ = cbResp.Body.Close()
				}
			}
		}
	}

	return LeaseResponse{
		Granted:   true,
		Preempted: preemptedNames,
		ExpiresAt: entry.ExpiresAt,
	}
}

func (a *priorityArbiter) handleReleaseLease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var payload struct {
		BackendName string `json:"backendName"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	delete(a.leases, payload.BackendName)
	a.updateLeaseMetricsLocked()
	a.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"released":true}` + "\n"))
}

func (a *priorityArbiter) handleListLeases(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	a.expireLeasesLocked()
	out := make([]LeaseEntry, 0, len(a.leases))
	for _, le := range a.leases {
		out = append(out, le)
	}
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (a *priorityArbiter) expireLeases() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.expireLeasesLocked()
	a.updateLeaseMetricsLocked()
}

func (a *priorityArbiter) expireLeasesLocked() {
	now := time.Now().UTC()
	for k, v := range a.leases {
		if now.After(v.ExpiresAt) {
			delete(a.leases, k)
		}
	}
}

func (a *priorityArbiter) totalLeasedLocked() uint64 {
	var sum uint64
	for _, v := range a.leases {
		sum += v.GTTBytes
	}
	return sum
}

func (a *priorityArbiter) updateLeaseMetricsLocked() {
	a.activeLeases.Set(float64(len(a.leases)))
	a.leasedBytes.Set(float64(a.totalLeasedLocked()))
}
