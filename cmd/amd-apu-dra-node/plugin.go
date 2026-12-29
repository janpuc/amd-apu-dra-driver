package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/janpuc/amd-apu-dra-driver/pkg/cdi"
	"github.com/janpuc/amd-apu-dra-driver/pkg/dra"
	"github.com/janpuc/amd-apu-dra-driver/pkg/drm"
)

type nodePluginParams struct {
	logger            *slog.Logger
	kubeClient        kubernetes.Interface
	cfg               config
	policy            dra.SlicePolicy
	devices           []drm.Device
	cdiWriter         *cdi.Writer
	dmemBackend       *drm.DMEMBackend
	powerGov          *drm.PowerGovernor
	metrics           *nodeMetrics
	hostLayerLibPath  string
	hostLayerJSONPath string
	cancelMain        context.CancelFunc
}

type nodeStatusSnapshot struct {
	NodeName          string              `json:"nodeName"`
	Timestamp         time.Time           `json:"timestamp"`
	MemTotalBytes     uint64              `json:"memTotalBytes"`
	MemAvailableBytes uint64              `json:"memAvailableBytes"`
	PSISomeAvg10      float64             `json:"psiSomeAvg10"`
	PSIFullAvg10      float64             `json:"psiFullAvg10"`
	DMEMAvailable     bool                `json:"dmemAvailable"`
	Devices           []deviceStatusEntry `json:"devices"`
	Pods              []podStatusEntry    `json:"pods"`
}

type deviceStatusEntry struct {
	Name                string `json:"name"`
	CardName            string `json:"cardName"`
	DeviceID            string `json:"deviceID"`
	GTTTotalBytes       uint64 `json:"gttTotalBytes"`
	GTTUsedBytes        uint64 `json:"gttUsedBytes"`
	GTTAdvertisedBytes  int64  `json:"gttAdvertisedBytes"`
	VRAMTotalBytes      uint64 `json:"vramTotalBytes"`
	VRAMUsedBytes       uint64 `json:"vramUsedBytes"`
	MemoryPressureTaint bool   `json:"memoryPressureTaint"`
	Healthy             bool   `json:"healthy"`
}

type podStatusEntry struct {
	Namespace      string  `json:"namespace"`
	Name           string  `json:"name"`
	PodUID         string  `json:"podUID"`
	PodIP          string  `json:"podIP"`
	ClaimName      string  `json:"claimName"`
	Priority       string  `json:"priority"`
	SleepURL       string  `json:"sleepURL,omitempty"`
	SleepMethod    string  `json:"sleepMethod,omitempty"`
	GTTUsedBytes   uint64  `json:"gttUsedBytes"`
	VRAMUsedBytes  uint64  `json:"vramUsedBytes"`
	GTTLimitBytes  int64   `json:"gttLimitBytes"`
	VRAMLimitBytes int64   `json:"vramLimitBytes"`
	ComputeSeconds float64 `json:"computeSeconds"`
	VCNSeconds     float64 `json:"vcnSeconds"`
}

type nodePlugin struct {
	logger            *slog.Logger
	kubeClient        kubernetes.Interface
	cfg               config
	policy            dra.SlicePolicy
	cdiWriter         *cdi.Writer
	dmemBackend       *drm.DMEMBackend
	powerGov          *drm.PowerGovernor
	metrics           *nodeMetrics
	hostLayerLibPath  string
	hostLayerJSONPath string
	cancelMain        context.CancelFunc

	mu             sync.RWMutex
	devices        []drm.Device
	devicesByName  map[string]drm.Device
	helper         *kubeletplugin.Helper
	podStore       cache.Store
	claimStore     cache.Store
	sliceDebouncer *dra.SliceDebouncer
	lastPodUsage   map[string]drm.PodUsage
	lastSnapshot   nodeStatusSnapshot

	claimSyncCh chan string
}

func newNodePlugin(p nodePluginParams) *nodePlugin {
	byName := make(map[string]drm.Device, len(p.devices))
	for _, d := range p.devices {
		byName[d.Name] = d
	}
	return &nodePlugin{
		logger:            p.logger,
		kubeClient:        p.kubeClient,
		cfg:               p.cfg,
		policy:            p.policy,
		devices:           p.devices,
		devicesByName:     byName,
		cdiWriter:         p.cdiWriter,
		dmemBackend:       p.dmemBackend,
		powerGov:          p.powerGov,
		metrics:           p.metrics,
		hostLayerLibPath:  p.hostLayerLibPath,
		hostLayerJSONPath: p.hostLayerJSONPath,
		cancelMain:        p.cancelMain,
		sliceDebouncer:    dra.NewSliceDebouncer(p.cfg.SliceMinInterval),
		lastPodUsage:      make(map[string]drm.PodUsage),
		claimSyncCh:       make(chan string, 128),
	}
}

