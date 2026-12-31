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

package manifests

import (
	"encoding/json"
	"fmt"
	"path"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxkustomize "github.com/fluxcd/pkg/apis/kustomize"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	kaitov1alpha1 "github.com/kaito-project/kaito/api/v1alpha1"
	kaitov1beta1 "github.com/kaito-project/kaito/api/v1beta1"
	"github.com/kaito-project/kaito/internal/featuregates"
	"github.com/kaito-project/kaito/internal/image"
	"github.com/kaito-project/kaito/internal/manifests/builder"
	pkgmodel "github.com/kaito-project/kaito/pkg/model"
)

const (
	// PortInferenceServer is the default port for the inference server.
	PortInferenceServer = int32(5000)

	// PortKVCacheEvents is the default ZMQ port for vLLM KV cache events.
	// See https://docs.vllm.ai/en/stable/api/vllm/config/kv_events/
	PortKVCacheEvents = int32(5557)

	// SpotInstanceKey and SpotInstanceValue are the AKS node label and taint
	// that mark spot instances.
	SpotInstanceKey   = "kubernetes.azure.com/scalesetpriority"
	SpotInstanceValue = "spot"

	// InferencePoolChartURL is the OCI registry URL for the llm-d router gateway chart.
	// Migrated from GWIE inferencepool chart to llm-d-router-gateway which provides
	// the same InferencePool deployment with advanced routing capabilities.
	InferencePoolChartURL = "oci://ghcr.io/llm-d/charts/llm-d-router-gateway"

	// InferencePoolChartVersion is the tag/version of the llm-d-router-gateway chart to deploy.
	InferencePoolChartVersion = "v0.9.0"

	// EPP (Endpoint Picker) image configuration.
	// The llm-d-router chart composes the image as: {registry}/{repository}:{tag}
	// Using llm-d router endpoint picker which provides advanced scheduling plugins
	// (KV cache-aware routing, P/D disaggregation, pluggable filters/scorers).
	// See: https://github.com/llm-d/llm-d-router
	EPPImageRegistry   = "mcr.microsoft.com/oss/v2/llm-d"
	EPPImageRepository = "llm-d-router-endpoint-picker"
	EPPImageTag        = "v0.9.0"
)

func GenerateHeadlessServiceManifest(workspaceObj *kaitov1beta1.Workspace) *corev1.Service {
	serviceName := fmt.Sprintf("%s-headless", workspaceObj.Name)
	selector := map[string]string{
		kaitov1beta1.LabelWorkspaceName: workspaceObj.Name,
	}

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: workspaceObj.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(workspaceObj, kaitov1beta1.GroupVersion.WithKind("Workspace")),
			},
		},
		Spec: corev1.ServiceSpec{
			Selector:                 selector,
			ClusterIP:                "None",
			Ports:                    []corev1.ServicePort{},
			PublishNotReadyAddresses: true,
		},
	}
}

func GenerateServiceManifest(workspaceObj *kaitov1beta1.Workspace, serviceType corev1.ServiceType) *corev1.Service {
	selector := map[string]string{
		kaitov1beta1.LabelWorkspaceName: workspaceObj.Name,
	}
	// select the pod with index 0 as the endpoint
	podNameForIndex0 := fmt.Sprintf("%s-0", workspaceObj.Name)
	selector["statefulset.kubernetes.io/pod-name"] = podNameForIndex0

	// Traffic always targets PortInferenceServer (5000). On decode pods the routing
	// sidecar listens on 5000 and forwards to vLLM on 5001; on prefill pods vLLM
	// listens directly on 5000.
	httpTargetPort := PortInferenceServer

	ports := []corev1.ServicePort{
		// HTTP API Port
		{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       80,
			TargetPort: intstr.FromInt32(httpTargetPort),
		},
		{
			Name:       "ray",
			Protocol:   corev1.ProtocolTCP,
			Port:       6379,
			TargetPort: intstr.FromInt32(6379),
		},
		{
			Name:       "dashboard",
			Protocol:   corev1.ProtocolTCP,
			Port:       8265,
			TargetPort: intstr.FromInt32(8265),
		},
	}

	// KV cache events ZMQ stream is unauthenticated/unencrypted and is only
	// produced by the vLLM runtime. Add the Service port only for vLLM
	// workspaces, and only on in-cluster (ClusterIP) Services so we don't
	// accidentally publish it to the internet on a LoadBalancer. Users who
	// need external access should create their own Service + NetworkPolicy.
	if serviceType == corev1.ServiceTypeClusterIP &&
		kaitov1beta1.GetWorkspaceRuntimeName(workspaceObj) == pkgmodel.RuntimeNameVLLM {
		ports = append(ports, corev1.ServicePort{
			Name:       "kv-events",
			Protocol:   corev1.ProtocolTCP,
			Port:       int32(PortKVCacheEvents),
			TargetPort: intstr.FromInt32(PortKVCacheEvents),
		})
	}

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workspaceObj.Name,
			Namespace: workspaceObj.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(workspaceObj, kaitov1beta1.GroupVersion.WithKind("Workspace")),
			},
		},
		Spec: corev1.ServiceSpec{
			Type:     serviceType,
			Ports:    ports,
			Selector: selector,
			// Added this to allow pods to discover each other
			// (DNS Resolution) During their initialization phase
			PublishNotReadyAddresses: true,
		},
	}
}

