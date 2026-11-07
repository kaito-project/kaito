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
	"fmt"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v2"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	"knative.dev/pkg/apis"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kaito-project/kaito/api/env"
	"github.com/kaito-project/kaito/api/internal/speculativedecoding"
	"github.com/kaito-project/kaito/pkg/accelerator/nvidia"
	"github.com/kaito-project/kaito/pkg/catalog"
	"github.com/kaito-project/kaito/pkg/consts"
	"github.com/kaito-project/kaito/pkg/model"
	"github.com/kaito-project/kaito/pkg/sku"
)

const (
	N_SERIES_PREFIX = "Standard_N"
	D_SERIES_PREFIX = "Standard_D"

	DefaultLoraConfigMapTemplate   = "lora-params-template"
	DefaultQloraConfigMapTemplate  = "qlora-params-template"
	DefaultInferenceConfigTemplate = "inference-params-template"
	MaxAdaptersNumber              = 10
)

// MaxWorkspaceNameLength caps new Workspace names. The Workspace's
// StatefulSet shares its name, and the StatefulSet controller labels each pod
// with controller-revision-hash=<name>-<hash of up to 10 characters>, which
// must fit the 63-character label value limit (kubernetes/kubernetes#64023).
const MaxWorkspaceNameLength = 52

// ValidateWorkspaceNameLength rejects a new Workspace name longer than
// MaxWorkspaceNameLength.
func ValidateWorkspaceNameLength(name string) *apis.FieldError {
	if len(name) > MaxWorkspaceNameLength {
		return apis.ErrInvalidValue(fmt.Sprintf("must be no more than %d characters", MaxWorkspaceNameLength), "name")
	}
	return nil
}

func (w *Workspace) SupportedVerbs() []admissionregistrationv1.OperationType {
	return []admissionregistrationv1.OperationType{
		admissionregistrationv1.Create,
		admissionregistrationv1.Update,
	}
}

func (w *Workspace) Validate(ctx context.Context) (errs *apis.FieldError) {
	if !w.DeletionTimestamp.IsZero() {
		klog.InfoS("Skip validation for deleting workspace", "workspace", fmt.Sprintf("%s/%s", w.Namespace, w.Name))
		return nil
	}

	errmsgs := validation.IsDNS1123Label(w.Name)
	if len(errmsgs) > 0 {
		errs = errs.Also(apis.ErrInvalidValue(strings.Join(errmsgs, ", "), "name"))
	}

	base := apis.GetBaseline(ctx)
	if base == nil {
		klog.InfoS("Validate creation", "workspace", fmt.Sprintf("%s/%s", w.Namespace, w.Name))
		errs = errs.Also(ValidateWorkspaceNameLength(w.Name))
		errs = errs.Also(w.ValidateCreate(ctx))
		errs = errs.Also(w.validateAdapterVolumes(nil))
	} else {
		klog.InfoS("Validate update", "workspace", fmt.Sprintf("%s/%s", w.Namespace, w.Name))
		old := base.(*Workspace)
		errs = errs.Also(w.ValidateUpdate(ctx, old))
		// Adapter rules below are not part of ValidateUpdate because InferenceSets
		// enforce their own equivalents on the projected child Workspace.
		errs = errs.Also(
			w.validateAdapterVolumes(old),
			w.validateChildAdapterImmutability(old),
			w.validateAdapterNamePrefixConfig(ctx, old),
		)
	}
	return errs
}

// ValidateUpdate runs the validations applied when a Workspace is updated from
// old. It can also validate a Workspace projected from another resource, such
// as the child Workspace of an InferenceSet.
func (w *Workspace) ValidateUpdate(ctx context.Context, old *Workspace) (errs *apis.FieldError) {
	errs = errs.Also(
		w.validateUpdate(old).ViaField("spec"),
		w.Resource.validateUpdate(ctx, &old.Resource).ViaField("resource"),
	)
	if w.GetAnnotations()[AnnotationNodeClassName] != old.GetAnnotations()[AnnotationNodeClassName] {
		errs = errs.Also(w.validateNodeClassNameAnnotation(ctx))
	}
	errs = errs.Also(w.validateCapacityTypeAnnotationUpdate(ctx, old))
	if env.FromContext(ctx).Features.ModelStreaming {
		errs = errs.Also(w.validateModelStreamingAnnotationImmutable(old))
	}
	if w.Inference != nil {
		errs = errs.Also(w.Inference.validateUpdate(old.Inference).ViaField("inference"))
	}
	// Validate speculative decoding annotation on updates too.
	errs = errs.Also(w.validateAnnotations())
	errs = errs.Also(w.validateSpeculativeDecoding(ctx))
	if w.Tuning != nil {
		errs = errs.Also(w.Tuning.validateUpdate(old.Tuning).ViaField("tuning"))
	}
	return errs
}

// ValidateCreate runs the validations applied when a Workspace is created.
// It can also validate a Workspace projected from another resource without
// inheriting that resource's update baseline from the admission context.
func (w *Workspace) ValidateCreate(ctx context.Context) (errs *apis.FieldError) {
	errs = errs.Also(w.validateCreate(ctx).ViaField("spec"))
	errs = errs.Also(w.validateAnnotations())
	errs = errs.Also(w.validateNodeClassNameAnnotation(ctx))
	errs = errs.Also(w.validateCapacityTypeAnnotation(ctx))
	errs = errs.Also(w.validateSpeculativeDecoding(ctx))
	if w.Inference != nil {
		bypassResourceChecks := false
		if w.GetAnnotations() != nil {
			if _, exists := w.GetAnnotations()[AnnotationBypassResourceChecks]; exists {
				bypassResourceChecks = true
			}
		}

		runtime := GetWorkspaceRuntimeName(w)
		errs = errs.Also(w.validateCPUInferenceConstraints(ctx))
		// TODO: Add Adapter Spec Validation - Including DataSource Validation for Adapter
		errs = errs.Also(
			w.Resource.validateCreateWithInference(ctx, w.Inference, bypassResourceChecks, runtime, w.Namespace).ViaField("resource"),
			w.Inference.validateCreate(ctx, runtime, w.Namespace).ViaField("inference"),
			w.validateInferenceConfig(ctx),
			w.validateAdapterNamePrefixConfig(ctx, nil),
			w.validateCustomModelStreaming(ctx),
		)
		if env.FromContext(ctx).Features.ModelStreaming {
			errs = errs.Also(w.validateStreamingCSIDriver(ctx))
		}
	}
	if w.Tuning != nil {
		// TODO: Add validate resource based on Tuning Spec
		errs = errs.Also(w.Resource.validateCreateWithTuning(w.Tuning).ViaField("resource"),
			w.Tuning.validateCreate(ctx, w.Namespace).ViaField("tuning"))
	}
	return errs
}