func (p *nodePlugin) setHelper(h *kubeletplugin.Helper) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.helper = h
}

func (p *nodePlugin) setStores(podStore, claimStore cache.Store) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.podStore = podStore
	p.claimStore = claimStore
}

// PrepareResourceClaims implements kubeletplugin.DRAPlugin.
func (p *nodePlugin) PrepareResourceClaims(ctx context.Context, claims []*resourcev1.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	results := make(map[types.UID]kubeletplugin.PrepareResult, len(claims))

	for _, claim := range claims {
		res := p.prepareSingleClaim(ctx, claim)
		results[claim.UID] = res
	}
	return results, nil
}

func (p *nodePlugin) prepareSingleClaim(_ context.Context, claim *resourcev1.ResourceClaim) kubeletplugin.PrepareResult {
	if claim.Status.Allocation == nil {
		return kubeletplugin.PrepareResult{Err: fmt.Errorf("claim %s/%s has no allocation", claim.Namespace, claim.Name)}
	}

	p.mu.RLock()
	devicesByName := p.devicesByName
	p.mu.RUnlock()

	var prepared []kubeletplugin.Device

	for _, alloc := range claim.Status.Allocation.Devices.Results {
		if alloc.Driver != p.cfg.DriverName || alloc.Pool != p.cfg.NodeName {
			continue
		}
		dev, ok := devicesByName[alloc.Device]
		if !ok {
			return kubeletplugin.PrepareResult{Err: fmt.Errorf("device %q not found on node %s", alloc.Device, p.cfg.NodeName)}
		}
		if err := drm.CheckHealth(dev, drm.DiscoverOptions{}); err != nil {
			return kubeletplugin.PrepareResult{Err: fmt.Errorf("device %s unhealthy: %w", dev.Name, err)}
		}

		gttBytes := consumedOrDefault(alloc.ConsumedCapacity, dra.CapacityGTTMemory, p.policy.GTTDefaultBytes)
		vramBytes := consumedOrDefault(alloc.ConsumedCapacity, dra.CapacityVRAMMemory, p.policy.VRAMDefaultBytes)
		cus := consumedOrDefault(alloc.ConsumedCapacity, dra.CapacityComputeUnits, 0)
		vcns := consumedOrDefault(alloc.ConsumedCapacity, dra.CapacityVCNSessions, 0)

		priority := claim.Annotations[dra.AnnotationPriority]
		if priority == "" {
			priority = dra.InferPriority(vcns, cus)
		} else {
			priority = dra.NormalizePriority(priority)
		}

		injectVK := p.cfg.EnableVulkanLayer && cus > 0
		if raw, exists := claim.Annotations[dra.AnnotationVulkanLayer]; exists {
			injectVK = strings.EqualFold(raw, "true") || raw == "1"
		}

		shareIDStr := ""
		if alloc.ShareID != nil {
			shareIDStr = string(*alloc.ShareID)
		}

		cdiID, err := p.cdiWriter.WriteClaimSpec(cdi.ClaimSpecParams{
			DriverName:        p.cfg.DriverName,
			NodeName:          p.cfg.NodeName,
			ClaimUID:          string(claim.UID),
			ShareID:           shareIDStr,
			Device:            dev,
			GTTLimitBytes:     gttBytes,
			VRAMLimitBytes:    vramBytes,
			ComputeUnits:      cus,
			VCNSessions:       vcns,
			Priority:          priority,
			InjectVulkanLayer: injectVK,
			HostLayerLibPath:  p.hostLayerLibPath,
			HostLayerJSONPath: p.hostLayerJSONPath,
		})
		if err != nil {
			return kubeletplugin.PrepareResult{Err: fmt.Errorf("write CDI spec for claim %s/%s: %w", claim.Namespace, claim.Name, err)}
		}

		// Optional kernel dmem cgroup limits when CONFIG_CGROUP_DMEM is enabled.
		if p.dmemBackend.Available() {
			for _, ref := range claim.Status.ReservedFor {
				if ref.Resource == "pods" {
					if err := p.dmemBackend.ApplyPodLimits(string(ref.UID), dev.CardName, uint64(gttBytes), uint64(vramBytes), 0); err != nil {
						p.logger.Warn("dmem cgroup limit apply deferred", "podUID", ref.UID, "err", err)
					}
				}
			}
		}

		p.logger.Info("prepared DRA claim",
			"claim", claim.Namespace+"/"+claim.Name,
			"claimUID", string(claim.UID),
			"device", dev.Name,
			"gttMiB", gttBytes/dra.MiB,
			"vramMiB", vramBytes/dra.MiB,
			"computeUnits", cus,
			"vcnSessions", vcns,
			"priority", priority,
			"vulkanLayer", injectVK,
			"cdiID", cdiID,
		)

		prepared = append(prepared, kubeletplugin.Device{
			Requests:     []string{alloc.Request},
			PoolName:     alloc.Pool,
			DeviceName:   alloc.Device,
			CDIDeviceIDs: []string{cdiID},
			ShareID:      alloc.ShareID,
		})
	}

	return kubeletplugin.PrepareResult{Devices: prepared}
}

