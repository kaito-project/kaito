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

package v1beta1

import (
	"context"
	"path"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kaito-project/kaito/pkg/model"
)

const (

	// Non-prefixed labels/annotations are reserved for end-use.

	// KAITOPrefix Kubernetes Data Mining prefix.
	KAITOPrefix = "kaito.sh/"

	// AnnotationEnableLB determines whether KAITO creates LoadBalancer type service for testing.
	AnnotationEnableLB = KAITOPrefix + "enablelb"

	// LabelWorkspaceName is the label for workspace name.
	LabelWorkspaceName = KAITOPrefix + "workspace"

	// LabelRAGEngineName is the label for ragengine name.
	LabelRAGEngineName = KAITOPrefix + "ragengine"

	// LabelWorkspaceName is the label for workspace namespace.
	LabelWorkspaceNamespace = KAITOPrefix + "workspacenamespace"

	// LabelRAGEngineNamespace is the label for ragengine namespace.
	LabelRAGEngineNamespace = KAITOPrefix + "ragenginenamespace"

	// WorkspaceRevisionAnnotation is the Annotations for revision number
	WorkspaceRevisionAnnotation = "workspace.kaito.io/revision"

	// RAGEngineRevisionAnnotation is the Annotations for revision number
	RAGEngineRevisionAnnotation = "ragengine.kaito.io/revision"

	// AnnotationWorkspaceRuntime is the annotation for runtime selection.
	AnnotationWorkspaceRuntime = KAITOPrefix + "runtime"

	// AnnotationBypassResourceChecks allows bypassing resource requirement checks like GPU memory.
	AnnotationBypassResourceChecks = KAITOPrefix + "bypass-resource-checks"

	// AnnotationNodeImageFamily specifies node image family used by generated NodeClaim.
	AnnotationNodeImageFamily = KAITOPrefix + "node-image-family"

	// AnnotationNodeClassName selects the Karpenter NodeClass used by the generated NodePool.
	// The value must name one of the KAITO-managed NodeClasses declared via the operator's
	// --karpenter-node-classes flag. When unset, the default NodeClass is used.
	AnnotationNodeClassName = KAITOPrefix + "node-class-name"

	// AnnotationCapacityType selects on-demand or spot capacity for a Karpenter NodePool.
	// When unset or empty, on-demand capacity is used.
	AnnotationCapacityType = KAITOPrefix + "capacity-type"

	// AnnotationDisableBenchmark disables the post-load throughput benchmark stage.
	// The benchmark is enabled by default. Set to "true" on a Workspace to
	// disable it; when absent or any other value, the benchmark runs.
	AnnotationDisableBenchmark = KAITOPrefix + "disable-benchmark"

	// InferenceSetRevisionAnnotation is the Annotations for revision number
	InferenceSetRevisionAnnotation = "inferenceset.kaito.io/revision"

	// WorkspaceCreatedByInferenceSetLabel is set on Workspaces created by an InferenceSet.
	WorkspaceCreatedByInferenceSetLabel = "inferenceset.kaito.sh/created-by"

	// LabelInferenceRole indicates the inference role of a workspace in P/D disaggregated serving.
	// Propagated from InferenceSet.Spec.Template.Metadata.Labels onto child workspaces by the InferenceSet controller.
	// Valid values: "prefill", "decode".
	LabelInferenceRole = KAITOPrefix + "inference-role"

	// InferenceRoleDecode is the decode role value for token generation in P/D disaggregated serving.
	InferenceRoleDecode = "decode"

	// AnnotationPerformanceMode selects the vLLM performance preset.
	// Valid values are "balanced" (default), "interactivity", and "throughput".
	//   - "interactivity": optimizes for low per-request latency (fine-grained CUDA
	//     graphs, latency-oriented kernels, smaller batch sizes).
	//   - "balanced": sensible trade-off between latency and throughput (default).
	//   - "throughput": maximizes aggregate tokens/sec (larger CUDA graphs, more
	//     aggressive batching, throughput-oriented kernels).
	// Only supported when the vLLM runtime is used.
	AnnotationPerformanceMode = KAITOPrefix + "performance-mode"

	// AnnotationEnableSpeculativeDecoding enables preset-driven speculative
	// decoding on a Workspace. Only "true" and "false" are valid values.
	AnnotationEnableSpeculativeDecoding = KAITOPrefix + "enable-speculative-decoding"

	// AnnotationUseLocalWeights makes the inference workload load model weights that
	// are already present on the node instead of downloading them from HuggingFace at
	// runtime. Set it to "true" to enable. When enabled, KAITO reads the weights from
	// LocalWeightsHostPathPrefix/<sanitized preset name> (e.g.
	// /opt/kaito/models/deepseek-ai-deepseek-v4-flash), mounts that host directory
	// read-only into the inference container, and passes it to vLLM as --model,
	// skipping the HuggingFace download entirely.
	AnnotationUseLocalWeights = KAITOPrefix + "use-local-weights"

	// LocalWeightsHostPathPrefix is the node directory under which baked model
	// weights live, one subdirectory per preset (see GetLocalWeightsPath). Used
	// when kaito.sh/use-local-weights is enabled.
	LocalWeightsHostPathPrefix = "/opt/kaito/models"

	// AnnotationPersistCompileCache keeps vLLM's compile cache in a node
	// directory, so a pod recreated on the same node reuses it instead of
	// recompiling. Set it to "true" to enable. See GetCompileCachePath.
	AnnotationPersistCompileCache = KAITOPrefix + "persist-compile-cache"

	// CompileCacheHostPathPrefix is the node directory under which vLLM compile
	// caches live, one subdirectory per namespace (see GetCompileCachePath).
	CompileCacheHostPathPrefix = "/opt/kaito/vllm-cache"
)