func (w *Workspace) validateAnnotations() (errs *apis.FieldError) {
	annotations := w.GetAnnotations()
	if annotations == nil {
		return nil
	}
	if v, ok := annotations[AnnotationPerformanceMode]; ok {
		switch v {
		case PerformanceModeBalanced, PerformanceModeInteractivity, PerformanceModeThroughput:
			// valid
		default:
			errs = errs.Also(apis.ErrInvalidValue(
				fmt.Sprintf("%q is not a valid performance mode; choose one of: balanced, interactivity, throughput", v),
				fmt.Sprintf("metadata.annotations[%s]", AnnotationPerformanceMode),
			))
		}
	}
	// use-local-weights is a boolean opt-in; accept only "true" or "false".
	if v, ok := annotations[AnnotationUseLocalWeights]; ok {
		if v != "true" && v != "false" {
			errs = errs.Also(apis.ErrInvalidValue(
				fmt.Sprintf("%q must be \"true\" or \"false\"", v),
				fmt.Sprintf("metadata.annotations[%s]", AnnotationUseLocalWeights),
			))
		}
	}
	// persist-compile-cache is a boolean opt-in; accept only "true" or "false".
	if v, ok := annotations[AnnotationPersistCompileCache]; ok {
		if v != "true" && v != "false" {
			errs = errs.Also(apis.ErrInvalidValue(
				fmt.Sprintf("%q must be \"true\" or \"false\"", v),
				fmt.Sprintf("metadata.annotations[%s]", AnnotationPersistCompileCache),
			))
		}
	}
	return errs
}

func (w *Workspace) validateCPUInferenceConstraints(ctx context.Context) (errs *apis.FieldError) {
	if !IsCPUInferenceWorkspace(ctx, w) {
		return nil
	}
	runtimeAnnotation := w.Annotations[AnnotationWorkspaceRuntime]
	if GetWorkspaceRuntimeName(w) != model.RuntimeNameVLLM || (runtimeAnnotation != "" && runtimeAnnotation != string(model.RuntimeNameVLLM)) {
		errs = errs.Also(apis.ErrInvalidValue("CPU preset inference supports only vllm; select the vllm runtime", "inference.preset"))
	}
	if w.Resource.Count != nil && *w.Resource.Count != 1 {
		errs = errs.Also(apis.ErrInvalidValue("basic CPU inference only supports a single node per Workspace", "resource.count"))
	}
	return errs
}

func (w *Workspace) validateSpeculativeDecoding(ctx context.Context) (errs *apis.FieldError) {
	presetName := ""
	if w.Inference != nil && w.Inference.Preset != nil {
		presetName = string(w.Inference.Preset.Name)
	}

	status, invalidValue := speculativedecoding.ValidateOptIn(
		w.GetAnnotations(),
		AnnotationEnableSpeculativeDecoding,
		presetName,
		GetWorkspaceRuntimeName(w),
	)
	switch status {
	case speculativedecoding.OptInDisabled:
		return nil
	case speculativedecoding.OptInInvalidValue:
		return errs.Also(apis.ErrInvalidValue(
			fmt.Sprintf("annotation %s has invalid value %q; expected \"true\" or \"false\"", AnnotationEnableSpeculativeDecoding, invalidValue),
			fmt.Sprintf("metadata.annotations[%s]", AnnotationEnableSpeculativeDecoding),
		))
	case speculativedecoding.OptInMissingPreset:
		return errs.Also(apis.ErrGeneric(
			"kaito.sh/enable-speculative-decoding requires a preset inference; remove the annotation or set inference.preset.name",
			fmt.Sprintf("metadata.annotations[%s]", AnnotationEnableSpeculativeDecoding),
		))
	case speculativedecoding.OptInRuntimeMismatch:
		return errs.Also(apis.ErrGeneric(
			fmt.Sprintf(
				"kaito.sh/enable-speculative-decoding requires the vLLM runtime; preset %q is configured for a different runtime",
				presetName,
			),
			fmt.Sprintf("metadata.annotations[%s]", AnnotationEnableSpeculativeDecoding),
		))
	}

	// Any preset is accepted: presets registered in generator.speculativeDecodingByPreset
	// get their preset-tuned config (e.g. mtp for DeepSeek R1/V3/V3.2); everything else
	// falls back to the universal ngram default at pod-spec generation time.
	//
	// Reachable methods are preset-tuned mtp and dspark plus the universal
	// ngram fallback; all run under pipeline parallelism (dspark's adaptive
	// verification is turned off there at pod-spec generation time).
	// If KAITO later adds a speculative-decoding method that is not PP-safe,
	// add an explicit guard here before accepting the annotation.

	return errs
}

func (w *Workspace) validateCreate(ctx context.Context) (errs *apis.FieldError) {
	if w.Inference == nil && w.Tuning == nil {
		errs = errs.Also(apis.ErrGeneric("Either Inference or Tuning must be specified, not neither", ""))
	}
	if w.Inference != nil && w.Tuning != nil {
		errs = errs.Also(apis.ErrGeneric("Either Inference or Tuning must be specified, but not both", ""))
	}

	if env.FromContext(ctx).NodeProvisioner != env.NodeProvisionerBYO {
		if w.Resource.InstanceType == "" {
			errs = errs.Also(apis.ErrMissingField("instanceType is required when node auto-provisioning is enabled", "resource.instanceType"))
		}
	}

	errmsgs := w.validateNodeImageFamilyAnnotation()
	if errmsgs != nil {
		errs = errs.Also(errmsgs)
	}

	return errs
}

func (w *Workspace) validateNodeImageFamilyAnnotation() (errs *apis.FieldError) {
	if w.GetAnnotations() == nil {
		return nil
	}

	nodeImageFamily, exists := w.GetAnnotations()[AnnotationNodeImageFamily]
	if !exists {
		return nil
	}

	if _, valid := NormalizeSupportedNodeImageFamily(nodeImageFamily); !valid {
		return apis.ErrInvalidValue(
			fmt.Sprintf("unsupported node image family %q, supported values are azurelinux, ubuntu", nodeImageFamily),
			fmt.Sprintf("metadata.annotations[%q]", AnnotationNodeImageFamily),
		)
	}

	return nil
}

// validateNodeClassNameAnnotation restricts the node-class-name annotation to the
// KAITO-managed NodeClasses declared via --karpenter-node-classes.
func (w *Workspace) validateNodeClassNameAnnotation(ctx context.Context) *apis.FieldError {
	name, ok := w.GetAnnotations()[AnnotationNodeClassName]
	if !ok || name == "" {
		return nil
	}
	// The annotation is inert unless karpenter is provisioning nodes.
	e := env.FromContext(ctx)
	if e.NodeProvisioner != env.NodeProvisionerKarpenter {
		return nil
	}
	field := fmt.Sprintf("metadata.annotations[%q]", AnnotationNodeClassName)

	allowed := e.NodeClassNames()
	if !slices.Contains(allowed, name) {
		return apis.ErrInvalidValue(
			fmt.Sprintf("%q is not a KAITO-managed NodeClass, supported values are %v", name, allowed),
			field,
		)
	}
	return nil
}

func (w *Workspace) validateCapacityTypeAnnotation(ctx context.Context) *apis.FieldError {
	if env.FromContext(ctx).NodeProvisioner != env.NodeProvisionerKarpenter {
		return nil
	}
	capacityType := w.GetAnnotations()[AnnotationCapacityType]
	if IsSupportedKarpenterCapacityType(capacityType) {
		return nil
	}
	return apis.ErrInvalidValue(
		fmt.Sprintf("%q is not a supported capacity type; choose one of: %s, %s",
			capacityType, CapacityTypeOnDemand, CapacityTypeSpot),
		fmt.Sprintf("metadata.annotations[%s]", AnnotationCapacityType),
	)
}

