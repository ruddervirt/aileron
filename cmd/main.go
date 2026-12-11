// SPDX-License-Identifier: GPL-3.0-only

package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	aileroniov1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	"github.com/ruddervirt/aileron/internal/build"
	"github.com/ruddervirt/aileron/internal/clone"
	"github.com/ruddervirt/aileron/internal/controller"
	"github.com/ruddervirt/aileron/internal/kubevirt"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(aileroniov1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	// Subcommand: copy firmware files to a target directory.
	// Used by the EFI firmware copy Job (distroless has no shell/cp).
	if len(os.Args) > 1 && os.Args[1] == "copy-firmware" {
		if len(os.Args) < 3 {
			fmt.Fprintf(os.Stderr, "usage: %s copy-firmware <dest-dir>\n", os.Args[0])
			os.Exit(1)
		}
		destDir := os.Args[2]
		for _, name := range []string{"OVMF_CODE.fd", "OVMF_VARS.fd"} {
			data, err := os.ReadFile("/data/" + name)
			if err != nil {
				fmt.Fprintf(os.Stderr, "reading /data/%s: %v\n", name, err)
				os.Exit(1)
			}
			if err := os.WriteFile(destDir+"/"+name, data, 0644); err != nil {
				fmt.Fprintf(os.Stderr, "writing %s/%s: %v\n", destDir, name, err)
				os.Exit(1)
			}
		}
		fmt.Println("Firmware files copied successfully")
		os.Exit(0)
	}

	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  managerCacheOptions(controller.OperatorNamespace()),
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "2b2b4a20.ruddervirt.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	// Set up signal handler once — reused for feature gate setup and manager start.
	ctx := ctrl.SetupSignalHandler()

	// Ensure required KubeVirt feature gates are enabled.
	if err := kubevirt.EnsureFeatureGates(ctx, mgr.GetConfig()); err != nil {
		setupLog.Error(err, "Failed to ensure KubeVirt feature gates (continuing anyway)")
	}

	// Ensure pc-i440fx* is in the amd64 emulated-machines allowlist so the
	// admission webhook accepts our build VMs' machine type.
	if err := kubevirt.EnsureEmulatedMachines(ctx, mgr.GetConfig()); err != nil {
		setupLog.Error(err, "Failed to ensure KubeVirt emulated machines (continuing anyway)")
	}

	// Enable KSM (identical-page merging across VMs) on the KubeVirt CR when
	// the chart asks for it. An existing ksmConfiguration is left as it is.
	if err := kubevirt.EnsureKSM(ctx, mgr.GetConfig(), kubevirt.KSMConfig{
		Enabled:           os.Getenv("KUBEVIRT_KSM_ENABLED") == "true",
		NodeLabelSelector: os.Getenv("KUBEVIRT_KSM_NODE_SELECTOR"),
	}); err != nil {
		setupLog.Error(err, "Failed to ensure KubeVirt KSM configuration (continuing anyway)")
	}

	buildLimits := build.LoadBuildLimits()
	setupLog.Info("Build limits loaded", "limits", buildLimits.String())

	// VM pod requests are the declared resources divided by these ratios; the
	// guest keeps its declared vCPU count and memory. See docs/scaling.md.
	vmPriorityClass := os.Getenv("VM_PRIORITY_CLASS_NAME")
	buildScheduling := clone.VMScheduling{Overcommit: clone.LoadOvercommit("BUILD"), PriorityClassName: vmPriorityClass}
	cloneScheduling := clone.VMScheduling{Overcommit: clone.LoadOvercommit("CLONE"), PriorityClassName: vmPriorityClass}
	setupLog.Info("VM scheduling loaded", "build", buildScheduling, "clone", cloneScheduling)

	if err := (&controller.VirtualMachineBuildReconciler{
		Client:       mgr.GetClient(),
		Scheme:       mgr.GetScheme(),
		RESTConfig:   mgr.GetConfig(),
		BuildLimits:  buildLimits,
		VMScheduling: buildScheduling,
		Recorder:     mgr.GetEventRecorder("virtualmachinebuild-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "VirtualMachineBuild")
		os.Exit(1)
	}
	if err := (&controller.VirtualMachineCloneReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		RESTConfig:      mgr.GetConfig(),
		APIReader:       mgr.GetAPIReader(),
		DefaultCloneTTL: envDuration("CLONE_DEFAULT_TTL"),
		MaxConcurrentProvisioning: envInt("CLONE_MAX_CONCURRENT_PROVISIONING",
			controller.DefaultCloneMaxConcurrentProvisioning),
		PVCTimeouts: clone.PVCTimeouts{
			Start:     envDuration("CLONE_PVC_START_TIMEOUT"),
			Provision: envDuration("CLONE_PVC_PROVISION_TIMEOUT"),
		},
		VMScheduling: cloneScheduling,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "VirtualMachineClone")
		os.Exit(1)
	}
	if err := (&controller.GradeRequestReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		RESTConfig: mgr.GetConfig(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "GradeRequest")
		os.Exit(1)
	}

	// Background reaper: garbage-collects clone PVCs orphaned by deleted (or
	// force-deleted) VirtualMachineClones and exposes Pending/orphan metrics, so a
	// dead-snapshot PVC can never linger or statically adopt an unrelated PV.
	if err := mgr.Add(&controller.PVCReaper{
		Client:           mgr.GetClient(),
		Reader:           mgr.GetAPIReader(),
		Interval:         envDuration("PVC_REAP_INTERVAL"),
		PendingThreshold: envDuration("PVC_PENDING_THRESHOLD"),
	}); err != nil {
		setupLog.Error(err, "Failed to add PVC reaper")
		os.Exit(1)
	}
	// Background stats collector: periodically republishes build/clone/grade/pod/PVC
	// counts as Prometheus gauges.
	if err := mgr.Add(&controller.StatsCollector{
		Client:   mgr.GetClient(),
		Reader:   mgr.GetAPIReader(),
		Interval: envDuration("STATS_INTERVAL"),
	}); err != nil {
		setupLog.Error(err, "Failed to add stats collector")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

// envDuration parses a Go duration from an environment variable, returning 0 (which
// callers treat as "use the built-in default") when it is unset or invalid.
func envDuration(name string) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		setupLog.Error(err, "Ignoring invalid duration env var", "name", name, "value", v)
		return 0
	}
	return d
}

// envInt parses a non-negative integer from an environment variable, returning def
// when it is unset or invalid.
func envInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		setupLog.Error(err, "Ignoring invalid integer env var", "name", name, "value", v)
		return def
	}
	return n
}