// Model streaming and mirror annotations on a Workspace.
const (
	AnnotationModelStreaming          = KAITOPrefix + "model-streaming"
	AnnotationModelMirrorStorageClass = KAITOPrefix + "model-mirror-storage-class"
	AnnotationStreamingServiceAccount = KAITOPrefix + "streaming-service-account"
)

// Valid values for AnnotationPerformanceMode.
const (
	PerformanceModeBalanced      = "balanced"
	PerformanceModeInteractivity = "interactivity"
	PerformanceModeThroughput    = "throughput"
)

// Valid values for AnnotationCapacityType.
const (
	CapacityTypeOnDemand = "on-demand"
	CapacityTypeSpot     = "spot"
)

// IsSupportedKarpenterCapacityType reports whether a Workspace annotation value
// can be used as a Karpenter capacity-type requirement. Empty selects the default.
func IsSupportedKarpenterCapacityType(value string) bool {
	return value == "" || value == CapacityTypeOnDemand || value == CapacityTypeSpot
}

// Valid values for AnnotationNodeImageFamily.
const (
	NodeImageFamilyUbuntu     = "ubuntu"
	NodeImageFamilyAzureLinux = "azurelinux"
)

// NormalizeSupportedNodeImageFamily returns the lower-cased, trimmed node image
// family and whether it is supported.
func NormalizeSupportedNodeImageFamily(value string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch normalized {
	case NodeImageFamilyUbuntu, NodeImageFamilyAzureLinux:
		return normalized, true
	default:
		return "", false
	}
}

// LabelSKU is the node label and taint key KAITO uses to separate GPU and CPU nodes.
const (
	LabelSKU = "sku"
	SKUGPU   = "gpu"
	SKUCPU   = "cpu"
)

// Labels KAITO sets on the Karpenter NodePools it manages.
const (
	LabelKarpenterManagedBy             = "karpenter.kaito.sh/managed-by"
	KarpenterManagedByKAITO             = "kaito"
	LabelKarpenterWorkspaceName         = "karpenter.kaito.sh/workspace-name"
	LabelKarpenterWorkspaceNamespace    = "karpenter.kaito.sh/workspace-namespace"
	LabelKarpenterInferenceSet          = "karpenter.kaito.sh/inferenceset"
	LabelKarpenterInferenceSetNamespace = "karpenter.kaito.sh/inferenceset-namespace"
)

// SAS-authenticated blob streaming annotations. When the static-model-mirror flag and the core
// annotations are present on a Workspace (with model streaming enabled), KAITO streams weights
// directly from a pre-existing external blob using a short-lived SAS token minted at pod start,
// instead of mirroring the model to a PVC.
//
// These belong to the streaming path, not the mirror path: mirroring is independent of
// streaming (it only copies weights to a PVC, skipping the download when no StorageClass
// is set), so it has no knowledge of these keys.
const (
	AnnotationStreamDatarefsURL = "inference.kaito.sh/stream-datarefs-url" // POST target to mint a fresh SAS
	// AnnotationStreamIdentityClientID is the workload identity client ID used to mint the SAS.
	AnnotationStreamIdentityClientID = "inference.kaito.sh/stream-identity-client-id" // WI client id for token exchange
	// AnnotationStreamSourceType selects the model source API flavor: "public" or "byo". It
	// drives the model-resolve URL derivation and the token audience used to mint the SAS.
	AnnotationStreamSourceType = "inference.kaito.sh/stream-source-type" // "public" | "byo"

	// AnnotationStaticModelMirror, when set to "true", marks the workspace as using a STATIC
	// model mirror: enabling this flag requires the core SAS annotations to be present.
	AnnotationStaticModelMirror = "inference.kaito.sh/static-model-mirror" // "true" => Mode=Static
)

