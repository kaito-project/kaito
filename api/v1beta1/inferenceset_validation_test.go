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
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"knative.dev/pkg/apis"

	"github.com/kaito-project/kaito/pkg/model"
)

func TestInferenceSetValidate(t *testing.T) {
	original := ValidateInferenceSetWorkspace
	t.Cleanup(func() { ValidateInferenceSetWorkspace = original })
	ValidateInferenceSetWorkspace = func(context.Context, *InferenceSet) *apis.FieldError { return nil }

	is := &InferenceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-is",
			Namespace: "default",
		},
		Spec: InferenceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "llm"}},
		},
	}
	errs := is.Validate(context.Background())
	assert.Nil(t, errs)
}

func TestInferenceSetValidateFailsClosedWithoutWorkspaceValidation(t *testing.T) {
	original := ValidateInferenceSetWorkspace
	t.Cleanup(func() { ValidateInferenceSetWorkspace = original })
	ValidateInferenceSetWorkspace = nil

	is := &InferenceSet{ObjectMeta: metav1.ObjectMeta{Name: "test-is", Namespace: "default"}}
	errs := is.Validate(context.Background())
	assert.NotNil(t, errs)
	assert.Contains(t, errs.Error(), "child Workspace validation is not configured")
}

func TestInferenceSetValidateDeletingSkipsWorkspaceValidation(t *testing.T) {
	original := ValidateInferenceSetWorkspace
	t.Cleanup(func() { ValidateInferenceSetWorkspace = original })

	workspaceValidationCalled := false
	ValidateInferenceSetWorkspace = func(context.Context, *InferenceSet) *apis.FieldError {
		workspaceValidationCalled = true
		return apis.ErrGeneric("referenced ConfigMap not found", "inference", "config")
	}

	now := metav1.Now()
	old := &InferenceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-is",
			Namespace:  "default",
			Finalizers: []string{"inferenceset.kaito.sh/finalizer"},
		},
	}
	deleting := old.DeepCopy()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = nil

	errs := deleting.Validate(apis.WithinUpdate(context.Background(), old))
	assert.Nil(t, errs)
	assert.False(t, workspaceValidationCalled)
}

func TestInferenceSetSetDefaults(t *testing.T) {
	is := &InferenceSet{}
	is.SetDefaults(context.Background())
}

func TestInferenceSetSupportedVerbs(t *testing.T) {
	is := &InferenceSet{}
	verbs := is.SupportedVerbs()
	assert.Len(t, verbs, 2)
}

func TestValidateInferenceSetMaintenanceWindow(t *testing.T) {
	// nil autoUpgrade
	errs := validateInferenceSetMaintenanceWindow(nil)
	assert.Nil(t, errs)

	// valid window
	errs = validateInferenceSetMaintenanceWindow(&AutoUpgradePolicy{
		MaintenanceWindow: &MaintenanceWindow{
			Schedule: "0 2 * * 6",
		},
	})
	assert.Nil(t, errs)
}

func TestInferenceSetBenchmarkHelpers(t *testing.T) {
	is := &InferenceSet{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{},
		},
		Spec: InferenceSetSpec{
			Template: InferenceSetTemplate{
				Resource: InferenceSetResourceSpec{InstanceType: "Standard_NC24ads_A100_v4"},
				Inference: InferenceSpec{
					Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "test-model"}},
				},
			},
		},
	}
	assert.Equal(t, model.RuntimeNameVLLM, GetInferenceSetRuntimeName(is))
	assert.True(t, IsInferenceSetBenchmarkEnabled(is))
	assert.True(t, ShouldRunInferenceSetBenchmark(testCtx(), is))

	is.Spec.Template.Resource.InstanceType = "Standard_D8s_v5"
	assert.False(t, ShouldRunInferenceSetBenchmark(testCtx(), is), "basic CPU inference should skip parent benchmark applicability")

	is.Annotations[AnnotationDisableBenchmark] = "true"
	assert.False(t, ShouldRunInferenceSetBenchmark(testCtx(), is))
}