func (w *Workspace) validateCapacityTypeAnnotationUpdate(ctx context.Context, old *Workspace) *apis.FieldError {
	if env.FromContext(ctx).NodeProvisioner != env.NodeProvisionerKarpenter {
		return nil
	}
	oldValue := old.GetAnnotations()[AnnotationCapacityType]
	newValue := w.GetAnnotations()[AnnotationCapacityType]
	if oldValue == newValue {
		return nil
	}
	if !IsSupportedKarpenterCapacityType(oldValue) {
		return w.validateCapacityTypeAnnotation(ctx)
	}
	return apis.ErrGeneric(
		fmt.Sprintf("annotation %s is immutable after creation", AnnotationCapacityType),
		fmt.Sprintf("metadata.annotations[%s]", AnnotationCapacityType),
	)
}

func (w *Workspace) validateUpdate(old *Workspace) (errs *apis.FieldError) {
	if (old.Inference == nil && w.Inference != nil) || (old.Inference != nil && w.Inference == nil) {
		errs = errs.Also(apis.ErrGeneric("Inference field cannot be toggled once set", "inference"))
	}

	if (old.Tuning == nil && w.Tuning != nil) || (old.Tuning != nil && w.Tuning == nil) {
		errs = errs.Also(apis.ErrGeneric("Tuning field cannot be toggled once set", "tuning"))
	}
	return errs
}

func (r *AdapterSpec) validateCreateorUpdate() (errs *apis.FieldError) {
	if r.Source == nil {
		errs = errs.Also(apis.ErrMissingField("Source"))
	} else {
		errs = errs.Also(r.Source.validateCreate().ViaField("Adapters"))

		if r.Source.Name == "" {
			errs = errs.Also(apis.ErrMissingField("Name of Adapter field must be specified"))
		} else if errmsgs := validation.IsDNS1123Subdomain(r.Source.Name); len(errmsgs) > 0 {
			errs = errs.Also(apis.ErrInvalidValue(strings.Join(errmsgs, ", "), "adapters.source.name"))
		}
		// Adapters support Image or Volume as source (not URLs)
		if r.Source.Image == "" && r.Source.Volume == nil {
			errs = errs.Also(apis.ErrGeneric("Either Image or Volume must be specified for adapter source", "adapters.source"))
		}
		if len(r.Source.URLs) > 0 {
			errs = errs.Also(apis.ErrGeneric("URLs are not supported as adapter source", "adapters.source.urls"))
		}
		if r.Strength == nil {
			var defaultStrength = "1.0"
			r.Strength = &defaultStrength
		}
		strength, err := strconv.ParseFloat(*r.Strength, 64)
		if err != nil {
			errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Invalid strength value for Adapter '%s': %v", r.Source.Name, err), "adapter"))
		}
		if strength < 0 || strength > 1.0 {
			errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Strength value for Adapter '%s' must be between 0 and 1", r.Source.Name), "adapter"))
		}

	}
	return errs
}

func (r *TuningSpec) validateCreate(ctx context.Context, workspaceNamespace string) (errs *apis.FieldError) {
	methodLowerCase := strings.ToLower(string(r.Method))
	if methodLowerCase != string(TuningMethodLora) && methodLowerCase != string(TuningMethodQLora) {
		errs = errs.Also(apis.ErrInvalidValue(r.Method, "Method"))
	}
	if r.Config == "" {
		klog.InfoS("Tuning config not specified. Using default based on method.")
		releaseNamespace, err := env.FromContext(ctx).RequireReleaseNamespace()
		if err != nil {
			errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Failed to determine release namespace: %v", err), "namespace"))
		}
		defaultConfigMapTemplateName := ""
		if methodLowerCase == string(TuningMethodLora) {
			defaultConfigMapTemplateName = DefaultLoraConfigMapTemplate
		} else if methodLowerCase == string(TuningMethodQLora) {
			defaultConfigMapTemplateName = DefaultQloraConfigMapTemplate
		}
		if err := r.validateConfigMap(ctx, releaseNamespace, methodLowerCase, defaultConfigMapTemplateName); err != nil {
			errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Failed to evaluate validateConfigMap: %v", err), "Config"))
		}
	} else {
		if err := r.validateConfigMap(ctx, workspaceNamespace, methodLowerCase, r.Config); err != nil {
			errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Failed to evaluate validateConfigMap: %v", err), "Config"))
		}
	}
	if r.Input == nil {
		errs = errs.Also(apis.ErrMissingField("Input"))
	} else {
		errs = errs.Also(r.Input.validateCreate().ViaField("Input"))
	}
	if r.Output == nil {
		errs = errs.Also(apis.ErrMissingField("Output"))
	} else {
		errs = errs.Also(r.Output.validateCreate().ViaField("Output"))
	}
	// Currently require a preset to specified, in future we can consider defining a template
	if r.Preset == nil {
		errs = errs.Also(apis.ErrMissingField("Preset"))
	} else if presetName := string(r.Preset.Name); !model.IsValidPreset(presetName) {
		errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("Unsupported tuning preset name %s", presetName), "presetName"))
	}
	return errs
}

func (r *TuningSpec) validateUpdate(old *TuningSpec) (errs *apis.FieldError) {
	// If old is nil, this means Tuning is being toggled on, which should be caught by validateUpdate in Workspace
	if old == nil {
		return errs
	}

	if r.Input == nil {
		errs = errs.Also(apis.ErrMissingField("Input"))
	} else {
		errs = errs.Also(r.Input.validateUpdate(old.Input, true).ViaField("Input"))
	}
	if r.Output == nil {
		errs = errs.Also(apis.ErrMissingField("Output"))
	} else {
		errs = errs.Also(r.Output.validateUpdate().ViaField("Output"))
	}
	if !reflect.DeepEqual(old.Preset, r.Preset) {
		errs = errs.Also(apis.ErrGeneric("Preset cannot be changed", "Preset"))
	}
	oldMethod, newMethod := strings.ToLower(string(old.Method)), strings.ToLower(string(r.Method))
	if !reflect.DeepEqual(oldMethod, newMethod) {
		errs = errs.Also(apis.ErrGeneric("Method cannot be changed", "Method"))
	}
	// Consider supporting config fields changing
	return errs
}

func (r *DataSource) validateCreate() (errs *apis.FieldError) {
	sourcesSpecified := 0
	if len(r.URLs) > 0 {
		for _, dataURL := range r.URLs {
			if err := validateDataSourceURL(dataURL); err != nil {
				errs = errs.Also(apis.ErrInvalidValue(err.Error(), "URLs"))
			}
		}
		sourcesSpecified++
	}
	if image := r.Image; image != "" {
		if _, err := reference.ParseDockerRef(image); err != nil {
			errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("Unable to parse input image reference: %s", err), "Image"))
		}

		sourcesSpecified++
	}

	if volume := r.Volume; volume != nil {
		sourcesSpecified++
	}

	// Ensure exactly one of URLs, Volume, or Image is specified
	if sourcesSpecified != 1 {
		errs = errs.Also(apis.ErrGeneric("Exactly one of URLs, Volume, or Image must be specified", "URLs", "Volume", "Image"))
	}

	return errs
}

func validateDataSourceURL(dataURL string) error {
	parsedURL, err := url.ParseRequestURI(dataURL)
	if err != nil || parsedURL.Host == "" {
		return fmt.Errorf("invalid data source URL")
	}

	if !strings.EqualFold(parsedURL.Scheme, "http") && !strings.EqualFold(parsedURL.Scheme, "https") {
		return fmt.Errorf("data source URL must use HTTP or HTTPS")
	}

	hostname := strings.ToLower(parsedURL.Hostname())
	if hostname == "localhost" || strings.HasSuffix(hostname, ".localhost") || isMetadataHostname(hostname) {
		return fmt.Errorf("data source URL must not target a local or metadata endpoint")
	}

	address := net.ParseIP(strings.SplitN(hostname, "%", 2)[0])
	if address != nil && (address.IsLoopback() || address.IsPrivate() || address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast()) {
		return fmt.Errorf("data source URL must not target a loopback, private, or link-local address")
	}

	return nil
}

