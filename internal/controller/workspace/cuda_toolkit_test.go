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

package workspace

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kaito-project/kaito/api/v1alpha1"
	"github.com/kaito-project/kaito/api/v1beta1"
	"github.com/kaito-project/kaito/internal/cache"
	"github.com/kaito-project/kaito/internal/featuregates"
	"github.com/kaito-project/kaito/internal/inference"
	"github.com/kaito-project/kaito/internal/testutil"
	"github.com/kaito-project/kaito/pkg/consts"
	pkgmodel "github.com/kaito-project/kaito/pkg/model"
)

func toolkitTestStatefulSet(path, image string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "main", Image: image, Args: []string{"new-arg"}, Env: []corev1.EnvVar{{Name: "CUDA_HOME", Value: path}, {Name: "USER_ENV", Value: "new"}}, VolumeMounts: []corev1.VolumeMount{{Name: cudaToolkitVolumeName, MountPath: path, ReadOnly: true}, {Name: "user", MountPath: "/user"}}}},
		Volumes:        []corev1.Volume{{Name: cudaToolkitVolumeName, VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: path}}}, {Name: "user"}},
		InitContainers: []corev1.Container{{Name: cudaToolkitProvisionerName, Image: image, Command: []string{"script", path}, Args: []string{"toolkit-arg"}, VolumeMounts: []corev1.VolumeMount{{Name: cudaToolkitVolumeName, MountPath: path}}}, {Name: "user-init", Image: "user:new"}},
	}}}}
}

func TestPreserveDeployedCUDAToolkit(t *testing.T) {
	existing := toolkitTestStatefulSet("/opt/kaito/cuda/129", "base:old")
	desired := toolkitTestStatefulSet("/opt/kaito/cuda/130", "base:new")
	existing.Spec.Template.Spec.Containers[0].Args = []string{"old-arg"}
	existing.Spec.Template.Spec.Containers[0].Env[1].Value = "old"
	before := existing.DeepCopy()
	require.NoError(t, preserveDeployedCUDAToolkit(existing, desired))
	preserveDeployedImages(existing, desired)
	require.Equal(t, before, existing, "must not mutate deployed objects")
	require.Equal(t, existing.Spec.Template.Spec.Volumes[0], desired.Spec.Template.Spec.Volumes[0])
	require.Equal(t, existing.Spec.Template.Spec.InitContainers[0], desired.Spec.Template.Spec.InitContainers[0])
	require.Equal(t, []string{"new-arg"}, desired.Spec.Template.Spec.Containers[0].Args)
	require.Contains(t, desired.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "USER_ENV", Value: "new"})
	require.Contains(t, desired.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "CUDA_HOME", Value: "/opt/kaito/cuda/129"})
	require.Contains(t, desired.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "user", MountPath: "/user"})
	require.Equal(t, "user-init", desired.Spec.Template.Spec.InitContainers[1].Name)
	require.Equal(t, "user", desired.Spec.Template.Spec.Volumes[1].Name)

	without := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "base:old"}}}}}}
	t.Run("toolkit addition on old image fails without mutation", func(t *testing.T) {
		want := toolkitTestStatefulSet("/opt/kaito/cuda/130", "base:new")
		before := want.DeepCopy()
		require.ErrorContains(t, preserveDeployedCUDAToolkit(without, want), "authorized base image upgrade")
		require.Equal(t, before, want)
	})
	t.Run("toolkit addition on current image is safe", func(t *testing.T) {
		want := toolkitTestStatefulSet("/opt/kaito/cuda/130", "base:old")
		before := want.DeepCopy()
		require.NoError(t, preserveDeployedCUDAToolkit(without, want))
		require.Equal(t, before, want)
	})
	t.Run("toolkit removal is allowed", func(t *testing.T) {
		want := without.DeepCopy()
		require.NoError(t, preserveDeployedCUDAToolkit(existing, want))
		require.Equal(t, without, want)
	})
	t.Run("CPU or non toolkit workload unchanged", func(t *testing.T) {
		want := without.DeepCopy()
		require.NoError(t, preserveDeployedCUDAToolkit(without, want))
		require.Equal(t, without, want)
	})
}