func GenerateStatefulSetManifest(revisionNum string, replicas int) func(*builder.WorkspaceGeneratorContext, *appsv1.StatefulSet) error {
	return func(ctx *builder.WorkspaceGeneratorContext, ss *appsv1.StatefulSet) error {
		selector := map[string]string{
			kaitov1beta1.LabelWorkspaceName: ctx.Workspace.Name,
		}
		// if workspaceObj.Labels contains "inferenceset.kaito.sh/created-by", add it to selector for VPA/HPA purpose
		if ctx.Workspace.Labels != nil {
			if createdBy, exists := ctx.Workspace.Labels[kaitov1beta1.WorkspaceCreatedByInferenceSetLabel]; exists {
				klog.Infof("Adding label %s=%s to statefulset selector", kaitov1beta1.WorkspaceCreatedByInferenceSetLabel, createdBy)
				selector[kaitov1beta1.WorkspaceCreatedByInferenceSetLabel] = createdBy
			}
			// Propagate MRI parent and inference-role labels to pod templates for InferencePool endpoint selection.
			if parent, exists := ctx.Workspace.Labels[kaitov1alpha1.LabelMultiRoleInferenceParent]; exists {
				selector[kaitov1alpha1.LabelMultiRoleInferenceParent] = parent
			}
			if role, exists := ctx.Workspace.Labels[kaitov1alpha1.LabelInferenceRole]; exists {
				selector[kaitov1alpha1.LabelInferenceRole] = role
			}
		}
		labelselector := &metav1.LabelSelector{
			MatchLabels: selector,
		}

		ss.ObjectMeta = metav1.ObjectMeta{
			Name:      ctx.Workspace.Name,
			Namespace: ctx.Workspace.Namespace,
			Annotations: map[string]string{
				kaitov1beta1.WorkspaceRevisionAnnotation: revisionNum,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(ctx.Workspace, kaitov1beta1.GroupVersion.WithKind("Workspace")),
			},
		}
		ss.Spec = appsv1.StatefulSetSpec{
			Replicas:            lo.ToPtr(int32(replicas)),
			PodManagementPolicy: appsv1.ParallelPodManagement,
			PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
				WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
				WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
			},
			Selector: labelselector,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: selector,
				},
			},
		}

		ss.Spec.ServiceName = fmt.Sprintf("%s-headless", ctx.Workspace.Name)
		return nil
	}
}

func AddStatefulSetVolumeClaimTemplates(volumeClaimTemplates corev1.PersistentVolumeClaim) func(*builder.WorkspaceGeneratorContext, *appsv1.StatefulSet) error {
	return func(ctx *builder.WorkspaceGeneratorContext, ss *appsv1.StatefulSet) error {
		ss.Spec.VolumeClaimTemplates = append(ss.Spec.VolumeClaimTemplates, volumeClaimTemplates)
		return nil
	}
}

func SetStatefulSetPodSpec(podSpec *corev1.PodSpec) func(*builder.WorkspaceGeneratorContext, *appsv1.StatefulSet) error {
	return func(ctx *builder.WorkspaceGeneratorContext, ss *appsv1.StatefulSet) error {
		ss.Spec.Template.Spec = *podSpec
		return nil
	}
}

