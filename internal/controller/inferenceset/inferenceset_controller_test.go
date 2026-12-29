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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kaito-project/kaito/api/v1beta1"
	"github.com/kaito-project/kaito/internal/cache"
	"github.com/kaito-project/kaito/internal/controller/workspace"
	"github.com/kaito-project/kaito/internal/featuregates"
	"github.com/kaito-project/kaito/internal/inference"
	inferencesetpkg "github.com/kaito-project/kaito/internal/inferenceset"
	"github.com/kaito-project/kaito/internal/k8s/resources"
	"github.com/kaito-project/kaito/internal/manifests"
	"github.com/kaito-project/kaito/internal/testutil"
	"github.com/kaito-project/kaito/pkg/consts"
	"github.com/kaito-project/kaito/pkg/model"
)

func TestRepairInvalidWorkspaceCapacityType(t *testing.T) {
	tests := []struct {
		name        string
		current     string
		desired     string
		wantChanged bool
		wantValue   string
		wantPresent bool
	}{
		{
			name:        "repair invalid value to spot",
			current:     "reserved",
			desired:     v1beta1.CapacityTypeSpot,
			wantChanged: true,
			wantValue:   v1beta1.CapacityTypeSpot,
			wantPresent: true,
		},
		{
			name:        "repair invalid value to default",
			current:     "reserved",
			wantChanged: true,
		},
		{
			name:        "do not mutate valid value",
			current:     v1beta1.CapacityTypeSpot,
			desired:     v1beta1.CapacityTypeOnDemand,
			wantValue:   v1beta1.CapacityTypeSpot,
			wantPresent: true,
		},
		{
			name:        "do not propagate invalid desired value",
			current:     "reserved",
			desired:     "unsupported",
			wantValue:   "reserved",
			wantPresent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := &v1beta1.Workspace{ObjectMeta: v1.ObjectMeta{Annotations: map[string]string{
				v1beta1.AnnotationCapacityType: tt.current,
			}}}
			changed := repairInvalidWorkspaceCapacityType(ws, tt.desired)
			assert.Equal(t, tt.wantChanged, changed)
			value, present := ws.Annotations[v1beta1.AnnotationCapacityType]
			assert.Equal(t, tt.wantPresent, present)
			assert.Equal(t, tt.wantValue, value)
		})
	}
}

func TestInferenceSetSyncControllerRevision(t *testing.T) {
	testcases := map[string]struct {
		callMocks     func(c *testutil.MockClient)
		inferenceset  v1beta1.InferenceSet
		expectedError error
		verifyCalls   func(c *testutil.MockClient)
	}{

		"No new revision needed": {
			callMocks: func(c *testutil.MockClient) {
				c.On("List", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevisionList{}), mock.Anything, mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.Background()), mock.Anything, mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).
					Run(func(args mock.Arguments) {
						dep := args.Get(2).(*appsv1.ControllerRevision)
						*dep = appsv1.ControllerRevision{
							ObjectMeta: v1.ObjectMeta{
								Annotations: map[string]string{
									InferenceSetHashAnnotation: inferencesetpkg.ComputeInferenceSetHash(&testutil.MockInferenceSetWithComputeHash),
								},
							},
							Revision: 1,
						}
					}).
					Return(nil)
				// Add mock for inferenceset retrieval in updateInferenceSetWithRetry
				c.On("Get", mock.IsType(context.Background()), mock.Anything, mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).
					Run(func(args mock.Arguments) {
						ws := args.Get(2).(*v1beta1.InferenceSet)
						*ws = testutil.MockInferenceSetWithComputeHash
					}).
					Return(nil)
				c.On("Update", mock.IsType(context.Background()), mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).
					Return(nil)
			},
			inferenceset:  testutil.MockInferenceSetWithComputeHash,
			expectedError: nil,
			verifyCalls: func(c *testutil.MockClient) {
				c.AssertNumberOfCalls(t, "List", 1)
				c.AssertNumberOfCalls(t, "Create", 0)
				c.AssertNumberOfCalls(t, "Get", 2) // 1 for ControllerRevision, 1 for InferenceSet
				c.AssertNumberOfCalls(t, "Delete", 0)
				c.AssertNumberOfCalls(t, "Update", 1)
			},
		},

		"Fail to create ControllerRevision": {
			callMocks: func(c *testutil.MockClient) {
				c.On("List", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevisionList{}), mock.Anything, mock.Anything).Return(nil)
				c.On("Create", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).Return(errors.New("failed to create ControllerRevision"))
				c.On("Get", mock.IsType(context.Background()), mock.Anything, mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).
					Return(apierrors.NewNotFound(appsv1.Resource("ControllerRevision"), testutil.MockInferenceSetFailToCreateCR.Name))
			},
			inferenceset:  testutil.MockInferenceSetFailToCreateCR,
			expectedError: errors.New("failed to create new ControllerRevision: failed to create ControllerRevision"),
			verifyCalls: func(c *testutil.MockClient) {
				c.AssertNumberOfCalls(t, "List", 1)
				c.AssertNumberOfCalls(t, "Create", 1)
				c.AssertNumberOfCalls(t, "Get", 1)
				c.AssertNumberOfCalls(t, "Delete", 0)
				c.AssertNumberOfCalls(t, "Update", 0)
			},
		},

		"Successfully create new ControllerRevision": {
			callMocks: func(c *testutil.MockClient) {
				c.On("List", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevisionList{}), mock.Anything, mock.Anything).Return(nil)
				c.On("Create", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.Background()), mock.Anything, mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).
					Return(apierrors.NewNotFound(appsv1.Resource("ControllerRevision"), testutil.MockInferenceSetFailToCreateCR.Name))
				// Add mock for inferenceset retrieval in updateInferenceSetWithRetry
				c.On("Get", mock.IsType(context.Background()), mock.Anything, mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).
					Run(func(args mock.Arguments) {
						ws := args.Get(2).(*v1beta1.InferenceSet)
						*ws = testutil.MockInferenceSetSuccessful
					}).
					Return(nil)
				c.On("Update", mock.IsType(context.Background()), mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).
					Return(nil)
			},
			inferenceset:  testutil.MockInferenceSetSuccessful,
			expectedError: nil,
			verifyCalls: func(c *testutil.MockClient) {
				c.AssertNumberOfCalls(t, "List", 1)
				c.AssertNumberOfCalls(t, "Create", 1)
				c.AssertNumberOfCalls(t, "Get", 2) // 1 for ControllerRevision, 1 for InferenceSet
				c.AssertNumberOfCalls(t, "Delete", 0)
				c.AssertNumberOfCalls(t, "Update", 1)
			},
		},

		"Successfully delete old ControllerRevision": {
			callMocks: func(c *testutil.MockClient) {
				revisions := &appsv1.ControllerRevisionList{}
				jsonData, _ := json.Marshal(testutil.MockInferenceSetWithUpdatedDeployment)

				for i := 0; i <= resources.MaxRevisionHistoryLimit; i++ {
					revision := &appsv1.ControllerRevision{
						ObjectMeta: v1.ObjectMeta{
							Name: fmt.Sprintf("revision-%d", i),
						},
						Revision: int64(i),
						Data:     runtime.RawExtension{Raw: jsonData},
					}
					revisions.Items = append(revisions.Items, *revision)
				}
				relevantMap := c.CreateMapWithType(revisions)

				for _, obj := range revisions.Items {
					m := obj
					objKey := client.ObjectKeyFromObject(&m)
					relevantMap[objKey] = &m
				}
				c.On("List", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevisionList{}), mock.Anything, mock.Anything).Return(nil)
				c.On("Create", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.Background()), mock.Anything, mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).
					Return(apierrors.NewNotFound(appsv1.Resource("ControllerRevision"), testutil.MockInferenceSetFailToCreateCR.Name))
				c.On("Delete", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).Return(nil)
				// Add mock for inferenceset retrieval in updateInferenceSetWithRetry
				c.On("Get", mock.IsType(context.Background()), mock.Anything, mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).
					Run(func(args mock.Arguments) {
						ws := args.Get(2).(*v1beta1.InferenceSet)
						*ws = testutil.MockInferenceSetWithDeleteOldCR
					}).
					Return(nil)
				c.On("Update", mock.IsType(context.Background()), mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).
					Return(nil)
			},
			inferenceset:  testutil.MockInferenceSetWithDeleteOldCR,
			expectedError: nil,
			verifyCalls: func(c *testutil.MockClient) {
				c.AssertNumberOfCalls(t, "List", 1)
				c.AssertNumberOfCalls(t, "Create", 1)
				c.AssertNumberOfCalls(t, "Get", 2) // 1 for ControllerRevision, 1 for InferenceSet
				c.AssertNumberOfCalls(t, "Delete", 1)
				c.AssertNumberOfCalls(t, "Update", 1)
			},
		},

		"Fail to update InferenceSet annotations": {
			callMocks: func(c *testutil.MockClient) {
				revisions := &appsv1.ControllerRevisionList{}
				jsonData, _ := json.Marshal(testutil.MockInferenceSetWithUpdatedDeployment)

				for i := 0; i <= resources.MaxRevisionHistoryLimit; i++ {
					revision := &appsv1.ControllerRevision{
						ObjectMeta: v1.ObjectMeta{
							Name: fmt.Sprintf("revision-%d", i),
						},
						Revision: int64(i),
						Data:     runtime.RawExtension{Raw: jsonData},
					}
					revisions.Items = append(revisions.Items, *revision)
				}
				relevantMap := c.CreateMapWithType(revisions)

				for _, obj := range revisions.Items {
					m := obj
					objKey := client.ObjectKeyFromObject(&m)
					relevantMap[objKey] = &m
				}
				c.On("List", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevisionList{}), mock.Anything, mock.Anything).Return(nil)
				c.On("Create", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.Background()), mock.Anything, mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).
					Return(apierrors.NewNotFound(appsv1.Resource("ControllerRevision"), testutil.MockInferenceSetFailToCreateCR.Name))
				c.On("Delete", mock.IsType(context.Background()), mock.IsType(&appsv1.ControllerRevision{}), mock.Anything).Return(nil)
				// Add mock for inferenceset retrieval in updateInferenceSetWithRetry
				c.On("Get", mock.IsType(context.Background()), mock.Anything, mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).
					Run(func(args mock.Arguments) {
						ws := args.Get(2).(*v1beta1.InferenceSet)
						*ws = testutil.MockInferenceSetUpdateCR
					}).
					Return(nil)
				c.On("Update", mock.IsType(context.Background()), mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).
					Return(fmt.Errorf("failed to update InferenceSet annotations"))
			},
			inferenceset:  testutil.MockInferenceSetUpdateCR,
			expectedError: fmt.Errorf("failed to update InferenceSet annotations: %w", fmt.Errorf("failed to update InferenceSet annotations")),
			verifyCalls: func(c *testutil.MockClient) {
				c.AssertNumberOfCalls(t, "List", 1)
				c.AssertNumberOfCalls(t, "Create", 1)
				c.AssertNumberOfCalls(t, "Get", 2) // 1 for ControllerRevision, 1 for InferenceSet
				c.AssertNumberOfCalls(t, "Delete", 1)
				c.AssertNumberOfCalls(t, "Update", 1)
			},
		},
	}
	for k, tc := range testcases {
		t.Run(k, func(t *testing.T) {
			mockClient := testutil.NewClient()
			tc.callMocks(mockClient)

			reconciler := &InferenceSetReconciler{
				Client: mockClient,
				Scheme: testutil.NewTestScheme(),
			}
			ctx := context.Background()

			err := reconciler.syncControllerRevision(ctx, &tc.inferenceset)
			if tc.expectedError == nil {
				assert.NoError(t, err)
			} else {
				assert.Equal(t, tc.expectedError.Error(), err.Error())
			}
			if tc.verifyCalls != nil {
				tc.verifyCalls(mockClient)
			}
		})
	}
}

