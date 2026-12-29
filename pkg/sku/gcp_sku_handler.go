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

package sku

import (
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/kaito-project/kaito/pkg/accelerator"
)

// labelGKEGPUPartitionSize is set by GKE on nodes whose GPUs are split into MIG
// slices, for example "1g.5gb".
// Reference: https://cloud.google.com/kubernetes-engine/docs/how-to/gpus-multi
const labelGKEGPUPartitionSize = "cloud.google.com/gke-gpu-partition-size"

func NewGCPSKUHandler() CloudSKUHandler {
	// Reference: https://cloud.google.com/compute/docs/gpus
	// KAITO only supports GPUs with CUDA compute capability >= 8.0 (Ampere and newer).
	// NVMeDiskEnabled is unset because the local NVMe storage class has not been
	// validated on GKE.
	supportedSKUs := []GPUConfig{
		// A2: A100 40GB (highgpu, megagpu) and A100 80GB (ultragpu).
		{SKU: "a2-highgpu-1g", GPUCount: 1, GPUMem: resource.MustParse("40Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA A100", CUDAComputeCapability: 8.0},
		{SKU: "a2-highgpu-2g", GPUCount: 2, GPUMem: resource.MustParse("80Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA A100", CUDAComputeCapability: 8.0},
		{SKU: "a2-highgpu-4g", GPUCount: 4, GPUMem: resource.MustParse("160Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA A100", CUDAComputeCapability: 8.0},
		{SKU: "a2-highgpu-8g", GPUCount: 8, GPUMem: resource.MustParse("320Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA A100", CUDAComputeCapability: 8.0},
		{SKU: "a2-megagpu-16g", GPUCount: 16, GPUMem: resource.MustParse("640Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA A100", CUDAComputeCapability: 8.0},
		{SKU: "a2-ultragpu-1g", GPUCount: 1, GPUMem: resource.MustParse("80Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA A100", CUDAComputeCapability: 8.0},
		{SKU: "a2-ultragpu-2g", GPUCount: 2, GPUMem: resource.MustParse("160Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA A100", CUDAComputeCapability: 8.0},
		{SKU: "a2-ultragpu-4g", GPUCount: 4, GPUMem: resource.MustParse("320Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA A100", CUDAComputeCapability: 8.0},
		{SKU: "a2-ultragpu-8g", GPUCount: 8, GPUMem: resource.MustParse("640Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA A100", CUDAComputeCapability: 8.0},
		// A3: H100 80GB (highgpu, megagpu, edgegpu) and H200 141GB (ultragpu).
		{SKU: "a3-highgpu-1g", GPUCount: 1, GPUMem: resource.MustParse("80Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA H100", CUDAComputeCapability: 9.0},
		{SKU: "a3-highgpu-2g", GPUCount: 2, GPUMem: resource.MustParse("160Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA H100", CUDAComputeCapability: 9.0},
		{SKU: "a3-highgpu-4g", GPUCount: 4, GPUMem: resource.MustParse("320Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA H100", CUDAComputeCapability: 9.0},
		{SKU: "a3-highgpu-8g", GPUCount: 8, GPUMem: resource.MustParse("640Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA H100", CUDAComputeCapability: 9.0},
		{SKU: "a3-megagpu-8g", GPUCount: 8, GPUMem: resource.MustParse("640Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA H100", CUDAComputeCapability: 9.0},
		{SKU: "a3-edgegpu-8g", GPUCount: 8, GPUMem: resource.MustParse("640Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA H100", CUDAComputeCapability: 9.0},
		{SKU: "a3-ultragpu-8g", GPUCount: 8, GPUMem: resource.MustParse("1128Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA H200", CUDAComputeCapability: 9.0},
		// A4: B200 180GB.
		{SKU: "a4-highgpu-8g", GPUCount: 8, GPUMem: resource.MustParse("1440Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA B200", CUDAComputeCapability: 10.0},
		// G2: L4 24GB.
		{SKU: "g2-standard-4", GPUCount: 1, GPUMem: resource.MustParse("24Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA L4", CUDAComputeCapability: 8.9},
		{SKU: "g2-standard-8", GPUCount: 1, GPUMem: resource.MustParse("24Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA L4", CUDAComputeCapability: 8.9},
		{SKU: "g2-standard-12", GPUCount: 1, GPUMem: resource.MustParse("24Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA L4", CUDAComputeCapability: 8.9},
		{SKU: "g2-standard-16", GPUCount: 1, GPUMem: resource.MustParse("24Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA L4", CUDAComputeCapability: 8.9},
		{SKU: "g2-standard-24", GPUCount: 2, GPUMem: resource.MustParse("48Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA L4", CUDAComputeCapability: 8.9},
		{SKU: "g2-standard-32", GPUCount: 1, GPUMem: resource.MustParse("24Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA L4", CUDAComputeCapability: 8.9},
		{SKU: "g2-standard-48", GPUCount: 4, GPUMem: resource.MustParse("96Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA L4", CUDAComputeCapability: 8.9},
		{SKU: "g2-standard-96", GPUCount: 8, GPUMem: resource.MustParse("192Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA L4", CUDAComputeCapability: 8.9},
		// G4: RTX PRO 6000 96GB. g4-standard-6, -12 and -24 are left out because they
		// attach a fraction of a GPU.
		{SKU: "g4-standard-48", GPUCount: 1, GPUMem: resource.MustParse("96Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA RTX PRO 6000", CUDAComputeCapability: 12.0},
		{SKU: "g4-standard-96", GPUCount: 2, GPUMem: resource.MustParse("192Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA RTX PRO 6000", CUDAComputeCapability: 12.0},
		{SKU: "g4-standard-192", GPUCount: 4, GPUMem: resource.MustParse("384Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA RTX PRO 6000", CUDAComputeCapability: 12.0},
		{SKU: "g4-standard-384", GPUCount: 8, GPUMem: resource.MustParse("768Gi"), Accelerator: accelerator.TypeNVIDIA, GPUModel: "NVIDIA RTX PRO 6000", CUDAComputeCapability: 12.0},
	}
	return NewGeneralSKUHandler(supportedSKUs)
}
