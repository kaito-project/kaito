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

package inference

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kaito-project/kaito/api/env"
	kaitov1alpha1 "github.com/kaito-project/kaito/api/v1alpha1"
	"github.com/kaito-project/kaito/api/v1beta1"
	iaccel "github.com/kaito-project/kaito/internal/accelerator"
	acceleratorcpu "github.com/kaito-project/kaito/internal/accelerator/cpu"
	"github.com/kaito-project/kaito/internal/cache"
	"github.com/kaito-project/kaito/internal/estimator/nodesestimator"
	"github.com/kaito-project/kaito/internal/featuregates"
	"github.com/kaito-project/kaito/internal/image"
	"github.com/kaito-project/kaito/internal/manifests"
	"github.com/kaito-project/kaito/internal/manifests/builder"
	"github.com/kaito-project/kaito/internal/testutil"
	"github.com/kaito-project/kaito/pkg/accelerator"
	"github.com/kaito-project/kaito/pkg/accelerator/nvidia"
	"github.com/kaito-project/kaito/pkg/catalog"
	"github.com/kaito-project/kaito/pkg/consts"
	pkgmodel "github.com/kaito-project/kaito/pkg/model"
	"github.com/kaito-project/kaito/pkg/sku"
)

func getCPUVLLMImageName() string {
	presetObj := image.BaseImage("base-cpu")
	return image.PresetImageName(presetObj.Registry, presetObj.Name, presetObj.Tag)
}

var ValidStrength string = "0.5"

// flashInferSamplerEnvVar is injected into every vLLM inference container to
// disable vLLM's FlashInfer sampler (KAITO does not support FlashInfer).
var flashInferSamplerEnvVar = corev1.EnvVar{
	Name:  vllmUseFlashInferSamplerEnvName,
	Value: "0",
}

// deepGEMMEnvVar is injected into every vLLM inference container to disable
// vLLM's DeepGEMM FP8 kernels (the native backend is absent from the base image).
var deepGEMMEnvVar = corev1.EnvVar{
	Name:  vllmUseDeepGEMMEnvName,
	Value: "0",
}

var wsl2PinMemoryEnvVar = corev1.EnvVar{
	Name:  vllmWSL2EnablePinMemoryEnvName,
	Value: "1",
}

func TestGeneratePresetInference(t *testing.T) {
	testutil.RegisterTestModel()
	baseImage := image.BaseImage("base")
	baseImageName := fmt.Sprintf("test-registry/kaito-base:%s", baseImage.Tag)
	testcases := map[string]struct {
		workspace       *v1beta1.Workspace
		nodeCount       int
		modelName       string
		callMocks       func(c *testutil.MockClient)
		expectedCmd     string
		hasAdapters     bool
		inferenceConfig string
		expectedVolume  string
		expectedEnvVars []corev1.EnvVar
	}{
		"test-model/vllm": {
			workspace: testutil.MockWorkspaceWithPresetVLLM,
			nodeCount: 1,
			modelName: "test-model",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			// No BaseCommand, AccelerateParams, or ModelRunParams
			// So expected cmd consists of shell command and inference file
			expectedCmd:     "/bin/sh -c python3 /workspace/vllm/inference_api.py --gpu-memory-utilization=0.92 --max-model-len=auto --tensor-parallel-size=1 --served-model-name=mymodel",
			hasAdapters:     false,
			expectedEnvVars: []corev1.EnvVar{flashInferSamplerEnvVar},
		},

		"test-model/vllm-with-user-config": {
			workspace: testutil.MockWorkspaceWithPresetVLLM,
			nodeCount: 1,
			modelName: "test-model",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			// User-provided Inference.Config should mount the configmap and append
			// --kaito-config-file pointing at the in-pod mount path.
			inferenceConfig: "my-inference-config",
			expectedCmd:     "/bin/sh -c python3 /workspace/vllm/inference_api.py --gpu-memory-utilization=0.92 --max-model-len=auto --tensor-parallel-size=1 --served-model-name=mymodel --kaito-config-file=/mnt/config/inference_config.yaml",
			hasAdapters:     false,
			expectedEnvVars: []corev1.EnvVar{flashInferSamplerEnvVar},
		},

		"test-model-no-parallel/vllm": {
			workspace: testutil.MockWorkspaceWithPresetVLLM,
			nodeCount: 1,
			modelName: "test-no-tensor-parallel-model",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			// No BaseCommand, AccelerateParams, or ModelRunParams
			// So expected cmd consists of shell command and inference file
			expectedCmd:     "/bin/sh -c python3 /workspace/vllm/inference_api.py --gpu-memory-utilization=0.92 --max-model-len=auto --tensor-parallel-size=1",
			hasAdapters:     false,
			expectedEnvVars: []corev1.EnvVar{flashInferSamplerEnvVar},
		},

		"test-model-no-lora-support/vllm": {
			workspace: testutil.MockWorkspaceWithPresetVLLM,
			nodeCount: 1,
			modelName: "test-no-lora-support-model",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			// No BaseCommand, AccelerateParams, or ModelRunParams
			// So expected cmd consists of shell command and inference file
			expectedCmd:     "/bin/sh -c python3 /workspace/vllm/inference_api.py --gpu-memory-utilization=0.92 --max-model-len=auto --tensor-parallel-size=1",
			hasAdapters:     false,
			expectedEnvVars: []corev1.EnvVar{flashInferSamplerEnvVar},
		},

		"test-model-with-adapters/vllm": {
			workspace: testutil.MockWorkspaceWithPresetVLLM,
			nodeCount: 1,
			modelName: "test-model",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			expectedCmd:    "/bin/sh -c python3 /workspace/vllm/inference_api.py --enable-lora --gpu-memory-utilization=0.92 --max-model-len=auto --tensor-parallel-size=1 --served-model-name=mymodel",
			hasAdapters:    true,
			expectedVolume: "adapter-volume",
			expectedEnvVars: []corev1.EnvVar{flashInferSamplerEnvVar, {
				Name:  expectedAdaptersEnvName,
				Value: "Adapter-1",
			}, {
				Name:  "Adapter-1",
				Value: "0.5",
			}},
		},

		"test-model/transformers": {
			workspace: testutil.MockWorkspaceWithPreset,
			nodeCount: 1,
			modelName: "test-model",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			// No BaseCommand, AccelerateParams, or ModelRunParams
			// So expected cmd consists of shell command and inference file
			expectedCmd: "/bin/sh -c accelerate launch /workspace/tfs/inference_api.py",
			hasAdapters: false,
		},

		"test-model-with-adapters": {
			workspace: testutil.MockWorkspaceWithPreset,
			nodeCount: 1,
			modelName: "test-model",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			expectedCmd:    "/bin/sh -c accelerate launch /workspace/tfs/inference_api.py",
			hasAdapters:    true,
			expectedVolume: "adapter-volume",
			expectedEnvVars: []corev1.EnvVar{{
				Name:  "Adapter-1",
				Value: "0.5",
			}},
		},

		"test-model-download-a100/vllm": {
			workspace: testutil.MockWorkspaceWithPresetDownloadA100VLLM,
			nodeCount: 1,
			modelName: "test-model-download-a100",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			expectedCmd: `/bin/sh -c python3 /workspace/vllm/inference_api.py --gpu-memory-utilization=0.92 --max-model-len=auto --tensor-parallel-size=2 --model=test-repo/test-model-a100 --code-revision=test-revision --download-dir=/workspace/weights`,
			expectedEnvVars: []corev1.EnvVar{flashInferSamplerEnvVar, {
				Name: "HF_TOKEN",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						Key: "HF_TOKEN",
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Optional: ptr.To(true),
					},
				},
			}},
		},

		"test-model-download-distributed/vllm": {
			workspace: testutil.MockWorkspaceWithPresetDownloadVLLM,
			nodeCount: 2,
			modelName: "test-model-download",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.Service{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			expectedCmd: `/bin/sh -c if [ "${POD_INDEX}" = "0" ]; then  --ray_cluster_size=4 --ray_port=6379 && python3 /workspace/vllm/inference_api.py --distributed-executor-backend=ray --model=test-repo/test-model --code-revision=test-revision --download-dir=/workspace/weights --gpu-memory-utilization=0.82 --max-model-len=auto --kaito-kv-cache-cpu-memory-utilization=0 --pipeline-parallel-size=4 --tensor-parallel-size=1; else  --ray_address=testWorkspace-0.testWorkspace-headless.kaito.svc.cluster.local --ray_port=6379; fi`,

			expectedEnvVars: []corev1.EnvVar{flashInferSamplerEnvVar, {
				Name: "HF_TOKEN",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						Key: "HF_TOKEN",
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Optional: ptr.To(true),
					},
				},
			}, {
				Name: "POD_INDEX",
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: fmt.Sprintf("metadata.labels['%s']", appsv1.PodIndexLabel),
					},
				},
			}},
		},

		"test-model-download-distributed/vllm (more nodes than required)": {
			// Using Standard_NV36ads_A10_v5, which has 24GB GPU memory per node.
			// The preset requires 64GB GPU memory for the model; estimator computes 4 nodes needed.
			workspace: testutil.MockWorkspaceWithPresetDownloadVLLM,
			nodeCount: 8, // 8 nodes requested; model requires 4, so 4 pipeline stages are used
			modelName: "test-model-download",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.Service{}), mock.Anything).Return(nil)
				// Mock node get for TryGetGPUConfigFromNode
				c.On("Get", mock.Anything, mock.Anything, mock.IsType(&corev1.Node{}), mock.Anything).Return(nil)
				// Mock node list for BYO node discovery
				c.On("List", mock.Anything, mock.IsType(&corev1.NodeList{}), mock.Anything).Return(nil)
			},
			expectedCmd: `/bin/sh -c if [ "${POD_INDEX}" = "0" ]; then  --ray_cluster_size=4 --ray_port=6379 && python3 /workspace/vllm/inference_api.py --distributed-executor-backend=ray --model=test-repo/test-model --code-revision=test-revision --download-dir=/workspace/weights --gpu-memory-utilization=0.82 --max-model-len=auto --kaito-kv-cache-cpu-memory-utilization=0 --pipeline-parallel-size=4 --tensor-parallel-size=1; else  --ray_address=testWorkspace-0.testWorkspace-headless.kaito.svc.cluster.local --ray_port=6379; fi`,

			expectedEnvVars: []corev1.EnvVar{flashInferSamplerEnvVar, {
				Name: "HF_TOKEN",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						Key: "HF_TOKEN",
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Optional: ptr.To(true),
					},
				},
			}, {
				Name: "POD_INDEX",
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: fmt.Sprintf("metadata.labels['%s']", appsv1.PodIndexLabel),
					},
				},
			}},
		},

		"test-model-download/transformers": {
			workspace: testutil.MockWorkspaceWithPresetDownloadTransformers,
			nodeCount: 1,
			modelName: "test-model-download",
			callMocks: func(c *testutil.MockClient) {
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
				c.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)
			},
			expectedCmd: "/bin/sh -c accelerate launch /workspace/tfs/inference_api.py --allow_remote_files --pretrained_model_name_or_path=test-repo/test-model --revision=test-revision",
			expectedEnvVars: []corev1.EnvVar{{
				Name: "HF_TOKEN",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						Key: "HF_TOKEN",
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Optional: ptr.To(true),
					},
				},
			}},
		},
	}

	estimator := &nodesestimator.NodeEstimator{}
	for k, tc := range testcases {
		t.Run(k, func(t *testing.T) {
			t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
			t.Setenv("PRESET_REGISTRY_NAME", "test-registry")
			t.Setenv("RELEASE_NAMESPACE", "kaito")

			mockClient := testutil.NewClient()
			tc.callMocks(mockClient)

			// Keep per-case config, adapters, and status changes out of shared fixtures.
			workspace := tc.workspace.DeepCopy()
			//nolint:staticcheck //SA1019: deprecate Resource.Count field
			workspace.Resource.Count = &tc.nodeCount

			// Set WorkerNodes to avoid node listing in tests (for BYO scenarios)
			workspace.Status.WorkerNodes = []string{"test-node-1"}

			// Set the Status.Inference.TargetNodeCount for proper node count calculation
			if workspace.Inference != nil {
				req, reqErr := nodesestimator.RequestFromWorkspace(t.Context(), workspace, mockClient)
				if reqErr != nil {
					t.Errorf("%s: failed to build estimate request: %v", k, reqErr)
					return
				}
				nodeCount, err := estimator.EstimateNodeCount(t.Context(), req, mockClient)
				if err != nil {
					t.Errorf("%s: failed to estimate node count: %v", k, err)
					return
				}
				workspace.Status.TargetNodeCount = int32(nodeCount)
				t.Logf("Estimated node count: %d", nodeCount)
			}

			expectedSecrets := []string{"fake-secret"}
			if tc.hasAdapters {
				workspace.Inference.Adapters = []v1beta1.AdapterSpec{
					{
						Source: &v1beta1.DataSource{
							Name:             "Adapter-1",
							Image:            "fake.kaito.com/kaito-image:0.0.1",
							ImagePullSecrets: expectedSecrets,
						},
						Strength: &ValidStrength,
					},
				}
			} else {
				workspace.Inference.Adapters = nil
			}

			workspace.Inference.Config = tc.inferenceConfig

			model := pkgmodel.KaitoModelRegister.MustGet(tc.modelName)

			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      workspace.Name,
					Namespace: workspace.Namespace,
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "10.0.0.1",
				},
			}
			mockClient.CreateOrUpdateObjectInMap(svc)

			result, _ := GeneratePresetInference(context.TODO(), workspace, testutil.MockWorkspaceWithPresetHash, model, mockClient, nil)

			statefulset := result.Workload.(*appsv1.StatefulSet)
			image := statefulset.Spec.Template.Spec.Containers[0].Image
			envVars := statefulset.Spec.Template.Spec.Containers[0].Env

			if image != baseImageName {
				t.Errorf("%s: image is not expected, got %s, expect %s", k, image, baseImageName)
			}

			// Mirror the default vLLM env prefix so cases only list case-specific vars.
			expectedEnvVars := tc.expectedEnvVars
			if len(expectedEnvVars) > 0 && expectedEnvVars[0] == flashInferSamplerEnvVar {
				withDefaults := []corev1.EnvVar{flashInferSamplerEnvVar, deepGEMMEnvVar, wsl2PinMemoryEnvVar}
				expectedEnvVars = append(withDefaults, expectedEnvVars[1:]...)
			}
			hasLMCacheSidecar := false
			for i := range statefulset.Spec.Template.Spec.InitContainers {
				container := &statefulset.Spec.Template.Spec.InitContainers[i]
				if container.Name == lmCacheSidecarName && container.RestartPolicy != nil &&
					*container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
					hasLMCacheSidecar = true
					break
				}
			}
			if hasLMCacheSidecar {
				expectedEnvVars = append(expectedEnvVars, corev1.EnvVar{
					Name: lmCacheDeploymentModeEnvName, Value: lmCacheDeploymentModeSidecar,
				})
			}

			if !reflect.DeepEqual(envVars, expectedEnvVars) {
				t.Errorf("%s: EnvVars are not expected, got %v, expect %v", k, envVars, expectedEnvVars)
			}

			workloadCmd := strings.Join(statefulset.Spec.Template.Spec.Containers[0].Command, " ")
			isVLLM := strings.Contains(tc.expectedCmd, "/workspace/vllm/inference_api.py")
			isDistributed := strings.Contains(workloadCmd, "POD_INDEX")

			// Only single-node vLLM gets the longer grace period for draining.
			gracePeriod := statefulset.Spec.Template.Spec.TerminationGracePeriodSeconds
			if isVLLM && !isDistributed {
				if gracePeriod == nil || *gracePeriod != 60 {
					t.Errorf("%s: expected terminationGracePeriodSeconds=60, got %v", k, gracePeriod)
				}
			} else if gracePeriod != nil {
				t.Errorf("%s: expected default terminationGracePeriodSeconds, got %d", k, *gracePeriod)
			}

			mainCmd := strings.Split(workloadCmd, "--")[0]
			params := toParameterMap(strings.Split(workloadCmd, "--")[1:])

			expectedMaincmd := strings.Split(tc.expectedCmd, "--")[0]
			expectedParams := toParameterMap(strings.Split(tc.expectedCmd, "--")[1:])

			// For vLLM, production always disables the FlashInfer allreduce+RMSNorm
			// fusion pass (its TRT-LLM MNNVL kernel JIT-compiles at runtime and needs
			// nvcc, which is absent from the runtime image). Inject it into the
			// expectation so each vLLM case doesn't need to list the flag explicitly.
			if isVLLM {
				expectedParams["compilation-config.pass_config.fuse_allreduce_rms"] = "False"
				expectedParams["kv-events-config"] = `'{"enable_kv_cache_events":true}'`
				if !isDistributed {
					expectedParams["shutdown-timeout"] = "50"
					expectedMaincmd = strings.Replace(expectedMaincmd, "/bin/sh -c python3", "/bin/sh -c exec python3", 1)
				}
			}

			if mainCmd != expectedMaincmd {
				t.Errorf("%s main cmdline is not expected, got %s, expect %s ", k, workloadCmd, tc.expectedCmd)
			}

			if !reflect.DeepEqual(params, expectedParams) {
				t.Errorf("%s parameters are not expected, got %s, expect %s ", k, params, expectedParams)
			}

			// Check for adapter volume
			if tc.hasAdapters {
				var actualSecrets []string
				for _, secret := range statefulset.Spec.Template.Spec.ImagePullSecrets {
					actualSecrets = append(actualSecrets, secret.Name)
				}

				if !reflect.DeepEqual(expectedSecrets, actualSecrets) {
					t.Errorf("%s: ImagePullSecrets are not expected, got %v, expect %v", k, actualSecrets, expectedSecrets)
				}
				found := false

				for _, volume := range statefulset.Spec.Template.Spec.Volumes {
					if volume.Name == tc.expectedVolume {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s: expected adapter volume %s not found", k, tc.expectedVolume)
				}
			}
		})
	}
}