func TestEnsureGatewayAPIInferenceExtension(t *testing.T) {
	testutil.RegisterTestModel()
	// Ensure GPU SKU lookup works inside inference dry-run
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	testcases := map[string]struct {
		callMocks     func(c *testutil.MockClient)
		featureGate   bool
		runtimeName   model.RuntimeName
		isPreset      bool
		expectedError error
	}{
		"feature gate off returns nil": {
			callMocks:     func(c *testutil.MockClient) {},
			featureGate:   false,
			runtimeName:   model.RuntimeNameVLLM,
			isPreset:      true,
			expectedError: nil,
		},
		"runtime not vllm returns nil": {
			callMocks:     func(c *testutil.MockClient) {},
			featureGate:   true,
			runtimeName:   model.RuntimeNameHuggingfaceTransformers,
			isPreset:      true,
			expectedError: nil,
		},
		"not preset returns nil": {
			callMocks:     func(c *testutil.MockClient) {},
			featureGate:   true,
			runtimeName:   model.RuntimeNameVLLM,
			isPreset:      false,
			expectedError: nil,
		},
		"OCIRepository and HelmRelease found and up-to-date": {
			callMocks: func(c *testutil.MockClient) {
				// Default inference template ConfigMap exists in target namespace
				c.On("Get", mock.Anything, mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.Anything, mock.Anything, mock.IsType(&sourcev1.OCIRepository{}), mock.Anything).Return(nil)
				c.On("Get", mock.Anything, mock.Anything, mock.IsType(&helmv2.HelmRelease{}), mock.Anything).Return(nil)

				ociRepository := manifests.GenerateInferencePoolOCIRepository(testutil.MockInferenceSetWithPresetVLLM)
				ociRepository.Status.Conditions = []v1.Condition{{Type: resources.ConditionReady, Status: v1.ConditionTrue}}
				c.CreateOrUpdateObjectInMap(ociRepository)

				helmRelease, _ := manifests.GenerateInferencePoolHelmRelease(testutil.MockInferenceSetWithPresetVLLM)
				helmRelease.Status.Conditions = []v1.Condition{{Type: resources.ConditionReady, Status: v1.ConditionTrue}}
				c.CreateOrUpdateObjectInMap(helmRelease)

				// Mock Update call for HelmRelease (in case specs are not equal)
				c.On("Update", mock.Anything, mock.IsType(&helmv2.HelmRelease{}), mock.Anything).Return(nil)

				// mock inferenceset.ListWorkspaces return one workspace with preset VLLM
				wsList := &v1beta1.WorkspaceList{}
				wsList.Items = append(wsList.Items, *testutil.MockWorkspaceWithPresetVLLM)
				c.On("List", mock.Anything, mock.IsType(&v1beta1.WorkspaceList{}), mock.Anything).Run(func(args mock.Arguments) {
					wsListArg := args.Get(1).(*v1beta1.WorkspaceList)
					*wsListArg = *wsList
				}).Return(nil)
			},
			featureGate:   true,
			runtimeName:   model.RuntimeNameVLLM,
			isPreset:      true,
			expectedError: nil,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			originalFeatureGate := featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension]
			featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension] = tc.featureGate
			defer func() {
				featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension] = originalFeatureGate
			}()

			iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
			if !tc.isPreset {
				iObj.Spec.Template.Inference.Preset = nil
			}
			// Ensure runtime selection aligns with the test case
			if tc.runtimeName != model.RuntimeNameVLLM {
				if iObj.Annotations == nil {
					iObj.Annotations = map[string]string{}
				}
				iObj.Annotations[v1beta1.AnnotationWorkspaceRuntime] = string(tc.runtimeName)
			}

			mockClient := testutil.NewClient()
			if tc.callMocks != nil {
				tc.callMocks(mockClient)
			}

			reconciler := &InferenceSetReconciler{Client: mockClient}
			err := reconciler.ensureGatewayAPIInferenceExtension(context.Background(), iObj)
			if tc.expectedError != nil {
				assert.ErrorContains(t, err, tc.expectedError.Error())
			} else {
				assert.NoError(t, err)
			}
		})
	}

	reconciler := &InferenceSetReconciler{Client: testutil.NewClient()}
	err := reconciler.ensureGatewayAPIInferenceExtension(context.Background(), nil)
	if err == nil || err.Error() != "InferenceSet object is nil" {
		t.Errorf("Expected error for nil InferenceSet, got: %v", err)
	}
}