// UnprepareResourceClaims implements kubeletplugin.DRAPlugin.
func (p *nodePlugin) UnprepareResourceClaims(_ context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	results := make(map[types.UID]error, len(claims))
	for _, claim := range claims {
		err := p.cdiWriter.DeleteClaimSpec(string(claim.UID))
		if err != nil {
			p.logger.Error("failed to delete CDI spec", "claim", claim.Namespace+"/"+claim.Name, "uid", string(claim.UID), "err", err)
		} else {
			p.logger.Info("unprepared DRA claim", "claim", claim.Namespace+"/"+claim.Name, "uid", string(claim.UID))
		}
		results[claim.UID] = err
	}
	return results, nil
}

// HandleError implements kubeletplugin.DRAPlugin.
func (p *nodePlugin) HandleError(_ context.Context, err error, msg string) {
	if errors.Is(err, kubeletplugin.ErrRecoverable) {
		p.logger.Warn("recoverable DRA helper error", "msg", msg, "err", err)
		return
	}
	p.logger.Error("fatal DRA helper error", "msg", msg, "err", err)
	if p.cancelMain != nil {
		p.cancelMain()
	}
}

// WatchHealthStatus implements kubeletplugin.DRAPlugin.
func (p *nodePlugin) WatchHealthStatus(ctx context.Context, reports chan<- kubeletplugin.DeviceHealthReport) error {
	send := func() bool {
		p.mu.RLock()
		devs := append([]drm.Device(nil), p.devices...)
		p.mu.RUnlock()

		now := time.Now().UTC()
		out := make([]kubeletplugin.DeviceHealth, 0, len(devs))
		for _, d := range devs {
			status := kubeletplugin.HealthStatusHealthy
			msg := "render node and sysfs healthy"
			if err := drm.CheckHealth(d, drm.DiscoverOptions{}); err != nil {
				status = kubeletplugin.HealthStatusUnhealthy
				msg = err.Error()
			}
			out = append(out, kubeletplugin.DeviceHealth{
				PoolName:           p.cfg.NodeName,
				DeviceName:         d.Name,
				Health:             status,
				LastUpdated:        now,
				HealthCheckTimeout: 30 * time.Second,
				Message:            msg,
			})
		}

		select {
		case <-ctx.Done():
			return false
		case reports <- kubeletplugin.DeviceHealthReport{Devices: out}:
			return true
		}
	}

	if !send() {
		return nil
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if !send() {
				return nil
			}
		}
	}
}

func (p *nodePlugin) checkAllHealthy() error {
	p.mu.RLock()
	devs := append([]drm.Device(nil), p.devices...)
	p.mu.RUnlock()
	for _, d := range devs {
		if err := drm.CheckHealth(d, drm.DiscoverOptions{}); err != nil {
			return err
		}
	}
	return nil
}

func (p *nodePlugin) allocatedGTTByDevice() (map[string]uint64, bool) {
	p.mu.RLock()
	store := p.claimStore
	p.mu.RUnlock()
	if store == nil {
		return nil, false
	}
	totals := make(map[string]uint64)
	for _, obj := range store.List() {
		claim, ok := obj.(*resourcev1.ResourceClaim)
		if !ok || !p.claimBelongsToNode(claim) {
			continue
		}
		for _, alloc := range claim.Status.Allocation.Devices.Results {
			if alloc.Driver != p.cfg.DriverName || alloc.Pool != p.cfg.NodeName {
				continue
			}
			gtt := consumedOrDefault(alloc.ConsumedCapacity, dra.CapacityGTTMemory, p.policy.GTTDefaultBytes)
			if gtt > 0 {
				totals[alloc.Device] += uint64(gtt)
			}
		}
	}
	return totals, true
}