// guardCacheProvider is a mock cache.Provider that is always available and ready
// and injects a sentinel label + env var whenever its PodMutations is invoked.
// It declares (via cache.PodApplicabilityChecker) that it only applies to a
// workload that loads the model through the run:ai streamer, so tests can prove
// the preset pipeline honours provider-declared applicability.
type guardCacheProvider struct{ name string }

const (
	guardCacheLabelKey = "cache-guard/injected"
	guardCacheEnvName  = "CACHE_GUARD_INJECTED"
)

func (p *guardCacheProvider) Name() string { return p.name }

func (p *guardCacheProvider) IsAvailable(_ context.Context, _ string) (bool, error) {
	return true, nil
}

func (p *guardCacheProvider) IsReady(_ context.Context, _ string) (bool, string, error) {
	return true, "ready", nil
}

func (p *guardCacheProvider) AppliesTo(_ cache.CacheConcern, _ *v1beta1.Workspace, ss *appsv1.StatefulSet) bool {
	if ss == nil {
		return false
	}
	for _, c := range ss.Spec.Template.Spec.Containers {
		for _, arg := range append(append([]string{}, c.Command...), c.Args...) {
			if strings.Contains(arg, "runai_streamer") {
				return true
			}
		}
	}
	return false
}

func (p *guardCacheProvider) PodMutations(_ context.Context, _ cache.CacheConcern, _ *v1beta1.Workspace, _, _ string, _ map[string]string) (*cache.PodMutations, error) {
	return &cache.PodMutations{
		Labels:  map[string]string{guardCacheLabelKey: "true"},
		EnvVars: []corev1.EnvVar{{Name: guardCacheEnvName, Value: "true"}},
	}, nil
}

// TestGeneratePresetInference_CacheGatedOnStreaming is the regression guard for
// the "cache is a silent no-op" bug: a preset workspace that requests a cache but
// loads the model via the default HuggingFace download path (--load_format=auto,
// i.e. streaming disabled) must NOT receive any cache injection, since nothing in
// that pod consumes the cache provider's client. The guard provider is always
// available and would inject a sentinel label/env, but declares (via
// PodApplicabilityChecker) that it only applies to a run:ai streamer workload, so
// absence of the sentinel proves the framework honoured the provider's
// applicability decision. This runs in the standard unit-test suite, unlike a
// provider e2e which only runs when the relevant cache env vars are set on a GPU
// cluster.
func TestApplyPresetCacheMutations_CacheGatedOnStreaming(t *testing.T) {
	testutil.RegisterTestModel()
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	t.Setenv("PRESET_REGISTRY_NAME", "test-registry")
	t.Setenv("RELEASE_NAMESPACE", "kaito")

	provider := &guardCacheProvider{name: "cache-guard-preset"}
	cache.Register(provider)

	origGate := featuregates.FeatureGates[featuregates.FeatureFlagDistributedCache]
	featuregates.FeatureGates[featuregates.FeatureFlagDistributedCache] = true
	defer func() { featuregates.FeatureGates[featuregates.FeatureFlagDistributedCache] = origGate }()

	// Sanity: the guard provider really would inject if invoked, so that the
	// negative assertion below is meaningful rather than trivially true.
	m, err := provider.PodMutations(context.TODO(), cache.CacheConcernModelWeights, nil, "", "", nil)
	if err != nil || m == nil || m.Labels[guardCacheLabelKey] != "true" {
		t.Fatalf("guard provider is not hot: err=%v mutations=%+v", err, m)
	}

	mockClient := testutil.NewClient()
	mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
	mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)

	// Preset vLLM workspace with a cache requested but streaming disabled.
	workspace := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
	nodeCount := 1
	//nolint:staticcheck //SA1019: deprecated Resource.Count field
	workspace.Resource.Count = &nodeCount
	workspace.Status.WorkerNodes = []string{"test-node-1"}
	workspace.Inference.Adapters = nil
	workspace.Inference.Config = ""
	if workspace.Annotations == nil {
		workspace.Annotations = make(map[string]string)
	}
	workspace.Annotations[cache.ConfigAnnotation] = "cache-attachment"
	mockClient.CreateOrUpdateObjectInMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cache-attachment", Namespace: workspace.Namespace},
		Data: map[string]string{cache.ConfigKey: fmt.Sprintf(
			"modelWeights:\n  provider: %s\n  mode: Opportunistic\n", provider.name)},
	})

	estimator := &nodesestimator.NodeEstimator{}
	req, reqErr := nodesestimator.RequestFromWorkspace(t.Context(), workspace, mockClient)
	if reqErr != nil {
		t.Fatalf("failed to build estimate request: %v", reqErr)
	}
	nc, err := estimator.EstimateNodeCount(t.Context(), req, mockClient)
	if err != nil {
		t.Fatalf("failed to estimate node count: %v", err)
	}
	workspace.Status.TargetNodeCount = int32(nc)

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: workspace.Name, Namespace: workspace.Namespace},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.0.0.1"},
	}
	mockClient.CreateOrUpdateObjectInMap(svc)

	model := pkgmodel.KaitoModelRegister.MustGet("test-model")

	createdObject, err := GeneratePresetInference(context.TODO(), workspace, testutil.MockWorkspaceWithPresetHash, model, mockClient, nil)
	if err != nil {
		t.Fatalf("GeneratePresetInference returned error: %v", err)
	}
	ss := createdObject.Workload.(*appsv1.StatefulSet)
	if err := cache.ApplyPresetCacheMutations(context.TODO(), workspace, mockClient, model, ss); err != nil {
		t.Fatalf("ApplyPresetCacheMutations returned error: %v", err)
	}

	// The model loads via --load_format=auto (no runai_streamer), so no cache
	// mutations should have been wired: no sentinel label, no sentinel env var.
	if _, ok := ss.Spec.Template.Labels[guardCacheLabelKey]; ok {
		t.Errorf("expected no cache label when streaming is disabled, but found %q on pod template", guardCacheLabelKey)
	}
	for _, c := range ss.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == guardCacheEnvName {
				t.Errorf("expected no cache env var when streaming is disabled, but found %q in container %q", guardCacheEnvName, c.Name)
			}
		}
	}
}

// gateTestProvider is a mock cache.Provider that is always available, ready and
// applicable (it does not implement cache.PodApplicabilityChecker, so the
// framework treats it as unconditionally applicable). It injects a sentinel
// label whenever its PodMutations is invoked, letting tests isolate the caller
// side feature-gate decision from provider-declared applicability.
type gateTestProvider struct{ name string }

const gateCacheLabelKey = "cache-gate/injected"

func (p *gateTestProvider) Name() string { return p.name }

func (p *gateTestProvider) IsAvailable(_ context.Context, _ string) (bool, error) {
	return true, nil
}

func (p *gateTestProvider) IsReady(_ context.Context, _ string) (bool, string, error) {
	return true, "ready", nil
}

func (p *gateTestProvider) PodMutations(_ context.Context, _ cache.CacheConcern, _ *v1beta1.Workspace, _, _ string, _ map[string]string) (*cache.PodMutations, error) {
	return &cache.PodMutations{
		Labels: map[string]string{gateCacheLabelKey: "true"},
	}, nil
}

// TestGeneratePresetInference_CacheFeatureGate proves that the distributed-cache
// feature gate is honoured on the workspacereconciler/operator side (the caller)
// rather than inside the internal/cache library: with the gate enabled an
// unconditionally-applicable provider injects its sentinel; with the gate
// disabled the same provider must be skipped entirely.
func TestApplyPresetCacheMutations_CacheFeatureGate(t *testing.T) {
	testutil.RegisterTestModel()
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	t.Setenv("PRESET_REGISTRY_NAME", "test-registry")
	t.Setenv("RELEASE_NAMESPACE", "kaito")

	provider := &gateTestProvider{name: "cache-gate-preset"}
	cache.Register(provider)

	for _, tc := range []struct {
		name        string
		gateEnabled bool
		expectLabel bool
	}{
		{name: "gate enabled - injected", gateEnabled: true, expectLabel: true},
		{name: "gate disabled - skipped", gateEnabled: false, expectLabel: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origGate := featuregates.FeatureGates[featuregates.FeatureFlagDistributedCache]
			featuregates.FeatureGates[featuregates.FeatureFlagDistributedCache] = tc.gateEnabled
			defer func() { featuregates.FeatureGates[featuregates.FeatureFlagDistributedCache] = origGate }()

			mockClient := testutil.NewClient()
			mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
			mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)

			workspace := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
			nodeCount := 1
			//nolint:staticcheck //SA1019: deprecated Resource.Count field
			workspace.Resource.Count = &nodeCount
			workspace.Status.WorkerNodes = []string{"test-node-1"}
			workspace.Inference.Adapters = nil
			workspace.Inference.Config = ""
			if workspace.Annotations == nil {
				workspace.Annotations = make(map[string]string)
			}
			workspace.Annotations[cache.ConfigAnnotation] = "cache-attachment"
			mockClient.CreateOrUpdateObjectInMap(&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "cache-attachment", Namespace: workspace.Namespace},
				Data: map[string]string{cache.ConfigKey: fmt.Sprintf(
					"modelWeights:\n  provider: %s\n  mode: Opportunistic\n", provider.name)},
			})

			estimator := &nodesestimator.NodeEstimator{}
			req, reqErr := nodesestimator.RequestFromWorkspace(t.Context(), workspace, mockClient)
			if reqErr != nil {
				t.Fatalf("failed to build estimate request: %v", reqErr)
			}
			nc, err := estimator.EstimateNodeCount(t.Context(), req, mockClient)
			if err != nil {
				t.Fatalf("failed to estimate node count: %v", err)
			}
			workspace.Status.TargetNodeCount = int32(nc)

			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: workspace.Name, Namespace: workspace.Namespace},
				Spec:       corev1.ServiceSpec{ClusterIP: "10.0.0.1"},
			}
			mockClient.CreateOrUpdateObjectInMap(svc)

			model := pkgmodel.KaitoModelRegister.MustGet("test-model")

			createdObject, err := GeneratePresetInference(context.TODO(), workspace, testutil.MockWorkspaceWithPresetHash, model, mockClient, nil)
			if err != nil {
				t.Fatalf("GeneratePresetInference returned error: %v", err)
			}
			ss := createdObject.Workload.(*appsv1.StatefulSet)
			if tc.gateEnabled {
				if err := cache.ApplyPresetCacheMutations(context.TODO(), workspace, mockClient, model, ss); err != nil {
					t.Fatalf("ApplyPresetCacheMutations returned error: %v", err)
				}
			}

			_, gotLabel := ss.Spec.Template.Labels[gateCacheLabelKey]
			if gotLabel != tc.expectLabel {
				t.Errorf("cache label %q presence = %v, want %v (gateEnabled=%v)", gateCacheLabelKey, gotLabel, tc.expectLabel, tc.gateEnabled)
			}
		})
	}
}

func TestGetDistributedInferenceProbe(t *testing.T) {
	testcases := map[string]struct {
		probeType           probeType
		workspace           *v1beta1.Workspace
		initialDelaySeconds int32
		periodSeconds       int32
		timeoutSeconds      int32
		failureThreshold    int32
		vllmPort            int32
		expectedProbe       *corev1.Probe
	}{
		"Liveness": {
			probeType: probeTypeLiveness,
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "test-ns",
				},
			},
			initialDelaySeconds: 30,
			periodSeconds:       5,
			timeoutSeconds:      5,
			failureThreshold:    1,
			expectedProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					Exec: &corev1.ExecAction{
						Command: []string{"/bin/sh", "-c", "python3 /workspace/vllm/multi-node-health-check.py liveness --leader-address=test-workspace-0.test-workspace-headless.test-ns.svc.cluster.local --ray-port=6379"},
					},
				},
				InitialDelaySeconds:           30,
				PeriodSeconds:                 5,
				TimeoutSeconds:                5,
				TerminationGracePeriodSeconds: lo.ToPtr(int64(1)),
				FailureThreshold:              1,
			},
		},
		"Readiness": {
			probeType: probeTypeReadiness,
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "test-ns",
				},
			},
			initialDelaySeconds: 30,
			periodSeconds:       5,
			timeoutSeconds:      5,
			failureThreshold:    1,
			expectedProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					Exec: &corev1.ExecAction{
						Command: []string{"/bin/sh", "-c", "python3 /workspace/vllm/multi-node-health-check.py readiness --leader-address=test-workspace-0.test-workspace-headless.test-ns.svc.cluster.local --vllm-port=5000"},
					},
				},
				InitialDelaySeconds: 30,
				PeriodSeconds:       5,
				TimeoutSeconds:      5,
				FailureThreshold:    1,
			},
		},
		"Readiness with custom port": {
			probeType: probeTypeReadiness,
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "test-ns",
				},
			},
			initialDelaySeconds: 0,
			periodSeconds:       10,
			timeoutSeconds:      1,
			failureThreshold:    1,
			vllmPort:            portDecodeVLLM,
			expectedProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					Exec: &corev1.ExecAction{
						Command: []string{"/bin/sh", "-c", "python3 /workspace/vllm/multi-node-health-check.py readiness --leader-address=test-workspace-0.test-workspace-headless.test-ns.svc.cluster.local --vllm-port=5001"},
					},
				},
				InitialDelaySeconds: 0,
				PeriodSeconds:       10,
				TimeoutSeconds:      1,
				FailureThreshold:    1,
			},
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			actualProbe := getDistributedInferenceProbe(tc.probeType, tc.workspace, tc.initialDelaySeconds, tc.periodSeconds, tc.timeoutSeconds, tc.failureThreshold, tc.vllmPort)
			if actualProbe.Exec != nil && tc.expectedProbe.Exec != nil {
				if !reflect.DeepEqual(tc.expectedProbe.Exec.Command, actualProbe.Exec.Command) {
					t.Errorf("Exec command mismatch: expected %q, got %q", tc.expectedProbe.Exec.Command, actualProbe.Exec.Command)
				}
			}
			if actualProbe.HTTPGet != nil && tc.expectedProbe.HTTPGet != nil {
				if !reflect.DeepEqual(actualProbe.HTTPGet, tc.expectedProbe.HTTPGet) {
					t.Errorf("HTTPGet mismatch: expected %+v, got %+v", tc.expectedProbe.HTTPGet, actualProbe.HTTPGet)
				}
			}
		})
	}
}

