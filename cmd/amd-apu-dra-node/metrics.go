package main

import (
	"context"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/janpuc/amd-apu-dra-driver/pkg/dra"
	"github.com/janpuc/amd-apu-dra-driver/pkg/drm"
)

type nodeMetrics struct {
	nodeName string

	nodeGTTTotal       *prometheus.GaugeVec
	nodeGTTUsed        *prometheus.GaugeVec
	nodeGTTAdvertised  *prometheus.GaugeVec
	nodeVRAMTotal      *prometheus.GaugeVec
	nodeVRAMUsed       *prometheus.GaugeVec
	nodeMemAvailable   prometheus.Gauge
	nodePSISomeAvg10   prometheus.Gauge
	nodePSIFullAvg10   prometheus.Gauge
	nodePressureTaint  *prometheus.GaugeVec
	nodeDPMHigh        *prometheus.GaugeVec
	dmemAvailable      prometheus.Gauge

	podGTTBytes        *prometheus.GaugeVec
	podVRAMBytes       *prometheus.GaugeVec
	podGTTLimitBytes   *prometheus.GaugeVec
	podVRAMLimitBytes  *prometheus.GaugeVec
	podComputeSeconds  *prometheus.GaugeVec
	podVCNSeconds      *prometheus.GaugeVec
}

func newNodeMetrics(reg prometheus.Registerer, nodeName string) *nodeMetrics {
	m := &nodeMetrics{
		nodeName: nodeName,
		nodeGTTTotal: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_node_gtt_total_bytes",
			Help: "Total kernel GTT memory pool reported by amdgpu sysfs.",
		}, []string{"node", "device", "card"}),
		nodeGTTUsed: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_node_gtt_used_bytes",
			Help: "Currently used GTT memory reported by amdgpu sysfs.",
		}, []string{"node", "device", "card"}),
		nodeGTTAdvertised: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_node_gtt_advertised_bytes",
			Help: "Dynamic GTT capacity currently advertised in the node ResourceSlice.",
		}, []string{"node", "device", "card"}),
		nodeVRAMTotal: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_node_vram_total_bytes",
			Help: "Total carve-out VRAM reported by amdgpu sysfs.",
		}, []string{"node", "device", "card"}),
		nodeVRAMUsed: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_node_vram_used_bytes",
			Help: "Currently used VRAM reported by amdgpu sysfs.",
		}, []string{"node", "device", "card"}),
		nodeMemAvailable: prometheus.NewGauge(prometheus.GaugeOpts{
			Name:        "amd_apu_dra_node_mem_available_bytes",
			Help:        "Host MemAvailable from /proc/meminfo.",
			ConstLabels: prometheus.Labels{"node": nodeName},
		}),
		nodePSISomeAvg10: prometheus.NewGauge(prometheus.GaugeOpts{
			Name:        "amd_apu_dra_node_psi_memory_some_avg10",
			Help:        "Host memory PSI some avg10 percentage.",
			ConstLabels: prometheus.Labels{"node": nodeName},
		}),
		nodePSIFullAvg10: prometheus.NewGauge(prometheus.GaugeOpts{
			Name:        "amd_apu_dra_node_psi_memory_full_avg10",
			Help:        "Host memory PSI full avg10 percentage.",
			ConstLabels: prometheus.Labels{"node": nodeName},
		}),
		nodePressureTaint: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_node_memory_pressure_taint",
			Help: "1 when the device currently carries a memory-pressure NoSchedule taint.",
		}, []string{"node", "device"}),
		nodeDPMHigh: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_node_dpm_high",
			Help: "1 when the DPM power governor is holding the APU in high performance mode.",
		}, []string{"node", "device", "card"}),
		dmemAvailable: prometheus.NewGauge(prometheus.GaugeOpts{
			Name:        "amd_apu_dra_node_dmem_cgroup_available",
			Help:        "1 when the host kernel exposes the cgroup v2 dmem controller.",
			ConstLabels: prometheus.Labels{"node": nodeName},
		}),
		podGTTBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_pod_gtt_bytes",
			Help: "Resident GTT bytes used by a pod from amdgpu fdinfo.",
		}, []string{"node", "namespace", "pod", "claim", "priority"}),
		podVRAMBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_pod_vram_bytes",
			Help: "Resident VRAM bytes used by a pod from amdgpu fdinfo.",
		}, []string{"node", "namespace", "pod", "claim", "priority"}),
		podGTTLimitBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_pod_gtt_limit_bytes",
			Help: "Allocated DRA GTT capacity limit for a pod.",
		}, []string{"node", "namespace", "pod", "claim", "priority"}),
		podVRAMLimitBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_pod_vram_limit_bytes",
			Help: "Allocated DRA VRAM capacity limit for a pod.",
		}, []string{"node", "namespace", "pod", "claim", "priority"}),
		podComputeSeconds: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_pod_engine_compute_seconds",
			Help: "Cumulative amdgpu compute engine time in seconds from fdinfo.",
		}, []string{"node", "namespace", "pod", "claim", "priority"}),
		podVCNSeconds: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amd_apu_dra_pod_engine_vcn_seconds",
			Help: "Cumulative amdgpu VCN decode and encode engine time in seconds from fdinfo.",
		}, []string{"node", "namespace", "pod", "claim", "priority"}),
	}

	reg.MustRegister(
		m.nodeGTTTotal,
		m.nodeGTTUsed,
		m.nodeGTTAdvertised,
		m.nodeVRAMTotal,
		m.nodeVRAMUsed,
		m.nodeMemAvailable,
		m.nodePSISomeAvg10,
		m.nodePSIFullAvg10,
		m.nodePressureTaint,
		m.nodeDPMHigh,
		m.dmemAvailable,
		m.podGTTBytes,
		m.podVRAMBytes,
		m.podGTTLimitBytes,
		m.podVRAMLimitBytes,
		m.podComputeSeconds,
		m.podVCNSeconds,
	)
	return m
}