// --------------------------------------------------------------------------
// TestInferenceSetBenchmarkAggregation covers the TPM sum and BenchmarkCompleted
// condition logic inside addOrUpdateInferenceSet.
// --------------------------------------------------------------------------

func TestReconcileExistingWorkspaceMetadata(t *testing.T) {
	t.Run("updates speculative decoding without clobbering runtime or unrelated child annotations", func(t *testing.T) {
		prevProvisioner := featuregates.NodeProvisioner
		featuregates.NodeProvisioner = featuregates.NodeProvisionerKarpenter
		defer func() { featuregates.NodeProvisioner = prevProvisioner }()

		iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
		iObj.Labels = map[string]string{
			v1beta1.LabelInferenceRole: "prefill",
		}
		iObj.Annotations = map[string]string{
			v1beta1.AnnotationWorkspaceRuntime: string(model.RuntimeNameHuggingfaceTransformers),
		}
		iObj.Spec.Template.Labels = map[string]string{
			"team": "serving",
		}
		iObj.Spec.Template.Annotations = map[string]string{
			v1beta1.AnnotationEnableSpeculativeDecoding: "true",
			v1beta1.AnnotationCapacityType:              v1beta1.CapacityTypeSpot,
			cache.ConfigAnnotation:                      "new-cache",
		}

		desired := inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), iObj)
		ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
		ws.Labels = map[string]string{
			"team":  "old-team",
			"extra": "keep-me",
		}
		ws.Annotations = map[string]string{
			v1beta1.AnnotationEnableSpeculativeDecoding: "false",
			v1beta1.AnnotationWorkspaceRuntime:          string(model.RuntimeNameVLLM),
			v1beta1.AnnotationCapacityType:              "reserved",
			v1beta1.AnnotationDisableBenchmark:          "true",
			"workspace.kaito.io/hash":                   "hash",
			"workspace.kaito.io/revision":               "3",
			"kaito.sh/upgrade-start-time":               "ts",
			"example.com/stale":                         "keep-me",
			cache.ConfigAnnotation:                      "old-cache",
		}

		updated := reconcileExistingWorkspaceMetadata(ws, desired)
		assert.True(t, updated)
		assert.Equal(t, "serving", ws.Labels["team"])
		assert.Equal(t, "prefill", ws.Labels[v1beta1.LabelInferenceRole])
		assert.Equal(t, iObj.Name, ws.Labels[v1beta1.WorkspaceCreatedByInferenceSetLabel])
		assert.Equal(t, "keep-me", ws.Labels["extra"], "non-InferenceSet labels should remain additive")
		assert.Equal(t, "true", ws.Annotations[v1beta1.AnnotationEnableSpeculativeDecoding])
		assert.Equal(t, string(model.RuntimeNameVLLM), ws.Annotations[v1beta1.AnnotationWorkspaceRuntime])
		assert.Equal(t, v1beta1.CapacityTypeSpot, ws.Annotations[v1beta1.AnnotationCapacityType])
		assert.Equal(t, "new-cache", ws.Annotations[cache.ConfigAnnotation])
		assert.Equal(t, "hash", ws.Annotations["workspace.kaito.io/hash"])
		assert.Equal(t, "3", ws.Annotations["workspace.kaito.io/revision"])
		assert.Equal(t, "ts", ws.Annotations["kaito.sh/upgrade-start-time"])
		assert.Equal(t, "keep-me", ws.Annotations["example.com/stale"])

		assert.False(t, reconcileExistingWorkspaceMetadata(ws, desired), "already-reconciled workspace metadata should be a no-op")
	})

	t.Run("removes speculative decoding annotation when no longer desired", func(t *testing.T) {
		iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
		desired := inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), iObj)
		ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
		ws.Annotations = map[string]string{
			v1beta1.AnnotationEnableSpeculativeDecoding: "true",
			"workspace.kaito.io/hash":                   "hash",
		}

		updated := reconcileExistingWorkspaceMetadata(ws, desired)
		assert.True(t, updated)
		assert.NotContains(t, ws.Annotations, v1beta1.AnnotationEnableSpeculativeDecoding)
		assert.Equal(t, "hash", ws.Annotations["workspace.kaito.io/hash"])
	})

	t.Run("adds cache annotation when newly configured", func(t *testing.T) {
		iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
		iObj.Spec.Template.Annotations = map[string]string{cache.ConfigAnnotation: "cache-config"}
		desired := inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), iObj)
		ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
		ws.Annotations = map[string]string{"workspace.kaito.io/hash": "hash"}

		assert.True(t, reconcileExistingWorkspaceMetadata(ws, desired))
		assert.Equal(t, "cache-config", ws.Annotations[cache.ConfigAnnotation])
		assert.Equal(t, "hash", ws.Annotations["workspace.kaito.io/hash"])
	})

	t.Run("removes cache annotation when no longer desired", func(t *testing.T) {
		iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
		desired := inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), iObj)
		ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
		ws.Annotations = map[string]string{
			cache.ConfigAnnotation:    "cache-config",
			"workspace.kaito.io/hash": "hash",
		}

		assert.True(t, reconcileExistingWorkspaceMetadata(ws, desired))
		assert.NotContains(t, ws.Annotations, cache.ConfigAnnotation)
		assert.Equal(t, "hash", ws.Annotations["workspace.kaito.io/hash"])
	})
}

func TestReconcileExistingWorkspaceMetadataPreservesRuntime(t *testing.T) {
	for _, tc := range []struct {
		name           string
		initialRuntime string
		updatedRuntime string
	}{
		{name: "parent runtime changed", initialRuntime: "vllm", updatedRuntime: "transformers"},
		{name: "parent runtime removed", initialRuntime: "transformers"},
		{name: "parent runtime added", updatedRuntime: "transformers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
			iObj.Annotations = map[string]string{}
			if tc.initialRuntime != "" {
				iObj.Annotations[v1beta1.AnnotationWorkspaceRuntime] = tc.initialRuntime
			}
			ws := inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), iObj)
			original := ws.DeepCopy()
			if tc.initialRuntime != "" {
				assert.Equal(t, tc.initialRuntime, ws.Annotations[v1beta1.AnnotationWorkspaceRuntime], "new Workspaces must inherit runtime selection")
			} else {
				assert.NotContains(t, ws.Annotations, v1beta1.AnnotationWorkspaceRuntime)
			}

			if tc.updatedRuntime == "" {
				delete(iObj.Annotations, v1beta1.AnnotationWorkspaceRuntime)
			} else {
				iObj.Annotations[v1beta1.AnnotationWorkspaceRuntime] = tc.updatedRuntime
			}
			desired := inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), iObj)
			assert.False(t, reconcileExistingWorkspaceMetadata(ws, desired), "parent runtime edits must not trigger child metadata updates")
			assert.Equal(t, original, ws, "existing Workspaces must retain their runtime selection")
			if tc.updatedRuntime != "" {
				assert.Equal(t, tc.updatedRuntime, desired.Annotations[v1beta1.AnnotationWorkspaceRuntime], "new Workspaces must inherit the edited runtime selection")
			} else {
				assert.NotContains(t, desired.Annotations, v1beta1.AnnotationWorkspaceRuntime)
			}
		})
	}
}