func TestBuildDistributedStartupProbe(t *testing.T) {
	testcases := map[string]struct {
		timeout           time.Duration
		workspace         *v1beta1.Workspace
		expectedThreshold int32
		expectedPeriod    int32
	}{
		"30 minutes maps to 180 failures at 10s period": {
			timeout: 30 * time.Minute,
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "test-ws", Namespace: "test-ns"},
			},
			expectedThreshold: 180,
			expectedPeriod:    10,
		},
		"45 minutes maps to 270 failures at 10s period": {
			timeout: 45 * time.Minute,
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "test-ws", Namespace: "test-ns"},
			},
			expectedThreshold: 270,
			expectedPeriod:    10,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			probe := buildDistributedStartupProbe(tc.timeout, tc.workspace)
			if probe == nil {
				t.Fatal("expected non-nil probe")
			}
			if probe.FailureThreshold != tc.expectedThreshold {
				t.Errorf("FailureThreshold: expected %d, got %d", tc.expectedThreshold, probe.FailureThreshold)
			}
			if probe.PeriodSeconds != tc.expectedPeriod {
				t.Errorf("PeriodSeconds: expected %d, got %d", tc.expectedPeriod, probe.PeriodSeconds)
			}
			if probe.InitialDelaySeconds != 0 {
				t.Errorf("InitialDelaySeconds: expected 0, got %d", probe.InitialDelaySeconds)
			}
			if probe.Exec == nil {
				t.Error("expected Exec probe handler, got nil")
			}
			if probe.HTTPGet != nil {
				t.Error("expected no HTTPGet probe handler for distributed startup probe")
			}
		})
	}
}

func TestBuildStartupProbe(t *testing.T) {
	testcases := map[string]struct {
		timeout           time.Duration
		expectedThreshold int32
		expectedPeriod    int32
	}{
		"30 minutes maps to 180 failures at 10s period": {
			timeout:           30 * time.Minute,
			expectedThreshold: 180,
			expectedPeriod:    10,
		},
		"45 minutes maps to 270 failures at 10s period": {
			timeout:           45 * time.Minute,
			expectedThreshold: 270,
			expectedPeriod:    10,
		},
		"non-divisible timeout rounds up to cover full budget": {
			timeout:           30*time.Minute + 5*time.Second,
			expectedThreshold: 181,
			expectedPeriod:    10,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			probe := buildStartupProbe(tc.timeout)
			if probe == nil {
				t.Fatal("expected non-nil probe")
			}
			if probe.FailureThreshold != tc.expectedThreshold {
				t.Errorf("FailureThreshold: expected %d, got %d", tc.expectedThreshold, probe.FailureThreshold)
			}
			if probe.PeriodSeconds != tc.expectedPeriod {
				t.Errorf("PeriodSeconds: expected %d, got %d", tc.expectedPeriod, probe.PeriodSeconds)
			}
			if probe.InitialDelaySeconds != 0 {
				t.Errorf("InitialDelaySeconds: expected 0, got %d", probe.InitialDelaySeconds)
			}
			if probe.HTTPGet == nil {
				t.Error("expected HTTPGet probe handler")
			}
		})
	}
}

func TestGetGPUConfig(t *testing.T) {
	testutil.RegisterTestModel()

	testcases := map[string]struct {
		workspace                   *v1beta1.Workspace
		model                       string
		callMocks                   func(c *testutil.MockClient)
		disableNodeAutoProvisioning bool
		expectedConfig              *sku.GPUConfig
		expectedErr                 string
	}{
		"SKU path - get config from instanceType": {
			workspace: &v1beta1.Workspace{
				Resource: v1beta1.ResourceSpec{
					InstanceType:   "Standard_NC24ads_A100_v4",
					PreferredNodes: []string{},
					LabelSelector:  &metav1.LabelSelector{},
				},
			},
			model: "test-model",
			callMocks: func(c *testutil.MockClient) {
				// No need for mock expectations here
			},
			disableNodeAutoProvisioning: false,
			expectedConfig: &sku.GPUConfig{
				SKU:             "Standard_NC24ads_A100_v4",
				GPUCount:        1,
				GPUMem:          resource.MustParse("80Gi"),
				GPUModel:        "NVIDIA A100",
				NVMeDiskEnabled: true,
			},
			expectedErr: "",
		},
		"Node status path - get config from node": {
			workspace: &v1beta1.Workspace{
				Resource: v1beta1.ResourceSpec{
					InstanceType:   "unknown-instance-type",
					PreferredNodes: []string{},
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test-label-key": "test-label-value",
						},
					},
				},
				Status: v1beta1.WorkspaceStatus{
					WorkerNodes: []string{"gpu-node-1"},
				},
			},
			model: "test-model",
			callMocks: func(c *testutil.MockClient) {
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "gpu-node-1",
						// TODO: add nvidia.com labels for GPU product, count, and memory
						Labels: map[string]string{
							// TODO: use the variable names for nvidia.com labels instead of the string literals.
							nvidia.LabelGPUProduct: "NVIDIA-A10-24Q",
							nvidia.LabelGPUCount:   "2",
							nvidia.LabelGPUMemory:  "24512", // in MiB
							"test-label-key":       "test-label-value",
						},
					},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{
							{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				}

				c.On("List", mock.Anything, mock.IsType(&corev1.NodeList{}), mock.Anything).
					Run(func(args mock.Arguments) {
						nodeListArg := args.Get(1).(*corev1.NodeList)
						nodeListArg.Items = []corev1.Node{*node}
					}).Return(nil)
			},
			disableNodeAutoProvisioning: true,
			expectedConfig: &sku.GPUConfig{
				SKU:      "unknown",
				GPUCount: 2,
				GPUModel: "NVIDIA-A10-24Q",
			},
			expectedErr: "",
		},
		"Return error when node list fails": {
			workspace: &v1beta1.Workspace{
				Resource: v1beta1.ResourceSpec{
					InstanceType:   "unknown-instance-type",
					PreferredNodes: []string{},
					LabelSelector:  &metav1.LabelSelector{},
				},
				Status: v1beta1.WorkspaceStatus{
					WorkerNodes: []string{"gpu-node-1"},
				},
			},
			model: "test-model",
			callMocks: func(c *testutil.MockClient) {
				c.On("List", mock.Anything, mock.IsType(&corev1.NodeList{}), mock.Anything).Return(fmt.Errorf("internal server error"))
			},
			disableNodeAutoProvisioning: true,
			expectedConfig:              nil,
			expectedErr:                 "failed to list ready nodes: internal server error",
		},
		"Return error when SKU look up fails": {
			workspace: &v1beta1.Workspace{
				Resource: v1beta1.ResourceSpec{
					InstanceType:  "unknown-instance-type",
					LabelSelector: &metav1.LabelSelector{},
				},
				Status: v1beta1.WorkspaceStatus{
					WorkerNodes: []string{"gpu-node-1"},
				},
			},
			model: "test-model",
			callMocks: func(c *testutil.MockClient) {
			},
			disableNodeAutoProvisioning: false,
			expectedConfig:              nil,
			expectedErr:                 "invalid value: Unsupported SKU 'unknown-instance-type' for cloud provider: sku",
		},
	}

	for k, tc := range testcases {
		t.Run(k, func(t *testing.T) {
			originalFeatureGate := featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning]
			featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = tc.disableNodeAutoProvisioning
			defer func() {
				featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = originalFeatureGate
			}()

			t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)

			mockClient := testutil.NewClient()
			tc.callMocks(mockClient)

			model := pkgmodel.KaitoModelRegister.MustGet(tc.model)

			gctx := &builder.WorkspaceGeneratorContext{
				Ctx:        context.TODO(),
				Workspace:  tc.workspace,
				Model:      model,
				KubeClient: mockClient,
			}

			config, err := getGPUConfig(gctx)
			if tc.expectedErr == "" {
				if err != nil {
					t.Errorf("Expected no error but got error: '%v'", err)
					return
				}
			} else {
				if err == nil {
					t.Errorf("Expected error '%v' but got no error", tc.expectedErr)
				} else {
					if err.Error() != tc.expectedErr {
						t.Errorf("Expected error to be '%v', got '%v'", tc.expectedErr, err)
					}
				}

				return
			}

			// Check each field against expected values
			if tc.expectedConfig.SKU != "" && config.SKU != tc.expectedConfig.SKU {
				t.Errorf("Expected SKU %s, got %s", tc.expectedConfig.SKU, config.SKU)
			}

			// GPUCount should always be verified
			if config.GPUCount != tc.expectedConfig.GPUCount {
				t.Errorf("Expected GPUCount %d, got %d", tc.expectedConfig.GPUCount, config.GPUCount)
			}

			// Check GPUModel if expected
			if tc.expectedConfig.GPUModel != "" && config.GPUModel != tc.expectedConfig.GPUModel {
				t.Errorf("Expected GPUModel %s, got %s", tc.expectedConfig.GPUModel, config.GPUModel)
			}

			// Check GPUMemGB if expected
			if !tc.expectedConfig.GPUMem.IsZero() && tc.expectedConfig.GPUMem.Cmp(config.GPUMem) != 0 {
				t.Errorf("Expected GPUMemGB %s, got %s", tc.expectedConfig.GPUMem.String(), config.GPUMem.String())
			}

			// Check NVMeDiskEnabled if expected
			if tc.expectedConfig.NVMeDiskEnabled && !config.NVMeDiskEnabled {
				t.Errorf("Expected NVMeDiskEnabled to be true, got false")
			}
		})
	}
}
func TestSetAdapterPuller(t *testing.T) {
	testcases := map[string]struct {
		workspace       *v1beta1.Workspace
		spec            *corev1.PodSpec
		expectedVolumes []string
		expectedEnvVars []string
		expectError     bool
	}{
		"no adapters": {
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "default",
				},
				Inference: &v1beta1.InferenceSpec{
					Adapters: []v1beta1.AdapterSpec{}, // empty adapters
				},
			},
			spec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: "test-workspace",
					},
				},
			},
			expectedVolumes: []string{},
			expectedEnvVars: []string{},
			expectError:     false,
		},
		"single adapter": {
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "default",
				},
				Inference: &v1beta1.InferenceSpec{
					Adapters: []v1beta1.AdapterSpec{
						{
							Source: &v1beta1.DataSource{
								Name:  "adapter-1",
								Image: "test-registry/adapter:v1",
							},
							Strength: &ValidStrength,
						},
					},
				},
			},
			spec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: "test-workspace",
					},
				},
			},
			expectedVolumes: []string{"adapter-volume"},
			expectedEnvVars: []string{"adapter-1"},
			expectError:     false,
		},
		"multiple adapters": {
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "default",
				},
				Inference: &v1beta1.InferenceSpec{
					Adapters: []v1beta1.AdapterSpec{
						{
							Source: &v1beta1.DataSource{
								Name:  "adapter-1",
								Image: "test-registry/adapter1:v1",
							},
							Strength: &ValidStrength,
						},
						{
							Source: &v1beta1.DataSource{
								Name:  "adapter-2",
								Image: "test-registry/adapter2:v1",
							},
							Strength: &ValidStrength,
						},
					},
				},
			},
			spec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: "test-workspace",
					},
				},
			},
			expectedVolumes: []string{"adapter-volume"},
			expectedEnvVars: []string{"adapter-1", "adapter-2"},
			expectError:     false,
		},
		"adapters with image pull secrets": {
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "default",
				},
				Inference: &v1beta1.InferenceSpec{
					Adapters: []v1beta1.AdapterSpec{
						{
							Source: &v1beta1.DataSource{
								Name:             "adapter-1",
								Image:            "private-registry/adapter:v1",
								ImagePullSecrets: []string{"my-secret"},
							},
							Strength: &ValidStrength,
						},
					},
				},
			},
			spec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: "test-workspace",
					},
				},
			},
			expectedVolumes: []string{"adapter-volume", "docker-config-adapter-1-inference-adapter"},
			expectedEnvVars: []string{"adapter-1"},
			expectError:     false,
		},
		"multiple containers": {
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "default",
				},
				Inference: &v1beta1.InferenceSpec{
					Adapters: []v1beta1.AdapterSpec{
						{
							Source: &v1beta1.DataSource{
								Name:  "adapter-1",
								Image: "test-registry/adapter:v1",
							},
							Strength: &ValidStrength,
						},
					},
				},
			},
			spec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: "test-workspace",
					},
					{
						Name: "sidecar",
					},
				},
			},
			expectedVolumes: []string{"adapter-volume"},
			expectedEnvVars: []string{"adapter-1"},
			expectError:     false,
		},
		"single volume adapter": {
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "default",
				},
				Inference: &v1beta1.InferenceSpec{
					Adapters: []v1beta1.AdapterSpec{
						{
							Source: &v1beta1.DataSource{
								Name: "adapter-1",
								Volume: &corev1.VolumeSource{
									PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
										ClaimName: "test-pvc",
									},
								},
							},
							Strength: &ValidStrength,
						},
					},
				},
			},
			spec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: "test-workspace",
					},
				},
			},
			expectedVolumes: []string{"adapter-volume-adapter-1"},
			expectedEnvVars: []string{"adapter-1"},
			expectError:     false,
		},
		"mixed image and volume adapters": {
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "default",
				},
				Inference: &v1beta1.InferenceSpec{
					Adapters: []v1beta1.AdapterSpec{
						{
							Source: &v1beta1.DataSource{
								Name:  "adapter-img",
								Image: "test-registry/adapter:v1",
							},
							Strength: &ValidStrength,
						},
						{
							Source: &v1beta1.DataSource{
								Name: "adapter-vol",
								Volume: &corev1.VolumeSource{
									PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
										ClaimName: "test-pvc",
									},
								},
							},
							Strength: &ValidStrength,
						},
					},
				},
			},
			spec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: "test-workspace",
					},
				},
			},
			expectedVolumes: []string{"adapter-volume", "adapter-volume-adapter-vol"},
			expectedEnvVars: []string{"adapter-img", "adapter-vol"},
			expectError:     false,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			ctx := &builder.WorkspaceGeneratorContext{
				Ctx:       context.TODO(),
				Workspace: tc.workspace,
			}

			err := SetAdapterPuller(ctx, tc.spec)

			if tc.expectError && err == nil {
				t.Errorf("expected error but got nil")
			}
			if !tc.expectError && err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			// Check volumes
			actualVolumes := make([]string, 0)
			for _, volume := range tc.spec.Volumes {
				actualVolumes = append(actualVolumes, volume.Name)
			}
			if !reflect.DeepEqual(actualVolumes, tc.expectedVolumes) {
				t.Errorf("volumes mismatch: expected %v, got %v", tc.expectedVolumes, actualVolumes)
			}

			// Check volume mounts on the main container only (adapter volumes, not docker-config secret volumes)
			if len(tc.expectedVolumes) > 0 {
				var mainContainer *corev1.Container
				for i := range tc.spec.Containers {
					if tc.spec.Containers[i].Name == tc.workspace.Name {
						mainContainer = &tc.spec.Containers[i]
						break
					}
				}
				if mainContainer != nil {
					for _, expectedVol := range tc.expectedVolumes {
						if !strings.HasPrefix(expectedVol, "adapter-volume") {
							continue // docker-config volumes are only mounted on init containers
						}
						foundMount := false
						for _, mount := range mainContainer.VolumeMounts {
							if mount.Name == expectedVol {
								foundMount = true
								break
							}
						}
						if !foundMount {
							t.Errorf("volume mount %s not found in main container %s", expectedVol, mainContainer.Name)
						}
					}
				}
			}

			// Check environment variables on the main container only
			if len(tc.expectedEnvVars) > 0 {
				var mainContainer *corev1.Container
				for i := range tc.spec.Containers {
					if tc.spec.Containers[i].Name == tc.workspace.Name {
						mainContainer = &tc.spec.Containers[i]
						break
					}
				}
				if mainContainer != nil {
					for _, expectedVar := range tc.expectedEnvVars {
						found := false
						for _, env := range mainContainer.Env {
							if env.Name == expectedVar {
								found = true
								break
							}
						}
						if !found {
							t.Errorf("expected env var %s not found in main container %s", expectedVar, mainContainer.Name)
						}
					}
				}
			}

			// Check init containers: only image-based adapters should produce pullers
			hasImageAdapters := false
			for _, adapter := range tc.workspace.Inference.Adapters {
				if adapter.Source != nil && adapter.Source.Image != "" {
					hasImageAdapters = true
					break
				}
			}
			if hasImageAdapters {
				if len(tc.spec.InitContainers) == 0 {
					t.Errorf("expected init containers for image-based adapter pulling but found none")
				}
			}

			// Check that volume-based adapters do NOT produce init containers
			hasOnlyVolumeAdapters := len(tc.workspace.Inference.Adapters) > 0 && !hasImageAdapters
			if hasOnlyVolumeAdapters {
				if len(tc.spec.InitContainers) != 0 {
					t.Errorf("expected no init containers for volume-only adapters but found %d", len(tc.spec.InitContainers))
				}
			}
		})
	}
}