func isMetadataHostname(hostname string) bool {
	switch hostname {
	case "metadata.google.internal", "metadata.google", "instance-data.ec2.internal":
		return true
	default:
		return false
	}
}

func (r *DataSource) validateUpdate(old *DataSource, isTuning bool) (errs *apis.FieldError) {
	if isTuning && !reflect.DeepEqual(old.Name, r.Name) {
		errs = errs.Also(apis.ErrInvalidValue("During tuning Name field cannot be changed once set", "Name"))
	}
	if image := r.Image; image != "" {
		if _, err := reference.ParseDockerRef(image); err != nil {
			errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("Unable to parse input image reference: %s", err), "Image"))
		}
	}

	return errs
}

func (r *DataDestination) validateCreate() (errs *apis.FieldError) {
	destinationsSpecified := 0
	if image := r.Image; image != "" {
		if _, err := reference.ParseDockerRef(image); err != nil {
			errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("Unable to parse output image reference: %s", err), "Image"))
		}

		// Cloud Provider requires credentials to push image
		if r.ImagePushSecret == "" {
			errs = errs.Also(apis.ErrMissingField("Must specify imagePushSecret with destination image"))
		}

		destinationsSpecified++
	}

	if volume := r.Volume; volume != nil {
		destinationsSpecified++
	}

	// Ensure exactly one of Volume or Image is specified
	if destinationsSpecified != 1 {
		errs = errs.Also(apis.ErrMissingField("Exactly one of Volume or Image must be specified")) // TODO: Consider allowing both Volume and Image to be specified
	}
	return errs
}

func (r *DataDestination) validateUpdate() (errs *apis.FieldError) {
	if image := r.Image; image != "" {
		if _, err := reference.ParseDockerRef(image); err != nil {
			errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("Unable to parse output image reference: %s", err), "Image"))
		}
	}

	return errs
}

func (r *ResourceSpec) validateCreateWithTuning(tuning *TuningSpec) (errs *apis.FieldError) {
	if *r.Count > 1 {
		errs = errs.Also(apis.ErrInvalidValue("Tuning does not currently support multinode configurations. Please set the node count to 1. Future support with DeepSpeed will allow this.", "count"))
	}
	if r.Partition != nil {
		errs = errs.Also(apis.ErrInvalidValue("GPU partitioning is not supported for tuning workloads", "partition"))
	}
	return errs
}