func (p *nodePlugin) publishSlice(ctx context.Context, force bool) error {
	mem, err := drm.ReadHostMemory("/proc")
	if err != nil {
		p.logger.Warn("failed to read host memory snapshot", "err", err)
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
	helper := p.helper
	p.mu.Unlock()

	if helper == nil {
		return nil
	}

	resources, computed := dra.BuildDriverResources(devs, mem, p.policy)
	var newGTT int64
	var newTaint bool
	if len(computed) > 0 {
		newGTT = computed[0].AdvertisedGTTBytes
		newTaint = computed[0].MemoryPressureTaint
	}

	now := time.Now()
	p.mu.Lock()
	shouldPub := p.sliceDebouncer.ShouldPublish(now, newGTT, newTaint, force)
	p.mu.Unlock()
	if !shouldPub {
		return nil
	}

	if err := helper.PublishResources(ctx, resources); err != nil {
		return fmt.Errorf("publish ResourceSlice: %w", err)
	}

	p.mu.Lock()
	p.sliceDebouncer.RecordPublished(now, newGTT, newTaint)
	p.mu.Unlock()

	p.logger.Info("published ResourceSlice",
		"node", p.cfg.NodeName,
		"advertisedGTTMiB", newGTT/dra.MiB,
		"memoryPressureTaint", newTaint,
		"memAvailableMiB", mem.MemAvailableBytes/dra.MiB,
		"psiSomeAvg10", mem.PSISomeAvg10,
	)
	return nil
}

func (p *nodePlugin) enqueueClaimStatusSync(claim *resourcev1.ResourceClaim) {
	if !p.claimBelongsToNode(claim) {
		return
	}
	key := claim.Namespace + "/" + claim.Name
	select {
	case p.claimSyncCh <- key:
	default:
	}
}

func (p *nodePlugin) claimBelongsToNode(claim *resourcev1.ResourceClaim) bool {
	if claim == nil || claim.Status.Allocation == nil {
		return false
	}
	for _, r := range claim.Status.Allocation.Devices.Results {
		if r.Driver == p.cfg.DriverName && r.Pool == p.cfg.NodeName {
			return true
		}
	}
	return false
}

func (p *nodePlugin) runClaimStatusWorker(ctx context.Context) {
	periodic := time.NewTicker(60 * time.Second)
	defer periodic.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case key := <-p.claimSyncCh:
			parts := strings.SplitN(key, "/", 2)
			if len(parts) == 2 {
				p.syncClaimStatus(ctx, parts[0], parts[1])
			}
		case <-periodic.C:
			p.syncAllNodeClaims(ctx)
		}
	}
}

func (p *nodePlugin) syncAllNodeClaims(ctx context.Context) {
	p.mu.RLock()
	store := p.claimStore
	p.mu.RUnlock()
	if store == nil {
		return
	}
	for _, obj := range store.List() {
		claim, ok := obj.(*resourcev1.ResourceClaim)
		if !ok || !p.claimBelongsToNode(claim) {
			continue
		}
		p.syncClaimStatus(ctx, claim.Namespace, claim.Name)
	}
}