func TestDefaultTolerations(t *testing.T) {
	testcases := map[string]struct {
		cloudProvider string
		workspace     *v1beta1.Workspace
		expectSpot    bool
		expectGPU     bool
		expectCPU     bool
	}{
		"azure gpu workspace includes gpu and spot tolerations": {
			cloudProvider: consts.AzureCloudName,
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "test-workspace"},
			},
			expectSpot: true,
			expectGPU:  true,
			expectCPU:  false,
		},
		"azure cpu workspace keeps spot toleration": {
			cloudProvider: consts.AzureCloudName,
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "cpu-workspace"},
				Resource:   v1beta1.ResourceSpec{InstanceType: "Standard_D8s_v5"},
				Inference:  &v1beta1.InferenceSpec{Preset: &v1beta1.PresetSpec{PresetMeta: v1beta1.PresetMeta{Name: "test-model"}}},
			},
			expectSpot: true,
			expectGPU:  false,
			expectCPU:  true,
		},
		"aws excludes spot toleration": {
			cloudProvider: consts.AWSCloudName,
			workspace: &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "test-workspace"},
			},
			expectSpot: false,
			expectGPU:  true,
			expectCPU:  false,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CLOUD_PROVIDER", tc.cloudProvider)

			actual := defaultTolerations(env.WithEnv(context.Background(), &env.Env{CloudProvider: env.CloudProvider(tc.cloudProvider)}), tc.workspace)
			hasSpot := false
			hasGPU := false
			hasCPU := false
			for _, toleration := range actual {
				if toleration.Key == manifests.SpotInstanceKey && toleration.Value == manifests.SpotInstanceValue {
					hasSpot = true
				}
				if toleration.Key == nvidia.ResourceGPU || (toleration.Key == v1beta1.LabelSKU && toleration.Value == v1beta1.SKUGPU) {
					hasGPU = true
				}
				if toleration.Key == v1beta1.LabelSKU && toleration.Value == v1beta1.SKUCPU {
					hasCPU = true
				}
			}

			if hasSpot != tc.expectSpot {
				t.Fatalf("spot toleration presence = %v, want %v", hasSpot, tc.expectSpot)
			}
			if hasGPU != tc.expectGPU {
				t.Fatalf("gpu toleration presence = %v, want %v", hasGPU, tc.expectGPU)
			}
			if hasCPU != tc.expectCPU {
				t.Fatalf("cpu toleration presence = %v, want %v", hasCPU, tc.expectCPU)
			}
		})
	}
}

func TestApplyCPUDedicatedPlacement(t *testing.T) {
	cpuWS := &v1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-a", Namespace: "ns-a"}}
	cpuWS.Labels = map[string]string{v1beta1.WorkspaceCreatedByInferenceSetLabel: "iset-a"}
	cpuWS.Inference = &v1beta1.InferenceSpec{Preset: &v1beta1.PresetSpec{PresetMeta: v1beta1.PresetMeta{Name: "test-model"}}}
	cpuWS.Resource = v1beta1.ResourceSpec{InstanceType: "Standard_D16s_v6"}

	spec := &corev1.PodSpec{}
	applyExclusivePlacement(cpuWS, spec, iaccel.ForType(accelerator.TypeCPU))
	if spec.Affinity == nil || spec.Affinity.PodAntiAffinity == nil {
		t.Fatalf("expected pod anti-affinity to be configured")
	}
	terms := spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if len(terms) != 1 {
		t.Fatalf("expected 1 required pod anti-affinity term, got %d", len(terms))
	}
	if terms[0].TopologyKey != corev1.LabelHostname {
		t.Fatalf("topologyKey = %q, want %q", terms[0].TopologyKey, corev1.LabelHostname)
	}
	if got := terms[0].LabelSelector.MatchLabels[acceleratorcpu.LabelExclusiveWorkload]; got != "true" {
		t.Fatalf("CPU workload selector = %q, want true", got)
	}

	require.NotNil(t, terms[0].NamespaceSelector, "CPU exclusivity must span all namespaces")
	require.Empty(t, terms[0].NamespaceSelector.MatchLabels)
	standaloneSpec := &corev1.PodSpec{}
	applyExclusivePlacement(&v1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-b"}}, standaloneSpec, iaccel.ForType(accelerator.TypeCPU))
	if standaloneSpec.Affinity == nil || standaloneSpec.Affinity.PodAntiAffinity == nil {
		t.Fatalf("expected standalone cpu workspace to get pod anti-affinity")
	}
	if got := standaloneSpec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector.MatchLabels[acceleratorcpu.LabelExclusiveWorkload]; got != "true" {
		t.Fatalf("CPU workload selector = %q, want true", got)
	}
}

func TestDefaultCPUVLLMMaxModelLen(t *testing.T) {
	testcases := map[string]struct {
		params *pkgmodel.PresetParam
		want   int
	}{
		"nil params use default": {
			want: 2048,
		},
		"zero token limit uses default": {
			params: &pkgmodel.PresetParam{},
			want:   2048,
		},
		"smaller model token limit caps default": {
			params: &pkgmodel.PresetParam{ModelTokenLimit: 1024},
			want:   1024,
		},
		"larger model token limit keeps default": {
			params: &pkgmodel.PresetParam{ModelTokenLimit: 4096},
			want:   2048,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			if got := defaultCPUVLLMMaxModelLen(tc.params); got != tc.want {
				t.Fatalf("defaultCPUVLLMMaxModelLen() = %d, want %d", got, tc.want)
			}
		})
	}
}

func toParameterMap(in []string) map[string]string {
	ret := make(map[string]string)
	for _, eachToken := range in {
		for _, each := range strings.Split(eachToken, " ") {
			each = strings.TrimSpace(each)
			each = strings.Trim(each, ";")
			if len(each) == 0 {
				continue
			}
			r := strings.Split(each, "=")
			k := r[0]
			var v string
			if len(r) == 1 {
				v = ""
			} else {
				v = r[1]
			}
			ret[k] = v
		}
	}
	return ret
}

func TestV41ExtendsVLLMEngineReadyTimeout(t *testing.T) {
	params := &pkgmodel.PresetParam{
		Metadata: pkgmodel.Metadata{
			Architectures: []string{"DeepseekV41ForCausalLM"},
		},
	}
	var timeout string
	for _, variable := range buildMainContainerEnv(pkgmodel.RuntimeNameVLLM, params, nil, "", "") {
		if variable.Name == "VLLM_ENGINE_READY_TIMEOUT_S" {
			timeout = variable.Value
		}
	}
	if timeout != "3600" {
		t.Fatalf("VLLM_ENGINE_READY_TIMEOUT_S = %q, want 3600", timeout)
	}
}

func TestQwen4ExpKeepsPLEOnDeviceOnA100(t *testing.T) {
	for _, tc := range []struct {
		gpuModel     string
		wantFlag     bool
		architecture string
	}{
		{gpuModel: "NVIDIA A100", wantFlag: true, architecture: "Qwen4ExpForConditionalGeneration"},
		{gpuModel: "A100-SXM4-80GB", wantFlag: true, architecture: "Qwen4ExpForCausalLM"},
		{gpuModel: "NVIDIA H100", wantFlag: false, architecture: "Qwen4ExpForConditionalGeneration"},
	} {
		t.Run(tc.gpuModel, func(t *testing.T) {
			params := &pkgmodel.PresetParam{
				Metadata: pkgmodel.Metadata{Architectures: []string{tc.architecture}},
			}
			gpuConfig := &sku.GPUConfig{GPUModel: tc.gpuModel}
			applyGeneratorRuntimeOverrides(params, gpuConfig)
			value, ok := params.VLLM.ModelRunParams["engram-config"]
			if tc.wantFlag {
				if !ok || value != `'{"cpu_offload":false}'` {
					t.Fatalf("engram-config = %q (set=%v), want '{\"cpu_offload\":false}'", value, ok)
				}
			} else if ok {
				t.Fatalf("unexpected engram-config = %q", value)
			}

			// The env var was removed from vLLM; the run param above replaces it.
			for _, variable := range buildMainContainerEnv(pkgmodel.RuntimeNameVLLM, params, gpuConfig, "", "") {
				if variable.Name == "VLLM_PLE_CPU_OFFLOAD" {
					t.Fatalf("unexpected VLLM_PLE_CPU_OFFLOAD env var")
				}
			}
		})
	}
}

func TestApplyGeneratorRuntimeOverrides(t *testing.T) {
	for _, tc := range []struct {
		name          string
		modelName     string
		architectures []string
		gpuModel      string
		runParams     map[string]string
		want          map[string]string
	}{
		{
			name:          "H100 Qwen uses FP8 indexer",
			architectures: []string{"Qwen4ExpForConditionalGeneration"},
			gpuModel:      "NVIDIA H100",
			want: map[string]string{
				"gpu-memory-utilization":            "0.92",
				"attention-config.indexer_kv_dtype": "fp8",
			},
		},
		{
			name:          "BYO A100 uses BF16 and keeps Engram on-device",
			architectures: []string{"Qwen4ExpForConditionalGeneration"},
			gpuModel:      "A100-SXM4-80GB",
			want: map[string]string{
				"gpu-memory-utilization":            "0.92",
				"attention-config.indexer_kv_dtype": "bf16",
				"engram-config":                     `'{"cpu_offload":false}'`,
			},
		},
		{
			name:          "Engram arch default preserved off A100",
			architectures: []string{"DeepseekV41ForCausalLM"},
			gpuModel:      "NVIDIA H100",
			runParams:     map[string]string{"engram-config": `'{"cpu_offload":true}'`},
			want: map[string]string{
				"gpu-memory-utilization": "0.92",
				"engram-config":          `'{"cpu_offload":true}'`,
			},
		},
		{
			name:      "A10 applies memory and graph policies",
			modelName: "nvidia-nemotron-nano-9b-v2",
			gpuModel:  "NVIDIA-A10",
			want: map[string]string{
				"gpu-memory-utilization":            "0.82",
				"compilation-config.cudagraph_mode": "FULL_DECODE_ONLY",
			},
		},
		{
			name:      "global model graph policy applies",
			modelName: "deepseek-v4-flash-0731",
			gpuModel:  "NVIDIA H100",
			want: map[string]string{
				"gpu-memory-utilization":            "0.92",
				"compilation-config.cudagraph_mode": "NONE",
			},
		},
		{
			name:      "A100 selects Marlin",
			modelName: "mistral-medium-3.5-128b",
			gpuModel:  "NVIDIA A100",
			want: map[string]string{
				"gpu-memory-utilization": "0.92",
				"linear-backend":         "marlin",
			},
		},
		{
			name:      "explicit graph and backend overrides win",
			modelName: "mistral-medium-3.5-128b",
			gpuModel:  "NVIDIA A100",
			runParams: map[string]string{
				"compilation-config.cudagraph_mode": "PIECEWISE",
				"linear-backend":                    "torch",
			},
			want: map[string]string{
				"gpu-memory-utilization":            "0.92",
				"compilation-config.cudagraph_mode": "PIECEWISE",
				"linear-backend":                    "torch",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := &pkgmodel.PresetParam{
				Metadata: pkgmodel.Metadata{Architectures: tc.architectures},
				RuntimeParam: pkgmodel.RuntimeParam{VLLM: pkgmodel.VLLMParam{
					ModelName:      tc.modelName,
					ModelRunParams: tc.runParams,
				}},
			}
			applyGeneratorRuntimeOverrides(params, &sku.GPUConfig{GPUModel: tc.gpuModel})
			if !reflect.DeepEqual(params.VLLM.ModelRunParams, tc.want) {
				t.Fatalf("runtime overrides = %#v, want %#v", params.VLLM.ModelRunParams, tc.want)
			}
		})
	}

	applyGeneratorRuntimeOverrides(nil, &sku.GPUConfig{GPUModel: "NVIDIA H100"})
	applyGeneratorRuntimeOverrides(&pkgmodel.PresetParam{}, nil)
}

func TestApplyInferenceRoleEnv(t *testing.T) {
	tests := []struct {
		name          string
		labels        map[string]string
		expectEnvSet  bool
		expectedValue string
	}{
		{
			name:         "no label - no env set",
			labels:       map[string]string{},
			expectEnvSet: false,
		},
		{
			name:         "invalid role - no env set",
			labels:       map[string]string{v1beta1.LabelInferenceRole: "invalid"},
			expectEnvSet: false,
		},
		{
			name:          "prefill role - env set",
			labels:        map[string]string{v1beta1.LabelInferenceRole: string(kaitov1alpha1.MultiRoleInferenceRolePrefill)},
			expectEnvSet:  true,
			expectedValue: string(kaitov1alpha1.MultiRoleInferenceRolePrefill),
		},
		{
			name:          "decode role - env set",
			labels:        map[string]string{v1beta1.LabelInferenceRole: string(kaitov1alpha1.MultiRoleInferenceRoleDecode)},
			expectEnvSet:  true,
			expectedValue: string(kaitov1alpha1.MultiRoleInferenceRoleDecode),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := &corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "test-workspace"},
				},
			}
			applyInferenceRoleEnv(tc.labels, "test-workspace", spec)

			found := false
			foundNIXL := false
			for _, e := range spec.Containers[0].Env {
				if e.Name == inferenceRoleEnvName {
					found = true
					if e.Value != tc.expectedValue {
						t.Errorf("expected value %q, got %q", tc.expectedValue, e.Value)
					}
				}
				if e.Name == "VLLM_NIXL_SIDE_CHANNEL_HOST" {
					foundNIXL = true
					if e.ValueFrom == nil || e.ValueFrom.FieldRef == nil || e.ValueFrom.FieldRef.FieldPath != "status.podIP" {
						t.Error("VLLM_NIXL_SIDE_CHANNEL_HOST should use fieldRef status.podIP")
					}
				}
			}
			if tc.expectEnvSet && !found {
				t.Error("expected KAITO_INFERENCE_ROLE to be set")
			}
			if !tc.expectEnvSet && found {
				t.Error("KAITO_INFERENCE_ROLE should not be set")
			}
			if tc.expectEnvSet && !foundNIXL {
				t.Error("expected VLLM_NIXL_SIDE_CHANNEL_HOST to be set")
			}
			if !tc.expectEnvSet && foundNIXL {
				t.Error("VLLM_NIXL_SIDE_CHANNEL_HOST should not be set")
			}
		})
	}
}