func (p *nodePlugin) runTelemetryLoop(ctx context.Context) {
	ticker := time.NewTicker(p.cfg.TelemetryInterval)
	defer ticker.Stop()

	p.collectOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.collectOnce(ctx)
		}
	}
}

type claimMetaForPod struct {
	claimName  string
	gttLimit   int64
	vramLimit  int64
	priority   string
}

func (p *nodePlugin) collectOnce(ctx context.Context) {
	mem, err := drm.ReadHostMemory("/proc")
	if err == nil {
		p.metrics.nodeMemAvailable.Set(float64(mem.MemAvailableBytes))
		p.metrics.nodePSISomeAvg10.Set(mem.PSISomeAvg10)
		p.metrics.nodePSIFullAvg10.Set(mem.PSIFullAvg10)
	}

	p.mu.RLock()
	podStore := p.podStore
	claimStore := p.claimStore
	p.mu.RUnlock()

	// Build pod UID -> claim metadata index from active node claims.
	claimByPodUID := make(map[string]claimMetaForPod)
	gpuPodUIDs := make(map[string]struct{})
	if claimStore != nil {
		for _, obj := range claimStore.List() {
			claim, ok := obj.(*resourcev1.ResourceClaim)
			if !ok || !p.claimBelongsToNode(claim) {
				continue
			}
			var gttLim, vramLim, cus, vcns int64
			for _, alloc := range claim.Status.Allocation.Devices.Results {
				if alloc.Driver != p.cfg.DriverName || alloc.Pool != p.cfg.NodeName {
					continue
				}
				gttLim += quantityBytesOrDefault(alloc.ConsumedCapacity, dra.CapacityGTTMemory, p.policy.GTTDefaultBytes)
				vramLim += quantityBytesOrDefault(alloc.ConsumedCapacity, dra.CapacityVRAMMemory, p.policy.VRAMDefaultBytes)
				cus += quantityBytesOrDefault(alloc.ConsumedCapacity, dra.CapacityComputeUnits, 0)
				vcns += quantityBytesOrDefault(alloc.ConsumedCapacity, dra.CapacityVCNSessions, 0)
			}
			prio := claim.Annotations[dra.AnnotationPriority]
			if prio == "" {
				prio = dra.InferPriority(vcns, cus)
			} else {
				prio = dra.NormalizePriority(prio)
			}
			for _, ref := range claim.Status.ReservedFor {
				if ref.Resource == "pods" {
					uid := strings.ToLower(string(ref.UID))
					gpuPodUIDs[uid] = struct{}{}
					claimByPodUID[uid] = claimMetaForPod{
						claimName: claim.Name,
						gttLimit:  gttLim,
						vramLimit: vramLim,
						priority:  prio,
					}
				}
			}
		}
	}

	// Build pod UID -> Pod index and include any pod on this node declaring a ResourceClaim.
	podsByUID := make(map[string]*corev1.Pod)
	if podStore != nil {
		for _, obj := range podStore.List() {
			pod, ok := obj.(*corev1.Pod)
			if !ok {
				continue
			}
			uid := strings.ToLower(string(pod.UID))
			podsByUID[uid] = pod
			if len(pod.Spec.ResourceClaims) > 0 {
				gpuPodUIDs[uid] = struct{}{}
			}
		}
	}

	usageMap, err := drm.CollectPodUsage(drm.FDInfoOptions{
		AllowedPodUIDs: gpuPodUIDs,
	})
	if err != nil {
		p.logger.Warn("fdinfo collection error", "err", err)
		usageMap = map[string]drm.PodUsage{}
	}

	allocByDev, allocKnown := p.allocatedGTTByDevice()

	p.mu.Lock()
	for i := range p.devices {
		_ = drm.RefreshUsage(&p.devices[i], drm.DiscoverOptions{})
		p.devices[i].AllocatedGTTKnown = allocKnown
		p.devices[i].AllocatedGTT = allocByDev[p.devices[i].Name]
		p.devicesByName[p.devices[i].Name] = p.devices[i]
	}
	devs := append([]drm.Device(nil), p.devices...)
	p.lastPodUsage = usageMap
	p.mu.Unlock()

	// Reset pod gauge vectors so terminated pods do not linger in Prometheus.
	p.metrics.podGTTBytes.Reset()
	p.metrics.podVRAMBytes.Reset()
	p.metrics.podGTTLimitBytes.Reset()
	p.metrics.podVRAMLimitBytes.Reset()
	p.metrics.podComputeSeconds.Reset()
	p.metrics.podVCNSeconds.Reset()

	// Emit metrics for every pod that either holds a DRA claim or has active amdgpu fdinfo.
	seenPods := make(map[string]struct{})
	for uid := range claimByPodUID {
		seenPods[uid] = struct{}{}
	}
	for uid := range usageMap {
		seenPods[uid] = struct{}{}
	}

	var podEntries []podStatusEntry
	var totalComputeSec, totalVCNSec float64
	for uid := range seenPods {
		pod := podsByUID[uid]
		cm, hasClaim := claimByPodUID[uid]
		u := usageMap[uid]
		totalComputeSec += u.ComputeSeconds
		totalVCNSec += u.VCNSeconds

		ns := "unknown"
		podName := uid
		podIP := ""
		priority := cm.priority
		sleepURL := ""
		sleepMethod := ""

		if pod != nil {
			ns = pod.Namespace
			podName = pod.Name
			podIP = pod.Status.PodIP
			if annPrio := pod.Annotations[dra.AnnotationPriority]; annPrio != "" {
				priority = dra.NormalizePriority(annPrio)
			}
			sleepURL = pod.Annotations[dra.AnnotationSleepURL]
			sleepMethod = pod.Annotations[dra.AnnotationSleepMethod]
		}
		if priority == "" {
			priority = dra.PriorityInteractive
		}
		claimName := cm.claimName
		if !hasClaim {
			claimName = "unmanaged"
		}

		labels := prometheus.Labels{
			"node":      p.cfg.NodeName,
			"namespace": ns,
			"pod":       podName,
			"claim":     claimName,
			"priority":  priority,
		}
		p.metrics.podGTTBytes.With(labels).Set(float64(u.GTTBytes))
		p.metrics.podVRAMBytes.With(labels).Set(float64(u.VRAMBytes))
		p.metrics.podGTTLimitBytes.With(labels).Set(float64(cm.gttLimit))
		p.metrics.podVRAMLimitBytes.With(labels).Set(float64(cm.vramLimit))
		p.metrics.podComputeSeconds.With(labels).Set(u.ComputeSeconds)
		p.metrics.podVCNSeconds.With(labels).Set(u.VCNSeconds)

		podEntries = append(podEntries, podStatusEntry{
			Namespace:      ns,
			Name:           podName,
			PodUID:         uid,
			PodIP:          podIP,
			ClaimName:      claimName,
			Priority:       priority,
			SleepURL:       sleepURL,
			SleepMethod:    sleepMethod,
			GTTUsedBytes:   u.GTTBytes,
			VRAMUsedBytes:  u.VRAMBytes,
			GTTLimitBytes:  cm.gttLimit,
			VRAMLimitBytes: cm.vramLimit,
			ComputeSeconds: u.ComputeSeconds,
			VCNSeconds:     u.VCNSeconds,
		})
	}

	if p.powerGov != nil {
		lvl, changed, govErr := p.powerGov.Observe(time.Now(), totalComputeSec, totalVCNSec)
		if govErr != nil {
			p.logger.Warn("DPM power governor disabled after sysfs write error", "err", govErr)
		} else if changed {
			p.logger.Info("switched amdgpu DPM performance level", "node", p.cfg.NodeName, "level", lvl)
		}
	}

	dpmHighVal := 0.0
	if p.powerGov != nil && p.powerGov.IsHigh() {
		dpmHighVal = 1.0
	}

	var devEntries []deviceStatusEntry
	for _, d := range devs {
		capInfo := dra.ComputeCapacity(d, mem, p.policy)
		healthy := drm.CheckHealth(d, drm.DiscoverOptions{}) == nil

		p.metrics.nodeGTTTotal.WithLabelValues(p.cfg.NodeName, d.Name, d.CardName).Set(float64(d.GTTTotal))
		p.metrics.nodeGTTUsed.WithLabelValues(p.cfg.NodeName, d.Name, d.CardName).Set(float64(d.GTTUsed))
		p.metrics.nodeGTTAdvertised.WithLabelValues(p.cfg.NodeName, d.Name, d.CardName).Set(float64(capInfo.AdvertisedGTTBytes))
		p.metrics.nodeVRAMTotal.WithLabelValues(p.cfg.NodeName, d.Name, d.CardName).Set(float64(d.VRAMTotal))
		p.metrics.nodeVRAMUsed.WithLabelValues(p.cfg.NodeName, d.Name, d.CardName).Set(float64(d.VRAMUsed))
		p.metrics.nodeDPMHigh.WithLabelValues(p.cfg.NodeName, d.Name, d.CardName).Set(dpmHighVal)
		if capInfo.MemoryPressureTaint {
			p.metrics.nodePressureTaint.WithLabelValues(p.cfg.NodeName, d.Name).Set(1)
		} else {
			p.metrics.nodePressureTaint.WithLabelValues(p.cfg.NodeName, d.Name).Set(0)
		}

		devEntries = append(devEntries, deviceStatusEntry{
			Name:                d.Name,
			CardName:            d.CardName,
			DeviceID:            d.DeviceID,
			GTTTotalBytes:       d.GTTTotal,
			GTTUsedBytes:        d.GTTUsed,
			GTTAdvertisedBytes:  capInfo.AdvertisedGTTBytes,
			VRAMTotalBytes:      d.VRAMTotal,
			VRAMUsedBytes:       d.VRAMUsed,
			MemoryPressureTaint: capInfo.MemoryPressureTaint,
			Healthy:             healthy,
		})
	}

	snap := nodeStatusSnapshot{
		NodeName:          p.cfg.NodeName,
		Timestamp:         time.Now().UTC(),
		MemTotalBytes:     mem.MemTotalBytes,
		MemAvailableBytes: mem.MemAvailableBytes,
		PSISomeAvg10:      mem.PSISomeAvg10,
		PSIFullAvg10:      mem.PSIFullAvg10,
		DMEMAvailable:     p.dmemBackend.Available(),
		Devices:           devEntries,
		Pods:              podEntries,
	}

	p.mu.Lock()
	p.lastSnapshot = snap
	p.mu.Unlock()

	if err := p.publishSlice(ctx, false); err != nil {
		p.logger.Warn("dynamic ResourceSlice republish failed", "err", err)
	}
}

func (p *nodePlugin) statusSnapshot() nodeStatusSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lastSnapshot
}

func quantityBytesOrDefault(caps map[resourcev1.QualifiedName]resource.Quantity, key resourcev1.QualifiedName, def int64) int64 {
	if caps == nil {
		return def
	}
	if q, ok := caps[key]; ok {
		return q.Value()
	}
	return def
}