// Valid values for AnnotationStreamSourceType.
const (
	StreamSourceTypePublic = "public"
	StreamSourceTypeBYO    = "byo"
)

// GetWorkspaceRuntimeName returns the runtime name of the workspace.
func GetWorkspaceRuntimeName(ws *Workspace) model.RuntimeName {
	if ws == nil {
		panic("workspace is nil")
	}

	runtime := model.RuntimeNameVLLM
	name := ws.Annotations[AnnotationWorkspaceRuntime]
	switch name {
	case string(model.RuntimeNameHuggingfaceTransformers):
		runtime = model.RuntimeNameHuggingfaceTransformers
	case string(model.RuntimeNameVLLM):
		runtime = model.RuntimeNameVLLM
	}

	return runtime
}

// IsRunBenchmarkEnabled reports whether the workspace benchmark is enabled.
// The benchmark is on by default; it is only disabled when the annotation
// kaito.sh/disable-benchmark is explicitly set to "true".
func IsRunBenchmarkEnabled(ws *Workspace) bool {
	return ws.Annotations[AnnotationDisableBenchmark] != "true"
}

// ShouldRunBenchmark reports whether the workspace should run the post-load
// benchmark. The benchmark requires all of the following:
//  1. The benchmark is not disabled via annotation.
//  2. The workspace uses the vLLM runtime (benchmark_entrypoint.py is vLLM-only).
//  3. The workspace uses a preset inference config (template workspaces use
//     custom containers that do not include the benchmark entrypoint).
func ShouldRunBenchmark(ws *Workspace) bool {
	return IsRunBenchmarkEnabled(ws) &&
		GetWorkspaceRuntimeName(ws) == model.RuntimeNameVLLM &&
		ws.Inference != nil && ws.Inference.Preset != nil
}

// GetPerformanceMode returns the performance mode annotation value, defaulting to
// PerformanceModeBalanced when the annotation is absent or empty.
func GetPerformanceMode(ws *Workspace) string {
	if ws == nil {
		return PerformanceModeBalanced
	}
	if v := ws.Annotations[AnnotationPerformanceMode]; v != "" {
		return v
	}
	return PerformanceModeBalanced
}

// UseLocalWeights reports whether the workspace opts into loading model weights
// from the node (kaito.sh/use-local-weights: "true") instead of downloading them
// from HuggingFace at runtime.
func UseLocalWeights(ws *Workspace) bool {
	if ws == nil {
		return false
	}
	return ws.Annotations[AnnotationUseLocalWeights] == "true"
}

// GetLocalWeightsPath returns the node directory holding baked model weights for
// the workspace's preset when kaito.sh/use-local-weights is enabled, or "" when
// it is disabled or the workspace has no preset. The path is
// LocalWeightsHostPathPrefix/<sanitized preset name>, e.g.
// /opt/kaito/models/deepseek-ai-deepseek-v4-flash.
func GetLocalWeightsPath(ws *Workspace) string {
	if !UseLocalWeights(ws) {
		return ""
	}
	if ws.Inference == nil || ws.Inference.Preset == nil {
		return ""
	}
	segment := sanitizePresetName(string(ws.Inference.Preset.Name))
	if segment == "" {
		return ""
	}
	return path.Join(LocalWeightsHostPathPrefix, segment)
}

// PersistCompileCache reports whether the workspace opts into keeping vLLM's
// compile cache on the node (kaito.sh/persist-compile-cache: "true").
func PersistCompileCache(ws *Workspace) bool {
	if ws == nil {
		return false
	}
	return ws.Annotations[AnnotationPersistCompileCache] == "true"
}

// GetCompileCachePath returns the node directory for the workspace's vLLM
// compile cache, e.g. /opt/kaito/vllm-cache/default, or "" when
// kaito.sh/persist-compile-cache is off. It is scoped by namespace so compiled
// artifacts are never shared across namespaces; vLLM hashes the model and
// engine config into its own keys, so models in one namespace don't collide.
func GetCompileCachePath(ws *Workspace) string {
	if !PersistCompileCache(ws) || ws.Namespace == "" {
		return ""
	}
	return path.Join(CompileCacheHostPathPrefix, ws.Namespace)
}