func TestInjectRoutingSidecar(t *testing.T) {
	tests := []struct {
		name          string
		labels        map[string]string
		expectSidecar bool
	}{
		{
			name:          "no label - no sidecar",
			labels:        map[string]string{},
			expectSidecar: false,
		},
		{
			name:          "prefill role - no sidecar",
			labels:        map[string]string{v1beta1.LabelInferenceRole: string(kaitov1alpha1.MultiRoleInferenceRolePrefill)},
			expectSidecar: false,
		},
		{
			name:          "decode role - sidecar injected",
			labels:        map[string]string{v1beta1.LabelInferenceRole: string(kaitov1alpha1.MultiRoleInferenceRoleDecode)},
			expectSidecar: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			workspace := &v1beta1.Workspace{}
			workspace.Labels = tc.labels

			spec := &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:    "vllm",
						Command: []string{"/bin/sh", "-c", "python3 /workspace/vllm/inference_api.py"},
						Ports: []corev1.ContainerPort{
							{ContainerPort: int32(manifests.PortInferenceServer), Name: "http", Protocol: corev1.ProtocolTCP},
						},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Port: intstr.FromInt32(int32(manifests.PortInferenceServer)),
									Path: "/health",
								},
							},
						},
						LivenessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Port: intstr.FromInt32(int32(manifests.PortInferenceServer)),
									Path: "/health",
								},
							},
						},
					},
				},
			}

			// Call production code
			shouldInject := needsRoutingSidecar(workspace)
			if shouldInject {
				injectRoutingSidecar(spec)
			}

			sidecarCount := 0
			for _, c := range spec.Containers {
				if c.Name == "llm-d-routing-sidecar" {
					sidecarCount++
				}
			}

			if tc.expectSidecar && sidecarCount == 0 {
				t.Error("expected routing sidecar to be present")
			}
			if !tc.expectSidecar && sidecarCount > 0 {
				t.Error("routing sidecar should not be present")
			}
			if sidecarCount > 1 {
				t.Errorf("found %d sidecar containers, expected at most 1", sidecarCount)
			}

			// Verify sidecar config for decode role
			if tc.expectSidecar {
				var sidecar *corev1.Container
				for i, c := range spec.Containers {
					if c.Name == "llm-d-routing-sidecar" {
						sidecar = &spec.Containers[i]
						break
					}
				}
				if sidecar == nil {
					t.Fatal("sidecar not found")
				}
				expectedImage := fmt.Sprintf("%s:%s", routingSidecarImage, routingSidecarTag)
				if sidecar.Image != expectedImage {
					t.Errorf("expected image %q, got %q", expectedImage, sidecar.Image)
				}
				if len(sidecar.Ports) != 1 || sidecar.Ports[0].ContainerPort != manifests.PortInferenceServer {
					t.Errorf("expected sidecar port %d, got %v", manifests.PortInferenceServer, sidecar.Ports)
				}
				expectedArgs := []string{
					fmt.Sprintf("--port=%d", manifests.PortInferenceServer),
					fmt.Sprintf("--vllm-port=%d", portDecodeVLLM),
					"--secure-proxy=false",
				}
				if len(sidecar.Args) != len(expectedArgs) {
					t.Errorf("expected %d args, got %d: %v", len(expectedArgs), len(sidecar.Args), sidecar.Args)
				} else {
					for i, expected := range expectedArgs {
						if sidecar.Args[i] != expected {
							t.Errorf("expected arg[%d] %q, got %q", i, expected, sidecar.Args[i])
						}
					}
				}
				// BACKEND_URL should NOT be present
				for _, env := range sidecar.Env {
					if env.Name == "BACKEND_URL" {
						t.Error("BACKEND_URL env should not be present on sidecar")
					}
				}

				// injectRoutingSidecar now only changes the port declaration and adds
				// the sidecar. Command --port and probe ports are set upstream via
				// RuntimeContext.InferencePort.
				main := spec.Containers[0]
				hasDecodePort := false
				for _, p := range main.Ports {
					if p.ContainerPort == portDecodeVLLM {
						hasDecodePort = true
					}
				}
				if !hasDecodePort {
					t.Errorf("main container should have containerPort %d", portDecodeVLLM)
				}
			}
		})
	}
}

func TestInjectLMCacheSidecar(t *testing.T) {
	spec := &corev1.PodSpec{
		Containers: []corev1.Container{{
			Name:    "workspace",
			Image:   GetBaseImageName(image.BaseImage("base")),
			Command: []string{"/bin/sh", "-c", "python3 /workspace/vllm/inference_api.py --tensor-parallel-size=2"},
			VolumeMounts: []corev1.VolumeMount{{
				Name: "config-volume", MountPath: manifests.DefaultConfigMapMountPath,
			}},
		}},
	}

	injectLMCacheSidecar(spec, "workspace", "2", iaccel.ForType(accelerator.TypeNVIDIA).SharedDeviceEnv())

	assert.Nil(t, spec.RuntimeClassName)
	require.Len(t, spec.InitContainers, 1)
	sidecar := spec.InitContainers[0]
	assert.Equal(t, lmCacheSidecarName, sidecar.Name)
	assert.Equal(t, GetBaseImageName(image.BaseImage("base")), sidecar.Image)
	require.NotNil(t, sidecar.RestartPolicy)
	assert.Equal(t, corev1.ContainerRestartPolicyAlways, *sidecar.RestartPolicy)
	assert.Empty(t, sidecar.Resources.Requests)
	assert.Contains(t, sidecar.Env, corev1.EnvVar{Name: "NVIDIA_VISIBLE_DEVICES", Value: "all"})
	assert.Contains(t, sidecar.Env, corev1.EnvVar{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "compute,utility"})
	assert.Contains(t, sidecar.Args, "--isolated-ipc")
	assert.Contains(t, sidecar.Args, "--tensor-parallel-size=2")
	assert.Contains(t, sidecar.Args, "--config-file=/mnt/config/inference_config.yaml")
	assert.Empty(t, sidecar.Ports)
	require.NotNil(t, sidecar.StartupProbe.Exec)
	assert.Contains(t, sidecar.StartupProbe.Exec.Command, "--server-health-check")
	assert.EqualValues(t, lmCacheProbeTimeoutSeconds, sidecar.StartupProbe.TimeoutSeconds)
	require.NotNil(t, sidecar.ReadinessProbe.Exec)
	assert.Contains(t, sidecar.ReadinessProbe.Exec.Command, "--server-health-check")
	assert.EqualValues(t, lmCacheProbeTimeoutSeconds, sidecar.ReadinessProbe.TimeoutSeconds)
	require.NotNil(t, sidecar.LivenessProbe)
	require.NotNil(t, sidecar.LivenessProbe.Exec)
	assert.Contains(t, sidecar.LivenessProbe.Exec.Command, "--server-health-check")
	assert.EqualValues(t, 10, sidecar.LivenessProbe.PeriodSeconds)
	assert.EqualValues(t, lmCacheProbeTimeoutSeconds, sidecar.LivenessProbe.TimeoutSeconds)
	assert.EqualValues(t, 3, sidecar.LivenessProbe.FailureThreshold)

	main := spec.Containers[0]
	assert.Contains(t, main.Env, corev1.EnvVar{Name: lmCacheDeploymentModeEnvName, Value: lmCacheDeploymentModeSidecar})
	require.NotNil(t, main.LivenessProbe.Exec)
	assert.Contains(t, main.LivenessProbe.Exec.Command, "--health-check")
	assert.EqualValues(t, lmCacheProbeTimeoutSeconds, main.LivenessProbe.TimeoutSeconds)
}

func TestLMCacheWorkloadEligibility(t *testing.T) {
	workspace := &v1beta1.Workspace{}
	runParams := map[string]string{"tensor-parallel-size": "1"}

	eligible, reason := isLMCacheWorkloadEligible(workspace, pkgmodel.RuntimeNameVLLM, runParams)
	assert.True(t, eligible, reason)

	runParams["kaito-kv-cache-cpu-memory-utilization"] = "0.5"
	eligible, reason = isLMCacheWorkloadEligible(workspace, pkgmodel.RuntimeNameVLLM, runParams)
	assert.True(t, eligible, reason)

	runParams["kaito-kv-cache-cpu-memory-utilization"] = "0"
	eligible, reason = isLMCacheWorkloadEligible(workspace, pkgmodel.RuntimeNameVLLM, runParams)
	assert.False(t, eligible)
	assert.Equal(t, "CPU KV offload is disabled", reason)
	delete(runParams, "kaito-kv-cache-cpu-memory-utilization")

	runParams["kv-transfer-config"] = `{"kv_connector":"Custom"}`
	eligible, reason = isLMCacheWorkloadEligible(workspace, pkgmodel.RuntimeNameVLLM, runParams)
	assert.False(t, eligible)
	assert.Equal(t, "custom KV connector configuration owns its server lifecycle", reason)
	delete(runParams, "kv-transfer-config")

	runParams["data-parallel-size"] = "2"
	eligible, reason = isLMCacheWorkloadEligible(workspace, pkgmodel.RuntimeNameVLLM, runParams)
	assert.False(t, eligible)
	assert.Equal(t, "data parallelism is unsupported", reason)
	delete(runParams, "data-parallel-size")

	runParams["pipeline-parallel-size"] = "2"
	eligible, reason = isLMCacheWorkloadEligible(workspace, pkgmodel.RuntimeNameVLLM, runParams)
	assert.False(t, eligible)
	assert.Equal(t, "multi-node pipeline parallelism is unsupported", reason)
	delete(runParams, "pipeline-parallel-size")

	workspace.Resource.Partition = &v1beta1.PartitionSpec{Mode: v1beta1.PartitionModeMIG}
	eligible, reason = isLMCacheWorkloadEligible(workspace, pkgmodel.RuntimeNameVLLM, runParams)
	assert.False(t, eligible)
	assert.Equal(t, "MIG is unsupported", reason)
}

func TestConfigureLMCacheSidecarReturnsConfigErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configData string
		getErr     error
		wantErr    string
	}{
		{
			name:    "ConfigMap read failure",
			getErr:  fmt.Errorf("temporary API failure"),
			wantErr: "get inference config ConfigMap test-ns/test-config: temporary API failure",
		},
		{
			name:       "invalid inference config",
			configData: "vllm: [",
			wantErr:    "parse inference config ConfigMap test-ns/test-config",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockClient := testutil.NewClient()
			mockClient.On("Get", mock.Anything, mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).
				Return(tc.getErr)
			if tc.getErr == nil {
				mockClient.CreateOrUpdateObjectInMap(&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "test-config", Namespace: "test-ns"},
					Data:       map[string]string{inferenceConfigKey: tc.configData},
				})
			}

			workspace := &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "workspace", Namespace: "test-ns"},
				Inference:  &v1beta1.InferenceSpec{Config: "test-config"},
			}
			spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "workspace"}}}
			modifier := ConfigureLMCacheSidecar(&lmCacheResolvedConfig{
				runtimeName: pkgmodel.RuntimeNameVLLM,
				runParams:   map[string]string{"tensor-parallel-size": "1"},
				driver:      iaccel.ForType(accelerator.TypeNVIDIA),
			})

			err := modifier(&builder.WorkspaceGeneratorContext{
				Ctx:        t.Context(),
				KubeClient: mockClient,
				Workspace:  workspace,
			}, spec)

			assert.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, spec.InitContainers)
		})
	}
}

// fakeNodeProvisioner is a minimal NodeProvisioner used to drive
// SetProvisionerNodeSelector tests. Only BuildNodeSelector is exercised.
type fakeNodeProvisioner struct {
	reqs []corev1.NodeSelectorRequirement
}

func (f *fakeNodeProvisioner) Name() string                  { return "fake" }
func (f *fakeNodeProvisioner) Start(_ context.Context) error { return nil }
func (f *fakeNodeProvisioner) ProvisionNodes(_ context.Context, _ *v1beta1.Workspace) error {
	return nil
}
func (f *fakeNodeProvisioner) DeleteNodes(_ context.Context, _ *v1beta1.Workspace) error { return nil }
func (f *fakeNodeProvisioner) EnsureNodesReady(_ context.Context, _ *v1beta1.Workspace) (bool, bool, error) {
	return true, false, nil
}
func (f *fakeNodeProvisioner) EnableDriftRemediation(_ context.Context, _, _ string) error {
	return nil
}
func (f *fakeNodeProvisioner) DisableDriftRemediation(_ context.Context, _, _ string) error {
	return nil
}
func (f *fakeNodeProvisioner) CollectNodeStatusInfo(_ context.Context, _ *v1beta1.Workspace) ([]metav1.Condition, error) {
	return nil, nil
}
func (f *fakeNodeProvisioner) BuildNodeSelector(_ context.Context, _ *v1beta1.Workspace) []corev1.NodeSelectorRequirement {
	return f.reqs
}

func TestSetProvisionerNodeSelector(t *testing.T) {
	wsReqs := []corev1.NodeSelectorRequirement{
		{
			Key:      v1beta1.LabelWorkspaceName,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{"ws-a"},
		},
		{
			Key:      v1beta1.LabelWorkspaceNamespace,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{"ns-a"},
		},
	}

	existingReq := corev1.NodeSelectorRequirement{
		Key:      "topology.kubernetes.io/zone",
		Operator: corev1.NodeSelectorOpIn,
		Values:   []string{"zone-1"},
	}

	testcases := map[string]struct {
		provisioner    *fakeNodeProvisioner
		initialSpec    *corev1.PodSpec
		expectAffinity bool
		expectReqs     []corev1.NodeSelectorRequirement
	}{
		"nil provisioner is a no-op": {
			provisioner:    nil,
			initialSpec:    &corev1.PodSpec{},
			expectAffinity: false,
		},
		"empty requirements is a no-op": {
			provisioner:    &fakeNodeProvisioner{reqs: nil},
			initialSpec:    &corev1.PodSpec{},
			expectAffinity: false,
		},
		"creates full affinity tree when spec has none": {
			provisioner:    &fakeNodeProvisioner{reqs: wsReqs},
			initialSpec:    &corev1.PodSpec{},
			expectAffinity: true,
			expectReqs:     wsReqs,
		},
		"creates NodeAffinity when spec has Affinity but no NodeAffinity": {
			provisioner:    &fakeNodeProvisioner{reqs: wsReqs},
			initialSpec:    &corev1.PodSpec{Affinity: &corev1.Affinity{}},
			expectAffinity: true,
			expectReqs:     wsReqs,
		},
		"appends to existing NodeSelectorTerms[0].MatchExpressions": {
			provisioner: &fakeNodeProvisioner{reqs: wsReqs},
			initialSpec: &corev1.PodSpec{
				Affinity: &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{
								{MatchExpressions: []corev1.NodeSelectorRequirement{existingReq}},
							},
						},
					},
				},
			},
			expectAffinity: true,
			expectReqs:     append([]corev1.NodeSelectorRequirement{existingReq}, wsReqs...),
		},
		"adds a term when NodeSelectorTerms is empty": {
			provisioner: &fakeNodeProvisioner{reqs: wsReqs},
			initialSpec: &corev1.PodSpec{
				Affinity: &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{},
					},
				},
			},
			expectAffinity: true,
			expectReqs:     wsReqs,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			ws := &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-a", Namespace: "ns-a"},
			}
			gctx := &builder.WorkspaceGeneratorContext{
				Ctx:       context.TODO(),
				Workspace: ws,
			}
			if tc.provisioner != nil {
				gctx.NodeProvisioner = tc.provisioner
			}

			if err := SetProvisionerNodeSelector(gctx, tc.initialSpec); err != nil {
				t.Fatalf("SetProvisionerNodeSelector returned error: %v", err)
			}

			if !tc.expectAffinity {
				if tc.initialSpec.Affinity != nil && tc.initialSpec.Affinity.NodeAffinity != nil &&
					tc.initialSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
					t.Fatalf("expected no node affinity, got %+v", tc.initialSpec.Affinity.NodeAffinity)
				}
				return
			}

			nodeSel := tc.initialSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			if nodeSel == nil || len(nodeSel.NodeSelectorTerms) == 0 {
				t.Fatalf("expected non-empty NodeSelectorTerms, got %+v", nodeSel)
			}
			got := nodeSel.NodeSelectorTerms[0].MatchExpressions
			if !reflect.DeepEqual(got, tc.expectReqs) {
				t.Errorf("MatchExpressions mismatch\n  got:  %+v\n  want: %+v", got, tc.expectReqs)
			}
		})
	}
}

