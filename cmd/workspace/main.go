// Copyright (c) KAITO authors.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	//+kubebuilder:scaffold:imports
	azurev1beta1 "github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"knative.dev/pkg/injection/sharedmain"
	"knative.dev/pkg/webhook"
	ctrl "sigs.k8s.io/controller-runtime"
	runtimecache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/kaito-project/kaito/api/env"
	kaitov1alpha1 "github.com/kaito-project/kaito/api/v1alpha1"
	kaitov1beta1 "github.com/kaito-project/kaito/api/v1beta1"
	"github.com/kaito-project/kaito/internal/cache"
	"github.com/kaito-project/kaito/internal/controller/autoupgrade"
	"github.com/kaito-project/kaito/internal/controller/drift"
	"github.com/kaito-project/kaito/internal/controller/inferenceset"
	modelmirrorcontroller "github.com/kaito-project/kaito/internal/controller/modelmirror"
	"github.com/kaito-project/kaito/internal/controller/multiroleinference"
	"github.com/kaito-project/kaito/internal/controller/workspace"
	"github.com/kaito-project/kaito/internal/featuregates"
	"github.com/kaito-project/kaito/internal/image"
	"github.com/kaito-project/kaito/internal/inference"
	"github.com/kaito-project/kaito/internal/inference/modelstreaming"
	"github.com/kaito-project/kaito/internal/inference/modelstreaming/registry"
	"github.com/kaito-project/kaito/internal/inferencepool"
	"github.com/kaito-project/kaito/internal/k8s/k8sclient"
	karpenterutils "github.com/kaito-project/kaito/internal/k8s/karpenter"
	"github.com/kaito-project/kaito/internal/modelmirror/download"
	nodeprovisionmanager "github.com/kaito-project/kaito/internal/nodeprovision/manager"
	"github.com/kaito-project/kaito/internal/runtimeenv"
	"github.com/kaito-project/kaito/internal/version"
	workspacewebhook "github.com/kaito-project/kaito/internal/webhook/workspace"
	"github.com/kaito-project/kaito/pkg/sku"
)

const (
	WebhookServiceName = "WEBHOOK_SERVICE"
	WebhookServicePort = "WEBHOOK_PORT"
)

