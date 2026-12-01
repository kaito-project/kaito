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
	"reflect"
	"strings"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"knative.dev/pkg/apis"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kaito-project/kaito/api/env"
	"github.com/kaito-project/kaito/pkg/model"
)

const (
	// adaptersImmutableMessage is reported when an InferenceSet update changes
	// its adapters.
	adaptersImmutableMessage = "adapters are immutable; delete and recreate the InferenceSet"
	// childAdaptersImmutableMessage is reported when a Workspace created by an
	// InferenceSet is edited directly to change the same values.
	childAdaptersImmutableMessage = "adapters are immutable on a Workspace created by an InferenceSet; delete and recreate the InferenceSet"
)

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