func TestInferenceSetBenchmarkAggregation(t *testing.T) {
	makeWorkspace := func(name string, tpm string) v1beta1.Workspace {
		ws := v1beta1.Workspace{
			ObjectMeta: v1.ObjectMeta{Name: name, Namespace: "default"},
			// Mark as succeeded so DetermineWorkspacePhase returns "succeeded".
			Status: v1beta1.WorkspaceStatus{
				State: v1beta1.WorkspaceStateReady,
				Conditions: []v1.Condition{
					{Type: string(v1beta1.WorkspaceConditionTypeSucceeded), Status: v1.ConditionTrue},
					{Type: string(v1beta1.WorkspaceConditionTypeInferenceStatus), Status: v1.ConditionTrue},
					{Type: string(v1beta1.ConditionTypeResourceStatus), Status: v1.ConditionTrue},
				},
			},
		}
		if tpm != "" {
			ws.Status.Performance = &v1beta1.Performance{
				Metrics: map[string]v1beta1.Metric{
					workspace.BenchmarkMetricPeakTPM: {Value: tpm},
				},
			}
		}
		return ws
	}

	makeInferenceSet := func(replicas int, benchmarkOff bool) *v1beta1.InferenceSet {
		iObj := &v1beta1.InferenceSet{
			ObjectMeta: v1.ObjectMeta{Name: "phi-4-mini", Namespace: "default"},
			Spec:       v1beta1.InferenceSetSpec{Replicas: lo.ToPtr(int32(replicas))},
		}
		if benchmarkOff {
			iObj.Annotations = map[string]string{
				v1beta1.AnnotationDisableBenchmark: "true",
			}
		}
		return iObj
	}

	tests := map[string]struct {
		workspaces            []v1beta1.Workspace
		inferenceset          *v1beta1.InferenceSet
		expectedTPM           string
		expectBenchmarkCond   bool
		expectBenchmarkStatus v1.ConditionStatus
		expectBenchmarkMsg    string
	}{
		"all replicas benchmarked — condition True, TPM is sum": {
			workspaces: []v1beta1.Workspace{
				makeWorkspace("ws-0", "100000"),
				makeWorkspace("ws-1", "200000"),
			},
			inferenceset:          makeInferenceSet(2, false),
			expectedTPM:           "300000",
			expectBenchmarkCond:   true,
			expectBenchmarkStatus: v1.ConditionTrue,
			expectBenchmarkMsg:    "2/2 replicas benchmarked",
		},
		"partial replicas benchmarked — condition False, TPM is partial sum": {
			workspaces: []v1beta1.Workspace{
				makeWorkspace("ws-0", "100000"),
				makeWorkspace("ws-1", ""), // no result yet
			},
			inferenceset:          makeInferenceSet(2, false),
			expectedTPM:           "100000",
			expectBenchmarkCond:   true,
			expectBenchmarkStatus: v1.ConditionFalse,
			expectBenchmarkMsg:    "1/2 replicas benchmarked",
		},
		"no replicas benchmarked — no TPM, condition False": {
			workspaces: []v1beta1.Workspace{
				makeWorkspace("ws-0", ""),
				makeWorkspace("ws-1", ""),
			},
			inferenceset:          makeInferenceSet(2, false),
			expectedTPM:           "",
			expectBenchmarkCond:   true,
			expectBenchmarkStatus: v1.ConditionFalse,
			expectBenchmarkMsg:    "0/2 replicas benchmarked",
		},
		"benchmark explicitly disabled — no condition set, TPM not written": {
			workspaces: []v1beta1.Workspace{
				makeWorkspace("ws-0", "100000"),
			},
			inferenceset: makeInferenceSet(1, true),
			// TPM is aggregated regardless, but not written to status when benchmark is disabled.
			// We verify only that the annotation gate works, not the aggregation itself.
			expectedTPM:         "100000",
			expectBenchmarkCond: false,
		},
		"all replicas benchmarked but replicas count mismatch — condition False": {
			// 2 workspaces benchmarked but Spec.Replicas is 3, so not all desired are done.
			workspaces: []v1beta1.Workspace{
				makeWorkspace("ws-0", "100000"),
				makeWorkspace("ws-1", "200000"),
			},
			inferenceset:          makeInferenceSet(3, false),
			expectedTPM:           "300000",
			expectBenchmarkCond:   true,
			expectBenchmarkStatus: v1.ConditionFalse,
			expectBenchmarkMsg:    "2/3 replicas benchmarked",
		},
		"zero replicas (scale-to-zero) — benchmark not applicable": {
			workspaces:            []v1beta1.Workspace{},
			inferenceset:          makeInferenceSet(0, false),
			expectedTPM:           "",
			expectBenchmarkCond:   true,
			expectBenchmarkStatus: v1.ConditionFalse,
			expectBenchmarkMsg:    "0/0 replicas benchmarked",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			totalTPM, _, benchmarkedReplicas, hasBenchmarkResult := aggregateBenchmarkResults(tc.workspaces)

			// Verify TPM aggregation.
			if tc.expectedTPM == "" {
				assert.False(t, hasBenchmarkResult, "expected no benchmark result")
			} else {
				assert.True(t, hasBenchmarkResult)
				assert.Equal(t, tc.expectedTPM, strconv.FormatFloat(totalTPM, 'f', -1, 64))
			}

			// Verify benchmark condition gate — annotation controls whether the condition is set.
			benchmarkEnabled := v1beta1.IsInferenceSetBenchmarkEnabled(tc.inferenceset)
			if !tc.expectBenchmarkCond {
				assert.False(t, benchmarkEnabled)
				return
			}

			assert.True(t, benchmarkEnabled)

			allBenchmarked := tc.inferenceset.Spec.Replicas != nil && benchmarkedReplicas >= int(*tc.inferenceset.Spec.Replicas) && *tc.inferenceset.Spec.Replicas > 0
			if tc.expectBenchmarkStatus == v1.ConditionTrue {
				assert.True(t, allBenchmarked)
			} else {
				assert.False(t, allBenchmarked)
			}
			assert.Equal(t, tc.expectBenchmarkMsg,
				fmt.Sprintf("%d/%d replicas benchmarked", benchmarkedReplicas, *tc.inferenceset.Spec.Replicas))
		})
	}
}

func TestInferenceSetScaleFromZeroRetriesPendingExpectations(t *testing.T) {
	ctx := context.Background()
	inferenceSet := testutil.MockInferenceSetWithPreset.DeepCopy()
	inferenceSet.Spec.Replicas = lo.ToPtr(int32(1))
	workspace := inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), inferenceSet)
	workspace.Name = inferenceSet.Name + "-initial"
	workspace.GenerateName = ""

	scheme := runtime.NewScheme()
	assert.NoError(t, v1beta1.AddToScheme(scheme))
	assert.NoError(t, appsv1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(inferenceSet).
		WithObjects(inferenceSet, workspace).
		Build()
	reconciler := NewInferenceSetReconciler(cl, scheme, logr.Discard(), nil)
	isKey := client.ObjectKeyFromObject(inferenceSet).String()

	// Scale down and intentionally do not report the Workspace deletion event.
	inferenceSet.Spec.Replicas = lo.ToPtr(int32(0))
	result, err := reconciler.addOrUpdateInferenceSet(ctx, inferenceSet)
	assert.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assertWorkspaceCount(t, ctx, cl, inferenceSet, 0)

	// Scale up. The missed observation leaves deletion expectations pending, so
	// reconciliation must retry without requiring another spec change.
	inferenceSet.Spec.Replicas = lo.ToPtr(int32(1))
	result, err = reconciler.addOrUpdateInferenceSet(ctx, inferenceSet)
	assert.NoError(t, err)
	assert.Equal(t, time.Second, result.RequeueAfter)
	assertWorkspaceCount(t, ctx, cl, inferenceSet, 0)

	// A delayed watch event satisfies the deletion expectation. The scheduled
	// retry then creates the replacement Workspace.
	reconciler.expectations.DeletionObserved(reconciler.klogger, isKey)
	result, err = reconciler.addOrUpdateInferenceSet(ctx, inferenceSet)
	assert.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assertWorkspaceCount(t, ctx, cl, inferenceSet, 1)

	// Until the creation event is observed, another retry must not create a
	// duplicate Workspace.
	result, err = reconciler.addOrUpdateInferenceSet(ctx, inferenceSet)
	assert.NoError(t, err)
	assert.Equal(t, time.Second, result.RequeueAfter)
	assertWorkspaceCount(t, ctx, cl, inferenceSet, 1)
}