var (
	scheme = runtime.NewScheme()

	workspaceController = fmt.Sprintf("kaito-workspace/%s", version.Version)

	exitWithErrorFunc = func() {
		klog.Flush()
		os.Exit(1)
	}
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(kaitov1alpha1.AddToScheme(scheme))
	utilruntime.Must(kaitov1beta1.AddToScheme(scheme))
	utilruntime.Must(karpenterutils.KarpenterSchemeBuilder.AddToScheme(scheme))
	utilruntime.Must(azurev1beta1.SchemeBuilder.AddToScheme(scheme))
	utilruntime.Must(karpenterutils.AwsSchemeBuilder.AddToScheme(scheme))
	utilruntime.Must(helmv2.AddToScheme(scheme))
	utilruntime.Must(sourcev1.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))

	//+kubebuilder:scaffold:scheme
	klog.InitFlags(nil)
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var enableWebhook bool
	var probeAddr string
	var featureGates string
	var defaultNodeImageFamily string
	var nodeProvisionerType string
	var karpenterNodeClassGroup string
	var karpenterNodeClassKind string
	var karpenterNodeClassVersion string
	var karpenterNodeClassResourceName string
	var karpenterNodeClasses string
	var kubeClientQPS int = 30
	var kubeClientBurst int = 50
	var printVersionAndExit bool
	var defaultModelMirrorStorageClass string
	var defaultStreamingServiceAccount string
	var modelMirrorDownloadCPU string
	var modelMirrorDownloadMemory string
	var modelMirrorDownloadCPULimit string
	var modelMirrorDownloadMemoryLimit string
	var inferencePoolChartURL string
	var inferencePoolChartVersion string
	var inferencePoolChartProvider string
	var eppImageRegistry string
	var eppImageRepository string
	var eppImageTag string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.IntVar(&kubeClientQPS, "kube-client-qps", kubeClientQPS, "the rate of qps to kube-apiserver.")
	flag.IntVar(&kubeClientBurst, "kube-client-burst", kubeClientBurst, "the max allowed burst of queries to the kube-apiserver.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&enableWebhook, "webhook", true,
		"Enable webhook for controller manager. Default is true.")
	flag.StringVar(&featureGates, "feature-gates", "disableNodeAutoProvisioning=false", "Enable Kaito feature gates. Default: disableNodeAutoProvisioning=false.")
	flag.StringVar(&defaultNodeImageFamily, "default-node-image-family", "", "Default node image family annotation for generated NodeClaims. Supported values: azurelinux, ubuntu. Empty means ubuntu. Unsupported values cause startup failure.")
	flag.StringVar(&nodeProvisionerType, "node-provisioner", "azure-gpu-provisioner", "Node provisioner type. Supported values: azure-gpu-provisioner, karpenter, byo. Default: azure-gpu-provisioner.")
	flag.StringVar(&karpenterNodeClassGroup, "karpenter-node-class-group", "karpenter.azure.com", "Karpenter NodeClass API group. Only used when node-provisioner=karpenter.")
	flag.StringVar(&karpenterNodeClassKind, "karpenter-node-class-kind", "AKSNodeClass", "Karpenter NodeClass API kind. Only used when node-provisioner=karpenter.")
	flag.StringVar(&karpenterNodeClassVersion, "karpenter-node-class-version", "v1beta1", "Karpenter NodeClass API version. Only used when node-provisioner=karpenter.")
	flag.StringVar(&karpenterNodeClassResourceName, "karpenter-node-class-resource-name", "aksnodeclasses", "Plural resource name for the NodeClass CRD (e.g. aksnodeclasses). Combined with --karpenter-node-class-group to form the full CRD name. Only used when node-provisioner=karpenter.")
	flag.StringVar(&karpenterNodeClasses, "karpenter-node-classes", "", `JSON array of NodeClasses KAITO reconciles at startup and lets Workspaces select, e.g. [{"name":"image-family-ubuntu","default":true,"spec":{...}}]. "spec" authoritatively replaces the provider's NodeClass spec. Existing resources must have karpenter.kaito.sh/managed-by=kaito. Exactly one entry must be default. Required when node-provisioner=karpenter.`)
	flag.BoolVar(&printVersionAndExit, "version", false, "Print version and exit.")
	flag.StringVar(&defaultModelMirrorStorageClass, "default-model-mirror-storage-class", "", "StorageClass for ModelMirror PVCs.")
	flag.StringVar(&defaultStreamingServiceAccount, "default-streaming-service-account", "", "Default ServiceAccount for streaming inference pods.")
	flag.StringVar(&modelMirrorDownloadCPU, "model-mirror-download-cpu", "", "CPU request for the ModelMirror download Job container. Empty uses the built-in default (2). Also sets the CPU limit unless --model-mirror-download-cpu-limit is provided.")
	flag.StringVar(&modelMirrorDownloadMemory, "model-mirror-download-memory", "", "Memory request for the ModelMirror download Job container. Empty uses the built-in default (6Gi). Also sets the memory limit unless --model-mirror-download-memory-limit is provided.")
	flag.StringVar(&modelMirrorDownloadCPULimit, "model-mirror-download-cpu-limit", "", "CPU limit for the ModelMirror download Job container. Empty uses the built-in default (4), or the configured CPU request when provided.")
	flag.StringVar(&modelMirrorDownloadMemoryLimit, "model-mirror-download-memory-limit", "", "Memory limit for the ModelMirror download Job container. Empty uses the built-in default (10Gi), or the configured memory request when provided.")
	flag.StringVar(&inferencePoolChartURL, "inference-pool-chart-url", "", fmt.Sprintf("oci:// URL of the InferencePool chart used when gatewayAPIInferenceExtension is enabled. Empty uses %s.", inferencepool.InferencePoolChartURL))
	flag.StringVar(&inferencePoolChartVersion, "inference-pool-chart-version", "", fmt.Sprintf("Tag of the InferencePool chart. Empty uses %s.", inferencepool.InferencePoolChartVersion))
	flag.StringVar(&inferencePoolChartProvider, "inference-pool-chart-provider", "", "Flux OCIRepository provider used to authenticate to the InferencePool chart registry. Supported values: generic, aws, azure, gcp. Empty uses generic.")
	flag.StringVar(&eppImageRegistry, "epp-image-registry", "", fmt.Sprintf("Registry of the endpoint picker (EPP) image deployed by the InferencePool chart. Empty uses %s.", inferencepool.EPPImageRegistry))
	flag.StringVar(&eppImageRepository, "epp-image-repository", "", fmt.Sprintf("Repository of the EPP image. Empty uses %s.", inferencepool.EPPImageRepository))
	flag.StringVar(&eppImageTag, "epp-image-tag", "", fmt.Sprintf("Tag of the EPP image. Empty uses %s.", inferencepool.EPPImageTag))
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	if printVersionAndExit {
		fmt.Println(version.VersionInfo())
		os.Exit(0)
	}
	klog.Info("version: ", version.VersionInfo())

	// A controller that cannot name its base images cannot deploy a workload.
	for _, name := range image.BaseImageNames() {
		if _, err := inference.GetBaseImageTag(image.BaseImage(name)); err != nil {
			klog.ErrorS(err, "cannot resolve the base image; the Helm chart sets its registry and tag on the controller",
				"image", name, "registryEnv", image.BaseImageRegistryEnv, "tagEnv", image.TagEnv(name))
			os.Exit(1)
		}
	}

	downloadResources, err := download.ResolveDownloadJobResources(
		modelMirrorDownloadCPU,
		modelMirrorDownloadMemory,
		modelMirrorDownloadCPULimit,
		modelMirrorDownloadMemoryLimit,
	)
	if err != nil {
		klog.ErrorS(err, "invalid ModelMirror download resources")
		exitWithErrorFunc()
	}

	inferencePoolSources, err := inferencepool.ResolveSources(inferencepool.Sources{
		ChartURL:           inferencePoolChartURL,
		ChartVersion:       inferencePoolChartVersion,
		ChartProvider:      inferencePoolChartProvider,
		EPPImageRegistry:   eppImageRegistry,
		EPPImageRepository: eppImageRepository,
		EPPImageTag:        eppImageTag,
	})
	if err != nil {
		klog.ErrorS(err, "invalid InferencePool sources")
		exitWithErrorFunc()
	}

	if err := featuregates.ParseAndValidateFeatureGates(featureGates); err != nil {
		klog.ErrorS(err, "unable to set `feature-gates` flag")
		exitWithErrorFunc()
	}

	skuHandler, err := sku.GetSKUHandler()
	if err != nil {
		klog.ErrorS(err, "unable to initialize SKU handler")
		exitWithErrorFunc()
	}
	sku.DefaultSKUHandler = skuHandler

	// ModelStreaming requires ModelMirror
	if featuregates.FeatureGates[featuregates.FeatureFlagModelStreaming] && !featuregates.FeatureGates[featuregates.FeatureFlagModelMirror] {
		klog.ErrorS(fmt.Errorf("ModelStreaming feature gate requires ModelMirror to be enabled"),
			"set --feature-gates=ModelMirror=true,ModelStreaming=true")
		exitWithErrorFunc()
	}

	// Expose the resolved provisioner type for downstream scheduling logic.
	featuregates.NodeProvisioner = nodeProvisionerType

	// Sync feature gate internal state based on --node-provisioner for downstream consumers.
	switch nodeProvisionerType {
	case featuregates.NodeProvisionerBYO:
		featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = true
	case featuregates.NodeProvisionerKarpenter:
		featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = false
	case featuregates.NodeProvisionerAzureGPU:
		featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = false
	default:
		klog.ErrorS(fmt.Errorf("unsupported node provisioner type %q", nodeProvisionerType), "unable to set --node-provisioner")
		exitWithErrorFunc()
	}

	if defaultNodeImageFamily == "" {
		defaultNodeImageFamily = kaitov1beta1.NodeImageFamilyUbuntu
	} else {
		normalizedNodeImageFamily, valid := kaitov1beta1.NormalizeSupportedNodeImageFamily(defaultNodeImageFamily)
		if !valid {
			klog.ErrorS(fmt.Errorf("unsupported node image family %q", defaultNodeImageFamily), "unable to set `default-node-image-family` flag")
			exitWithErrorFunc()
		}
		defaultNodeImageFamily = normalizedNodeImageFamily
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	ctx := withShutdownSignal(context.Background())

	// The client is set once the manager exists; runnables and webhooks read
	// the Env only after start.
	runtimeEnv := runtimeenv.New(skuHandler)
	ctx = env.WithEnv(ctx, runtimeEnv)

	cfg := ctrl.GetConfigOrDie()
	cfg.UserAgent = workspaceController
	setRestConfig(cfg, kubeClientQPS, kubeClientBurst)

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "ef60f9b0.io",
		BaseContext:            runtimeEnv.BaseContext,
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
		Cache: runtimecache.Options{
			DefaultTransform: runtimecache.TransformStripManagedFields(),
		},
	})
	if err != nil {
		klog.ErrorS(err, "unable to start manager")
		exitWithErrorFunc()
	}

	k8sclient.SetGlobalClient(mgr.GetClient())
	kClient := k8sclient.GetGlobalClient()
	runtimeEnv.Client = mgr.GetClient()

	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		klog.ErrorS(err, "unable to create kubernetes client")
		exitWithErrorFunc()
	}
	k8sclient.SetGlobalClientGoClient(kubeClient)

	// Create a direct (non-cached) client for provisioner initialization.
	// This is necessary because nodeProvisioner.Start() runs before mgr.Start(),
	// and the manager's cached client is not usable until the cache is started.
	// The direct client is only used for lightweight CRD existence checks and
	// global NodeClass reconciliation during startup.
	directClient, directErr := client.New(cfg, client.Options{Scheme: scheme})
	if directErr != nil {
		klog.ErrorS(directErr, "unable to create direct client for provisioner Start")
		exitWithErrorFunc()
	}

	// Select and initialize the node provisioner based on feature gates.
	recorder := mgr.GetEventRecorderFor("KAITO-Workspace-controller")
	provisionerCfg := nodeprovisionmanager.ProvisionerConfig{
		KClient:                kClient,
		DirectClient:           directClient,
		Recorder:               recorder,
		DefaultNodeImageFamily: defaultNodeImageFamily,
		ProvisionerType:        nodeProvisionerType,
		NodeClassGroup:         karpenterNodeClassGroup,
		NodeClassKind:          karpenterNodeClassKind,
		NodeClassVersion:       karpenterNodeClassVersion,
		NodeClassResourceName:  karpenterNodeClassResourceName,
	}
	if nodeProvisionerType == featuregates.NodeProvisionerKarpenter {
		nodeClasses, nodeClassNames, ncErr := nodeprovisionmanager.ParseNodeClasses(karpenterNodeClasses)
		if ncErr != nil {
			klog.ErrorS(ncErr, "invalid NodeClass configuration")
			exitWithErrorFunc()
		}
		provisionerCfg.NodeClasses = nodeClasses
		provisionerCfg.NodeClassNames = nodeClassNames
	} else if karpenterNodeClasses != "" {
		klog.InfoS("ignoring --karpenter-node-classes", "nodeProvisioner", nodeProvisionerType)
	}
	nodeProvisioner := nodeprovisionmanager.NewNodeProvisioner(provisionerCfg)
	klog.InfoS("Node provisioner selected", "name", nodeProvisioner.Name())
	if err := nodeProvisioner.Start(ctx); err != nil {
		klog.ErrorS(err, "failed to start node provisioner")
		exitWithErrorFunc()
	}

	// Set streaming defaults once at startup (read by the modelstreaming package via StreamingDefaults).
	if featuregates.FeatureGates[featuregates.FeatureFlagModelStreaming] {
		streamer, streamerErr := registry.GetModelStreamer(os.Getenv("CLOUD_PROVIDER"))
		if streamerErr != nil {
			klog.ErrorS(streamerErr, "unable to resolve model streamer")
			exitWithErrorFunc()
		}
		modelstreaming.StreamingDefaults.StorageClass = defaultModelMirrorStorageClass
		modelstreaming.StreamingDefaults.ServiceAccount = defaultStreamingServiceAccount
		modelstreaming.StreamingDefaults.ModelStreamer = streamer
	}

	workspaceReconciler := workspace.NewWorkspaceReconciler(
		kClient,
		mgr.GetScheme(),
		log.Log.WithName("controllers").WithName("Workspace"),
		recorder,
		nodeProvisioner,
	)

	if err = workspaceReconciler.SetupWithManager(mgr); err != nil {
		klog.ErrorS(err, "unable to create controller", "controller", "Workspace")
		exitWithErrorFunc()
	}

	// Cache controller — monitors provider readiness.
	if featuregates.FeatureGates[featuregates.FeatureFlagDistributedCache] {
		cacheController := cache.NewController(kClient, mgr.GetEventRecorderFor("KAITO-Cache-controller"))
		if err = cacheController.SetupWithManager(mgr); err != nil {
			klog.ErrorS(err, "unable to create controller", "controller", "Cache")
			exitWithErrorFunc()
		}
	}

	if featuregates.FeatureGates[featuregates.FeatureFlagEnableInferenceSetController] {
		inferenceSetReconciler := inferenceset.NewInferenceSetReconciler(
			kClient,
			mgr.GetScheme(),
			log.Log.WithName("controllers").WithName("InferenceSet"),
			mgr.GetEventRecorderFor("KAITO-InferenceSet-controller"),
			inferencePoolSources,
		)

		if err = inferenceSetReconciler.SetupWithManager(mgr); err != nil {
			klog.ErrorS(err, "unable to create controller", "controller", "InferenceSet")
			exitWithErrorFunc()
		}

		if featuregates.IsKarpenterProvisioner() {
			driftReconciler := drift.NewDriftReconciler(
				kClient,
				mgr.GetScheme(),
				mgr.GetEventRecorderFor("drift-controller"),
				nodeProvisioner,
			)
			if err = driftReconciler.SetupWithManager(mgr); err != nil {
				klog.ErrorS(err, "unable to create controller", "controller", "Drift")
				exitWithErrorFunc()
			}
		}

		// Register AutoUpgradeRunner for automatic base image upgrades.
		if featuregates.FeatureGates[featuregates.FeatureFlagEnableBaseImageAutoUpgrade] {
			if err = mgr.Add(&autoupgrade.AutoUpgradeRunner{
				Client:   kClient,
				Interval: autoupgrade.DefaultInterval,
			}); err != nil {
				klog.ErrorS(err, "unable to register AutoUpgradeRunner")
				exitWithErrorFunc()
			}
		}
	}

	// MultiRoleInference controller — requires enableMultiRoleInferenceController.
	if featuregates.FeatureGates[featuregates.FeatureFlagEnableMultiRoleInferenceController] {
		mriReconciler := multiroleinference.NewMultiRoleInferenceReconciler(
			kClient,
			mgr.GetScheme(),
			log.Log.WithName("controllers").WithName("MultiRoleInference"),
			mgr.GetEventRecorderFor("KAITO-MultiRoleInference-controller"),
			featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension],
			inferencePoolSources,
		)
		if err = mriReconciler.SetupWithManager(mgr); err != nil {
			klog.ErrorS(err, "unable to create controller", "controller", "MultiRoleInference")
			exitWithErrorFunc()
		}
	}

	// ModelMirror controller — requires ModelMirror feature gate.
	if featuregates.FeatureGates[featuregates.FeatureFlagModelMirror] {
		mmReconciler := modelmirrorcontroller.NewModelMirrorReconciler(
			kClient,
			mgr.GetAPIReader(),
			log.Log.WithName("controllers").WithName("ModelMirror"),
			downloadResources,
		)
		if err = mmReconciler.SetupWithManager(mgr); err != nil {
			klog.ErrorS(err, "unable to create controller", "controller", "ModelMirror")
			exitWithErrorFunc()
		}
	}

	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		klog.ErrorS(err, "unable to set up health check")
		exitWithErrorFunc()
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		klog.ErrorS(err, "unable to set up ready check")
		exitWithErrorFunc()
	}

	if enableWebhook {
		klog.InfoS("starting webhook reconcilers")
		p, err := strconv.Atoi(os.Getenv(WebhookServicePort))
		if err != nil {
			klog.ErrorS(err, "unable to parse the webhook port number")
			exitWithErrorFunc()
		}
		ctx := webhook.WithOptions(ctx, webhook.Options{
			ServiceName: os.Getenv(WebhookServiceName),
			Port:        p,
			SecretName:  "workspace-webhook-cert",
		})
		ctx = sharedmain.WithHealthProbesDisabled(ctx)
		ctx = sharedmain.WithHADisabled(ctx)
		go sharedmain.MainWithConfig(ctx, "webhook", ctrl.GetConfigOrDie(), workspacewebhook.NewControllerWebhooks(runtimeEnv)...)

		// wait 2 seconds to allow reconciling webhookconfiguration and service endpoint.
		time.Sleep(2 * time.Second)
	}

	klog.InfoS("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		klog.ErrorS(err, "problem running manager")
		exitWithErrorFunc()
	}
}

// withShutdownSignal returns a copy of the parent context that will close if
// the process receives termination signals.
func withShutdownSignal(ctx context.Context) context.Context {
	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, syscall.SIGTERM, syscall.SIGINT, os.Interrupt)

	nctx, cancel := context.WithCancel(ctx)

	go func() {
		<-signalChan
		klog.Info("received shutdown signal")
		cancel()
	}()
	return nctx
}

func setRestConfig(c *rest.Config, kubeClientQPS, kubeClientBurst int) {
	if kubeClientQPS > 0 {
		c.QPS = float32(kubeClientQPS)
	}
	if kubeClientBurst > 0 {
		c.Burst = kubeClientBurst
	}
}
