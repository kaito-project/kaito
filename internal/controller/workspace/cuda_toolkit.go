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
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/kaito-project/kaito/internal/inference"
)

const (
	cudaToolkitVolumeName      = "cuda-toolkit-hostpath"
	cudaToolkitProvisionerName = "cuda-toolkit-provisioner"
)

// preserveDeployedCUDAToolkit keeps the toolkit path and provision script contract
// coupled to retained images. A model that no longer needs the toolkit may remove
// it; adding one to an older image requires explicit image upgrade authorization.
func preserveDeployedCUDAToolkit(existing, desired *appsv1.StatefulSet) error {
	oldSpec, newSpec := &existing.Spec.Template.Spec, &desired.Spec.Template.Spec
	volumeIndex := func(volumes []corev1.Volume) int {
		return slices.IndexFunc(volumes, func(v corev1.Volume) bool { return v.Name == cudaToolkitVolumeName })
	}
	desiredVolume := volumeIndex(newSpec.Volumes)
	if desiredVolume < 0 {
		return nil
	}
	existingVolume := volumeIndex(oldSpec.Volumes)
	if existingVolume < 0 {
		if inference.ContainerImage(existing) != inference.ContainerImage(desired) {
			return fmt.Errorf("adding a CUDA toolkit to a retained base image requires an authorized base image upgrade")
		}
		return nil
	}
	// Even when the main image already matches, an independently retained init
	// image must not be paired with the latest toolkit path or command.
	newSpec.Volumes[desiredVolume] = *oldSpec.Volumes[existingVolume].DeepCopy()
	for i := range newSpec.Containers {
		oldIndex := slices.IndexFunc(oldSpec.Containers, func(c corev1.Container) bool { return c.Name == newSpec.Containers[i].Name })
		if oldIndex < 0 {
			continue
		}
		oldContainer, newContainer := &oldSpec.Containers[oldIndex], &newSpec.Containers[i]
		newContainer.VolumeMounts = slices.DeleteFunc(newContainer.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == cudaToolkitVolumeName })
		for _, mount := range oldContainer.VolumeMounts {
			if mount.Name == cudaToolkitVolumeName {
				newContainer.VolumeMounts = append(newContainer.VolumeMounts, mount)
			}
		}
		newContainer.Env = slices.DeleteFunc(newContainer.Env, func(e corev1.EnvVar) bool { return e.Name == "CUDA_HOME" })
		for _, env := range oldContainer.Env {
			if env.Name == "CUDA_HOME" {
				newContainer.Env = append(newContainer.Env, *env.DeepCopy())
			}
		}
	}
	newSpec.InitContainers = slices.DeleteFunc(newSpec.InitContainers, func(c corev1.Container) bool { return c.Name == cudaToolkitProvisionerName })
	for _, container := range oldSpec.InitContainers {
		if container.Name == cudaToolkitProvisionerName {
			newSpec.InitContainers = append([]corev1.Container{*container.DeepCopy()}, newSpec.InitContainers...)
		}
	}
	return nil
}
