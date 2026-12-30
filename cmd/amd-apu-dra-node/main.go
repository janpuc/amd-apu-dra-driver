package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/janpuc/amd-apu-dra-driver/pkg/cdi"
	"github.com/janpuc/amd-apu-dra-driver/pkg/dra"
	"github.com/janpuc/amd-apu-dra-driver/pkg/drm"
)

type config struct {
	DriverName              string
	NodeName                string
	CDIDir                  string
	RegistrarDir            string
	PluginsDir              string
	MetricsAddr             string
	VulkanLayerSourceDir    string
	EnableVulkanLayer       bool
	EnableBindingConditions bool
	EnableDPMGovernor       bool
	DPMIdleHold             time.Duration
	SliceMinInterval        time.Duration
	GTTSafetyReserveMiB     uint64
	VRAMSystemReserveMiB    uint64
	HostRAMHeadroomMiB      uint64
	GTTOvercommitRatio      float64
	CriticalRAMMiB          uint64
	CriticalPSISomeAvg10    float64
	VCNSessions             int64
	TelemetryInterval       time.Duration
	Kubeconfig              string
}

func main() {
	var cfg config
	flag.StringVar(&cfg.DriverName, "driver-name", envOrDefault("DRA_DRIVER_NAME", dra.DefaultDriverName), "DRA driver name")
	flag.StringVar(&cfg.NodeName, "node-name", os.Getenv("NODE_NAME"), "Kubernetes node name")
	flag.StringVar(&cfg.CDIDir, "cdi-dir", envOrDefault("CDI_ROOT", "/run/cdi"), "CDI spec directory")
	flag.StringVar(&cfg.RegistrarDir, "registrar-dir", envOrDefault("KUBELET_REGISTRAR_DIRECTORY_PATH", kubeletplugin.KubeletRegistryDir), "Kubelet registrar directory")
	flag.StringVar(&cfg.PluginsDir, "plugins-dir", envOrDefault("KUBELET_PLUGINS_DIRECTORY_PATH", kubeletplugin.KubeletPluginsDir), "Kubelet plugins directory")
	flag.StringVar(&cfg.MetricsAddr, "metrics-addr", envOrDefault("METRICS_ADDR", ":9101"), "HTTP listen address for metrics and status")
	flag.StringVar(&cfg.VulkanLayerSourceDir, "vulkan-layer-source-dir", envOrDefault("VULKAN_LAYER_SOURCE_DIR", "/opt/amd-apu-dra/vulkan"), "Container directory holding libvk_amd_apu_dra.so and manifest")
	flag.BoolVar(&cfg.EnableVulkanLayer, "enable-vulkan-layer", true, "Inject libvk_amd_apu_dra.so via CDI for compute claims")
	flag.BoolVar(&cfg.EnableBindingConditions, "enable-binding-conditions", true, "Use DRADeviceBindingConditions health verification before pod binding")
	flag.BoolVar(&cfg.EnableDPMGovernor, "enable-dpm-governor", true, "Dynamically switch amdgpu DPM between auto and high during compute or VCN activity")
	flag.DurationVar(&cfg.DPMIdleHold, "dpm-idle-hold", 15*time.Second, "Idle duration before returning amdgpu DPM from high back to auto")
	flag.DurationVar(&cfg.SliceMinInterval, "slice-min-interval", 30*time.Second, "Minimum hold and interval for ResourceSlice GTT recovery publishes")
	flag.Uint64Var(&cfg.GTTSafetyReserveMiB, "gtt-safety-reserve-mib", 128, "GTT reserve held back from ResourceSlice capacity (MiB)")
	flag.Uint64Var(&cfg.VRAMSystemReserveMiB, "vram-system-reserve-mib", 32, "VRAM reserve held back for firmware/display (MiB)")
	flag.Uint64Var(&cfg.HostRAMHeadroomMiB, "host-ram-headroom-mib", 1024, "Host RAM headroom kept free before shrinking advertised GTT (MiB)")
	flag.Float64Var(&cfg.GTTOvercommitRatio, "gtt-overcommit-ratio", 1.0, "Multiplier for schedulable ResourceSlice GTT capacity when time-slicing sleeping workloads (>=1.0)")
	flag.Uint64Var(&cfg.CriticalRAMMiB, "critical-ram-mib", 512, "MemAvailable floor below which a NoSchedule device taint is applied (MiB)")
	flag.Float64Var(&cfg.CriticalPSISomeAvg10, "critical-psi-some-avg10", 15.0, "Memory PSI some avg10 threshold for applying a NoSchedule device taint")
	flag.Int64Var(&cfg.VCNSessions, "vcn-sessions", 4, "Advertised VCN media sessions per APU")
	flag.DurationVar(&cfg.TelemetryInterval, "telemetry-interval", 2*time.Second, "Polling interval for fdinfo and host memory telemetry")
	flag.StringVar(&cfg.Kubeconfig, "kubeconfig", os.Getenv("KUBECONFIG"), "Optional kubeconfig path for out-of-cluster testing")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	if cfg.NodeName == "" {
		hostname, err := os.Hostname()
		if err != nil {
			logger.Error("node name not set and hostname lookup failed", "err", err)
			os.Exit(1)
		}
		cfg.NodeName = hostname
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	restCfg, err := buildRestConfig(cfg.Kubeconfig)
	if err != nil {
		logger.Error("failed to build kubernetes client config", "err", err)
		os.Exit(1)
	}
	kubeClient, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		logger.Error("failed to create kubernetes clientset", "err", err)
		os.Exit(1)
	}

	nodeObj, err := kubeClient.CoreV1().Nodes().Get(ctx, cfg.NodeName, metav1.GetOptions{})
	if err != nil {
		logger.Error("failed to get node object", "node", cfg.NodeName, "err", err)
		os.Exit(1)
	}

	devices, err := drm.DiscoverAMDDevices(drm.DiscoverOptions{})
	if err != nil {
		logger.Error("failed to discover AMD DRM devices", "err", err)
		os.Exit(1)
	}
	logger.Info("discovered AMD DRM devices", "node", cfg.NodeName, "count", len(devices))
	for _, d := range devices {
		logger.Info("device",
			"name", d.Name,
			"card", d.CardName,
			"render", d.RenderName,
			"deviceID", d.DeviceID,
			"pciBusID", d.PCIBusID,
			"gttMiB", d.GTTTotal/dra.MiB,
			"vramMiB", d.VRAMTotal/dra.MiB,
			"computeUnits", d.ComputeUnits,
			"hasKFD", d.HasKFD,
		)
	}

	hostLayerLib, hostLayerJSON := stageVulkanLayer(logger, cfg)
	dmemBackend := drm.NewDMEMBackend("/sys/fs/cgroup")
	logger.Info("cgroup dmem detection complete", "available", dmemBackend.Available())

	cardNames := make([]string, 0, len(devices))
	for _, d := range devices {
		cardNames = append(cardNames, d.CardName)
	}
	powerGov := drm.NewPowerGovernor("/sys/class/drm", cardNames, cfg.DPMIdleHold, cfg.EnableDPMGovernor)
	defer powerGov.Close()
	logger.Info("DPM power governor initialized", "enabled", cfg.EnableDPMGovernor, "idleHold", cfg.DPMIdleHold.String(), "cards", cardNames)

	policy := dra.DefaultSlicePolicy(cfg.DriverName, cfg.NodeName)
	policy.GTTSafetyReserveBytes = cfg.GTTSafetyReserveMiB * dra.MiB
	policy.VRAMSystemReserveBytes = cfg.VRAMSystemReserveMiB * dra.MiB
	policy.HostRAMHeadroomBytes = cfg.HostRAMHeadroomMiB * dra.MiB
	policy.GTTOvercommitRatio = cfg.GTTOvercommitRatio
	policy.CriticalRAMBytes = cfg.CriticalRAMMiB * dra.MiB
	policy.CriticalPSISomeAvg10 = cfg.CriticalPSISomeAvg10
	policy.VCNSessions = cfg.VCNSessions
	policy.EnableBindingConditions = cfg.EnableBindingConditions

	reg := prometheus.NewRegistry()
	metrics := newNodeMetrics(reg, cfg.NodeName)
	if dmemBackend.Available() {
		metrics.dmemAvailable.Set(1)
	} else {
		metrics.dmemAvailable.Set(0)
	}

	plugin := newNodePlugin(nodePluginParams{
		logger:            logger,
		kubeClient:        kubeClient,
		cfg:               cfg,
		policy:            policy,
		devices:           devices,
		cdiWriter:         cdi.NewWriter(cfg.CDIDir, cfg.DriverName),
		dmemBackend:       dmemBackend,
		powerGov:          powerGov,
		metrics:           metrics,
		hostLayerLibPath:  hostLayerLib,
		hostLayerJSONPath: hostLayerJSON,
		cancelMain:        cancel,
	})

	pluginDataDir := filepath.Join(cfg.PluginsDir, cfg.DriverName)
	if err := os.MkdirAll(pluginDataDir, 0o755); err != nil {
		logger.Error("failed to create plugin data directory", "dir", pluginDataDir, "err", err)
		os.Exit(1)
	}

	helper, err := kubeletplugin.Start(ctx, plugin,
		kubeletplugin.DriverName(cfg.DriverName),
		kubeletplugin.KubeClient(kubeClient),
		kubeletplugin.NodeName(cfg.NodeName),
		kubeletplugin.NodeUID(nodeObj.UID),
		kubeletplugin.RegistrarDirectoryPath(cfg.RegistrarDir),
		kubeletplugin.PluginDataDirectoryPath(pluginDataDir),
		kubeletplugin.CDIDirectory(cfg.CDIDir),
		kubeletplugin.HealthService(true),
	)
	if err != nil {
		logger.Error("failed to start DRA kubelet plugin", "err", err)
		os.Exit(1)
	}
	defer helper.Stop()
	plugin.setHelper(helper)

	// Publish initial ResourceSlice immediately.
	if err := plugin.publishSlice(ctx, true); err != nil {
		logger.Error("initial ResourceSlice publish failed", "err", err)
		os.Exit(1)
	}

	// Start informers for node-local Pods and ResourceClaims.
	nodePodFactory := informers.NewSharedInformerFactoryWithOptions(
		kubeClient,
		30*time.Second,
		informers.WithTweakListOptions(func(lo *metav1.ListOptions) {
			lo.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", cfg.NodeName).String()
		}),
	)
	podInformer := nodePodFactory.Core().V1().Pods().Informer()

	claimFactory := informers.NewSharedInformerFactory(kubeClient, 30*time.Second)
	claimInformer := claimFactory.Resource().V1().ResourceClaims().Informer()

	_, _ = claimInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if claim, ok := obj.(*resourcev1.ResourceClaim); ok {
				plugin.enqueueClaimStatusSync(claim)
			}
		},
		UpdateFunc: func(_, newObj any) {
			if claim, ok := newObj.(*resourcev1.ResourceClaim); ok {
				plugin.enqueueClaimStatusSync(claim)
			}
		},
	})

	nodePodFactory.Start(ctx.Done())
	claimFactory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), podInformer.HasSynced, claimInformer.HasSynced) {
		logger.Error("failed to sync Kubernetes informer caches")
		os.Exit(1)
	}
	plugin.setStores(podInformer.GetStore(), claimInformer.GetStore())

	// Start HTTP metrics and node status server.
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if err := plugin.checkAllHealthy(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/api/v1/status", func(w http.ResponseWriter, _ *http.Request) {
		snap := plugin.statusSnapshot()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snap)
	})
	srv := &http.Server{
		Addr:              cfg.MetricsAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		logger.Info("starting HTTP telemetry server", "addr", cfg.MetricsAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server error", "err", err)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		plugin.runClaimStatusWorker(ctx)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		plugin.runTelemetryLoop(ctx)
	}()

	<-ctx.Done()
	logger.Info("shutting down amd-apu-dra-node")

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
	wg.Wait()
}

func buildRestConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// stageVulkanLayer copies libvk_amd_apu_dra.so and its manifest onto the host plugin directory
// so containerd CDI can bind-mount them read-only into Vulkan pods.
func stageVulkanLayer(logger *slog.Logger, cfg config) (string, string) {
	if !cfg.EnableVulkanLayer {
		return "", ""
	}
	srcLib := filepath.Join(cfg.VulkanLayerSourceDir, "libvk_amd_apu_dra.so")
	srcJSON := filepath.Join(cfg.VulkanLayerSourceDir, "VkLayer_amd_apu_dra.json")
	if _, err := os.Stat(srcLib); err != nil {
		logger.Warn("vulkan layer library not found in image, CDI injection disabled", "path", srcLib)
		return "", ""
	}
	if _, err := os.Stat(srcJSON); err != nil {
		logger.Warn("vulkan layer manifest not found in image, CDI injection disabled", "path", srcJSON)
		return "", ""
	}

	dstDir := filepath.Join(cfg.PluginsDir, cfg.DriverName, "vulkan")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		logger.Warn("failed to create host vulkan layer directory", "dir", dstDir, "err", err)
		return "", ""
	}
	dstLib := filepath.Join(dstDir, "libvk_amd_apu_dra.so")
	dstJSON := filepath.Join(dstDir, "VkLayer_amd_apu_dra.json")

	if err := copyFileAtomic(srcLib, dstLib, 0o755); err != nil {
		logger.Warn("failed to stage vulkan layer library", "dst", dstLib, "err", err)
		return "", ""
	}
	if err := copyFileAtomic(srcJSON, dstJSON, 0o644); err != nil {
		logger.Warn("failed to stage vulkan layer manifest", "dst", dstJSON, "err", err)
		return "", ""
	}
	logger.Info("staged Vulkan quota layer for CDI", "lib", dstLib, "manifest", dstJSON)
	return dstLib, dstJSON
}

func copyFileAtomic(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