// A ready Workspace deleted on scale-down stays listed until its finalizer is removed; it is not a replica, so the
// InferenceSet is ready with the desired number of ready replicas.
func TestInferenceSetReadyIgnoresDeletingWorkspaces(t *testing.T) {
	ctx := context.Background()
	inferenceSet := testutil.MockInferenceSetWithPreset.DeepCopy()
	inferenceSet.Spec.Replicas = lo.ToPtr(int32(2))

	objs := []client.Object{inferenceSet}
	for i := range 3 {
		ws := inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), inferenceSet)
		ws.Name = fmt.Sprintf("%s-%d", inferenceSet.Name, i)
		ws.GenerateName = ""
		ws.Finalizers = []string{"workspace.finalizer.kaito.sh"}
		ws.Status.Conditions = []v1.Condition{{Type: string(v1beta1.WorkspaceConditionTypeSucceeded),
			Status: v1.ConditionTrue, Reason: "workspaceSucceeded"}}
		objs = append(objs, ws)
	}

	scheme := runtime.NewScheme()
	assert.NoError(t, v1beta1.AddToScheme(scheme))
	assert.NoError(t, appsv1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(inferenceSet).WithObjects(objs...).Build()
	reconciler := NewInferenceSetReconciler(cl, scheme, logr.Discard(), nil)

	_, err := reconciler.addOrUpdateInferenceSet(ctx, inferenceSet)
	assert.NoError(t, err)
	assertWorkspaceCount(t, ctx, cl, inferenceSet, 3)

	got := &v1beta1.InferenceSet{}
	assert.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(inferenceSet), got))
	assert.Equal(t, 2, got.Status.ReadyReplicas)
	ready := meta.FindStatusCondition(got.Status.Conditions, string(v1beta1.InferenceSetConditionTypeReady))
	if assert.NotNil(t, ready) {
		assert.Equal(t, v1.ConditionTrue, ready.Status, ready.Message)
	}
}

// A replica needs targetNodeCount nodes, which is only known once the first Workspace reports it.
func TestInferenceSetStaysWithinNodeCountLimit(t *testing.T) {
	testcases := map[string]struct {
		replicas       int32
		nodeCountLimit int
		byo            bool
		// nodeCounts holds status.targetNodeCount of the existing Workspaces, oldest first.
		nodeCounts         []int32
		expectedWorkspaces int
		expectedNote       string
	}{
		"no limit creates every replica": {
			replicas: 3, expectedWorkspaces: 3,
		},
		"creates only the first replica while the node count is unknown": {
			replicas: 3, nodeCountLimit: 2, expectedWorkspaces: 1,
		},
		"waits for the first replica to report its node count": {
			replicas: 3, nodeCountLimit: 2, nodeCounts: []int32{0}, expectedWorkspaces: 1,
		},
		"keeps existing replicas while the node count is unknown": {
			replicas: 3, nodeCountLimit: 1, nodeCounts: []int32{0, 0, 0}, expectedWorkspaces: 3,
		},
		"creates every replica that fits": {
			replicas: 3, nodeCountLimit: 3, nodeCounts: []int32{1}, expectedWorkspaces: 3,
		},
		"limits replicas with one node": {
			replicas: 3, nodeCountLimit: 2, nodeCounts: []int32{1}, expectedWorkspaces: 2,
			expectedNote: "spec.nodeCountLimit 2 allows only 2 of 3 replicas",
		},
		"limits replicas with several nodes": {
			replicas: 3, nodeCountLimit: 5, nodeCounts: []int32{2}, expectedWorkspaces: 2,
			expectedNote: "spec.nodeCountLimit 5 allows only 2 of 3 replicas",
		},
		"keeps one replica when the limit is lower than its node count": {
			replicas: 2, nodeCountLimit: 1, nodeCounts: []int32{4}, expectedWorkspaces: 1,
			expectedNote: "spec.nodeCountLimit 1 allows only 1 of 2 replicas",
		},
		"removes replicas after the limit is lowered": {
			replicas: 3, nodeCountLimit: 1, nodeCounts: []int32{1, 1, 1}, expectedWorkspaces: 1,
			expectedNote: "spec.nodeCountLimit 1 allows only 1 of 3 replicas",
		},
		"uses the node count of the oldest replica": {
			replicas: 2, nodeCountLimit: 2, nodeCounts: []int32{1, 2}, expectedWorkspaces: 2,
		},
		"scales to zero": {
			replicas: 0, nodeCountLimit: 2, nodeCounts: []int32{1}, expectedWorkspaces: 0,
		},
		"ignores the limit with bring-your-own nodes": {
			replicas: 3, nodeCountLimit: 1, byo: true, nodeCounts: []int32{1}, expectedWorkspaces: 3,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			originalGate := featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning]
			featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = tc.byo
			t.Cleanup(func() {
				featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = originalGate
			})

			ctx := context.Background()
			inferenceSet := testutil.MockInferenceSetWithPreset.DeepCopy()
			inferenceSet.Spec.Replicas = lo.ToPtr(tc.replicas)
			inferenceSet.Spec.NodeCountLimit = tc.nodeCountLimit

			created := time.Now().Add(-time.Hour)
			objs := []client.Object{inferenceSet}
			for i, nodeCount := range tc.nodeCounts {
				ws := inferencesetpkg.NewWorkspaceForInferenceSet(ctx, inferenceSet)
				ws.Name = fmt.Sprintf("%s-%d", inferenceSet.Name, i)
				ws.GenerateName = ""
				ws.CreationTimestamp = v1.NewTime(created.Add(time.Duration(i) * time.Minute))
				ws.Status.TargetNodeCount = nodeCount
				objs = append(objs, ws)
			}

			scheme := runtime.NewScheme()
			require.NoError(t, v1beta1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(inferenceSet).WithObjects(objs...).Build()
			reconciler := NewInferenceSetReconciler(cl, scheme, logr.Discard(), nil)

			_, err := reconciler.addOrUpdateInferenceSet(ctx, inferenceSet)
			require.NoError(t, err)
			assertWorkspaceCount(t, ctx, cl, inferenceSet, tc.expectedWorkspaces)

			got := &v1beta1.InferenceSet{}
			require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(inferenceSet), got))
			assert.Equal(t, tc.expectedWorkspaces, got.Status.Replicas)
			ready := meta.FindStatusCondition(got.Status.Conditions, string(v1beta1.InferenceSetConditionTypeReady))
			require.NotNil(t, ready)
			if tc.expectedNote == "" {
				assert.NotContains(t, ready.Message, "nodeCountLimit")
			} else {
				assert.Contains(t, ready.Message, tc.expectedNote)
			}
		})
	}
}

func assertWorkspaceCount(t *testing.T, ctx context.Context, cl client.Client, inferenceSet *v1beta1.InferenceSet, expected int) {
	t.Helper()
	workspaceList := &v1beta1.WorkspaceList{}
	err := cl.List(ctx, workspaceList,
		client.InNamespace(inferenceSet.Namespace),
		client.MatchingLabels{v1beta1.WorkspaceCreatedByInferenceSetLabel: inferenceSet.Name})
	assert.NoError(t, err)
	assert.Len(t, workspaceList.Items, expected)
}