func (r *ResourceSpec) validateCreateWithInference(ctx context.Context, inference *InferenceSpec, bypassResourceChecks bool, runtime model.RuntimeName, wsNamespace string) (errs *apis.FieldError) {
	var presetName, secretName string
	configMapName := inference.Config
	if inference.Preset != nil {
		presetName = strings.ToLower(string(inference.Preset.Name))
		secretName = inference.Preset.PresetOptions.ModelAccessSecret
		// Since inference.Preset exists, we must validate preset name.
		if !model.IsValidPreset(presetName) {
			// Return to skip the rest of checks, the Inference spec validation will return proper err msg.
			return errs
		}
	}

	instanceType := string(r.InstanceType)
	var skuConfig *sku.GPUConfig
	var machineCount int

	// Validate labelSelector
	if _, err := metav1.LabelSelectorAsMap(r.LabelSelector); err != nil {
		errs = errs.Also(apis.ErrInvalidValue(err.Error(), "labelSelector"))
		return errs
	}

	// Warn (don't reject) when the user-provided selector includes labels
	// reserved for KAITO-managed resources. These keys are silently ignored
	// at runtime to avoid cross-workspace/RAGEngine targeting.
	if r.LabelSelector != nil {
		for k := range r.LabelSelector.MatchLabels {
			if IsReservedSelectorLabel(k) {
				klog.Warningf("labelSelector contains reserved KAITO label %q; it will be ignored", k)
			}
		}
	}

	// Reject when, after stripping KAITO-reserved keys, no usable matchLabels
	// remain from a user-supplied set. An all-reserved selector would otherwise
	// be silently dropped and end up matching every node in the cluster.
	if r.LabelSelector != nil && len(r.LabelSelector.MatchLabels) > 0 &&
		len(SanitizedMatchLabels(r.LabelSelector)) == 0 {
		errs = errs.Also(apis.ErrInvalidValue(
			"matchLabels must contain at least one non-reserved label",
			"labelSelector.matchLabels"))
		return errs
	}

	e := env.FromContext(ctx)
	napDisabled := e.NodeProvisioner == env.NodeProvisionerBYO
	isCPUInference := IsCPUInferenceTarget(ctx, inference, r.InstanceType)

	// Defer GPU-memory sufficiency checks when BYO reconciliation selects the
	// effective SKU. Admission accepts the workspace and lets it remain Pending
	// until suitable capacity is available.
	relaxedBYONodeFit := false

	if napDisabled {
		// MIG uses a single non-shardable slice, so the node-label/multi-node GPU
		// sizing below doesn't apply; validate the slice-specific fit instead.
		if r.Partition != nil {
			if pErr := r.validatePartition(ctx); pErr != nil {
				return errs.Also(pErr)
			}
			if isCPUInference {
				return errs.Also(apis.ErrInvalidValue(
					"basic CPU inference does not support resource.partition",
					"resource.partition",
				))
			}
			if r.Partition.Mode == PartitionModeMIG && presetName != "" {
				errs = errs.Also(r.validateMIGModelFit(ctx, presetName, configMapName, secretName, wsNamespace, bypassResourceChecks))
			}
			return errs
		}

		if isCPUInference {
			return errs
		}

		if presetName != "" { // If the user is using a custom pod template instead of a preset, we don't need to list the BYO nodes to get GPU info as we don't know the GPU requirements of a custom model.
			// Note: for tests like aikit.yaml, it creates nodes with kind that do not have GPU labels, so we need to account for that case.
			kClient, err := e.RequireClient()
			if err != nil {
				return errs.Also(apis.ErrGeneric(err.Error()))
			}

			// List matching nodes (KAITO-reserved label keys are stripped to avoid
			// matching nodes that belong to other Workspaces or RAGEngines).
			nodeList := &corev1.NodeList{}
			labelSelector := client.MatchingLabels(SanitizedMatchLabels(r.LabelSelector))

			err = kClient.List(ctx, nodeList, labelSelector)
			if err != nil {
				errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Failed to list nodes with labelSelector: %v", err)))
				return errs
			}

			nodeItems := nodeList.Items
			if r.InstanceType != "" {
				filtered := make([]corev1.Node, 0, len(nodeList.Items))
				for i := range nodeList.Items {
					if nodeList.Items[i].Labels[corev1.LabelInstanceTypeStable] == r.InstanceType {
						filtered = append(filtered, nodeList.Items[i])
					}
				}
				nodeItems = filtered
			}

			// Auto-selected or explicitly requested SKUs may coexist with other GPU
			// SKUs. Keep strict uniformity only for the legacy explicit-selector path.
			relaxed := r.AutoSelectsSKU() || r.InstanceType != ""
			relaxedBYONodeFit = relaxed

			machineCount = len(nodeItems)
			if machineCount == 0 {
				if relaxed {
					return errs
				}
				errs = errs.Also(apis.ErrGeneric("No nodes found matching the specified label selector"))
				return errs
			}

			groupCount := 0
			for i := range nodeItems {
				node := &nodeItems[i]
				gpuConfig, err := sku.GetGPUConfigFromNodeWithHandler(e.SKUHandler, node)
				if err != nil {
					if relaxed {
						continue
					}
					errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Failed to get GPU config from known instance type or nvidia labels on node %s: %v", node.Name, err)))
					return errs
				}
				gpuModel := gpuConfig.CanonicalGPUModel()
				currentGPUModel := ""
				if skuConfig != nil {
					currentGPUModel = skuConfig.CanonicalGPUModel()
				}

				switch {
				case skuConfig == nil:
					skuConfig = gpuConfig
					groupCount = 1
				case relaxed:
					if gpuConfig.GPUMem.Cmp(skuConfig.GPUMem) > 0 {
						skuConfig = gpuConfig
						groupCount = 1
					} else if gpuConfig.GPUMem.Equal(skuConfig.GPUMem) &&
						gpuModel == currentGPUModel &&
						gpuConfig.GPUCount == skuConfig.GPUCount {
						groupCount++
					}
				default:
					if gpuModel != currentGPUModel {
						errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Non-uniform GPU product: node %s has %s GPUs, but previous node has %s GPUs, all nodes must have the same GPU product for homogeneous placement", node.Name, gpuConfig.GPUModel, skuConfig.GPUModel)))
						return errs
					}
					if gpuConfig.GPUCount != skuConfig.GPUCount {
						errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Non-uniform GPU count: node %s has %d GPUs, but previous node has %d GPUs", node.Name, gpuConfig.GPUCount, skuConfig.GPUCount)))
						return errs
					}
					if !gpuConfig.GPUMem.Equal(skuConfig.GPUMem) {
						errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Non-uniform GPU memory: node %s has %s memory, but previous node has %s memory", node.Name, gpuConfig.GPUMem.String(), skuConfig.GPUMem.String())))
						return errs
					}
					groupCount++
				}
			}

			if skuConfig == nil {
				if relaxed {
					return errs
				}
				errs = errs.Also(apis.ErrGeneric("Failed to determine GPU configuration from existing nodes, ensure nodes have a known instance type or appropriate NVIDIA GPU labels"))
				return errs
			}
			machineCount = groupCount
		}
	} else { // NAP enabled
		// GPU partitioning (MIG or accelerator) is only supported on BYO nodes.
		if r.Partition != nil {
			return errs.Also(apis.ErrGeneric("GPU partitioning is only supported with BYO nodes (disableNodeAutoProvisioning=true)", "partition"))
		}
		if isCPUInference {
			if selectorSKU := SanitizedMatchLabels(r.LabelSelector)[LabelSKU]; selectorSKU != "" && selectorSKU != SKUCPU {
				errs = errs.Also(apis.ErrInvalidValue(
					fmt.Sprintf("auto-provisioned basic CPU inference reserves labelSelector.matchLabels[%q]=%q; got %q", LabelSKU, SKUCPU, selectorSKU),
					fmt.Sprintf("labelSelector.matchLabels[%s]", LabelSKU),
				))
			}
			if err := ValidateCPUInstanceTypeForNAP(ctx, instanceType); err != nil {
				errs = errs.Also(err)
			}

			return errs
		}
		// Regardless of if preset is empty or not, we do want to make sure the instance type is valid for NAP and can't skip node validation like BYO.
		skuHandler, err := e.RequireSKUHandler()
		if err != nil {
			errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Failed to get SKU handler: %v", err), "instanceType"))
			return errs
		}

		machineCount = 1
		if r.Count != nil {
			machineCount = *r.Count
		}
		skuConfig = skuHandler.GetGPUConfigBySKU(instanceType)

		if skuConfig == nil {
			// Check for other instance types pattern matches if cloud provider is Azure
			if e.CloudProvider != consts.AzureCloudName || !sku.HasSKUNamePrefix(instanceType, N_SERIES_PREFIX, D_SERIES_PREFIX) {
				errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("Unsupported instance type %s. Supported SKUs: %s", instanceType, skuHandler.GetSupportedSKUs()), "instanceType"))
			}
		}
	}

	if presetName != "" && skuConfig != nil {
		if napDisabled || (runtime != model.RuntimeNameVLLM && !napDisabled) {
			modelPreset, err := catalog.GetModelByName(ctx, presetName, configMapName, secretName, wsNamespace, e.Client) // InferenceSpec has been validated so the name is valid.
			if err != nil {
				errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("failed to get model preset: %v", err), "preset"))
				return errs
			}
			params := modelPreset.GetInferenceParameters()

			machineTotalGPUMem := resource.NewQuantity(int64(machineCount)*skuConfig.GPUMem.Value(), resource.BinarySI) // Total GPU memory

			// GPU memory check and distributed inference runtime check: only run if TotalSafeTensorFileSize is specified
			if params.TotalSafeTensorFileSize == "" {
				klog.V(4).Infof("Skipping GPU memory validation for preset %s: TotalSafeTensorFileSize not specified", presetName)
			} else {
				modelTotalGPUMemory, err := resource.ParseQuantity(params.TotalSafeTensorFileSize)
				if err != nil {
					klog.Warningf("Failed to parse TotalSafeTensorFileSize %q for preset %s: %v", params.TotalSafeTensorFileSize, presetName, err)
					errs = errs.Also(apis.ErrInvalidValue(
						fmt.Sprintf("invalid TotalSafeTensorFileSize %q for preset %s: %v", params.TotalSafeTensorFileSize, presetName, err),
						"TotalSafeTensorFileSize",
					))
				} else {
					if machineTotalGPUMem.Cmp(modelTotalGPUMemory) < 0 {
						if bypassResourceChecks {
							klog.Warningf("Bypassing resource check: Insufficient total GPU memory detected but continuing due to bypass flag. Instance type %s has a total of %s, but preset %s requires at least %s",
								instanceType, machineTotalGPUMem.String(), presetName, modelTotalGPUMemory.String())
						} else if relaxedBYONodeFit {
							klog.Warningf("BYO node fit deferred to reconcile: instance type %s has a total of %s, but preset %s requires at least %s; workload will remain Pending until the cluster is scaled",
								instanceType, machineTotalGPUMem.String(), presetName, modelTotalGPUMemory.String())
						} else {
							errs = errs.Also(apis.ErrInvalidValue(
								fmt.Sprintf(
									"Insufficient total GPU memory: Instance type %s has a total of %s, but preset %s requires at least %s",
									instanceType,
									machineTotalGPUMem.String(),
									presetName,
									modelTotalGPUMemory.String(),
								),
								"instanceType",
							))
						}
					}

					// If the model preset supports distributed inference, and a single machine has insufficient GPU memory to run the model,
					// then we need to make sure the Workspace is not using the Huggingface Transformers runtime since it no longer supports
					// multi-node distributed inference.
					totalGPUMemoryPerMachine := resource.NewQuantity(skuConfig.GPUMem.Value(), resource.BinarySI)
					distributedInferenceRequired := modelTotalGPUMemory.Cmp(*totalGPUMemoryPerMachine) > 0
					if modelPreset.SupportDistributedInference() && distributedInferenceRequired && runtime == model.RuntimeNameHuggingfaceTransformers {
						errs = errs.Also(apis.ErrGeneric("Multi-node distributed inference is not supported with Huggingface Transformers runtime"))
					}
				}
			}
		}
	}

	return errs
}