// TestGeneratePresetInferenceNodeImageWeights verifies that when a workspace opts
// into loading model weights from a custom GPU node image via the
// kaito.sh/use-local-weights annotation, the generated StatefulSet:
//   - mounts the preset-derived weights host directory read-only and the default
//     CUDA toolkit host directory (for DeepGEMM models),
//   - points vLLM at the local weights path via --model (no HF download),
//   - does not add the default emptyDir weights volume or a model puller, and
//   - sets CUDA_HOME to the mounted toolkit path.
func TestGeneratePresetInferenceNodeImageWeights(t *testing.T) {
	testutil.RegisterTestModel()
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	t.Setenv("PRESET_REGISTRY_NAME", "test-registry")
	t.Setenv("RELEASE_NAMESPACE", "kaito")

	const cudaPath = defaultCudaHomePath

	mockClient := testutil.NewClient()
	mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
	mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)

	workspace := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
	nodeCount := 1
	//nolint:staticcheck //SA1019: deprecate Resource.Count field
	workspace.Resource.Count = &nodeCount
	workspace.Status.WorkerNodes = []string{"test-node-1"}
	workspace.Status.TargetNodeCount = 1
	workspace.Inference.Adapters = nil
	workspace.Inference.Config = ""
	workspace.Annotations = map[string]string{
		v1beta1.AnnotationUseLocalWeights: "true",
	}
	// Weights load from the preset-derived node directory
	// (LocalWeightsHostPathPrefix/<sanitized preset name>).
	weightsPath := v1beta1.GetLocalWeightsPath(workspace)

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: workspace.Name, Namespace: workspace.Namespace},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.0.0.1"},
	}
	mockClient.CreateOrUpdateObjectInMap(svc)

	model := pkgmodel.KaitoModelRegister.MustGet("test-deepgemm-model")

	result, err := GeneratePresetInference(context.TODO(), workspace, testutil.MockWorkspaceWithPresetHash, model, mockClient, nil)
	if err != nil {
		t.Fatalf("GeneratePresetInference returned error: %v", err)
	}

	ss := result.Workload.(*appsv1.StatefulSet)
	podSpec := ss.Spec.Template.Spec

	// hostPath volumes for weights and CUDA toolkit are present; the default
	// emptyDir model-weights-volume is not.
	volumesByName := map[string]corev1.Volume{}
	for _, v := range podSpec.Volumes {
		volumesByName[v.Name] = v
	}
	if v, ok := volumesByName["model-weights-hostpath"]; !ok {
		t.Errorf("expected model-weights-hostpath volume, got volumes %v", volumesByName)
	} else if v.HostPath == nil || v.HostPath.Path != weightsPath {
		t.Errorf("model-weights-hostpath volume hostPath = %v, want %s", v.HostPath, weightsPath)
	}
	if v, ok := volumesByName["cuda-toolkit-hostpath"]; !ok {
		t.Errorf("expected cuda-toolkit-hostpath volume, got volumes %v", volumesByName)
	} else if v.HostPath == nil || v.HostPath.Path != cudaPath {
		t.Errorf("cuda-toolkit-hostpath volume hostPath = %v, want %s", v.HostPath, cudaPath)
	}
	if _, ok := volumesByName["model-weights-volume"]; ok {
		t.Errorf("did not expect default emptyDir model-weights-volume when loading from node image")
	}

	// The main container mounts both host directories read-only and does not mount
	// the default weights path.
	container := podSpec.Containers[0]
	mountsByPath := map[string]corev1.VolumeMount{}
	for _, m := range container.VolumeMounts {
		mountsByPath[m.MountPath] = m
	}
	if m, ok := mountsByPath[weightsPath]; !ok || !m.ReadOnly {
		t.Errorf("expected read-only weights mount at %s, got %v", weightsPath, mountsByPath)
	}
	if m, ok := mountsByPath[cudaPath]; !ok || !m.ReadOnly {
		t.Errorf("expected read-only cuda mount at %s, got %v", cudaPath, mountsByPath)
	}
	if _, ok := mountsByPath[pkgmodel.DefaultWeightsVolumePath]; ok {
		t.Errorf("did not expect default weights mount at %s", pkgmodel.DefaultWeightsVolumePath)
	}

	// No prewarm init container: local weights load via the RunAI streamer, whose
	// concurrent reads make a page-cache prewarm pass unnecessary.
	for _, ic := range podSpec.InitContainers {
		if ic.Name == "model-weights-prewarm" {
			t.Errorf("did not expect model-weights-prewarm init container")
		}
	}

	// Command points --model at the local path, loads via runai_streamer, and has no
	// HF download flags.
	cmd := strings.Join(container.Command, " ")
	if !strings.Contains(cmd, "--model="+weightsPath) {
		t.Errorf("command should set --model=%s, got %s", weightsPath, cmd)
	}
	if !strings.Contains(cmd, "--load-format=runai_streamer") {
		t.Errorf("command should set --load-format=runai_streamer, got %s", cmd)
	}
	if strings.Contains(cmd, "download-dir") || strings.Contains(cmd, "code-revision") {
		t.Errorf("command should not contain download-dir/code-revision, got %s", cmd)
	}

	// CUDA_HOME is set to the mounted toolkit path.
	var cudaHome string
	for _, e := range container.Env {
		if e.Name == "CUDA_HOME" {
			cudaHome = e.Value
		}
	}
	if cudaHome != cudaPath {
		t.Errorf("CUDA_HOME = %q, want %q", cudaHome, cudaPath)
	}

	// KAITO_PROCESSOR points the benchmark's tokenizer resolution at the local
	// weights path.
	var processor string
	for _, e := range container.Env {
		if e.Name == "KAITO_PROCESSOR" {
			processor = e.Value
		}
	}
	if processor != weightsPath {
		t.Errorf("KAITO_PROCESSOR = %q, want %q", processor, weightsPath)
	}
}

// TestGeneratePresetInferenceCUDAToolkitProvisioner verifies that CUDA toolkit
// provisioning is gated on models that require runtime CUDA compilation: such a model gets a
// cuda-toolkit-provisioner init container and a read-write hostPath at the
// resolved toolkit path (the default baked path when no annotation is set), with
// CUDA_HOME pointing at that node path; a model that does not require the toolkit
// gets no CUDA toolkit at all.
func TestGeneratePresetInferenceCUDAToolkitProvisioner(t *testing.T) {
	testutil.RegisterTestModel()
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	t.Setenv("PRESET_REGISTRY_NAME", "test-registry")
	t.Setenv("RELEASE_NAMESPACE", "kaito")

	genPodSpec := func(t *testing.T, presetName string, annotations map[string]string) corev1.PodSpec {
		t.Helper()
		mockClient := testutil.NewClient()
		mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
		mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)

		workspace := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
		nodeCount := 1
		//nolint:staticcheck //SA1019: deprecate Resource.Count field
		workspace.Resource.Count = &nodeCount
		workspace.Status.WorkerNodes = []string{"test-node-1"}
		workspace.Status.TargetNodeCount = 1
		workspace.Inference.Adapters = nil
		workspace.Inference.Config = ""
		workspace.Annotations = annotations

		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: workspace.Name, Namespace: workspace.Namespace},
			Spec:       corev1.ServiceSpec{ClusterIP: "10.0.0.1"},
		}
		mockClient.CreateOrUpdateObjectInMap(svc)

		m := pkgmodel.KaitoModelRegister.MustGet(presetName)
		result2, err := GeneratePresetInference(context.TODO(), workspace, testutil.MockWorkspaceWithPresetHash, m, mockClient, nil)
		if err != nil {
			t.Fatalf("GeneratePresetInference returned error: %v", err)
		}
		return result2.Workload.(*appsv1.StatefulSet).Spec.Template.Spec
	}

	t.Run("DeepGEMM model without annotation uses the default baked path", func(t *testing.T) {
		const defaultPath = "/opt/kaito/cuda/129"
		podSpec := genPodSpec(t, "test-deepgemm-model", nil)

		var prov *corev1.Container
		for i := range podSpec.InitContainers {
			if podSpec.InitContainers[i].Name == "cuda-toolkit-provisioner" {
				prov = &podSpec.InitContainers[i]
			}
		}
		if prov == nil {
			t.Fatalf("expected cuda-toolkit-provisioner init container, got %v", podSpec.InitContainers)
		}
		// The toolkit path is passed as a positional arg (last element), not
		// interpolated into the script body, to avoid shell injection.
		if n := len(prov.Command); n < 4 || prov.Command[n-1] != defaultPath || strings.Contains(prov.Command[2], defaultPath) {
			t.Errorf("provisioner command should pass %s as a trailing positional arg, got %v", defaultPath, prov.Command)
		}
		// The provisioner mounts the hostPath read-write so it can install the toolkit.
		if len(prov.VolumeMounts) != 1 || prov.VolumeMounts[0].MountPath != defaultPath || prov.VolumeMounts[0].ReadOnly {
			t.Errorf("provisioner should mount the cuda hostPath read-write at %s, got %v", defaultPath, prov.VolumeMounts)
		}

		volumesByName := map[string]corev1.Volume{}
		for _, v := range podSpec.Volumes {
			volumesByName[v.Name] = v
		}
		if _, ok := volumesByName["cuda-toolkit-install"]; ok {
			t.Errorf("did not expect a cuda-toolkit-install emptyDir volume, got %v", volumesByName)
		}
		if v, ok := volumesByName["cuda-toolkit-hostpath"]; !ok || v.HostPath == nil || v.HostPath.Path != defaultPath {
			t.Errorf("expected cuda-toolkit-hostpath volume at %s, got %v", defaultPath, volumesByName)
		} else if v.HostPath.Type == nil || *v.HostPath.Type != corev1.HostPathDirectoryOrCreate {
			t.Errorf("cuda-toolkit-hostpath volume type = %v, want DirectoryOrCreate", v.HostPath.Type)
		}

		// The main container mounts the same hostPath read-only.
		for _, m := range podSpec.Containers[0].VolumeMounts {
			if m.Name == "cuda-toolkit-hostpath" && (m.MountPath != defaultPath || !m.ReadOnly) {
				t.Errorf("main container should mount cuda hostPath read-only at %s, got %v", defaultPath, m)
			}
		}

		var cudaHome string
		for _, e := range podSpec.Containers[0].Env {
			if e.Name == "CUDA_HOME" {
				cudaHome = e.Value
			}
		}
		if cudaHome != defaultPath {
			t.Errorf("CUDA_HOME = %q, want %q", cudaHome, defaultPath)
		}
	})

	t.Run("model without runtime CUDA compilation gets no CUDA toolkit", func(t *testing.T) {
		podSpec := genPodSpec(t, "test-model", nil)
		for _, ic := range podSpec.InitContainers {
			if ic.Name == "cuda-toolkit-provisioner" {
				t.Errorf("did not expect cuda-toolkit-provisioner for a model without runtime CUDA compilation")
			}
		}
		for _, e := range podSpec.Containers[0].Env {
			if e.Name == "CUDA_HOME" {
				t.Errorf("did not expect CUDA_HOME for a model without runtime CUDA compilation, got %q", e.Value)
			}
		}
	})

	t.Run("cpu preset path skips cuda toolkit provisioning even for deepgemm models", func(t *testing.T) {

		mockClient := testutil.NewClient()
		mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
		mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)

		workspace := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
		workspace.Resource.InstanceType = "Standard_D8s_v5"
		workspace.Status.WorkerNodes = []string{"test-node-1"}
		workspace.Status.TargetNodeCount = 1
		workspace.Inference.Preset.PresetMeta.Name = "test-deepgemm-model"
		workspace.Inference.Adapters = nil
		workspace.Inference.Config = ""

		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: workspace.Name, Namespace: workspace.Namespace},
			Spec:       corev1.ServiceSpec{ClusterIP: "10.0.0.1"},
		}
		mockClient.CreateOrUpdateObjectInMap(svc)

		m := pkgmodel.KaitoModelRegister.MustGet("test-deepgemm-model")
		result, err := GeneratePresetInference(context.TODO(), workspace, testutil.MockWorkspaceWithPresetHash, m, mockClient, nil)
		if err != nil {
			t.Fatalf("GeneratePresetInference returned error: %v", err)
		}
		podSpec := result.Workload.(*appsv1.StatefulSet).Spec.Template.Spec
		for _, ic := range podSpec.InitContainers {
			if ic.Name == "cuda-toolkit-provisioner" {
				t.Fatalf("did not expect cuda-toolkit-provisioner on cpu preset path")
			}
		}
		for _, e := range podSpec.Containers[0].Env {
			if e.Name == "CUDA_HOME" {
				t.Fatalf("did not expect CUDA_HOME on cpu preset path, got %q", e.Value)
			}
		}
	})
}

func TestPresetInferenceRuntimeImages(t *testing.T) {
	testutil.RegisterTestModel()
	for _, tc := range []struct {
		name, instanceType, runtime string
		wantCPU, wantError          bool
	}{
		{"cpu vllm", "Standard_D8s_v5", "vllm", true, false},
		{"cpu default runtime", "Standard_D8s_v5", "", true, false},
		{"cpu transformers rejected", "Standard_D8s_v5", "transformers", false, true},
		{"gpu transformers unchanged", "Standard_NC6s_v3", "transformers", false, false},
		{"gpu vllm unchanged", "Standard_NC6s_v3", "vllm", false, false},
		{"ARM does not select CPU image", "Standard_D16ps_v5", "vllm", false, false},
		{"label-only does not select CPU image", "", "vllm", false, false},
		{"unknown does not select CPU image", "unknown", "vllm", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
			ws.Resource.InstanceType = tc.instanceType
			ws.Annotations = map[string]string{v1beta1.AnnotationWorkspaceRuntime: tc.runtime}
			gotImage, err := GetDesiredInferenceImageName(context.Background(), ws)
			if tc.wantError {
				require.ErrorContains(t, err, "CPU preset inference supports only vllm")
				assert.Empty(t, gotImage)
				ws.Status.TargetNodeCount = 1
				_, err = GeneratePresetInference(context.Background(), ws, testutil.MockWorkspaceWithPresetHash, pkgmodel.KaitoModelRegister.MustGet("test-model"), nil, nil)
				require.ErrorContains(t, err, "CPU preset inference supports only vllm")
				return
			}
			require.NoError(t, err)
			want := GetBaseImageName(image.BaseImage("base"))
			if tc.wantCPU {
				want = getCPUVLLMImageName()
			}
			assert.Equal(t, want, gotImage)
		})
	}
}