func TestSelectWorkspacesToDelete(t *testing.T) {
	ctx := context.Background()
	const ns = "default"
	iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
	desiredImage, err := inference.GetDesiredInferenceImageName(context.Background(), inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), iObj))
	require.NoError(t, err)
	oldImage := desiredImage + "-old"

	type wsSpec struct {
		name        string
		ready       bool
		old         bool
		terminating bool
	}

	build := func(specs []wsSpec) ([]v1beta1.Workspace, []client.Object) {
		var wss []v1beta1.Workspace
		var objs []client.Object
		for _, s := range specs {
			ws := v1beta1.Workspace{ObjectMeta: v1.ObjectMeta{Name: s.name, Namespace: ns}}
			if s.terminating {
				now := v1.Now()
				ws.DeletionTimestamp = &now
				ws.Finalizers = []string{"kaito.sh/test"}
			}
			if s.ready {
				ws.Status.Conditions = []v1.Condition{{
					Type:               string(v1beta1.WorkspaceConditionTypeSucceeded),
					Status:             v1.ConditionTrue,
					Reason:             "ready",
					LastTransitionTime: v1.Now(),
				}}
			}
			wss = append(wss, ws)

			img := desiredImage
			if s.old {
				img = oldImage
			}
			objs = append(objs, &appsv1.StatefulSet{
				ObjectMeta: v1.ObjectMeta{Name: s.name, Namespace: ns},
				Spec: appsv1.StatefulSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: s.name, Image: img}}},
					},
				},
			})
		}
		return wss, objs
	}

	oldByName := func(specs []wsSpec) map[string]bool {
		m := make(map[string]bool)
		for _, s := range specs {
			m[s.name] = s.old
		}
		return m
	}

	tests := []struct {
		name            string
		specs           []wsSpec
		desiredReplicas int
		numToDelete     int
		wantDeleted     int
		wantOldDeleted  int
		wantNewDeleted  int
	}{
		{
			// Surge in flight: 3 old Ready + 1 new not-Ready. The controller must wait
			// for the new replica to become Ready before retiring an old one.
			name: "waits for new-image replica to become Ready",
			specs: []wsSpec{
				{name: "old-1", ready: true, old: true},
				{name: "old-2", ready: true, old: true},
				{name: "old-3", ready: true, old: true},
				{name: "new-1", ready: false, old: false},
			},
			desiredReplicas: 3,
			numToDelete:     1,
			wantDeleted:     0,
		},
		{
			// New replica is now Ready: retire exactly one old-image workspace.
			name: "retires an old-image replica once the new one is Ready",
			specs: []wsSpec{
				{name: "old-1", ready: true, old: true},
				{name: "old-2", ready: true, old: true},
				{name: "old-3", ready: true, old: true},
				{name: "new-1", ready: true, old: false},
			},
			desiredReplicas: 3,
			numToDelete:     1,
			wantDeleted:     1,
			wantOldDeleted:  1,
		},
		{
			// User scale-down during an upgrade: prefer removing old-image workspaces.
			name: "scale down prefers old-image workspaces",
			specs: []wsSpec{
				{name: "old-1", ready: true, old: true},
				{name: "old-2", ready: true, old: true},
				{name: "new-1", ready: true, old: false},
				{name: "new-2", ready: true, old: false},
			},
			desiredReplicas: 2,
			numToDelete:     2,
			wantDeleted:     2,
			wantOldDeleted:  2,
		},
		{
			// Hard scale-down: not enough old workspaces, so new ones must go too.
			name: "deletes new-image workspaces when surplus exceeds old count",
			specs: []wsSpec{
				{name: "old-1", ready: true, old: true},
				{name: "new-1", ready: true, old: false},
				{name: "new-2", ready: true, old: false},
				{name: "new-3", ready: true, old: false},
			},
			desiredReplicas: 1,
			numToDelete:     3,
			wantDeleted:     3,
			wantOldDeleted:  1,
			wantNewDeleted:  2,
		},
		{
			// A workspace already terminating counts toward the target without a new delete.
			name: "terminating workspace counts toward the target",
			specs: []wsSpec{
				{name: "old-1", terminating: true, old: true},
				{name: "old-2", ready: true, old: true},
				{name: "old-3", ready: true, old: true},
			},
			desiredReplicas: 2,
			numToDelete:     1,
			wantDeleted:     0,
		},
		{
			// A not-ready old workspace is retired first (free: does not reduce Ready count).
			name: "deletes not-ready old workspace first",
			specs: []wsSpec{
				{name: "old-1", ready: false, old: true},
				{name: "new-1", ready: true, old: false},
				{name: "new-2", ready: true, old: false},
			},
			desiredReplicas: 2,
			numToDelete:     1,
			wantDeleted:     1,
			wantOldDeleted:  1,
		},
		{
			// Scale-to-zero: no Ready floor to preserve, so every workspace is retired
			// (old-image ones first), even Ready ones.
			name: "scale to zero deletes all workspaces",
			specs: []wsSpec{
				{name: "old-1", ready: true, old: true},
				{name: "new-1", ready: true, old: false},
			},
			desiredReplicas: 0,
			numToDelete:     2,
			wantDeleted:     2,
			wantOldDeleted:  1,
			wantNewDeleted:  1,
		},
	}

	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wss, objs := build(tt.specs)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
			c := &InferenceSetReconciler{Client: cl}

			toDelete, err := c.selectWorkspacesToDelete(ctx, iObj, wss, tt.desiredReplicas, tt.numToDelete)
			assert.NoError(t, err)
			assert.Len(t, toDelete, tt.wantDeleted)

			isOld := oldByName(tt.specs)
			oldDeleted, newDeleted := 0, 0
			for _, ws := range toDelete {
				if isOld[ws.Name] {
					oldDeleted++
				} else {
					newDeleted++
				}
			}
			assert.Equal(t, tt.wantOldDeleted, oldDeleted, "old workspaces deleted")
			assert.Equal(t, tt.wantNewDeleted, newDeleted, "new workspaces deleted")
		})
	}
}