// validatePartition validates the GPU partitioning configuration for an inference
// workload and dispatches on the partition mode. Callers should return early after
// invoking this helper because partitioned workloads use a different resource type
// and skip the standard GPU checks. It is only invoked on the BYO (NAP-disabled)
// path; the caller enforces that MIG requires BYO nodes.
func (r *ResourceSpec) validatePartition(ctx context.Context) (errs *apis.FieldError) {
	switch r.Partition.Mode {
	case PartitionModeMIG:
		return r.validateMIGPartition(ctx)
	case PartitionModeAccelerator:
		return r.validateAcceleratorPartition(ctx)
	default:
		return apis.ErrInvalidValue(fmt.Sprintf("unsupported partition mode %q, supported modes are \"mig\" and \"accelerator\"", r.Partition.Mode), "partition.mode")
	}
}

// validateMIGPartition validates a MIG partition. MIG is only supported behind the
// enableMIG feature gate, and the requested profile must be a known MIG profile.
// The BYO-node (NAP-disabled) requirement is enforced by the caller. Model-to-
// partition fit is left to the lightweight webhook check and the node estimator.
func (r *ResourceSpec) validateMIGPartition(ctx context.Context) (errs *apis.FieldError) {
	if !env.FromContext(ctx).Features.EnableMIG {
		return apis.ErrGeneric("MIG support is not enabled, set feature gate enableMIG=true", "partition")
	}
	if r.Partition.Count != nil {
		return apis.ErrInvalidValue("count is only valid for accelerator mode", "partition.count")
	}
	if err := nvidia.ValidateMIGProfile(r.Partition.Profile); err != nil {
		return apis.ErrInvalidValue(err.Error(), "partition.profile")
	}

	return errs
}

// validateAcceleratorPartition validates an accelerator partition, which allocates
// Count whole GPUs to the workload. It is only supported behind the enableAccelerator
// feature gate. Count is required in this mode (the >= 1 bound is enforced by the CRD
// schema); Profile is not valid. The BYO-node (NAP-disabled) requirement is enforced
// by the caller.
func (r *ResourceSpec) validateAcceleratorPartition(ctx context.Context) (errs *apis.FieldError) {
	if !env.FromContext(ctx).Features.EnableAccelerator {
		return apis.ErrGeneric("accelerator partition support is not enabled, set feature gate enableAccelerator=true", "partition")
	}
	if r.Partition.Profile != "" {
		errs = errs.Also(apis.ErrInvalidValue("profile is not valid for accelerator mode", "partition.profile"))
	}
	if r.Partition.Count == nil {
		errs = errs.Also(apis.ErrMissingField("partition.count"))
	}
	return errs
}

// validateMIGModelFit is a lightweight admission-time check that a preset model's
// weights can fit within a single MIG slice. It is intentionally coarse — it
// compares the raw weight size against the slice's advertised memory and ignores
// runtime overhead — so it only rejects models that can never fit. The node
// estimator performs the authoritative, overhead-aware sizing at reconcile time.
func (r *ResourceSpec) validateMIGModelFit(ctx context.Context, presetName, configMapName, secretName, wsNamespace string, bypassResourceChecks bool) (errs *apis.FieldError) {
	// The profile is already validated by validateMIGPartition before this runs,
	// so this failure is defensive and should not occur in practice.
	migConfig, err := sku.MIGGPUConfig(r.Partition.Profile)
	if err != nil {
		return apis.ErrInvalidValue(err.Error(), "partition.profile")
	}
	modelPreset, err := catalog.GetModelByName(ctx, presetName, configMapName, secretName, wsNamespace, env.FromContext(ctx).Client)
	if err != nil {
		return apis.ErrInvalidValue(fmt.Sprintf("failed to get model preset: %v", err), "preset")
	}
	params := modelPreset.GetInferenceParameters()
	if params == nil || params.TotalSafeTensorFileSize == "" {
		return errs
	}
	modelSize, err := resource.ParseQuantity(params.TotalSafeTensorFileSize)
	if err != nil {
		return apis.ErrInvalidValue(
			fmt.Sprintf("invalid TotalSafeTensorFileSize %q for preset %s: %v", params.TotalSafeTensorFileSize, presetName, err),
			"TotalSafeTensorFileSize")
	}
	if migConfig.GPUMem.Cmp(modelSize) < 0 {
		if bypassResourceChecks {
			klog.Warningf("Bypassing resource check: model %s weights (%s) exceed the %s MIG slice capacity (%s)",
				presetName, params.TotalSafeTensorFileSize, r.Partition.Profile, migConfig.GPUMem.String())
			return errs
		}
		return apis.ErrInvalidValue(
			fmt.Sprintf("Model %s requires at least %s for weights, which exceeds the %s MIG slice capacity of %s",
				presetName, params.TotalSafeTensorFileSize, r.Partition.Profile, migConfig.GPUMem.String()),
			"partition")
	}
	return errs
}

func ValidateCPUInstanceTypeForNAP(ctx context.Context, instanceType string) *apis.FieldError {
	if instanceType == "" {
		return apis.ErrMissingField("instanceType is required when node auto-provisioning is enabled", "instanceType")
	}

	switch env.FromContext(ctx).CloudProvider {
	case consts.AzureCloudName:
		if !isAzureCPUInstanceType(instanceType) {
			if isAzureGPUOrAcceleratorSKU(instanceType) {
				return apis.ErrInvalidValue(
					fmt.Sprintf("unsupported CPU instance type %s. Azure N-series GPU/accelerator SKUs are not allowed for the basic CPU path", instanceType),
					"instanceType",
				)
			}
			return apis.ErrInvalidValue(
				fmt.Sprintf("unsupported CPU instance type %s. Expected a non-GPU, non-ARM Azure CPU instance type such as Standard_D8s_v5 or Standard_E8s_v5", instanceType),
				"instanceType",
			)
		}
		return nil
	default:
		return apis.ErrInvalidValue("CPU node auto-provisioning is only supported on Azure", "instanceType")
	}
}

func (r *ResourceSpec) validateUpdate(ctx context.Context, old *ResourceSpec) (errs *apis.FieldError) {
	// We disable changing node count for now.
	if r.Count != nil && old.Count != nil && *r.Count != *old.Count {
		errs = errs.Also(apis.ErrGeneric("field is immutable", "count"))
	}

	// Partition config is immutable once set
	if !apiequality.Semantic.DeepEqual(r.Partition, old.Partition) {
		errs = errs.Also(apis.ErrGeneric("field is immutable", "partition"))
	}

	// Check node auto-provisioning feature gate and validate instanceType accordingly
	if env.FromContext(ctx).NodeProvisioner == env.NodeProvisionerBYO {
		// Keep instanceType immutable once set, while allowing it to be added and
		// preserving the v0.7 upgrade path that clears it.
		if old.InstanceType != "" && r.InstanceType != "" && old.InstanceType != r.InstanceType {
			errs = errs.Also(apis.ErrInvalidValue("instanceType cannot be changed once set", "instanceType"))
		}
	} else {
		if r.InstanceType == "" {
			errs = errs.Also(apis.ErrMissingField("instanceType is required when node auto-provisioning is enabled", "instanceType"))
		} else if old.InstanceType != "" && old.InstanceType != r.InstanceType {
			errs = errs.Also(apis.ErrGeneric("instanceType cannot be changed once set when node auto-provisioning is enabled", "instanceType"))
		}
	}

	errs = errs.Also(ValidateLabelSelectorUpdate(r.LabelSelector, old.LabelSelector))
	return errs
}