func GenerateTuningJobManifest(revisionNum string) func(*builder.WorkspaceGeneratorContext, *batchv1.Job) error {
	return func(ctx *builder.WorkspaceGeneratorContext, j *batchv1.Job) error {
		labels := map[string]string{
			kaitov1beta1.LabelWorkspaceName: ctx.Workspace.Name,
		}

		j.ObjectMeta = metav1.ObjectMeta{
			Name:      ctx.Workspace.Name,
			Namespace: ctx.Workspace.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				kaitov1beta1.WorkspaceRevisionAnnotation: revisionNum,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(ctx.Workspace, kaitov1beta1.GroupVersion.WithKind("Workspace")),
			},
		}

		j.Spec = batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
			},
		}
		return nil
	}
}

func SetJobPodSpec(podSpec *corev1.PodSpec) func(*builder.WorkspaceGeneratorContext, *batchv1.Job) error {
	return func(ctx *builder.WorkspaceGeneratorContext, j *batchv1.Job) error {
		if len(podSpec.Containers) > 1 {
			podSpec.ShareProcessNamespace = ptr.To(true)
		}
		j.Spec.Template.Spec = *podSpec
		return nil
	}
}

func GeneratePullerContainers(wObj *kaitov1beta1.Workspace, adapters []kaitov1beta1.AdapterSpec, volumeMounts []corev1.VolumeMount) ([]corev1.Container, []corev1.EnvVar, []corev1.Volume) {
	size := len(adapters)

	initContainers := make([]corev1.Container, 0, size)
	var envVars []corev1.EnvVar
	volumes := make([]corev1.Volume, 0, size)

	for _, adapter := range adapters {
		source := adapter.Source
		sourceName := source.Name

		outputDirectory := path.Join("/mnt/adapter", sourceName)
		pullerContainer := image.NewPullerContainer(source.Image, outputDirectory)
		pullerContainer.Name += "-" + sourceName
		pullerContainer.VolumeMounts = volumeMounts

		if len(source.ImagePullSecrets) > 0 {
			volume, volumeMount := ConfigImagePullSecretVolume(sourceName+"-inference-adapter", source.ImagePullSecrets)
			volumes = append(volumes, volume)
			pullerContainer.VolumeMounts = append(pullerContainer.VolumeMounts, volumeMount)
		}

		if adapter.Strength != nil {
			envVar := corev1.EnvVar{
				Name:  sourceName,
				Value: *adapter.Strength,
			}
			envVars = append(envVars, envVar)
		}

		initContainers = append(initContainers, *pullerContainer)
	}

	return initContainers, envVars, volumes
}

