package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/janpuc/amd-apu-dra-driver/pkg/dra"
)

type kubeClaimResolver struct {
	kubeClient      kubernetes.Interface
	driverName      string
	deviceClassName string
	dcStore         cache.Store
}

func (r *kubeClaimResolver) GetResourceClaimTemplate(ctx context.Context, namespace, name string) (*resourcev1.ResourceClaimTemplate, error) {
	return r.kubeClient.ResourceV1().ResourceClaimTemplates(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (r *kubeClaimResolver) GetResourceClaim(ctx context.Context, namespace, name string) (*resourcev1.ResourceClaim, error) {
	return r.kubeClient.ResourceV1().ResourceClaims(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (r *kubeClaimResolver) IsManagedDeviceClass(className string) bool {
	if className == r.deviceClassName || className == r.driverName {
		return true
	}
	if r.dcStore == nil {
		return false
	}
	obj, exists, err := r.dcStore.GetByKey(className)
	if err != nil || !exists {
		return false
	}
	dc, ok := obj.(*resourcev1.DeviceClass)
	if !ok {
		return false
	}
	for _, sel := range dc.Spec.Selectors {
		if sel.CEL != nil && strings.Contains(sel.CEL.Expression, r.driverName) {
			return true
		}
	}
	return false
}

// reloadingCertLoader reloads TLS cert/key files automatically when cert-manager rotates them.
type reloadingCertLoader struct {
	certPath string
	keyPath  string

	mu       sync.RWMutex
	cert     *tls.Certificate
	modTime  time.Time
}

func (l *reloadingCertLoader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	st, err := os.Stat(l.certPath)
	if err != nil {
		return nil, err
	}
	l.mu.RLock()
	if l.cert != nil && !st.ModTime().After(l.modTime) {
		c := l.cert
		l.mu.RUnlock()
		return c, nil
	}
	l.mu.RUnlock()

	pair, err := tls.LoadX509KeyPair(l.certPath, l.keyPath)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.cert = &pair
	l.modTime = st.ModTime()
	l.mu.Unlock()
	return &pair, nil
}

func main() {
	var (
		driverName        string
		deviceClassName   string
		namespace         string
		nodeLabelSelector string
		nodeMetricsPort   int
		webhookAddr       string
		httpAddr          string
		tlsCertFile       string
		tlsKeyFile        string
		defaultGTTMiB     int64
		criticalRAMMiB    uint64
		psiThreshold      float64
		vcnGTTRatio       float64
		leaseBudgetMiB    uint64
		pollInterval      time.Duration
		kubeconfig        string
	)

	flag.StringVar(&driverName, "driver-name", envOrDefault("DRA_DRIVER_NAME", dra.DefaultDriverName), "DRA driver name")
	flag.StringVar(&deviceClassName, "device-class-name", envOrDefault("DEVICE_CLASS_NAME", dra.DefaultDriverName), "Managed DeviceClass name")
	flag.StringVar(&namespace, "namespace", envOrDefault("POD_NAMESPACE", "kube-system"), "Namespace where amd-apu-dra-node DaemonSet runs")
	flag.StringVar(&nodeLabelSelector, "node-label-selector", "app.kubernetes.io/component=node,app.kubernetes.io/name=amd-apu-dra-driver", "Label selector for node plugin pods")
	flag.IntVar(&nodeMetricsPort, "node-metrics-port", 9101, "HTTP status port exposed by amd-apu-dra-node pods")
	flag.StringVar(&webhookAddr, "webhook-addr", ":9443", "HTTPS listen address for MutatingAdmissionWebhook")
	flag.StringVar(&httpAddr, "http-addr", ":8080", "HTTP listen address for metrics, healthz, and lease API")
	flag.StringVar(&tlsCertFile, "tls-cert-file", "/certs/tls.crt", "TLS certificate path for webhook server")
	flag.StringVar(&tlsKeyFile, "tls-key-file", "/certs/tls.key", "TLS private key path for webhook server")
	flag.Int64Var(&defaultGTTMiB, "default-gtt-mib", 256, "Default GTT memory assumed when a matching claim omits gttMemory (MiB)")
	flag.Uint64Var(&criticalRAMMiB, "critical-ram-mib", 512, "MemAvailable threshold for priority sleep triggers (MiB)")
	flag.Float64Var(&psiThreshold, "psi-threshold", 15.0, "Memory PSI some avg10 threshold for priority sleep triggers")
	flag.Float64Var(&vcnGTTRatio, "vcn-gtt-ratio", 0.85, "Node GTT usage ratio above which active realtime VCN sleeps batch workloads")
	flag.Uint64Var(&leaseBudgetMiB, "lease-budget-mib", 1920, "Total GTT lease budget coordinated for on-demand mux backends (MiB)")
	flag.DurationVar(&pollInterval, "poll-interval", 5*time.Second, "Priority arbiter polling interval")
	flag.StringVar(&kubeconfig, "kubeconfig", os.Getenv("KUBECONFIG"), "Optional kubeconfig path")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	restCfg, err := buildRestConfig(kubeconfig)
	if err != nil {
		logger.Error("failed to build rest config", "err", err)
		os.Exit(1)
	}
	kubeClient, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		logger.Error("failed to create clientset", "err", err)
		os.Exit(1)
	}

	factory := informers.NewSharedInformerFactory(kubeClient, 60*time.Second)
	dcInformer := factory.Resource().V1().DeviceClasses().Informer()
	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), dcInformer.HasSynced) {
		logger.Error("failed to sync DeviceClass informer")
		os.Exit(1)
	}

	reg := prometheus.NewRegistry()
	resolver := &kubeClaimResolver{
		kubeClient:      kubeClient,
		driverName:      driverName,
		deviceClassName: deviceClassName,
		dcStore:         dcInformer.GetStore(),
	}
	mutator := newPodMutator(logger, resolver, defaultGTTMiB*dra.MiB, reg)
	arbiter := newPriorityArbiter(logger, kubeClient, arbiterConfig{
		Namespace:           namespace,
		NodeLabelSelector:   nodeLabelSelector,
		NodeMetricsPort:     nodeMetricsPort,
		PollInterval:        pollInterval,
		CriticalRAMBytes:    criticalRAMMiB * dra.MiB,
		PSIThreshold:        psiThreshold,
		VCNGTTPressureRatio: vcnGTTRatio,
		SleepCooldown:       60 * time.Second,
		LeaseBudgetBytes:    leaseBudgetMiB * dra.MiB,
	}, reg)

	httpMux := http.NewServeMux()
	httpMux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	httpMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	httpMux.HandleFunc("/api/v1/leases", arbiter.handleListLeases)
	httpMux.HandleFunc("/api/v1/leases/acquire", arbiter.handleAcquireLease)
	httpMux.HandleFunc("/api/v1/leases/release", arbiter.handleReleaseLease)

	httpSrv := &http.Server{
		Addr:              httpAddr,
		Handler:           httpMux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	webhookMux := http.NewServeMux()
	webhookMux.Handle("/mutate-pods", mutator)
	webhookMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	certLoader := &reloadingCertLoader{certPath: tlsCertFile, keyPath: tlsKeyFile}
	webhookSrv := &http.Server{
		Addr:              webhookAddr,
		Handler:           webhookMux,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: certLoader.GetCertificate,
		},
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		logger.Info("starting controller HTTP server", "addr", httpAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server error", "err", err)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		logger.Info("starting mutating webhook HTTPS server", "addr", webhookAddr)
		if err := webhookSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("webhook HTTPS server error", "err", err)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		arbiter.Run(ctx)
	}()

	<-ctx.Done()
	logger.Info("shutting down amd-apu-dra-controller")
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	_ = httpSrv.Shutdown(shutCtx)
	_ = webhookSrv.Shutdown(shutCtx)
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