// ValidateLabelSelectorUpdate rejects changes to an immutable labelSelector.
// Errors are reported at the "labelSelector" path.
func ValidateLabelSelectorUpdate(selector, old *metav1.LabelSelector) *apis.FieldError {
	newLabels, err0 := metav1.LabelSelectorAsMap(selector)
	oldLabels, err1 := metav1.LabelSelectorAsMap(old)
	if err0 != nil || err1 != nil {
		return apis.ErrGeneric("Only allow matchLabels or 'IN' matchExpression", "labelSelector")
	}
	if !reflect.DeepEqual(newLabels, oldLabels) {
		return apis.ErrGeneric("field is immutable", "labelSelector")
	}
	return nil
}

func (i *InferenceSpec) validateCreate(ctx context.Context, runtime model.RuntimeName, wsNamespace string) (errs *apis.FieldError) {
	// Check if both Preset and Template are not set
	if i.Preset == nil && i.Template == nil {
		errs = errs.Also(apis.ErrMissingField("Preset or Template must be specified"))
	}

	// Check if both Preset and Template are set at the same time
	if i.Preset != nil && i.Template != nil {
		errs = errs.Also(apis.ErrGeneric("Preset and Template cannot be set at the same time"))
	}

	if i.Preset != nil {
		presetName := string(i.Preset.Name)
		// Validate preset name
		if !model.IsValidPreset(presetName) {
			// A name in the reserved "custom-" namespace is not merely unknown:
			// it is an internal, content-addressed registry key, so point the
			// user at the supported way to bring their own weights instead of a
			// generic "unsupported" message.
			if model.IsReservedCustomModelName(presetName) {
				errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("inference preset name %q is reserved; select preset %q and supply the model configuration through 'inference.config'", presetName, model.PresetNameCustom), "presetName"))
			} else {
				errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("Unsupported inference preset name %s", presetName), "presetName"))
			}
			// Need to return here. Otherwise, a panic will be hit when doing following checks.
			return errs
		}
		if err := i.validateCustomPreset(); err != nil {
			return errs.Also(err)
		}
		modelPreset, err := catalog.GetModelByName(ctx, string(i.Preset.Name), i.Config, i.Preset.PresetOptions.ModelAccessSecret, wsNamespace, env.FromContext(ctx).Client)
		if err != nil {
			errs = errs.Also(apis.ErrInvalidValue(fmt.Sprintf("failed to get model preset: %v", err), "preset"))
			return errs
		}
		params := modelPreset.GetInferenceParameters()
		useAdapterStrength := false
		for _, adapter := range i.Adapters {
			if adapter.Strength != nil {
				useAdapterStrength = true
				break
			}
		}
		err = params.Validate(model.RuntimeContext{
			RuntimeName: runtime,
			RuntimeContextExtraArguments: model.RuntimeContextExtraArguments{
				AdaptersEnabled:        len(i.Adapters) > 0,
				AdapterStrengthEnabled: useAdapterStrength,
			},
		})
		if err != nil {
			errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Runtime validation: %v", err)))
		}
		if params.DownloadAuthRequired && i.Preset.PresetOptions.ModelAccessSecret == "" {
			errs = errs.Also(apis.ErrGeneric("This preset requires authentication and needs a modelAccessSecret with HF_TOKEN key under presetOptions to download the model"))
		}
	}
	if len(i.Adapters) > MaxAdaptersNumber {
		errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Number of Adapters exceeds the maximum limit, maximum of %s allowed", strconv.Itoa(MaxAdaptersNumber))))
	}

	errs = errs.Also(validateAdapters(i.Adapters))

	return errs
}

func (i *InferenceSpec) validateUpdate(old *InferenceSpec) (errs *apis.FieldError) {
	// If old is nil, this means Inference is being toggled on, which should be caught by validateUpdate in Workspace
	if old == nil {
		return errs
	}

	if !reflect.DeepEqual(i.Preset, old.Preset) {
		errs = errs.Also(apis.ErrGeneric("field is immutable", "preset"))
	}
	// For a bring-your-own model the ConfigMap is the model itself, so
	// repointing it would swap the weights underneath an already-sized
	// deployment. Serving a different model means a new Workspace or
	// InferenceSet and an explicit cutover.
	if i.Preset != nil && model.IsCustomPreset(string(i.Preset.Name)) && i.Config != old.Config {
		errs = errs.Also(apis.ErrGeneric(
			fmt.Sprintf("field is immutable for preset %q: serving a different model or different runtime settings requires a new Workspace or InferenceSet", model.PresetNameCustom),
			"config"))
	}
	// inference.template can be changed, but cannot be set/unset.
	if (i.Template != nil && old.Template == nil) || (i.Template == nil && old.Template != nil) {
		errs = errs.Also(apis.ErrGeneric("field cannot be unset/set if it was set/unset", "template"))
	}

	// check if adapter names are duplicate
	for _, adapter := range i.Adapters {
		errs = errs.Also(adapter.validateCreateorUpdate())
	}

	// check if adapter names are duplicate

	if len(i.Adapters) > 0 {
		nameMap := make(map[string]bool)
		errs = errs.Also(validateDuplicateName(i.Adapters, nameMap))
	}
	return errs
}

func validateDuplicateName(adapters []AdapterSpec, nameMap map[string]bool) (errs *apis.FieldError) {
	for _, adapter := range adapters {
		if adapter.Source == nil {
			continue
		}
		if _, ok := nameMap[adapter.Source.Name]; ok {
			errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("Duplicate adapter source name found: %s", adapter.Source.Name)))
		} else {
			nameMap[adapter.Source.Name] = true
		}
	}
	return errs
}

func (w *Workspace) validateModelStreamingAnnotationImmutable(old *Workspace) *apis.FieldError {
	oldVal := old.GetAnnotations()[AnnotationModelStreaming]
	newVal := w.GetAnnotations()[AnnotationModelStreaming]
	if oldVal != newVal {
		return apis.ErrGeneric(
			fmt.Sprintf("annotation %s is immutable after creation", AnnotationModelStreaming),
			fmt.Sprintf("metadata.annotations[%s]", AnnotationModelStreaming),
		)
	}
	return nil
}

// validateStreamingCSIDriver validates that the required CSI driver for model streaming
// is installed on the cluster. The CSI driver name is resolved from CLOUD_PROVIDER env
// via consts.CSIDriverNameForCloud. To add a new cloud provider: add a constant and case
// in pkg/consts.
func (w *Workspace) validateStreamingCSIDriver(ctx context.Context) *apis.FieldError {
	if w.Inference == nil || w.Inference.Preset == nil {
		return nil
	}
	if w.GetAnnotations()[AnnotationModelStreaming] == "disabled" {
		return nil
	}

	if GetWorkspaceRuntimeName(w) != model.RuntimeNameVLLM {
		return nil
	}

	e := env.FromContext(ctx)
	expectedDriver := consts.CSIDriverNameForCloud(string(e.CloudProvider))
	if expectedDriver == "" {
		return apis.ErrGeneric(
			fmt.Sprintf("unsupported cloud provider %q for model streaming", e.CloudProvider),
			"metadata.annotations",
		)
	}

	csiDriver := &storagev1.CSIDriver{}
	c, err := e.RequireClient()
	if err != nil {
		return apis.ErrGeneric(err.Error(), "metadata.annotations")
	}
	if err := c.Get(ctx, client.ObjectKey{Name: expectedDriver}, csiDriver); err != nil {
		return apis.ErrGeneric(
			fmt.Sprintf("CSI driver %s not found; required for model streaming. "+
				"Ensure the CSI driver is enabled on your cluster",
				expectedDriver),
			"metadata.annotations",
		)
	}
	return nil
}