func GenerateManifestWithPodTemplate(workspaceObj *kaitov1beta1.Workspace, tolerations []corev1.Toleration) *appsv1.StatefulSet {
	selectorLabels := kaitov1beta1.SanitizedMatchLabels(workspaceObj.Resource.LabelSelector)
	nodeRequirements := make([]corev1.NodeSelectorRequirement, 0, len(selectorLabels))
	for key, value := range selectorLabels {
		nodeRequirements = append(nodeRequirements, corev1.NodeSelectorRequirement{
			Key:      key,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{value},
		})
	}

	templateCopy := workspaceObj.Inference.Template.DeepCopy()

	if templateCopy.ObjectMeta.Labels == nil {
		templateCopy.ObjectMeta.Labels = make(map[string]string)
	}
	templateCopy.ObjectMeta.Labels[kaitov1beta1.LabelWorkspaceName] = workspaceObj.Name
	labelselector := &metav1.LabelSelector{
		MatchLabels: map[string]string{
			kaitov1beta1.LabelWorkspaceName: workspaceObj.Name,
		},
	}

	// if workspaceObj.Labels contains "inferenceset.kaito.sh/created-by", add it to selector for VPA/HPA purpose
	if workspaceObj.Labels != nil {
		if createdBy, exists := workspaceObj.Labels[kaitov1beta1.WorkspaceCreatedByInferenceSetLabel]; exists {
			klog.Infof("Adding label %s=%s to statefulset selector", kaitov1beta1.WorkspaceCreatedByInferenceSetLabel, createdBy)
			templateCopy.ObjectMeta.Labels[kaitov1beta1.WorkspaceCreatedByInferenceSetLabel] = createdBy
			labelselector.MatchLabels[kaitov1beta1.WorkspaceCreatedByInferenceSetLabel] = createdBy
		}
		// Propagate MRI parent and inference-role labels to pod templates for InferencePool endpoint selection.
		if parent, exists := workspaceObj.Labels[kaitov1alpha1.LabelMultiRoleInferenceParent]; exists {
			templateCopy.ObjectMeta.Labels[kaitov1alpha1.LabelMultiRoleInferenceParent] = parent
			labelselector.MatchLabels[kaitov1alpha1.LabelMultiRoleInferenceParent] = parent
		}
		if role, exists := workspaceObj.Labels[kaitov1alpha1.LabelInferenceRole]; exists {
			templateCopy.ObjectMeta.Labels[kaitov1alpha1.LabelInferenceRole] = role
			labelselector.MatchLabels[kaitov1alpha1.LabelInferenceRole] = role
		}
	}

	// Overwrite affinity. Only set node affinity when there are user-defined
	// node requirements; an empty MatchExpressions list is rejected by the
	// Kubernetes API server.
	if len(nodeRequirements) > 0 {
		templateCopy.Spec.Affinity = &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{
							MatchExpressions: nodeRequirements,
						},
					},
				},
			},
		}
	} else {
		templateCopy.Spec.Affinity = nil
	}

	// append tolerations
	if templateCopy.Spec.Tolerations == nil {
		templateCopy.Spec.Tolerations = tolerations
	} else {
		templateCopy.Spec.Tolerations = append(templateCopy.Spec.Tolerations, tolerations...)
	}

	if seconds := kaitov1beta1.GetTerminationGracePeriodSeconds(workspaceObj); seconds != nil {
		templateCopy.Spec.TerminationGracePeriodSeconds = seconds
	}

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workspaceObj.Name,
			Namespace: workspaceObj.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(workspaceObj, kaitov1beta1.GroupVersion.WithKind("Workspace")),
			},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: lo.ToPtr(workspaceObj.Status.TargetNodeCount),
			Selector: labelselector,
			Template: *templateCopy,
		},
	}
}

// GenerateInferencePoolOCIRepository generates a Flux OCIRepository for the inference pool.
func GenerateInferencePoolOCIRepository(inferenceSetObj *kaitov1beta1.InferenceSet) *sourcev1.OCIRepository {
	return &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      InferencePoolName(inferenceSetObj.Name),
			Namespace: inferenceSetObj.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(inferenceSetObj, kaitov1beta1.GroupVersion.WithKind("InferenceSet")),
			},
		},
		Spec: sourcev1.OCIRepositorySpec{
			// Chart source for llm-d router gateway;
			// keep in sync with InferencePoolChartVersion when upgrading.
			URL: InferencePoolChartURL,
			Reference: &sourcev1.OCIRepositoryRef{
				Tag: InferencePoolChartVersion,
			},
		},
	}
}

// inferencePoolTargetPort returns the target port for the InferencePool.
// Always PortInferenceServer (5000) — on decode pods the routing sidecar
// listens on 5000; on prefill pods vLLM listens directly on 5000.
func inferencePoolTargetPort() int32 {
	return PortInferenceServer
}

