package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	"github.com/weftplane/weftplane-operator/internal/adapter/customagent"
	"github.com/weftplane/weftplane-operator/internal/adapter/kagent"
	"github.com/weftplane/weftplane-operator/internal/bundle"
	"github.com/weftplane/weftplane-operator/internal/controller"
	operatorwebhook "github.com/weftplane/weftplane-operator/internal/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(agentsv1alpha1.AddToScheme(scheme))
}

func main() {
	var resyncPeriod = 10 * time.Hour
	var metricsAddr string
	var probeAddr string
	var enableLeaderElection bool
	var pullerImage string
	var runtimeImage string
	var policyGate bool
	var webhooks bool
	var webhookCertDir string
	var adaptersFlag string
	var customAgentGatewayEndpoint string
	var kagentHarness string
	var kagentGatewayEndpoint string
	var gatewayLeaseEndpoint string
	var gatewayLeaseCluster string
	var gatewayLeaseClientCert string
	var gatewayLeaseClientKey string
	var gatewayLeaseCA string
	var registryHosts string
	var watchNamespaces string
	var sandboxEnabled bool
	var sandboxGatewayEndpoint string
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "metrics endpoint bind address; 0 disables, :8080 serves on all interfaces")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "health probe bind address")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false, "enable leader election for HA")
	// Adapters are opt-in: a release whose adapter is not enabled fails
	// per-release (SyncFailed reason=AdapterMissing) rather than taking the
	// operator down. Fail-fast applies only to an enabled adapter.
	flag.StringVar(&adaptersFlag, "adapters", "", "comma-separated adapters to enable: custom-agent, kagent")
	// Digest-pinned images for the custom-agent adapter; fail-fast when unset
	// (an operator that cannot render pinned workloads must not start).
	flag.StringVar(&pullerImage, "custom-agent-puller-image", "", "digest-pinned bundle-puller image, name@sha256:<64 hex> (required when the adapter is enabled)")
	flag.StringVar(&runtimeImage, "custom-agent-runtime-image", "", "digest-pinned agent runtime image, name@sha256:<64 hex> (required when the adapter is enabled)")
	// Empty keeps Gateway profiles fail-closed at render (§5.3 rule 1); legal
	// to omit unless a release actually declares provider: Gateway.
	flag.StringVar(&customAgentGatewayEndpoint, "custom-agent-gateway-endpoint", "", "weftplane Gateway endpoint for provider Gateway ModelProfiles in custom-agent releases (§4.2)")
	flag.StringVar(&kagentHarness, "kagent-harness", "", "name of the chart-provided default kagent Harness (required with --adapters=kagent)")
	// Empty keeps Gateway profiles fail-closed at render (§5.3 rule 1); legal
	// to omit unless a release actually declares provider: Gateway.
	flag.StringVar(&kagentGatewayEndpoint, "kagent-gateway-endpoint", "", "OpenAI-compatible weftplane Gateway endpoint for provider Gateway ModelProfiles (§4.2)")
	// Gateway lease-refresh loop (§7.5): all flags are set together by the
	// chart; leaving them empty keeps Gateway-provider releases fail-closed
	// with LeaseRefreshFailed while their children still reconcile.
	flag.StringVar(&gatewayLeaseEndpoint, "gateway-lease-endpoint", "", "Gateway internal mTLS endpoint for lease refresh (§7.5); requires all other --gateway-lease-* flags")
	flag.StringVar(&gatewayLeaseCluster, "gateway-lease-cluster", "", "cluster segment of lease release_ref {cluster}/{namespace}/{name}")
	flag.StringVar(&gatewayLeaseClientCert, "gateway-lease-client-cert", "", "operator SPIFFE client certificate file for Gateway mTLS")
	flag.StringVar(&gatewayLeaseClientKey, "gateway-lease-client-key", "", "operator SPIFFE client private key file for Gateway mTLS")
	flag.StringVar(&gatewayLeaseCA, "gateway-lease-ca", "", "Gateway internal CA bundle file for mTLS verification")
	// F-op-3: bundle pulls are denied for any repository host outside this
	// list; empty means no host policy is configured.
	flag.StringVar(&registryHosts, "registry-allowed-hosts", "", "comma-separated registry hosts allowed for bundle pulls; empty allows any")
	// Namespace-scoped installs. Empty keeps cluster-wide
	// informers (the up.sh default); when set, the manager's cache watches
	// ONLY these namespaces and the chart must grant per-namespace Roles.
	flag.StringVar(&watchNamespaces, "watch-namespaces", "", "comma-separated namespaces to watch; empty watches the whole cluster")
	flag.BoolVar(&policyGate, "policy-gate", false, "require PolicyCompliant=True before rendering (gate seam, §4.11)")
	// SandboxRun adoption (OQ-studio-02, design-studio.md §5). Cluster-scoped
	// only: it creates/deletes wp-sbx-* namespaces. The runtime image is the
	// ONE shared agent runtime pin (--custom-agent-runtime-image).
	flag.BoolVar(&sandboxEnabled, "sandbox-enabled", false, "reconcile SandboxRun CRs (design-studio.md §5); requires --custom-agent-runtime-image and cluster-scoped mode")
	flag.StringVar(&sandboxGatewayEndpoint, "sandbox-gateway-endpoint", "", "OpenAI-compatible weftplane Gateway endpoint for sandbox model/MCP egress (§5.3); empty fail-closes any sandbox agent")
	flag.BoolVar(&webhooks, "webhooks", false, "serve the §3.4 validating webhook; enable only when the chart provisions serving certs")
	flag.StringVar(&webhookCertDir, "webhook-cert-dir", "/tmp/k8s-webhook-server/serving-certs", "directory holding tls.crt/tls.key for the webhook server")
	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	enabled := map[string]bool{}
	for _, a := range strings.Split(adaptersFlag, ",") {
		if a = strings.TrimSpace(a); a != "" {
			enabled[a] = true
		}
	}
	var adapters []adapter.RuntimeAdapter
	if enabled["custom-agent"] {
		ca, err := customagent.New(customagent.Options{
			PullerImage:     pullerImage,
			RuntimeImage:    runtimeImage,
			GatewayEndpoint: customAgentGatewayEndpoint,
		})
		if err != nil {
			setupLog.Error(err, "custom-agent adapter images must be digest-pinned")
			os.Exit(1)
		}
		adapters = append(adapters, ca)
	}
	if enabled["kagent"] {
		ka, err := kagent.New(kagent.Options{HarnessName: kagentHarness, GatewayEndpoint: kagentGatewayEndpoint})
		if err != nil {
			setupLog.Error(err, "kagent adapter requires a harness name")
			os.Exit(1)
		}
		adapters = append(adapters, ka)
	}
	for name := range enabled {
		if name != "custom-agent" && name != "kagent" {
			setupLog.Error(fmt.Errorf("unknown adapter %q", name), "adapters flag")
			os.Exit(1)
		}
	}
	registry := adapter.NewRegistry(adapters...) // empty: every release fails AdapterMissing

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), func() ctrl.Options {
		o := ctrl.Options{
			Scheme: scheme,
			// The 10h resync (§3.3) is a cache-level sync period in
			// controller-runtime v0.25.
			Cache:                  cacheOptions(resyncPeriod, watchNamespaces),
			Metrics:                metricsserver.Options{BindAddress: metricsAddr, FilterProvider: filters.WithAuthenticationAndAuthorization},
			HealthProbeBindAddress: probeAddr,
			LeaderElection:         enableLeaderElection,
			LeaderElectionID:       "weftplane-operator.agents.weftplane.io",
		}
		if webhooks {
			o.WebhookServer = webhook.NewServer(webhook.Options{CertDir: webhookCertDir})
		}
		return o
	}())
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	var allowedHosts []string
	for _, h := range strings.Split(registryHosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			allowedHosts = append(allowedHosts, h)
		}
	}
	var bundleOpts []bundle.Option
	if len(allowedHosts) > 0 {
		bundleOpts = append(bundleOpts, bundle.WithAllowedHosts(allowedHosts))
	}
	leaseFlags := []string{
		strings.TrimSpace(gatewayLeaseEndpoint),
		strings.TrimSpace(gatewayLeaseCluster),
		strings.TrimSpace(gatewayLeaseClientCert),
		strings.TrimSpace(gatewayLeaseClientKey),
		strings.TrimSpace(gatewayLeaseCA),
	}
	var leaseRefresher controller.LeaseRefresher
	leaseSet := 0
	for _, v := range leaseFlags {
		if v != "" {
			leaseSet++
		}
	}
	if leaseSet > 0 {
		if leaseSet != len(leaseFlags) {
			setupLog.Error(fmt.Errorf("gateway lease endpoint, cluster, client cert, client key, and CA must be set together"), "gateway lease flags")
			os.Exit(1)
		}
		leaseClient, err := controller.NewGatewayLeaseClient(controller.GatewayLeaseConfig{
			Endpoint:       leaseFlags[0],
			ClusterName:    leaseFlags[1],
			ClientCertFile: leaseFlags[2],
			ClientKeyFile:  leaseFlags[3],
			CAFile:         leaseFlags[4],
		})
		if err != nil {
			setupLog.Error(err, "invalid gateway lease configuration")
			os.Exit(1)
		}
		leaseRefresher = leaseClient
	}
	if err := (&controller.AgentReleaseReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		Registry:   registry,
		Bundles:    bundle.New(bundleOpts...),
		PolicyGate: policyGate,
		Lease:      leaseRefresher,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AgentRelease")
		os.Exit(1)
	}

	for _, rc := range []interface{ SetupWithManager(ctrl.Manager) error }{
		&controller.AgentDefinitionReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), PolicyGate: policyGate},
		&controller.AgentSkillReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()},
		&controller.AgentPromptReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()},
		&controller.MCPArtifactReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), PolicyGate: policyGate},
	} {
		if err := rc.SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller")
			os.Exit(1)
		}
	}

	// Sandbox lane (OQ-studio-02): opt-in, cluster-scoped only — the
	// namespace-scoped cache cannot watch wp-sbx-* namespaces it creates.
	if sandboxEnabled {
		if watchNamespaces != "" {
			setupLog.Error(fmt.Errorf("sandbox requires cluster-scoped mode"), "--sandbox-enabled with --watch-namespaces")
			os.Exit(1)
		}
		sr, err := controller.NewSandboxRunReconciler(runtimeImage, sandboxGatewayEndpoint)
		if err != nil {
			setupLog.Error(err, "sandbox controller requires a digest-pinned runtime image")
			os.Exit(1)
		}
		sr.Client = mgr.GetClient()
		sr.Scheme = mgr.GetScheme()
		if err := sr.SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "SandboxRun")
			os.Exit(1)
		}
	}

	// Admission reads via GetAPIReader: the validating path must not see a
	// lagging cache (§3.4).
	if webhooks {
		if err := operatorwebhook.Register(mgr, mgr.GetAPIReader()); err != nil {
			setupLog.Error(err, "unable to register validating webhooks")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// cacheOptions keeps the §3.3 resync and applies the deviation-4 namespace
// scope: an empty flag means cluster-wide informers (nil DefaultNamespaces),
// a non-empty flag restricts the cache to exactly the listed namespaces.
func cacheOptions(resyncPeriod time.Duration, watchNamespaces string) cache.Options {
	o := cache.Options{SyncPeriod: &resyncPeriod}
	if strings.TrimSpace(watchNamespaces) == "" {
		return o
	}
	o.DefaultNamespaces = map[string]cache.Config{}
	for _, ns := range strings.Split(watchNamespaces, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			o.DefaultNamespaces[ns] = cache.Config{}
		}
	}
	if len(o.DefaultNamespaces) == 0 {
		o.DefaultNamespaces = nil
	}
	return o
}