func TestInferenceSetValidatePassesBaselineToWorkspaceValidation(t *testing.T) {
	original := ValidateInferenceSetWorkspace
	t.Cleanup(func() { ValidateInferenceSetWorkspace = original })

	var gotBaseline any
	calls := 0
	ValidateInferenceSetWorkspace = func(ctx context.Context, _ *InferenceSet) *apis.FieldError {
		calls++
		gotBaseline = apis.GetBaseline(ctx)
		return nil
	}

	old := &InferenceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-is", Namespace: "default"},
		Spec: InferenceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "llm"}},
		},
	}
	updated := old.DeepCopy()

	assert.Nil(t, updated.Validate(context.Background()))
	assert.Equal(t, 1, calls)
	assert.Nil(t, gotBaseline)

	assert.Nil(t, updated.Validate(apis.WithinUpdate(context.Background(), old)))
	assert.Equal(t, 2, calls)
	assert.Same(t, old, gotBaseline)
}

func TestInferenceSetValidateSelector(t *testing.T) {
	original := ValidateInferenceSetWorkspace
	t.Cleanup(func() { ValidateInferenceSetWorkspace = original })
	ValidateInferenceSetWorkspace = func(context.Context, *InferenceSet) *apis.FieldError { return nil }

	newIS := func(selector *metav1.LabelSelector, templateLabels map[string]string) *InferenceSet {
		return &InferenceSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-is", Namespace: "default"},
			Spec: InferenceSetSpec{
				Selector: selector,
				Template: InferenceSetTemplate{ObjectMeta: metav1.ObjectMeta{Labels: templateLabels}},
			},
		}
	}
	appIn := func(values ...string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "app", Operator: metav1.LabelSelectorOpIn, Values: values},
		}}
	}

	tests := []struct {
		name    string
		old     *InferenceSet
		is      *InferenceSet
		wantErr string
	}{
		{
			name:    "nil selector is rejected on create",
			is:      newIS(nil, nil),
			wantErr: "missing field(s): spec.labelSelector",
		},
		{
			name:    "empty selector is rejected on create",
			is:      newIS(&metav1.LabelSelector{}, nil),
			wantErr: "labelSelector must not be empty",
		},
		{
			name: "matchLabels without template labels is accepted",
			is:   newIS(&metav1.LabelSelector{MatchLabels: map[string]string{"app": "llm"}}, nil),
		},
		{
			name:    "template label conflicting with matchLabels is rejected",
			is:      newIS(&metav1.LabelSelector{MatchLabels: map[string]string{"app": "llm"}}, map[string]string{"app": "other"}),
			wantErr: "spec.template.metadata.labels[app]",
		},
		{
			name: "matchExpressions are not checked against template labels",
			is:   newIS(appIn("llm"), nil),
		},
		{
			name: "existing empty selector remains updatable",
			old:  newIS(&metav1.LabelSelector{}, nil),
			is:   newIS(&metav1.LabelSelector{}, nil),
		},
		{
			name: "template labels are not rechecked on update",
			old:  newIS(&metav1.LabelSelector{MatchLabels: map[string]string{"app": "llm"}}, nil),
			is:   newIS(&metav1.LabelSelector{MatchLabels: map[string]string{"app": "llm"}}, map[string]string{"app": "other"}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.old != nil {
				ctx = apis.WithinUpdate(ctx, tt.old)
			}
			errs := tt.is.Validate(ctx)
			if tt.wantErr == "" {
				assert.Nil(t, errs)
				return
			}
			assert.NotNil(t, errs)
			assert.Contains(t, errs.Error(), tt.wantErr)
		})
	}
}