// GenerateInferencePoolHelmRelease generates a Flux HelmRelease for the inference pool.
func GenerateInferencePoolHelmRelease(inferenceSetObj *kaitov1beta1.InferenceSet) (*helmv2.HelmRelease, error) {
	inferencePoolName := InferencePoolName(inferenceSetObj.Name)
	// llm-d-router-gateway v0.9.0 has no value for extending EPP pod labels.
	eppPodLabelPatch, err := json.Marshal([]map[string]string{{
		"op":   "copy",
		"from": "/metadata/name",
		"path": "/spec/template/metadata/labels/inferencepool",
	}})
	if err != nil {
		return nil, err
	}
	matchLabels := map[string]string{
		kaitov1beta1.WorkspaceCreatedByInferenceSetLabel: inferenceSetObj.Name,
	}

	// The Endpoint Picker (EPP) from llm-d router picks an endpoint that can serve traffic.
	// It provides advanced scheduling plugins (KV cache-aware routing, P/D disaggregation,
	// pluggable filters/scorers).
	// In a multi-node inference environment, this means we need to select the leader pod (with pod index 0)
	// since only the leader pod is capable of serving traffic.
	matchLabels[appsv1.PodIndexLabel] = "0"

	// Based on https://github.com/llm-d/llm-d-router/blob/v0.9.0/config/charts/routerlib/values.yaml
	helmValues := map[string]any{
		"router": map[string]any{
			"epp": map[string]any{
				"image": map[string]string{
					"registry":   EPPImageRegistry,
					"repository": EPPImageRepository,
					"tag":        EPPImageTag,
					"pullPolicy": string(corev1.PullIfNotPresent),
				},
				"resources": map[string]any{
					"requests": map[string]string{
						"cpu":    "1",
						"memory": "2Gi",
					},
					"limits": map[string]string{
						"memory": "16Gi",
					},
				},
				// Disable EPP's built-in TLS on the ext_proc gRPC port so the
				// Istio Gateway can connect in plaintext. The llm-d-router-gateway
				// chart's EPP binary defaults to --secure-serving=true, but our
				// Istio DestinationRule for the EPP service is configured with
				// tls.mode: DISABLE. Without turning this off, Envoy's ext_proc
				// filter fails with "Connection refused" / "no healthy upstream"
				// during TLS handshake against a plaintext client.
				"flags": map[string]any{
					"metrics-endpoint-auth": false,
					"secure-serving":        false,
				},
			},
			"modelServers": map[string]any{
				"matchLabels": matchLabels,
				"targetPorts": []map[string]any{{
					"number": inferencePoolTargetPort(),
				}},
			},
		},
	}
	if featuregates.FeatureGates[featuregates.FeatureFlagEnableEPPFlowControl] {
		// The router chart treats pluginsCustomConfig as a complete
		// EndpointPickerConfig rather than merging it with the built-in default.
		// Preserve that default plugin stack here while adding the flowControl
		// feature gate. EPP v0.9.0's deprecated environment toggle is applied too
		// late to initialize the Flow Control admission controller.
		eppValues := helmValues["router"].(map[string]any)["epp"].(map[string]any)
		eppValues["pluginsConfigFile"] = "flow-control-plugins.yaml"
		eppValues["pluginsCustomConfig"] = map[string]string{
			"flow-control-plugins.yaml": `apiVersion: llm-d.ai/v1alpha1
kind: EndpointPickerConfig
featureGates:
- flowControl
plugins:
- type: queue-scorer
- type: kv-cache-utilization-scorer
- type: prefix-cache-scorer
- type: metrics-data-source
  parameters:
    scheme: "http"
    path: "/metrics"
    insecureSkipVerify: true
- type: core-metrics-extractor
schedulingProfiles:
- name: default
  plugins:
  - pluginRef: queue-scorer
    weight: 2
  - pluginRef: kv-cache-utilization-scorer
    weight: 2
  - pluginRef: prefix-cache-scorer
    weight: 3
`,
		}
	}
	rawHelmValues, err := json.Marshal(helmValues)
	if err != nil {
		return nil, err
	}

	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      inferencePoolName,
			Namespace: inferenceSetObj.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(inferenceSetObj, kaitov1beta1.GroupVersion.WithKind("InferenceSet")),
			},
		},
		Spec: helmv2.HelmReleaseSpec{
			PostRenderers: []helmv2.PostRenderer{{
				Kustomize: &helmv2.Kustomize{
					Patches: []fluxkustomize.Patch{{
						Patch: string(eppPodLabelPatch),
						Target: &fluxkustomize.Selector{
							Group:         "apps",
							Version:       "v1",
							Kind:          "Deployment",
							LabelSelector: "llm-d.ai/igw-mode=llm-d-router-gateway",
						},
					}},
				},
			}},
			// Referencing the OCIRepository created above
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind:      sourcev1.OCIRepositoryKind,
				Namespace: inferenceSetObj.Namespace,
				Name:      inferencePoolName,
			},
			Values: &apiextensionsv1.JSON{
				Raw: rawHelmValues,
			},
		},
	}, nil
}