func (p *nodePlugin) syncClaimStatus(ctx context.Context, ns, name string) {
	p.mu.RLock()
	store := p.claimStore
	devicesByName := p.devicesByName
	p.mu.RUnlock()

	var claim *resourcev1.ResourceClaim
	if store != nil {
		if obj, exists, err := store.GetByKey(ns + "/" + name); err == nil && exists {
			if c, ok := obj.(*resourcev1.ResourceClaim); ok {
				claim = c
			}
		}
	}
	if claim == nil {
		fetched, err := p.kubeClient.ResourceV1().ResourceClaims(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if !apierrors.IsNotFound(err) {
				p.logger.Warn("get ResourceClaim failed", "claim", ns+"/"+name, "err", err)
			}
			return
		}
		claim = fetched
	}
	if !p.claimBelongsToNode(claim) {
		return
	}

	updated := claim.DeepCopy()
	changed := false

	for _, alloc := range claim.Status.Allocation.Devices.Results {
		if alloc.Driver != p.cfg.DriverName || alloc.Pool != p.cfg.NodeName {
			continue
		}
		dev, exists := devicesByName[alloc.Device]
		var healthErr error
		if !exists {
			healthErr = fmt.Errorf("device %q not present on node %s", alloc.Device, p.cfg.NodeName)
		} else {
			healthErr = drm.CheckHealth(dev, drm.DiscoverOptions{})
		}

		var shareIDPtr *string
		if alloc.ShareID != nil {
			s := string(*alloc.ShareID)
			shareIDPtr = &s
		}

		// Keep ResourceClaim status limited to static allocation metadata and health conditions.
		// Live GTT, VRAM, compute, and VCN telemetry is exported via /metrics and /api/v1/status
		// so etcd is not written on every active inference tick.
		statusPayload := map[string]any{
			"card":              dev.CardName,
			"renderNode":        dev.RenderName,
			"gttLimitBytes":     consumedOrDefault(alloc.ConsumedCapacity, dra.CapacityGTTMemory, p.policy.GTTDefaultBytes),
			"vramLimitBytes":    consumedOrDefault(alloc.ConsumedCapacity, dra.CapacityVRAMMemory, p.policy.VRAMDefaultBytes),
			"dmemCgroupEnabled": p.dmemBackend.Available(),
		}
		rawData, _ := json.Marshal(statusPayload)

		idx := findAllocatedDeviceStatusIndex(updated.Status.Devices, alloc.Driver, alloc.Pool, alloc.Device, shareIDPtr)
		if idx < 0 {
			updated.Status.Devices = append(updated.Status.Devices, resourcev1.AllocatedDeviceStatus{
				Driver:  alloc.Driver,
				Pool:    alloc.Pool,
				Device:  alloc.Device,
				ShareID: shareIDPtr,
			})
			idx = len(updated.Status.Devices) - 1
			changed = true
		}

		entry := &updated.Status.Devices[idx]
		readyCond := metav1.Condition{
			Type:    dra.ConditionReady,
			Status:  metav1.ConditionTrue,
			Reason:  "DeviceHealthy",
			Message: "AMD APU render device verified healthy on node",
		}
		failCond := metav1.Condition{
			Type:    dra.ConditionDeviceUnhealthy,
			Status:  metav1.ConditionFalse,
			Reason:  "DeviceHealthy",
			Message: "No hardware or sysfs fault detected",
		}
		if healthErr != nil {
			readyCond.Status = metav1.ConditionFalse
			readyCond.Reason = "DeviceUnhealthy"
			readyCond.Message = healthErr.Error()
			failCond.Status = metav1.ConditionTrue
			failCond.Reason = "HealthCheckFailed"
			failCond.Message = healthErr.Error()
		}

		if setConditionChanged(&entry.Conditions, readyCond) {
			changed = true
		}
		if setConditionChanged(&entry.Conditions, failCond) {
			changed = true
		}
		if entry.Data == nil || string(entry.Data.Raw) != string(rawData) {
			entry.Data = &runtime.RawExtension{Raw: rawData}
			changed = true
		}
	}

	if !changed {
		return
	}

	if _, err := p.kubeClient.ResourceV1().ResourceClaims(ns).UpdateStatus(ctx, updated, metav1.UpdateOptions{}); err != nil {
		if !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			p.logger.Warn("update ResourceClaim status failed", "claim", ns+"/"+name, "err", err)
		}
	}
}

func findAllocatedDeviceStatusIndex(list []resourcev1.AllocatedDeviceStatus, driver, pool, device string, shareID *string) int {
	for i := range list {
		e := list[i]
		if e.Driver != driver || e.Pool != pool || e.Device != device {
			continue
		}
		sameShare := (e.ShareID == nil && shareID == nil) || (e.ShareID != nil && shareID != nil && *e.ShareID == *shareID)
		if sameShare {
			return i
		}
	}
	return -1
}

func setConditionChanged(conds *[]metav1.Condition, next metav1.Condition) bool {
	existing := meta.FindStatusCondition(*conds, next.Type)
	if existing != nil && existing.Status == next.Status && existing.Reason == next.Reason && existing.Message == next.Message {
		return false
	}
	meta.SetStatusCondition(conds, next)
	return true
}

func consumedOrDefault(caps map[resourcev1.QualifiedName]resource.Quantity, key resourcev1.QualifiedName, def int64) int64 {
	return quantityBytesOrDefault(caps, key, def)
}