func TestAnalyzeNotReadyWorkspaces(t *testing.T) {
	ws := func(name string, conds ...v1.Condition) v1beta1.Workspace {
		return v1beta1.Workspace{ObjectMeta: v1.ObjectMeta{Name: name}, Status: v1beta1.WorkspaceStatus{Conditions: conds}}
	}
	cond := func(t v1beta1.ConditionType, s v1.ConditionStatus, reason, msg string) v1.Condition {
		return v1.Condition{Type: string(t), Status: s, Reason: reason, Message: msg}
	}
	resourcesReady := cond(v1beta1.ConditionTypeResourceStatus, v1.ConditionTrue, "workspaceResourceStatusSuccess", "workspace resource is ready")
	quota := cond(v1beta1.ConditionTypeResourceStatus, v1.ConditionFalse, "CreateInstanceFailed", "vCPU quota reached")
	provisioning := cond(v1beta1.ConditionTypeResourceStatus, v1.ConditionFalse, "NodeClaimNotReady",
		"NodeClaim Registered=Unknown (NodeNotFound): Node not registered with cluster")
	inferencePending := cond(v1beta1.WorkspaceConditionTypeInferenceStatus, v1.ConditionFalse, "WorkspaceInferenceStatusPending", "Inference workload is not ready")
	imagePull := cond(v1beta1.WorkspaceConditionTypeInferenceStatus, v1.ConditionFalse, "ImagePullError", "image not found")
	mirrorDeleting := cond(v1beta1.WorkspaceConditionTypeModelMirrorReady, v1.ConditionFalse, "ModelMirrorDeleting", "waiting for the previous mirror")
	mirrorPending := cond(v1beta1.WorkspaceConditionTypeModelMirrorReady, v1.ConditionFalse, "ModelMirrorPending", "Model download in progress")
	mirrorDownloadFailed := cond(v1beta1.WorkspaceConditionTypeModelMirrorReady, v1.ConditionFalse, "DownloadFailed", "download job failed")
	mirrorNotReady := cond(v1beta1.ConditionTypeResourceStatus, v1.ConditionFalse, "ModelMirrorNotReady", "Model download in progress")
	nodeClaimQuota := cond(v1beta1.ConditionTypeNodeClaimStatus, v1.ConditionFalse, "CreateInstanceFailed", "vCPU quota reached")
	nodeClaimProvisioning := cond(v1beta1.ConditionTypeNodeClaimStatus, v1.ConditionFalse, "NodeClaimNotReady", "NodeClaim Launched=Unknown (AwaitingReconciliation)")
	unschedulable := cond(v1beta1.WorkspaceConditionTypeInferenceStatus, v1.ConditionFalse, "Unschedulable", "0/3 nodes are available")
	nodeClaimQuotaExceeded := cond(v1beta1.ConditionTypeNodeClaimStatus, v1.ConditionFalse, consts.ReasonQuotaExceeded, "CreateInstanceFailed: vCPU quota reached")
	mirrorOOMKilled := cond(v1beta1.WorkspaceConditionTypeModelMirrorReady, v1.ConditionFalse, consts.ReasonDownloadOOMKilled, "download container was OOMKilled")
	gpuProvisionerAwaiting := cond(v1beta1.ConditionTypeResourceStatus, v1.ConditionFalse, "AwaitingReconciliation", "object is awaiting reconciliation")
	streamingStorageClassNotFound := cond(v1beta1.WorkspaceConditionTypeInferenceStatus, v1.ConditionFalse, consts.ReasonModelStreamingStorageClassNotFound, "StorageClass fast not found")
	succeeded := cond(v1beta1.WorkspaceConditionTypeSucceeded, v1.ConditionTrue, "workspaceSucceeded", "workspace succeeds")

	deleting := ws("ws-0", quota)
	deleting.DeletionTimestamp = &v1.Time{Time: time.Now()}

	cases := []struct {
		name            string
		workspaces      []v1beta1.Workspace
		ready           int
		expectedReason  string
		expectedMessage string
	}{
		{
			name:            "no workspace conditions yet",
			workspaces:      []v1beta1.Workspace{ws("ws-a")},
			expectedReason:  "inferencesetNotReady",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready",
		},
		{
			name:            "provisioning failure of a not ready replica",
			workspaces:      []v1beta1.Workspace{ws("ws-a", succeeded, resourcesReady), ws("ws-b", quota, inferencePending)},
			ready:           1,
			expectedReason:  "CreateInstanceFailed",
			expectedMessage: "inferenceset is not ready, 1/2 replicas are ready; workspace ws-b ResourceReady=False (CreateInstanceFailed): vCPU quota reached",
		},
		{
			name:            "progress is reported as on the workspace",
			workspaces:      []v1beta1.Workspace{ws("ws-a", provisioning, inferencePending)},
			expectedReason:  "NodeClaimNotReady",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-a ResourceReady=False (NodeClaimNotReady): NodeClaim Registered=Unknown (NodeNotFound): Node not registered with cluster",
		},
		{
			name:            "a failing workspace comes before a progressing one",
			workspaces:      []v1beta1.Workspace{ws("ws-1", quota), ws("ws-0", provisioning)},
			expectedReason:  "CreateInstanceFailed",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-1 ResourceReady=False (CreateInstanceFailed): vCPU quota reached; workspace ws-0 ResourceReady=False (NodeClaimNotReady): NodeClaim Registered=Unknown (NodeNotFound): Node not registered with cluster",
		},
		{
			name:            "progressing nodes come before progressing inference",
			workspaces:      []v1beta1.Workspace{ws("ws-b", provisioning), ws("ws-a", inferencePending)},
			expectedReason:  "NodeClaimNotReady",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-b ResourceReady=False (NodeClaimNotReady): NodeClaim Registered=Unknown (NodeNotFound): Node not registered with cluster; workspace ws-a InferenceReady=False (WorkspaceInferenceStatusPending): Inference workload is not ready",
		},
		{
			name:            "a terminal node failure comes before a terminal inference failure",
			workspaces:      []v1beta1.Workspace{ws("ws-a", resourcesReady, imagePull), ws("ws-b", nodeClaimQuotaExceeded)},
			expectedReason:  consts.ReasonQuotaExceeded,
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-b NodeClaimReady=False (QuotaExceeded): CreateInstanceFailed: vCPU quota reached; workspace ws-a InferenceReady=False (ImagePullError): image not found",
		},
		{
			name:            "a terminal model failure comes before a terminal inference failure",
			workspaces:      []v1beta1.Workspace{ws("ws-a", provisioning, streamingStorageClassNotFound), ws("ws-b", mirrorNotReady, mirrorOOMKilled)},
			expectedReason:  consts.ReasonDownloadOOMKilled,
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-b ModelMirrorReady=False (DownloadOOMKilled): download container was OOMKilled; workspace ws-a InferenceReady=False (ModelStreamingStorageClassNotFound): StorageClass fast not found",
		},
		{
			name:            "a node provisioning failure is not hidden while the model weights download",
			workspaces:      []v1beta1.Workspace{ws("ws-a", mirrorNotReady, nodeClaimQuota, mirrorPending, inferencePending)},
			expectedReason:  "CreateInstanceFailed",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-a NodeClaimReady=False (CreateInstanceFailed): vCPU quota reached",
		},
		{
			name:            "a model download failure is not hidden while nodes are provisioned",
			workspaces:      []v1beta1.Workspace{ws("ws-b", provisioning, nodeClaimProvisioning, inferencePending), ws("ws-a", mirrorNotReady, nodeClaimProvisioning, mirrorDownloadFailed)},
			expectedReason:  "DownloadFailed",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-a ModelMirrorReady=False (DownloadFailed): download job failed; workspace ws-b ResourceReady=False (NodeClaimNotReady): NodeClaim Registered=Unknown (NodeNotFound): Node not registered with cluster",
		},
		{
			name:            "inference failures caused by resources still progressing are progress",
			workspaces:      []v1beta1.Workspace{ws("ws-a", provisioning, unschedulable), ws("ws-b", provisioning, inferencePending)},
			expectedReason:  "NodeClaimNotReady",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-a ResourceReady=False (NodeClaimNotReady): NodeClaim Registered=Unknown (NodeNotFound): Node not registered with cluster; workspace ws-b ResourceReady=False (NodeClaimNotReady): NodeClaim Registered=Unknown (NodeNotFound): Node not registered with cluster",
		},
		{
			name:            "inference failure once resources are ready",
			workspaces:      []v1beta1.Workspace{ws("ws-a", resourcesReady, imagePull)},
			expectedReason:  "ImagePullError",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-a InferenceReady=False (ImagePullError): image not found",
		},
		{
			name:            "model mirror comes before inference",
			workspaces:      []v1beta1.Workspace{ws("ws-a", resourcesReady, inferencePending, mirrorDeleting)},
			expectedReason:  "ModelMirrorDeleting",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-a ModelMirrorReady=False (ModelMirrorDeleting): waiting for the previous mirror",
		},
		{
			name:            "ignores deleting workspaces",
			workspaces:      []v1beta1.Workspace{deleting, ws("ws-a", inferencePending)},
			expectedReason:  "WorkspaceInferenceStatusPending",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-a InferenceReady=False (WorkspaceInferenceStatusPending): Inference workload is not ready",
		},
		{
			name:            "a workspace without a root cause yet is counted but does not set the reason",
			workspaces:      []v1beta1.Workspace{ws("ws-a"), ws("ws-b", quota)},
			expectedReason:  "CreateInstanceFailed",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-b ResourceReady=False (CreateInstanceFailed): vCPU quota reached; and 1 more",
		},
		{
			name: "lists at most three workspaces, failing ones first",
			workspaces: []v1beta1.Workspace{
				ws("ws-a", provisioning), ws("ws-b", provisioning), ws("ws-c", provisioning), ws("ws-d", quota), ws("ws-e", quota),
			},
			expectedReason: "CreateInstanceFailed",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; " +
				"workspace ws-d ResourceReady=False (CreateInstanceFailed): vCPU quota reached; " +
				"workspace ws-e ResourceReady=False (CreateInstanceFailed): vCPU quota reached; " +
				"workspace ws-a ResourceReady=False (NodeClaimNotReady): NodeClaim Registered=Unknown (NodeNotFound): Node not registered with cluster; and 2 more",
		},
		{
			name:            "a gpu-provisioner NodeClaim awaiting reconciliation is progress",
			workspaces:      []v1beta1.Workspace{ws("ws-a", gpuProvisionerAwaiting), ws("ws-b", quota)},
			expectedReason:  "CreateInstanceFailed",
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-b ResourceReady=False (CreateInstanceFailed): vCPU quota reached; workspace ws-a ResourceReady=False (AwaitingReconciliation): object is awaiting reconciliation",
		},
		{
			name:            "a terminal workspace comes before a failing one",
			workspaces:      []v1beta1.Workspace{ws("ws-a", quota), ws("ws-b", nodeClaimQuotaExceeded)},
			expectedReason:  consts.ReasonQuotaExceeded,
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-b NodeClaimReady=False (QuotaExceeded): CreateInstanceFailed: vCPU quota reached; workspace ws-a ResourceReady=False (CreateInstanceFailed): vCPU quota reached",
		},
		{
			name:            "a terminal model download failure is not hidden by a node failure",
			workspaces:      []v1beta1.Workspace{ws("ws-a", mirrorNotReady, nodeClaimQuota, mirrorOOMKilled)},
			expectedReason:  consts.ReasonDownloadOOMKilled,
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-a ModelMirrorReady=False (DownloadOOMKilled): download container was OOMKilled",
		},
		{
			name:            "a terminal inference failure is not hidden while nodes are provisioned",
			workspaces:      []v1beta1.Workspace{ws("ws-a", provisioning, streamingStorageClassNotFound)},
			expectedReason:  consts.ReasonModelStreamingStorageClassNotFound,
			expectedMessage: "inferenceset is not ready, 0/2 replicas are ready; workspace ws-a InferenceReady=False (ModelStreamingStorageClassNotFound): StorageClass fast not found",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, message := analyzeNotReadyWorkspaces(tc.workspaces, tc.ready, 2)
			assert.Equal(t, tc.expectedReason, reason)
			assert.Equal(t, tc.expectedMessage, message)
		})
	}
}