// CPU inference must keep the native vLLM probes and must not depend on the
// GPU-only LMCache server, for declared CPU instance types.
func assertNoLMCacheSidecar(t *testing.T, spec *corev1.PodSpec) {
	t.Helper()
	for _, c := range spec.InitContainers {
		assert.NotEqual(t, lmCacheSidecarName, c.Name)
	}
	for _, v := range spec.Volumes {
		assert.NotEqual(t, lmCacheRuntimeVolumeName, v.Name)
	}
	for _, c := range spec.Containers {
		for _, e := range c.Env {
			assert.NotEqual(t, lmCacheDeploymentModeEnvName, e.Name)
		}
		for _, m := range c.VolumeMounts {
			assert.NotEqual(t, lmCacheRuntimeVolumeName, m.Name)
		}
	}
	require.NotEmpty(t, spec.Containers)
	main := spec.Containers[0]
	require.NotNil(t, main.LivenessProbe)
	require.NotNil(t, main.LivenessProbe.HTTPGet)
	assert.Equal(t, "/health", main.LivenessProbe.HTTPGet.Path)
	assert.Nil(t, main.LivenessProbe.Exec)
}

func TestGeneratePresetInference_VLLMCPUSkipsLMCache(t *testing.T) {
	testutil.RegisterTestModel()
	for _, runtimeName := range []string{"", "vllm"} {
		t.Run("runtime="+runtimeName, func(t *testing.T) {
			ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
			ws.Resource.InstanceType = "Standard_D16s_v6"
			ws.Status.TargetNodeCount = 1
			ws.Annotations = map[string]string{v1beta1.AnnotationWorkspaceRuntime: runtimeName}
			result, err := GeneratePresetInference(t.Context(), ws, testutil.MockWorkspaceWithPresetHash, pkgmodel.KaitoModelRegister.MustGet("test-model"), nil, nil)
			require.NoError(t, err)
			spec := &result.Workload.(*appsv1.StatefulSet).Spec.Template.Spec
			assert.Equal(t, getCPUVLLMImageName(), spec.Containers[0].Image)
			assertNoLMCacheSidecar(t, spec)
		})
	}
}

func TestConfigureLMCacheSidecarCPUAndGPU(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cpu    bool
		config string
	}{
		{name: "CPU defaults", cpu: true},
		{name: "CPU config cannot enable GPU sidecar", cpu: true, config: "custom-inference-config"},
		{name: "GPU retains sidecar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "workspace", Namespace: "default"},
				Inference:  &v1beta1.InferenceSpec{Config: tc.config},
			}
			spec := &corev1.PodSpec{Containers: []corev1.Container{{
				Name:          "workspace",
				LivenessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(5000)}}},
			}}}
			before := spec.DeepCopy()
			driver := iaccel.ForType(accelerator.TypeNVIDIA)
			if tc.cpu {
				driver = iaccel.ForType(accelerator.TypeCPU)
			}
			modifier := ConfigureLMCacheSidecar(&lmCacheResolvedConfig{
				runtimeName: pkgmodel.RuntimeNameVLLM,
				runParams:   map[string]string{"tensor-parallel-size": "1", "kaito-kv-cache-cpu-memory-utilization": "0.5"},
				driver:      driver,
			})
			// CPU must return before querying a user ConfigMap or modifying the pod.
			err := modifier(&builder.WorkspaceGeneratorContext{Ctx: t.Context(), Workspace: workspace}, spec)
			require.NoError(t, err)
			if tc.cpu {
				assert.Equal(t, before, spec)
				assertNoLMCacheSidecar(t, spec)
			} else {
				require.Len(t, spec.InitContainers, 1)
				assert.Equal(t, lmCacheSidecarName, spec.InitContainers[0].Name)
				assert.Contains(t, spec.Containers[0].Env, corev1.EnvVar{Name: lmCacheDeploymentModeEnvName, Value: lmCacheDeploymentModeSidecar})
				require.NotNil(t, spec.Containers[0].LivenessProbe.Exec)
				assert.Contains(t, spec.Containers[0].LivenessProbe.Exec.Command, "--health-check")
			}
		})
	}
}

func TestCPUPlacementPreservesNodeAffinity(t *testing.T) {
	ws := &v1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "cpu"}}
	for _, terms := range []int{0, 1, 2} {
		spec := &corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{}}}}
		for i := 0; i < terms; i++ {
			spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms = append(spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms, corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"cpu"}}}})
		}
		original := spec.DeepCopy()
		applyExclusivePlacement(ws, spec, iaccel.ForType(accelerator.TypeNVIDIA))
		require.Equal(t, original, spec, "GPU affinity must stay unchanged")
		applyExclusivePlacement(ws, spec, iaccel.ForType(accelerator.TypeCPU))
		require.Equal(t, original.Affinity.NodeAffinity, spec.Affinity.NodeAffinity, "CPU placement must not impose an architecture")
		require.Len(t, spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 1)
	}
}

// A generation captures its CPU/GPU target before building images, resources and
// probes. Changes after capture must not cause another resolution within that
// generation; a subsequent reconcile must still read the current inventory.
func TestGeneratePresetInference_CapturedTarget(t *testing.T) {
	testutil.RegisterTestModel()
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	t.Setenv("PRESET_REGISTRY_NAME", "test-registry")
	t.Setenv(image.BaseImageTagEnv, "0.0.1")
	t.Setenv(image.BaseCPUImageTagEnv, "0.0.1")
	oldNAP := featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning]
	t.Cleanup(func() {
		featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = oldNAP
	})
	featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = true
	for _, cpu := range []bool{true, false} {
		t.Run(fmt.Sprintf("CPU=%t", cpu), func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "target", Labels: map[string]string{"pool": "inference", corev1.LabelArchStable: "amd64"}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
			if !cpu {
				node.Labels[corev1.LabelInstanceTypeStable] = "Standard_NC6s_v3"
				node.Labels[nvidia.LabelGPUProduct] = "NVIDIA-V100"
				node.Labels[nvidia.LabelGPUCount] = "1"
				node.Labels[nvidia.LabelGPUMemory] = "16384"
			}
			inventoryAvailable := true
			reads := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				nl, ok := list.(*corev1.NodeList)
				if !ok {
					return c.List(ctx, list, opts...)
				}
				reads++
				if !inventoryAvailable {
					return fmt.Errorf("inventory changed after target capture")
				}
				nl.Items = []corev1.Node{node}
				return nil
			}}).Build()
			ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
			ws.Resource.InstanceType = ""
			if cpu {
				ws.Resource.InstanceType = "Standard_D16s_v6"
			}
			ws.Resource.LabelSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "inference"}}
			ws.Inference.Config = ""
			ws.Inference.Adapters = nil
			ws.Status.TargetNodeCount = 1
			gctx := &builder.WorkspaceGeneratorContext{Ctx: context.Background(), Workspace: ws, Model: pkgmodel.KaitoModelRegister.MustGet("test-model"), KubeClient: c}
			config, err := getGPUConfig(gctx)
			require.NoError(t, err)
			require.Equal(t, cpu, config == nil)
			readsAtCapture := reads
			inventoryAvailable = false
			spec := &corev1.PodSpec{}
			require.NoError(t, GenerateInferencePodSpec(config, 1, "", "", "", &lmCacheResolvedConfig{})(gctx, spec))
			require.Equal(t, readsAtCapture, reads, "pod generation must reuse the captured target")
			wantImage := GetBaseImageName(image.BaseImage("base"))
			wantTolerations := []corev1.Toleration{
				{Effect: corev1.TaintEffectNoSchedule, Operator: corev1.TolerationOpExists, Key: "nvidia.com/gpu"},
				{Effect: corev1.TaintEffectNoSchedule, Operator: corev1.TolerationOpEqual, Key: "sku", Value: "gpu"},
			}
			if cpu {
				wantImage = GetBaseImageName(image.BaseImage("base-cpu"))
				wantTolerations = []corev1.Toleration{
					{Effect: corev1.TaintEffectNoSchedule, Operator: corev1.TolerationOpEqual, Key: "sku", Value: "cpu"},
				}
			}
			wantTolerations = append(wantTolerations, corev1.Toleration{
				Effect: corev1.TaintEffectNoSchedule, Operator: corev1.TolerationOpEqual,
				Key: "kubernetes.azure.com/scalesetpriority", Value: "spot",
			})
			require.Equal(t, wantImage, spec.Containers[0].Image)
			_, hasGPU := spec.Containers[0].Resources.Limits[corev1.ResourceName("nvidia.com/gpu")]
			require.Equal(t, !cpu, hasGPU)
			require.NotNil(t, spec.Containers[0].ReadinessProbe.HTTPGet)
			require.Equal(t, wantTolerations, spec.Tolerations)
			_, err = getGPUConfig(gctx)
			if cpu {
				require.NoError(t, err)
				require.Zero(t, reads, "declared CPU requires no node lookup")
			} else {
				require.ErrorContains(t, err, "inventory changed", "a later GPU generation must resolve afresh")
			}
			inventoryAvailable = true
			readsBeforeGeneration := reads
			result, err := GeneratePresetInference(context.Background(), ws, "0", gctx.Model, c, nil)
			require.NoError(t, err)
			require.Equal(t, readsAtCapture, reads-readsBeforeGeneration, "image and tag selection must not add node lookups")
			expectedBaseImage := image.BaseImage("base")
			if cpu {
				expectedBaseImage = image.BaseImage("base-cpu")
			}
			require.Equal(t, expectedBaseImage, result.BaseImage)
			tag, err := GetBaseImageTag(result.BaseImage)
			require.NoError(t, err)
			require.Equal(t, expectedBaseImage.Tag, tag)
			complete := result.Workload.(*appsv1.StatefulSet).Spec.Template.Spec
			require.Equal(t, image.PresetImageName(result.BaseImage.Registry, result.BaseImage.Name, tag), complete.Containers[0].Image)
			require.Equal(t, spec.Containers[0].Image, complete.Containers[0].Image)
			require.Equal(t, spec.Containers[0].Resources, complete.Containers[0].Resources)
			require.Equal(t, spec.Containers[0].ReadinessProbe, complete.Containers[0].ReadinessProbe)
			require.Equal(t, spec.Tolerations, complete.Tolerations)
		})
	}
}

func TestCPUNodeExclusivityAcrossParentsAndNamespaces(t *testing.T) {
	for _, parent := range []string{"", "parent-a", "parent-b"} {
		for _, namespace := range []string{"first", "second"} {
			ws := &v1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Labels: map[string]string{v1beta1.WorkspaceCreatedByInferenceSetLabel: parent}}}
			pod := &corev1.PodTemplateSpec{}
			applyExclusivePlacement(ws, &pod.Spec, iaccel.ForType(accelerator.TypeCPU))
			require.Len(t, pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 1)
			term := pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0]
			require.Equal(t, corev1.LabelHostname, term.TopologyKey)
			require.NotNil(t, term.NamespaceSelector)
			nsSelector, err := metav1.LabelSelectorAsSelector(term.NamespaceSelector)
			require.NoError(t, err)
			require.True(t, nsSelector.Matches(labels.Set{"kubernetes.io/metadata.name": "other-namespace"}))
			selector, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
			require.NoError(t, err)
			require.True(t, selector.Matches(labels.Set{acceleratorcpu.LabelExclusiveWorkload: "true", v1beta1.WorkspaceCreatedByInferenceSetLabel: "different-parent"}))
			require.False(t, selector.Matches(labels.Set{acceleratorcpu.LabelExclusiveWorkload: "false"}))
		}
	}
}

// TestDeepSeekV41FlashDSparkCommandOnH100 builds the vLLM command KAITO renders
// for DeepSeek-V4.1-Flash-1017 with speculative decoding enabled on an 8x H100
// node and checks it matches the configuration validated there.
func TestDeepSeekV41FlashDSparkCommandOnH100(t *testing.T) {
	m, err := catalog.GetModelByNameWithToken(context.Background(), "deepseek-ai/DeepSeek-V4.1-Flash-1017", "")
	if err != nil {
		t.Fatalf("resolve model: %v", err)
	}
	gpuConfig := &sku.GPUConfig{SKU: "Standard_ND96isr_H100_v5", GPUCount: 8, GPUMem: resource.MustParse("640Gi"), GPUModel: "NVIDIA H100"}

	for _, tc := range []struct {
		name       string
		annotation string
		wantFlags  []string
		denyFlags  []string
	}{
		{
			name:       "enabled",
			annotation: "true",
			wantFlags: []string{
				`--speculative-config='{"draft_sample_method":"probabilistic","enable_adaptive_verification":true,"method":"dspark","num_speculative_tokens":5,"rejection_sample_method":"block"}'`,
				"--max-num-batched-tokens=4096",
				"--max-num-seqs=256",
				"--max-cudagraph-capture-size=1024",
				"--gpu-memory-utilization=0.92",
			},
		},
		{
			name:       "disabled",
			annotation: "false",
			denyFlags:  []string{"--speculative-config", "--max-num-seqs", "--max-num-batched-tokens", "--max-cudagraph-capture-size"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &v1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{
				Name:        "dsv41",
				Annotations: map[string]string{v1beta1.AnnotationEnableSpeculativeDecoding: tc.annotation},
			}}
			params := m.GetInferenceParameters().DeepCopy()
			if _, err := applySpeculativeDecoding(ws, pkgmodel.RuntimeNameVLLM, params, nil, false, gpuConfig, 1); err != nil {
				t.Fatalf("applySpeculativeDecoding: %v", err)
			}
			applyGeneratorRuntimeOverrides(params, gpuConfig)
			cmd := params.GetInferenceCommand(pkgmodel.RuntimeContext{
				RuntimeName: pkgmodel.RuntimeNameVLLM,
				GPUConfig:   gpuConfig,
				SKUNumGPUs:  gpuConfig.GPUCount,
				NumNodes:    1,
				MaxNumSeqs:  resolveMaxNumSeqs(ws.Name, params, gpuConfig, 1),
				MaxModelLen: pkgmodel.MaxModelLenAuto,
			})
			command := strings.Join(cmd, " ")
			for _, flag := range tc.wantFlags {
				if !strings.Contains(command, flag) {
					t.Errorf("command missing %s\n%s", flag, command)
				}
			}
			for _, flag := range tc.denyFlags {
				if strings.Contains(command, flag) {
					t.Errorf("command unexpectedly contains %s\n%s", flag, command)
				}
			}
		})
	}
}

func TestDeepSeekV41FlashDSparkEngramOffloadOverride(t *testing.T) {
	for _, tc := range []struct {
		name     string
		offload  bool
		decision SpecDecoDecision
	}{
		{"disabled", false, SpecDecoSkippedLowGPUMemory},
		{"enabled", true, SpecDecoInjected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "dsv41", Namespace: "default",
					Annotations: map[string]string{v1beta1.AnnotationEnableSpeculativeDecoding: "true"},
				},
				Inference: &v1beta1.InferenceSpec{Config: "engram-config"},
			}
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: ws.Inference.Config, Namespace: ws.Namespace},
				Data: map[string]string{
					pkgmodel.ConfigfileNameVLLM: fmt.Sprintf("vllm:\n  engram-config: '{\"cpu_offload\":%t}'\n", tc.offload),
				},
			}
			kubeClient := fake.NewClientBuilder().WithObjects(cm).Build()
			m, err := catalog.GetModelByName(t.Context(), "deepseek-ai/DeepSeek-V4.1-Flash-1017", ws.Inference.Config, "", ws.Namespace, kubeClient)
			require.NoError(t, err)
			params := m.GetInferenceParameters()
			gpuConfig := &sku.GPUConfig{GPUCount: 8, GPUMem: resource.MustParse("640Gi"), GPUModel: "NVIDIA H100"}
			decision, err := applySpeculativeDecoding(ws, pkgmodel.RuntimeNameVLLM, params, nil, false, gpuConfig, 1)
			require.NoError(t, err)
			assert.Equal(t, tc.decision, decision)
			_, injected := params.VLLM.ModelRunParams["speculative-config"]
			assert.Equal(t, tc.offload, injected)
		})
	}
}