// sanitizePresetName maps a preset model id to a single path segment: lowercased
// with path separators replaced by dashes (e.g. "deepseek-ai/DeepSeek-V4-Flash"
// -> "deepseek-ai-deepseek-v4-flash"). It returns "" for a name that would not be
// a safe single directory segment, so the derived path cannot escape
// LocalWeightsHostPathPrefix.
func sanitizePresetName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "\\", "-")
	if s == "" || s == "." || s == ".." {
		return ""
	}
	return s
}

// reservedSelectorLabelKeys are labels that KAITO controllers apply to their
// own NodeClaims/Nodes/NodePools. Users must not include them in resource
// label selectors; if they do, the values are silently ignored to prevent
// cross-resource targeting (e.g. matching another Workspace's nodes).
var reservedSelectorLabelKeys = map[string]struct{}{
	// KAITO workspace/ragengine identity labels.
	LabelWorkspaceName:      {},
	LabelRAGEngineName:      {},
	LabelWorkspaceNamespace: {},
	LabelRAGEngineNamespace: {},

	// Karpenter NodePool management labels.
	LabelKarpenterWorkspaceName:         {},
	LabelKarpenterWorkspaceNamespace:    {},
	LabelKarpenterInferenceSet:          {},
	LabelKarpenterInferenceSetNamespace: {},

	// Controller-owned workload isolation labels.
	WorkspaceCreatedByInferenceSetLabel: {},
}

// IsReservedSelectorLabel reports whether the given label key is reserved by
// KAITO and must not be honored when supplied via a user-defined selector.
func IsReservedSelectorLabel(key string) bool {
	_, ok := reservedSelectorLabelKeys[key]
	return ok
}

// IsEmptyLabelSelector reports whether selector is nil or has no matchLabels
// and no matchExpressions. Both forms mean "no node selector" for BYO GPU SKU
// auto-selection.
func IsEmptyLabelSelector(selector *metav1.LabelSelector) bool {
	return selector == nil || (len(selector.MatchLabels) == 0 && len(selector.MatchExpressions) == 0)
}

// AutoSelectsSKU reports whether BYO mode should auto-select the GPU SKU,
// which happens when neither instanceType nor a non-empty labelSelector is set.
func (r *ResourceSpec) AutoSelectsSKU() bool {
	return r.InstanceType == "" && IsEmptyLabelSelector(r.LabelSelector)
}

// SanitizedMatchLabels normalizes matchLabels and supported single-value In
// matchExpressions into a map with any
// KAITO-reserved keys removed. Returns nil when selector is nil or has no
// non-reserved entries. The returned map is always a fresh copy when at
// least one entry is preserved; callers must not assume identity with the
// input map.
func SanitizedMatchLabels(selector *metav1.LabelSelector) map[string]string {
	if selector == nil {
		return nil
	}
	// Admission accepts exactly the selectors supported by LabelSelectorAsMap.
	matchLabels, err := metav1.LabelSelectorAsMap(selector)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(matchLabels))
	for k, v := range matchLabels {
		if IsReservedSelectorLabel(k) {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// GetInferenceSetRuntimeName returns the runtime name for an InferenceSet.
func GetInferenceSetRuntimeName(iObj *InferenceSet) model.RuntimeName {
	if iObj == nil {
		panic("inferenceset is nil")
	}

	runtime := model.RuntimeNameVLLM
	name := iObj.Annotations[AnnotationWorkspaceRuntime]
	switch name {
	case string(model.RuntimeNameHuggingfaceTransformers):
		runtime = model.RuntimeNameHuggingfaceTransformers
	case string(model.RuntimeNameVLLM):
		runtime = model.RuntimeNameVLLM
	}

	return runtime
}

// IsInferenceSetBenchmarkEnabled reports whether the InferenceSet benchmark is enabled.
func IsInferenceSetBenchmarkEnabled(iObj *InferenceSet) bool {
	return iObj.Annotations[AnnotationDisableBenchmark] != "true"
}

// ShouldRunInferenceSetBenchmark reports whether the InferenceSet's child workspaces should
// run the post-load benchmark.
func ShouldRunInferenceSetBenchmark(ctx context.Context, iObj *InferenceSet) bool {
	return IsInferenceSetBenchmarkEnabled(iObj) &&
		GetInferenceSetRuntimeName(iObj) == model.RuntimeNameVLLM &&
		iObj.Spec.Template.Inference.Preset != nil &&
		!IsCPUInferenceTarget(ctx, &iObj.Spec.Template.Inference, iObj.Spec.Template.Resource.InstanceType)
}