func TestAddOrUpdateInferenceSet_PropagatesCacheAnnotationToWorkspace(t *testing.T) {
	originalFeatureGate := featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension]
	featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension] = false
	defer func() {
		featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension] = originalFeatureGate
	}()

	replicas := int32(1)
	iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
	iObj.Spec.Replicas = &replicas
	iObj.Spec.Selector = &v1.LabelSelector{MatchLabels: map[string]string{"app": "test"}}
	if iObj.Spec.Template.Annotations == nil {
		iObj.Spec.Template.Annotations = make(map[string]string)
	}
	iObj.Spec.Template.Annotations[cache.ConfigAnnotation] = "cache-attachment"

	mockClient := testutil.NewClient()
	mockClient.CreateOrUpdateObjectInMap(iObj)
	mockClient.On("List", mock.Anything, mock.IsType(&v1beta1.WorkspaceList{}), mock.Anything).Return(nil)
	mockClient.On("Create", mock.Anything, mock.IsType(&v1beta1.Workspace{}), mock.Anything).Return(nil)
	mockClient.On("Get", mock.Anything, mock.Anything, mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).Return(nil)
	mockClient.StatusMock.On("Update", mock.Anything, mock.IsType(&v1beta1.InferenceSet{}), mock.Anything).Return(nil)

	reconciler := NewInferenceSetReconciler(mockClient, testutil.NewTestScheme(), logr.Discard(), record.NewFakeRecorder(4))
	_, err := reconciler.addOrUpdateInferenceSet(context.Background(), iObj)
	assert.NoError(t, err)

	workspaceMap := mockClient.ObjectMap[reflect.TypeOf(&v1beta1.Workspace{})]
	if len(workspaceMap) != 1 {
		t.Fatalf("expected one workspace to be created, got %d", len(workspaceMap))
	}
	for _, obj := range workspaceMap {
		workspace := obj.(*v1beta1.Workspace)
		assert.Equal(t, "cache-attachment", workspace.Annotations[cache.ConfigAnnotation])
	}
}

func TestSelectWorkspacesToDelete_UsesRuntimeAwareDesiredImageForCPU(t *testing.T) {
	ctx := context.Background()

	iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
	iObj.Spec.Template.Resource.InstanceType = "Standard_D8s_v5"
	desiredImage, err := inference.GetDesiredInferenceImageName(context.Background(), inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), iObj))
	require.NoError(t, err)
	// Exercise an ordinary CPU image version upgrade, not GPU-to-CPU migration.
	oldCPUImage := desiredImage[:strings.LastIndex(desiredImage, ":")+1] + "old-version"

	wss := []v1beta1.Workspace{
		{ObjectMeta: v1.ObjectMeta{Name: "old-cpu", Namespace: "default"}, Status: v1beta1.WorkspaceStatus{Conditions: []v1.Condition{{Type: string(v1beta1.WorkspaceConditionTypeSucceeded), Status: v1.ConditionTrue}}}},
		{ObjectMeta: v1.ObjectMeta{Name: "new-cpu", Namespace: "default"}, Status: v1beta1.WorkspaceStatus{Conditions: []v1.Condition{{Type: string(v1beta1.WorkspaceConditionTypeSucceeded), Status: v1.ConditionTrue}}}},
	}
	objs := []client.Object{
		&appsv1.StatefulSet{ObjectMeta: v1.ObjectMeta{Name: "old-cpu", Namespace: "default"}, Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "old-cpu", Image: oldCPUImage}}}}}},
		&appsv1.StatefulSet{ObjectMeta: v1.ObjectMeta{Name: "new-cpu", Namespace: "default"}, Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "new-cpu", Image: desiredImage}}}}}},
	}

	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	c := &InferenceSetReconciler{Client: cl}

	toDelete, err := c.selectWorkspacesToDelete(ctx, iObj, wss, 1, 1)
	assert.NoError(t, err)
	assert.Len(t, toDelete, 1)
	assert.Equal(t, "old-cpu", toDelete[0].Name)
}

func TestEnsureGatewayAPIInferenceExtensionDeclaredCPU(t *testing.T) {
	old := featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension]
	t.Cleanup(func() { featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension] = old })
	featuregates.FeatureGates[featuregates.FeatureFlagGatewayAPIInferenceExtension] = true
	iObj := testutil.MockInferenceSetWithPresetVLLM.DeepCopy()
	ws := inferencesetpkg.NewWorkspaceForInferenceSet(context.Background(), iObj)
	ws.Resource.InstanceType = "Standard_D16s_v6"
	c := testutil.NewClient()
	c.On("List", mock.Anything, mock.IsType(&v1beta1.WorkspaceList{}), mock.Anything).Run(func(args mock.Arguments) { args.Get(1).(*v1beta1.WorkspaceList).Items = []v1beta1.Workspace{*ws} }).Return(nil).Once()
	r := &InferenceSetReconciler{Client: c}
	require.NoError(t, r.ensureGatewayAPIInferenceExtension(context.Background(), iObj))
	c.AssertExpectations(t)
	c.AssertNotCalled(t, "List", mock.Anything, mock.IsType(&corev1.NodeList{}), mock.Anything)
	c.AssertNotCalled(t, "Create", mock.Anything, mock.Anything, mock.Anything)
}