func TestDeepSeekV41FlashDSparkRuntimeConfigOverrides(t *testing.T) {
	for _, tc := range []struct {
		name         string
		config       string
		wantAdaptive bool
		wantMode     string
	}{
		{"default", "vllm: {}\n", true, "FULL_DECODE_ONLY"},
		{"pipeline parallel override", "vllm:\n  pipeline-parallel-size: 2\n", false, "FULL_DECODE_ONLY"},
		{"eager execution", "vllm:\n  enforce-eager: true\n", false, "FULL_DECODE_ONLY"},
		{"no graphs", "vllm:\n  compilation-config.cudagraph_mode: NONE\n", false, "NONE"},
		{"piecewise graphs", "vllm:\n  compilation-config.cudagraph_mode: PIECEWISE\n", false, "PIECEWISE"},
		{"JSON graph config", "vllm:\n  compilation-config: '{\"cudagraph_mode\":\"NONE\"}'\n", false, "NONE"},
		{"full graphs", "vllm:\n  compilation-config.cudagraph_mode: FULL\n", true, "FULL"},
		{"full decode graphs", "vllm:\n  compilation-config.cudagraph_mode: FULL_DECODE_ONLY\n", true, "FULL_DECODE_ONLY"},
		{"mixed full graphs", "vllm:\n  compilation-config.cudagraph_mode: FULL_AND_PIECEWISE\n", true, "FULL_AND_PIECEWISE"},
		{"numeric JSON graph mode", "vllm:\n  compilation-config: '{\"cudagraph_mode\":0}'\n", false, "NONE"},
		{"dotted graph mode wins", "vllm:\n  compilation-config: '{\"cudagraph_mode\":\"NONE\"}'\n  compilation-config.cudagraph_mode: FULL\n", true, "FULL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "dsv41", Namespace: "default",
					Annotations: map[string]string{v1beta1.AnnotationEnableSpeculativeDecoding: "true"},
				},
				Inference: &v1beta1.InferenceSpec{Config: "runtime-config"},
			}
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: ws.Inference.Config, Namespace: ws.Namespace},
				Data:       map[string]string{pkgmodel.ConfigfileNameVLLM: tc.config},
			}
			kubeClient := fake.NewClientBuilder().WithObjects(cm).Build()
			m, err := catalog.GetModelByName(t.Context(), "deepseek-ai/DeepSeek-V4.1-Flash-1017", ws.Inference.Config, "", ws.Namespace, kubeClient)
			require.NoError(t, err)
			userConfig, err := loadUserSpeculativeConfig(t.Context(), kubeClient, ws)
			require.NoError(t, err)
			params := m.GetInferenceParameters()
			shared := params.SpeculativeDecoding
			gpuConfig := &sku.GPUConfig{GPUCount: 8, GPUMem: resource.MustParse("640Gi"), GPUModel: "NVIDIA H100"}
			decision, err := applySpeculativeDecoding(ws, pkgmodel.RuntimeNameVLLM, params, userConfig, false, gpuConfig, 1)
			require.NoError(t, err)
			assert.Equal(t, SpecDecoInjected, decision)
			assert.Equal(t, tc.wantAdaptive, strings.Contains(params.VLLM.ModelRunParams["speculative-config"], `"enable_adaptive_verification":true`))
			assert.True(t, shared.DSpark.EnableAdaptiveVerification, "the shared preset must not be mutated")
			applyGeneratorRuntimeOverrides(params, gpuConfig)
			assert.Equal(t, tc.wantMode, params.VLLM.ModelRunParams["compilation-config.cudagraph_mode"])
			command := strings.Join(params.GetInferenceCommand(pkgmodel.RuntimeContext{
				RuntimeName: pkgmodel.RuntimeNameVLLM,
				GPUConfig:   gpuConfig,
				SKUNumGPUs:  gpuConfig.GPUCount,
				NumNodes:    1,
				MaxModelLen: pkgmodel.MaxModelLenAuto,
			}), " ")
			assert.Contains(t, command, "--compilation-config.cudagraph_mode="+tc.wantMode)
			var after corev1.ConfigMap
			require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(cm), &after))
			assert.Equal(t, cm.Data, after.Data, "the user's settings must not be rewritten")
		})
	}
}

// TestGLM53RuntimeOverrides checks that the catalog's GLM-5.3 preset picks up
// its H100 memory utilization and graph mode for FlashMLA's sparse decode
// scratch, and that explicit inference config values still win.
func TestGLM53RuntimeOverrides(t *testing.T) {
	m, err := catalog.GetModelByNameWithToken(context.Background(), "zai-org/GLM-5.3", "")
	require.NoError(t, err)
	for _, tc := range []struct {
		gpuModel  string
		override  string
		want      string
		wantGraph string
	}{
		{gpuModel: "NVIDIA-H100-80GB-HBM3", want: "0.90", wantGraph: "FULL_DECODE_ONLY"},
		{gpuModel: "NVIDIA H100", override: "0.8", want: "0.8", wantGraph: "FULL_DECODE_ONLY"},
		{gpuModel: "NVIDIA A100", want: "0.92"},
	} {
		params := m.GetInferenceParameters()
		if tc.override != "" {
			params.VLLM.ModelRunParams["gpu-memory-utilization"] = tc.override
		}
		applyGeneratorRuntimeOverrides(params, &sku.GPUConfig{GPUCount: 8, GPUMem: resource.MustParse("640Gi"), GPUModel: tc.gpuModel})
		assert.Equal(t, tc.want, params.VLLM.ModelRunParams["gpu-memory-utilization"], tc.gpuModel)
		assert.Equal(t, tc.wantGraph, params.VLLM.ModelRunParams["compilation-config.cudagraph_mode"], tc.gpuModel)
	}
}

func TestDeepSeekV41FlashDSparkGPUMemoryUtilizationOverride(t *testing.T) {
	for _, tc := range []struct {
		name       string
		override   string
		wantValue  string
		wantDSpark bool
	}{
		{"default", "", "0.92", true},
		{"below threshold", "0.70", "0.7", false},
		{"quoted override", "'0.70'", "0.7", false},
		{"above threshold", "0.72", "0.72", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := "vllm: {}\n"
			if tc.override != "" {
				config = fmt.Sprintf("vllm:\n  gpu-memory-utilization: %s\n", tc.override)
			}
			ws := &v1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "dsv41", Namespace: "default",
					Annotations: map[string]string{v1beta1.AnnotationEnableSpeculativeDecoding: "true"},
				},
				Inference: &v1beta1.InferenceSpec{Config: "memory-config"},
			}
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: ws.Inference.Config, Namespace: ws.Namespace},
				Data:       map[string]string{pkgmodel.ConfigfileNameVLLM: config},
			}
			kubeClient := fake.NewClientBuilder().WithObjects(cm).Build()
			m, err := catalog.GetModelByName(t.Context(), "deepseek-ai/DeepSeek-V4.1-Flash-1017", ws.Inference.Config, "", ws.Namespace, kubeClient)
			require.NoError(t, err)
			params := m.GetInferenceParameters()
			gpuConfig := &sku.GPUConfig{GPUCount: 8, GPUMem: resource.MustParse("640Gi"), GPUModel: "NVIDIA H100"}
			decision, err := applySpeculativeDecoding(ws, pkgmodel.RuntimeNameVLLM, params, nil, false, gpuConfig, 1)
			require.NoError(t, err)
			if tc.wantDSpark {
				assert.Equal(t, SpecDecoInjected, decision)
			} else {
				assert.Equal(t, SpecDecoSkippedLowGPUMemory, decision)
			}
			_, injected := params.VLLM.ModelRunParams["speculative-config"]
			assert.Equal(t, tc.wantDSpark, injected)
			applyGeneratorRuntimeOverrides(params, gpuConfig)
			assert.Equal(t, tc.wantValue, params.VLLM.ModelRunParams["gpu-memory-utilization"])
		})
	}
}

// TestDeepSeekV4FlashDSparkCommandGatedByGPUMemory checks the vLLM command KAITO
// renders for DeepSeek-V4-Flash-0731 with speculative decoding enabled: on
// Standard_NC80adis_H100_v5 the weights leave too little GPU memory, so DSpark
// is not injected; on an 8x H100 node it is, with the recipe's config.
func TestDeepSeekV4FlashDSparkCommandGatedByGPUMemory(t *testing.T) {
	m, err := catalog.GetModelByNameWithToken(context.Background(), "deepseek-ai/DeepSeek-V4-Flash-0731", "")
	if err != nil {
		t.Fatalf("resolve model: %v", err)
	}
	specConfig := `--speculative-config='{"draft_sample_method":"probabilistic","method":"dspark","num_speculative_tokens":7}'`
	for _, tc := range []struct {
		name      string
		gpuConfig *sku.GPUConfig
		enabled   bool
		wantSpec  bool
	}{
		{
			name:      "NC80adis enabled: gated off",
			gpuConfig: &sku.GPUConfig{SKU: "Standard_NC80adis_H100_v5", GPUCount: 2, GPUMem: resource.MustParse("188Gi"), GPUModel: "NVIDIA H100"},
			enabled:   true,
		},
		{
			name:      "8x H100 enabled: injected",
			gpuConfig: &sku.GPUConfig{SKU: "Standard_ND96isr_H100_v5", GPUCount: 8, GPUMem: resource.MustParse("640Gi"), GPUModel: "NVIDIA H100"},
			enabled:   true,
			wantSpec:  true,
		},
		{
			name:      "8x H100 disabled",
			gpuConfig: &sku.GPUConfig{SKU: "Standard_ND96isr_H100_v5", GPUCount: 8, GPUMem: resource.MustParse("640Gi"), GPUModel: "NVIDIA H100"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &v1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{
				Name:        "dsv4",
				Annotations: map[string]string{v1beta1.AnnotationEnableSpeculativeDecoding: strconv.FormatBool(tc.enabled)},
			}}
			params := m.GetInferenceParameters().DeepCopy()
			if _, err := applySpeculativeDecoding(ws, pkgmodel.RuntimeNameVLLM, params, nil, false, tc.gpuConfig, 1); err != nil {
				t.Fatalf("applySpeculativeDecoding: %v", err)
			}
			applyGeneratorRuntimeOverrides(params, tc.gpuConfig)
			command := strings.Join(params.GetInferenceCommand(pkgmodel.RuntimeContext{
				RuntimeName: pkgmodel.RuntimeNameVLLM,
				GPUConfig:   tc.gpuConfig,
				SKUNumGPUs:  tc.gpuConfig.GPUCount,
				NumNodes:    1,
				MaxModelLen: pkgmodel.MaxModelLenAuto,
			}), " ")
			if got := strings.Contains(command, specConfig); got != tc.wantSpec {
				t.Errorf("command contains %s = %v, want %v\n%s", specConfig, got, tc.wantSpec, command)
			}
			for _, flag := range []string{"--max-num-batched-tokens", "--max-num-seqs"} {
				if strings.Contains(command, flag) {
					t.Errorf("command sets %s; DeepSeek-V4-Flash uses vLLM's default\n%s", flag, command)
				}
			}
			if !tc.wantSpec && strings.Contains(command, "--speculative-config") {
				t.Errorf("speculative-config injected:\n%s", command)
			}
		})
	}
}

func TestGeneratePresetInferencePersistCompileCache(t *testing.T) {
	testutil.RegisterTestModel()
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	t.Setenv("PRESET_REGISTRY_NAME", "test-registry")
	t.Setenv("RELEASE_NAMESPACE", "kaito")

	tests := []struct {
		name        string
		annotations map[string]string
		wantCache   bool
	}{
		{
			name:        "enabled mounts the namespace cache and sets VLLM_CACHE_ROOT",
			annotations: map[string]string{v1beta1.AnnotationPersistCompileCache: "true"},
			wantCache:   true,
		},
		{
			name:        "disabled leaves the pod unchanged",
			annotations: map[string]string{v1beta1.AnnotationPersistCompileCache: "false"},
			wantCache:   false,
		},
		{
			name:      "absent leaves the pod unchanged",
			wantCache: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := testutil.NewClient()
			mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&corev1.ConfigMap{}), mock.Anything).Return(nil)
			mockClient.On("Get", mock.IsType(context.TODO()), mock.Anything, mock.IsType(&storagev1.StorageClass{}), mock.Anything).Return(nil)

			workspace := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
			nodeCount := 1
			//nolint:staticcheck //SA1019: deprecate Resource.Count field
			workspace.Resource.Count = &nodeCount
			workspace.Status.WorkerNodes = []string{"test-node-1"}
			workspace.Status.TargetNodeCount = 1
			workspace.Inference.Adapters = nil
			workspace.Inference.Config = ""
			workspace.Annotations = tt.annotations

			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: workspace.Name, Namespace: workspace.Namespace},
				Spec:       corev1.ServiceSpec{ClusterIP: "10.0.0.1"},
			}
			mockClient.CreateOrUpdateObjectInMap(svc)

			model := pkgmodel.KaitoModelRegister.MustGet("test-model")
			result, err := GeneratePresetInference(context.TODO(), workspace, testutil.MockWorkspaceWithPresetHash, model, mockClient, nil)
			if err != nil {
				t.Fatalf("GeneratePresetInference returned error: %v", err)
			}
			podSpec := result.Workload.(*appsv1.StatefulSet).Spec.Template.Spec

			var vol *corev1.Volume
			for i := range podSpec.Volumes {
				if podSpec.Volumes[i].Name == compileCacheHostVolumeName {
					vol = &podSpec.Volumes[i]
				}
			}
			var mount *corev1.VolumeMount
			for i, m := range podSpec.Containers[0].VolumeMounts {
				if m.Name == compileCacheHostVolumeName {
					mount = &podSpec.Containers[0].VolumeMounts[i]
				}
			}
			var cacheRoot string
			for _, e := range podSpec.Containers[0].Env {
				if e.Name == vllmCacheRootEnvName {
					cacheRoot = e.Value
				}
			}

			if !tt.wantCache {
				if vol != nil || mount != nil || cacheRoot != "" {
					t.Errorf("expected no compile cache wiring, got volume=%v mount=%v %s=%q", vol, mount, vllmCacheRootEnvName, cacheRoot)
				}
				return
			}

			wantHostPath := v1beta1.CompileCacheHostPathPrefix + "/" + workspace.Namespace
			if vol == nil || vol.HostPath == nil {
				t.Fatalf("expected %s hostPath volume, got volumes %v", compileCacheHostVolumeName, podSpec.Volumes)
			}
			if vol.HostPath.Path != wantHostPath {
				t.Errorf("compile cache hostPath = %q, want %q", vol.HostPath.Path, wantHostPath)
			}
			if vol.HostPath.Type == nil || *vol.HostPath.Type != corev1.HostPathDirectoryOrCreate {
				t.Errorf("compile cache hostPath type = %v, want DirectoryOrCreate", vol.HostPath.Type)
			}
			if mount == nil || mount.MountPath != compileCacheMountPath || mount.ReadOnly {
				t.Errorf("expected read-write mount at %s, got %v", compileCacheMountPath, mount)
			}
			if cacheRoot != compileCacheMountPath {
				t.Errorf("%s = %q, want %q", vllmCacheRootEnvName, cacheRoot, compileCacheMountPath)
			}
		})
	}
}

func TestConfigureCompileCacheVolumeSkipsNonVLLM(t *testing.T) {
	ws := &v1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{
		Namespace:   "team-a",
		Annotations: map[string]string{v1beta1.AnnotationPersistCompileCache: "true"},
	}}
	volumes, mounts, env := configureCompileCacheVolume(ws, pkgmodel.RuntimeNameHuggingfaceTransformers, nil, nil, nil)
	if len(volumes) != 0 || len(mounts) != 0 || len(env) != 0 {
		t.Errorf("expected no compile cache wiring for transformers, got volumes=%v mounts=%v env=%v", volumes, mounts, env)
	}
}