func TestInferenceSetBenchmarkApplicabilityRequiresDeclaredCPUType(t *testing.T) {
	is := &InferenceSet{Spec: InferenceSetSpec{Template: InferenceSetTemplate{Inference: InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "test-model"}}}}}}
	assert.True(t, ShouldRunInferenceSetBenchmark(testCtx(), is), "label-only targets do not select CPU")
	is.Spec.Template.Resource.InstanceType = "Standard_D16s_v6"
	assert.False(t, ShouldRunInferenceSetBenchmark(testCtx(), is), "declared CPU skips benchmark")
	is.Spec.Template.Resource.InstanceType = "Standard_NC6s_v3"
	assert.True(t, ShouldRunInferenceSetBenchmark(testCtx(), is), "GPU behavior unchanged")
}

const isImmutableMsg = "adapters are immutable; delete and recreate the InferenceSet"

func TestInferenceSetValidateAdapterImmutability(t *testing.T) {
	original := ValidateInferenceSetWorkspace
	t.Cleanup(func() { ValidateInferenceSetWorkspace = original })
	ValidateInferenceSetWorkspace = func(context.Context, *InferenceSet) *apis.FieldError { return nil }

	newIS := func(annotations map[string]string, replicas int32, adapters ...AdapterSpec) *InferenceSet {
		is := &InferenceSet{ObjectMeta: metav1.ObjectMeta{Name: "is1", Namespace: "kaito"}}
		is.Spec.Replicas = &replicas
		is.Spec.Template.Annotations = annotations
		is.Spec.Template.Inference.Adapters = adapters
		return is
	}
	base := newIS(nil, 1, imageAdapter("a"), imageAdapter("b"))
	tests := []struct {
		name   string
		is     *InferenceSet
		reject bool
	}{
		{name: "adapter added", is: newIS(nil, 1, imageAdapter("a"), imageAdapter("b"), imageAdapter("c")), reject: true},
		{name: "adapter removed", is: newIS(nil, 1, imageAdapter("a")), reject: true},
		{name: "adapters reordered", is: newIS(nil, 1, imageAdapter("b"), imageAdapter("a")), reject: true},
		{name: "adapter source changed", is: newIS(nil, 1, imageAdapter("a"), volumeAdapter("b", pvcVolume)), reject: true},
		{name: "replicas changed", is: newIS(nil, 3, imageAdapter("a"), imageAdapter("b"))},
		{name: "unrelated annotation added", is: newIS(map[string]string{"x": "y"}, 1, imageAdapter("a"), imageAdapter("b"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertContains(t, tt.is.Validate(apis.WithinUpdate(context.Background(), base)), isImmutableMsg, tt.reject)
		})
	}

	t.Run("hostPath adapter rejected on create", func(t *testing.T) {
		is := newIS(nil, 1, volumeAdapter("a", hostPathVolume))
		err := is.Validate(context.Background())
		assertContains(t, err, `adapter volume type "hostPath" is not supported`, true)
		assertContains(t, err, "spec.template.inference.adapters[0].source.volumeSource", true)
	})
}

// Helm installs the chart copy of the CRD, and the API server drops fields that
// the installed CRD does not declare.
func TestInferenceSetChartCRDTerminationGracePeriodSeconds(t *testing.T) {
	raw, err := os.ReadFile("../../charts/kaito/workspace/templates/kaito.sh_inferencesets.yaml")
	require.NoError(t, err)
	crd := &apiextensionsv1.CustomResourceDefinition{}
	require.NoError(t, yaml.Unmarshal(raw, crd))
	i := slices.IndexFunc(crd.Spec.Versions, func(v apiextensionsv1.CustomResourceDefinitionVersion) bool {
		return v.Name == GroupVersion.Version
	})
	require.NotEqual(t, -1, i)

	field, ok := crd.Spec.Versions[i].Schema.OpenAPIV3Schema.
		Properties["spec"].Properties["template"].Properties["terminationGracePeriodSeconds"]
	require.True(t, ok)
	assert.Nil(t, field.Default, "a default would change InferenceSets that leave the field out")
	assert.Equal(t, 1.0, ptr.Deref(field.Minimum, 0))
}