// childAdaptersImmutableMessage is reported when a Workspace created by an
// InferenceSet is edited directly to change the same values.
const childAdaptersImmutableMessage = "adapters are immutable on a Workspace created by an InferenceSet; delete and recreate the InferenceSet"

// allowedAdapterVolumeTypes are the VolumeSource members (by JSON name)
// accepted as an adapter source. Node-local types such as hostPath are
// deliberately excluded.
var allowedAdapterVolumeTypes = []string{"persistentVolumeClaim", "csi", "azureFile", "nfs"}

// validateAdapters applies the per-adapter field rules and the duplicate-name
// check.
func validateAdapters(adapters []AdapterSpec) (errs *apis.FieldError) {
	for _, adapter := range adapters {
		errs = errs.Also(adapter.validateCreateorUpdate())
	}
	if len(adapters) > 0 {
		errs = errs.Also(validateDuplicateName(adapters, map[string]bool{}))
	}
	return errs
}

func inferenceAdapters(w *Workspace) []AdapterSpec {
	if w == nil || w.Inference == nil {
		return nil
	}
	return w.Inference.Adapters
}

// validateAdapterVolumeSources rejects adapter volumes whose type is not
// allowlisted. Adapters whose volume is unchanged from the same-named adapter
// in old are skipped so that existing objects stay updatable. Pass a nil old on
// create. Error paths are "adapters[<i>].source.volumeSource".
func validateAdapterVolumeSources(adapters, old []AdapterSpec) (errs *apis.FieldError) {
	oldByName := make(map[string]*corev1.VolumeSource, len(old))
	for _, o := range old {
		if o.Source != nil {
			oldByName[o.Source.Name] = o.Source.Volume
		}
	}
	for i, a := range adapters {
		if a.Source == nil || a.Source.Volume == nil {
			continue
		}
		if prev, ok := oldByName[a.Source.Name]; ok && apiequality.Semantic.DeepEqual(prev, a.Source.Volume) {
			continue
		}
		if msg := adapterVolumeTypeError(a.Source.Volume); msg != "" {
			errs = errs.Also(apis.ErrGeneric(msg, fmt.Sprintf("adapters[%d].source.volumeSource", i)))
		}
	}
	return errs
}

func adapterVolumeTypeError(v *corev1.VolumeSource) string {
	var set []string
	rv := reflect.ValueOf(*v)
	rt := rv.Type()
	for i := 0; i < rt.NumField(); i++ {
		if f := rv.Field(i); f.Kind() == reflect.Ptr && !f.IsNil() {
			set = append(set, strings.Split(rt.Field(i).Tag.Get("json"), ",")[0])
		}
	}
	allowed := strings.Join(allowedAdapterVolumeTypes, ", ")
	switch {
	case len(set) == 0:
		return fmt.Sprintf("adapter volume must set one of: %s", allowed)
	case len(set) > 1:
		return fmt.Sprintf("adapter volume must set exactly one volume type, got: %s", strings.Join(set, ", "))
	}
	for _, t := range allowedAdapterVolumeTypes {
		if set[0] == t {
			return ""
		}
	}
	return fmt.Sprintf("adapter volume type %q is not supported; use one of: %s", set[0], allowed)
}

// validateAdapterVolumes enforces the adapter volume allowlist. old is nil on
// create; on update, adapters whose volume is unchanged are not re-checked.
func (w *Workspace) validateAdapterVolumes(old *Workspace) *apis.FieldError {
	return validateAdapterVolumeSources(inferenceAdapters(w), inferenceAdapters(old)).ViaField("inference")
}

// isInferenceSetOwned reports whether obj was created by a KAITO InferenceSet,
// either through the created-by label or an owner reference.
func isInferenceSetOwned(obj metav1.Object) bool {
	if obj.GetLabels()[WorkspaceCreatedByInferenceSetLabel] != "" {
		return true
	}
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind != "InferenceSet" {
			continue
		}
		if gv, err := schema.ParseGroupVersion(ref.APIVersion); err == nil && gv.Group == GroupVersion.Group {
			return true
		}
	}
	return false
}

// validateChildAdapterImmutability keeps a Workspace created by an
// InferenceSet from being edited directly to change what the InferenceSet
// forbids changing. Ownership is read from old so that removing the label in
// the same update does not bypass the check.
func (w *Workspace) validateChildAdapterImmutability(old *Workspace) *apis.FieldError {
	if !isInferenceSetOwned(old) || apiequality.Semantic.DeepEqual(inferenceAdapters(w), inferenceAdapters(old)) {
		return nil
	}
	return apis.ErrGeneric(childAdaptersImmutableMessage, "inference.adapters")
}

// hasServedModelNameOverride reports whether a vLLM inference config sets
// served-model-name, in either dash or underscore spelling.
func hasServedModelNameOverride(vllmConfig map[string]string) bool {
	for k := range vllmConfig {
		if strings.ReplaceAll(strings.TrimLeft(k, "-"), "_", "-") == "served-model-name" {
			return true
		}
	}
	return false
}

// validateAdapterNamePrefixConfig rejects a vLLM inference config that
// overrides served-model-name when adapters are set, because adapter IDs are
// prefixed with it. Pass a nil old on create. On update it runs only when the
// adapters or the config name changed, so a later ConfigMap edit does not
// block unrelated updates. A ConfigMap that is missing or unparsable is reported by
// validateInferenceConfig, not here.
func (w *Workspace) validateAdapterNamePrefixConfig(ctx context.Context, old *Workspace) *apis.FieldError {
	if len(inferenceAdapters(w)) == 0 || w.Inference.Config == "" || GetWorkspaceRuntimeName(w) != model.RuntimeNameVLLM {
		return nil
	}
	if old != nil && old.Inference != nil && w.Inference.Config == old.Inference.Config &&
		apiequality.Semantic.DeepEqual(inferenceAdapters(w), inferenceAdapters(old)) {
		return nil
	}
	kubeClient, err := env.FromContext(ctx).RequireClient()
	if err != nil {
		return apis.ErrGeneric(err.Error())
	}
	var cm corev1.ConfigMap
	if err := kubeClient.Get(ctx, client.ObjectKey{Name: w.Inference.Config, Namespace: w.Namespace}, &cm); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return apis.ErrGeneric(fmt.Sprintf("Failed to get ConfigMap '%s' in namespace '%s': %v", w.Inference.Config, w.Namespace, err), "inference.config")
	}
	var cfg InferenceConfig
	parseErr := yaml.Unmarshal([]byte(cm.Data["inference_config.yaml"]), &cfg)
	if parseErr == nil && hasServedModelNameOverride(cfg.VLLM) {
		return apis.ErrGeneric(
			"inference config must not set served-model-name when adapters are specified; adapter IDs are prefixed with the served model name",
			"inference.config",
		)
	}
	return nil
}