func TestReconcileRetainedCUDAToolkit(t *testing.T) {
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	t.Setenv("PRESET_REGISTRY_NAME", "mcr.microsoft.com/aks/kaito")
	t.Setenv("BASE_IMAGE_TAG", "0.0.1")
	testutil.RegisterTestModel()
	oldNAP := featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning]
	t.Cleanup(func() { featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = oldNAP })
	featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = true
	for _, label := range []string{"none", "wrong", "correct"} {
		for _, fullTemplate := range []bool{false, true} {
			name := label + "/mutable"
			if fullTemplate {
				name = label + "/full-template"
			}
			t.Run(name, func(t *testing.T) {
				ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
				ws.Resource.InstanceType = "Standard_NC24ads_A100_v4"
				ws.Inference.Preset.Name = "test-deepgemm-model"
				ws.Inference.Config = ""
				ws.Annotations = map[string]string{v1beta1.AnnotationWorkspaceRuntime: "vllm", v1beta1.WorkspaceRevisionAnnotation: "1"}
				c := fake.NewClientBuilder().WithScheme(benchmarkTestScheme(t)).WithStatusSubresource(ws).WithObjects(ws, benchmarkTestGPUNode()).Build()
				r := &WorkspaceReconciler{Client: c}
				require.NoError(t, r.applyInference(t.Context(), ws))
				current := &appsv1.StatefulSet{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ws), current))
				generated := current.DeepCopy()
				data, err := json.Marshal(current)
				require.NoError(t, err)
				require.Contains(t, string(data), "/opt/kaito/cuda/130", "new workspaces use the new bundle")
				require.NoError(t, json.Unmarshal([]byte(strings.ReplaceAll(string(data), "/opt/kaito/cuda/130", "/opt/kaito/cuda/129")), current))
				current.Spec.Template.Spec.Containers[0].Image = "registry/kaito-base:old129"
				current.Spec.Template.Spec.Containers[0].Command = []string{"outdated-user-command"}
				current.Spec.Template.Spec.Containers[0].Env = append(current.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "REMOVED_USER_ENV", Value: "old"})
				for i := range current.Spec.Template.Spec.InitContainers {
					if current.Spec.Template.Spec.InitContainers[i].Name == cudaToolkitProvisionerName {
						current.Spec.Template.Spec.InitContainers[i].Image = "registry/kaito-base:old129"
					}
				}
				if fullTemplate {
					if current.Spec.Template.Annotations == nil {
						current.Spec.Template.Annotations = map[string]string{}
					}
					current.Spec.Template.Annotations[cache.MutationHashAnnotation] = "old-cache-mutation"
				}
				require.NoError(t, c.Update(t.Context(), current))
				deployed := current.DeepCopy()
				ws.Annotations[v1beta1.WorkspaceRevisionAnnotation] = "2"
				// An ordinary user config update must still reach the new command and mount.
				ws.Inference.Config = "updated-user-config"
				config := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: ws.Inference.Config, Namespace: ws.Namespace},
					Data:       map[string]string{pkgmodel.ConfigfileNameVLLM: "{}"},
				}
				require.NoError(t, c.Create(t.Context(), config.DeepCopy()))
				fresh := fake.NewClientBuilder().WithScheme(benchmarkTestScheme(t)).WithStatusSubresource(ws).WithObjects(ws, benchmarkTestGPUNode(), config).Build()
				require.NoError(t, (&WorkspaceReconciler{Client: fresh}).applyInference(t.Context(), ws))
				require.NoError(t, fresh.Get(t.Context(), client.ObjectKeyFromObject(ws), generated))
				if label != "none" {
					tag := "wrong-version"
					if label == "correct" {
						base, err := inference.GetDesiredInferenceBaseImage(t.Context(), ws)
						require.NoError(t, err)
						tag, err = inference.GetBaseImageTag(base)
						require.NoError(t, err)
					}
					ws.Labels = map[string]string{v1alpha1.LabelUpgradeToVersion: tag}
				}
				require.NoError(t, r.applyInference(t.Context(), ws))
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ws), current))
				expected := generated.DeepCopy()
				if label != "correct" {
					// Build the expected old bundle independently of the helper under test.
					data, err := json.Marshal(expected)
					require.NoError(t, err)
					require.NoError(t, json.Unmarshal([]byte(strings.ReplaceAll(string(data), "/opt/kaito/cuda/130", "/opt/kaito/cuda/129")), expected))
					preserveDeployedImages(deployed, expected)
				}
				// Preservation may reorder the named entries, but not change their values.
				require.ElementsMatch(t, expected.Spec.Template.Spec.Containers[0].Env, current.Spec.Template.Spec.Containers[0].Env)
				require.ElementsMatch(t, expected.Spec.Template.Spec.Containers[0].VolumeMounts, current.Spec.Template.Spec.Containers[0].VolumeMounts)
				expected.Spec.Template.Spec.Containers[0].Env = current.Spec.Template.Spec.Containers[0].Env
				expected.Spec.Template.Spec.Containers[0].VolumeMounts = current.Spec.Template.Spec.Containers[0].VolumeMounts
				require.Equal(t, expected.Spec.Template.Spec.Containers[0], current.Spec.Template.Spec.Containers[0])
				require.Equal(t, expected.Spec.Template.Spec.Volumes, current.Spec.Template.Spec.Volumes)
				require.Equal(t, expected.Spec.Template.Spec.InitContainers, current.Spec.Template.Spec.InitContainers)
				data, err = json.Marshal(current.Spec.Template.Spec)
				require.NoError(t, err)
				if label == "correct" {
					require.NotContains(t, string(data), "/opt/kaito/cuda/129")
				} else {
					require.NotContains(t, string(data), "/opt/kaito/cuda/130")
				}
			})
		}
	}
}

