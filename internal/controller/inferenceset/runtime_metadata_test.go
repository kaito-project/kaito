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

package inferenceset

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kaitov1beta1 "github.com/kaito-project/kaito/api/v1beta1"
	"github.com/kaito-project/kaito/internal/controller/workspace"
	"github.com/kaito-project/kaito/internal/inference"
	inferencesetpkg "github.com/kaito-project/kaito/internal/inferenceset"
	"github.com/kaito-project/kaito/internal/testutil"
	"github.com/kaito-project/kaito/pkg/catalog"
	"github.com/kaito-project/kaito/pkg/consts"
)

// TestInferenceSetRuntimeMetadata verifies that the runtime metadata written into
// the aggregated benchmark metric's Config resolves the same way the InferenceSet
// controller populates it, using the InferenceSet's own runtime name.
func TestInferenceSetRuntimeMetadata(t *testing.T) {
	iObj := &kaitov1beta1.InferenceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-inferenceset"},
		Spec: kaitov1beta1.InferenceSetSpec{
			Template: kaitov1beta1.InferenceSetTemplate{
				Inference: kaitov1beta1.InferenceSpec{
					Preset: &kaitov1beta1.PresetSpec{
						PresetMeta: kaitov1beta1.PresetMeta{Name: kaitov1beta1.ModelName("base")},
					},
				},
			},
		},
	}

	// Mirror the controller: resolve runtime name and preset name, then populate
	// the aggregated metric's Config.
	runtimeName := kaitov1beta1.GetInferenceSetRuntimeName(iObj)
	presetName := string(iObj.Spec.Template.Inference.Preset.Name)

	metric := kaitov1beta1.Metric{
		Value:  "42",
		Config: workspace.RuntimeMetadataConfig(runtimeName, presetName, catalog.MustGet("base")),
	}

	require.NotNil(t, metric.Config)
	assert.Equal(t, string(runtimeName), metric.Config[workspace.ConfigKeyEngine])
	assert.Equal(t, catalog.MustGet("base").RuntimeVersion.VLLM, metric.Config[workspace.ConfigKeyEngineVersion])
	assert.NotEmpty(t, metric.Config[workspace.ConfigKeyEngineVersion])
	// base is not quantized.
	assert.Empty(t, metric.Config[workspace.ConfigKeyQuantization])
}

// CPU startup benchmarks are currently disabled. Verify selection independently,
// and ensure reconciliation never publishes GPU metadata for stale CPU results.
func TestInferenceSetSelectedRuntimeMetadata(t *testing.T) {
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	for _, tc := range []struct {
		name, sku, base string
		cpu             bool
	}{
		{name: "CPU", sku: "Standard_D8s_v5", base: "base-cpu", cpu: true},
		{name: "GPU", sku: "Standard_NC24ads_A100_v4", base: "base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := testutil.MockInferenceSetWithPreset.DeepCopy()
			is.Spec.Template.Resource.InstanceType = tc.sku
			is.Spec.Template.Inference.Preset.Name = "base"
			is.Annotations = map[string]string{kaitov1beta1.AnnotationWorkspaceRuntime: "vllm"}
			replicas := int32(1)
			is.Spec.Replicas = &replicas
			desired := inferencesetpkg.NewWorkspaceForInferenceSet(t.Context(), is)
			selected, err := inference.GetDesiredInferenceBaseImage(t.Context(), desired)
			require.NoError(t, err)
			cfg := workspace.RuntimeMetadataConfig(kaitov1beta1.GetWorkspaceRuntimeName(desired), "base", selected)
			require.Equal(t, catalog.MustGet(tc.base).RuntimeVersion.VLLM, cfg[workspace.ConfigKeyEngineVersion])
			desired.Name = is.Name + "-ready"
			desired.GenerateName = ""
			desired.Status.Conditions = []metav1.Condition{{Type: string(kaitov1beta1.WorkspaceConditionTypeSucceeded), Status: metav1.ConditionTrue, Reason: "Succeeded"}}
			desired.Status.Performance = &kaitov1beta1.Performance{Metrics: map[string]kaitov1beta1.Metric{workspace.BenchmarkMetricPeakTPM: {Value: "42", Config: cfg}}}
			is.Status.Performance = &kaitov1beta1.Performance{Metrics: map[string]kaitov1beta1.Metric{workspace.BenchmarkMetricAggregatedPeakTPM: {Value: "old", Config: map[string]string{workspace.ConfigKeyEngineVersion: "incorrect-gpu-version"}}}}
			scheme := runtime.NewScheme()
			require.NoError(t, kaitov1beta1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(is).WithObjects(is, desired).Build()
			r := NewInferenceSetReconciler(c, scheme, logr.Discard(), nil)
			_, err = r.addOrUpdateInferenceSet(t.Context(), is)
			require.NoError(t, err)
			got := &kaitov1beta1.InferenceSet{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(is), got))
			if tc.cpu {
				require.Nil(t, got.Status.Performance)
				require.Nil(t, meta.FindStatusCondition(got.Status.Conditions, string(kaitov1beta1.InferenceSetConditionTypeBenchmarkCompleted)))
			} else {
				require.Equal(t, "42.00", got.Status.Performance.Metrics[workspace.BenchmarkMetricAggregatedPeakTPM].Value)
				require.Equal(t, cfg, got.Status.Performance.Metrics[workspace.BenchmarkMetricAggregatedPeakTPM].Config)
			}
		})
	}
}