func TestReconcileCUDAToolkitAdditionRequiresUpgrade(t *testing.T) {
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	t.Setenv("PRESET_REGISTRY_NAME", "mcr.microsoft.com/aks/kaito")
	t.Setenv("BASE_IMAGE_TAG", "0.0.1")
	testutil.RegisterTestModel()
	oldNAP := featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning]
	t.Cleanup(func() { featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = oldNAP })
	featuregates.FeatureGates[featuregates.FeatureFlagDisableNodeAutoProvisioning] = true
	ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
	ws.Resource.InstanceType = "Standard_NC24ads_A100_v4"
	ws.Inference.Preset.Name = "test-deepgemm-model"
	ws.Inference.Config = ""
	ws.Annotations = map[string]string{v1beta1.AnnotationWorkspaceRuntime: "vllm", v1beta1.WorkspaceRevisionAnnotation: "1"}
	c := fake.NewClientBuilder().WithScheme(benchmarkTestScheme(t)).WithStatusSubresource(ws).WithObjects(ws, benchmarkTestGPUNode()).Build()
	r := &WorkspaceReconciler{Client: c}
	require.NoError(t, r.applyInference(t.Context(), ws))
	sts := &appsv1.StatefulSet{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ws), sts))
	spec := &sts.Spec.Template.Spec
	spec.Containers[0].Image = "registry/kaito-base:old129"
	spec.Containers[0].Env = slices.DeleteFunc(spec.Containers[0].Env, func(e corev1.EnvVar) bool { return e.Name == "CUDA_HOME" })
	spec.Containers[0].VolumeMounts = slices.DeleteFunc(spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == cudaToolkitVolumeName })
	spec.Volumes = slices.DeleteFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == cudaToolkitVolumeName })
	spec.InitContainers = slices.DeleteFunc(spec.InitContainers, func(c corev1.Container) bool { return c.Name == cudaToolkitProvisionerName })
	require.NoError(t, c.Update(t.Context(), sts))
	before := sts.DeepCopy()
	ws.Annotations[v1beta1.WorkspaceRevisionAnnotation] = "2"
	require.ErrorContains(t, r.applyInference(t.Context(), ws), "authorized base image upgrade")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ws), sts))
	require.Equal(t, before, sts, "failed transition must not update the deployed workload")
	ws.Labels = map[string]string{v1alpha1.LabelUpgradeToVersion: "0.0.1"}
	require.NoError(t, r.applyInference(t.Context(), ws))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ws), sts))
	require.Contains(t, sts.Spec.Template.Spec.Containers[0].Image, "0.0.1")
	require.Contains(t, sts.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "CUDA_HOME", Value: "/opt/kaito/cuda/130"})
}
