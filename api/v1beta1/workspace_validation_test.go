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
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"knative.dev/pkg/apis"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kaito-project/kaito/api/env"
	"github.com/kaito-project/kaito/pkg/model"
)

const DefaultReleaseNamespace = "kaito-workspace"

var ValidStrength string = "0.5"
var InvalidStrength1 string = "invalid"
var InvalidStrength2 string = "1.5"

var totalSafeTensorFileSize string
var perGPUMemoryRequirement string

var invalidSourceName string

func init() {
	// Define a invalid source name longer than 253
	for i := 0; i < 32; i++ {
		invalidSourceName += "Adapter1"
	}
}

type testModel struct{}

func (*testModel) GetInferenceParameters() *model.PresetParam {
	return &model.PresetParam{
		TotalSafeTensorFileSize: totalSafeTensorFileSize,
		ModelTokenLimit:         4096, // Add ModelTokenLimit for validation testing
		RuntimeParam: model.RuntimeParam{
			Transformers: model.HuggingfaceTransformersParam{
				BaseCommand: "accelerate launch",
			},
		},
	}
}
func (*testModel) GetTuningParameters() *model.PresetParam {
	return &model.PresetParam{
		TotalSafeTensorFileSize: totalSafeTensorFileSize,
	}
}
func (*testModel) SupportDistributedInference() bool {
	return false
}
func (*testModel) SupportTuning() bool {
	return true
}

type testModelStatic struct{}

func (*testModelStatic) GetInferenceParameters() *model.PresetParam {
	return &model.PresetParam{
		TotalSafeTensorFileSize: "16Gi",
	}
}
func (*testModelStatic) GetTuningParameters() *model.PresetParam {
	return &model.PresetParam{
		TotalSafeTensorFileSize: "16Gi",
	}
}
func (*testModelStatic) SupportDistributedInference() bool {
	return false
}
func (*testModelStatic) SupportTuning() bool {
	return true
}

type testModelDownload struct{}

func (*testModelDownload) GetInferenceParameters() *model.PresetParam {
	return &model.PresetParam{
		Metadata: model.Metadata{
			Version:              "https://huggingface.co/test-repo/test-model/commit/test-revision",
			DownloadAuthRequired: true,
		},
		TotalSafeTensorFileSize: "32Gi",
	}
}
func (*testModelDownload) GetTuningParameters() *model.PresetParam {
	return nil
}
func (*testModelDownload) SupportDistributedInference() bool {
	return true
}
func (*testModelDownload) SupportTuning() bool {
	return false
}

// Represents a large model that requires significant resources
type testModelLarge struct{}

func (*testModelLarge) GetInferenceParameters() *model.PresetParam {
	return &model.PresetParam{
		TotalSafeTensorFileSize: "131Gi", // Approximately 131GB total memory requirement
	}
}
func (*testModelLarge) GetTuningParameters() *model.PresetParam {
	return nil
}
func (*testModelLarge) SupportDistributedInference() bool {
	return true // Supports distributed inference across multiple nodes
}
func (*testModelLarge) SupportTuning() bool {
	return false
}

// Represents a smaller model that fits on a single A10 GPU
type testModelSmallA10 struct{}

func (*testModelSmallA10) GetInferenceParameters() *model.PresetParam {
	return &model.PresetParam{
		TotalSafeTensorFileSize: "7Gi", // Small model that fits on A10
	}
}
func (*testModelSmallA10) GetTuningParameters() *model.PresetParam {
	return nil
}
func (*testModelSmallA10) SupportDistributedInference() bool {
	return false // Does not support distributed inference
}
func (*testModelSmallA10) SupportTuning() bool {
	return false
}

type testModelVLLMOnly struct{}

func (*testModelVLLMOnly) GetInferenceParameters() *model.PresetParam {
	return &model.PresetParam{
		TotalSafeTensorFileSize: "7Gi",
		RuntimeParam: model.RuntimeParam{
			VLLM: model.VLLMParam{
				ModelName: "test-vllm-only",
			},
		},
	}
}
func (*testModelVLLMOnly) GetTuningParameters() *model.PresetParam {
	return nil
}
func (*testModelVLLMOnly) SupportDistributedInference() bool {
	return false
}
func (*testModelVLLMOnly) SupportTuning() bool {
	return false
}

func RegisterValidationTestModels() {
	var test testModel
	var testStatic testModelStatic
	var testDownload testModelDownload
	var testLarge testModelLarge
	var testSmallA10 testModelSmallA10
	var testVLLMOnly testModelVLLMOnly
	model.KaitoModelRegister.Register(&model.Registration{
		Name:     "test-validation",
		Instance: &test,
	})
	model.KaitoModelRegister.Register(&model.Registration{
		Name:     "test-validation-static",
		Instance: &testStatic,
	})
	model.KaitoModelRegister.Register(&model.Registration{
		Name:     "test-validation-download",
		Instance: &testDownload,
	})
	model.KaitoModelRegister.Register(&model.Registration{
		Name:     "test-large-model",
		Instance: &testLarge,
	})
	model.KaitoModelRegister.Register(&model.Registration{
		Name:     "test-small-a10",
		Instance: &testSmallA10,
	})
	model.KaitoModelRegister.Register(&model.Registration{
		Name:     "test-vllm-only",
		Instance: &testVLLMOnly,
	})
}

func pointerToInt(i int) *int {
	return &i
}

func defaultConfigMapManifest() *v1.ConfigMap {
	return &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DefaultLoraConfigMapTemplate,
			Namespace: DefaultReleaseNamespace, // Replace this with the appropriate namespace variable if dynamic
		},
		Data: map[string]string{
			"training_config.yaml": `training_config:
  ModelConfig:
    torch_dtype: "bfloat16"
    local_files_only: true
    device_map: "auto"

  QuantizationConfig:
    load_in_4bit: false

  LoraConfig:
    r: 16
    lora_alpha: 32
    target_modules: "query_key_value"
    lora_dropout: 0.05
    bias: "none"

  TrainingArguments:
    output_dir: "output"
    num_train_epochs: 4
    auto_find_batch_size: true
    ddp_find_unused_parameters: false
    save_strategy: "epoch"

  DatasetConfig:
    shuffle_dataset: true
    train_test_split: 1

  DataCollator:
    mlm: true`,
		},
	}
}

func qloraConfigMapManifest() *v1.ConfigMap {
	return &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DefaultQloraConfigMapTemplate,
			Namespace: DefaultReleaseNamespace,
		},
		Data: map[string]string{
			"training_config.yaml": `training_config:
  ModelConfig:
    torch_dtype: "bfloat16"
    local_files_only: true
    device_map: "auto"

  QuantizationConfig:
    load_in_4bit: true
    bnb_4bit_quant_type: "nf4"
    bnb_4bit_compute_dtype: "bfloat16"
    bnb_4bit_use_double_quant: true

  LoraConfig:
    r: 16
    lora_alpha: 32
    target_modules: "query_key_value"
    lora_dropout: 0.05
    bias: "none"

  TrainingArguments:
    output_dir: "output"
    num_train_epochs: 4
    auto_find_batch_size: true
    ddp_find_unused_parameters: false
    save_strategy: "epoch"

  DatasetConfig:
    shuffle_dataset: true
    train_test_split: 1

  DataCollator:
    mlm: true`,
		},
	}
}

func defaultInferenceConfigMapManifest() *v1.ConfigMap {
	return &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DefaultInferenceConfigTemplate,
			Namespace: DefaultReleaseNamespace,
		},
		Data: map[string]string{
			"inference_config.yaml": `# Maximum number of steps to find the max available seq len fitting in the GPU memory.
max_probe_steps: 6

vllm:
  cpu-offload-gb: 0
  gpu-memory-utilization: 0.95
  swap-space: 4

  # max-seq-len-to-capture: 8192
  # num-scheduler-steps: 1
  # enable-chunked-prefill: false
  # max-model-len: 2048
  # see https://docs.vllm.ai/en/stable/serving/engine_args.html for more options.`,
		},
	}
}

func TestResourceSpecValidateCreate(t *testing.T) {
	RegisterValidationTestModels()
	tests := []struct {
		name                    string
		resourceSpec            *ResourceSpec
		modelPerGPUMemory       string
		totalSafeTensorFileSize string
		preset                  bool
		presetNameOverride      string
		runtime                 model.RuntimeName
		errContent              string // Content expect error to include, if any
		expectErrs              bool
		validateTuning          bool      // To indicate if we are testing tuning validation
		testNodes               []v1.Node // Test nodes for BYO scenarios
		useFeatureGate          bool      // Whether to enable BYO feature gate
	}{
		{
			name: "Valid Resource",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_ND96asr_v4",
				Count:        pointerToInt(1),
			},
			modelPerGPUMemory:       "19Gi",
			totalSafeTensorFileSize: "152Gi",
			preset:                  true,
			runtime:                 model.RuntimeNameVLLM,
			errContent:              "",
			expectErrs:              false,
			validateTuning:          false,
		},
		{
			name: "Valid Resource - SKU Capacity == Model Requirement",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(1),
			},
			modelPerGPUMemory:       "16Gi",
			totalSafeTensorFileSize: "16Gi",
			preset:                  true,
			runtime:                 model.RuntimeNameVLLM,
			errContent:              "",
			expectErrs:              false,
			validateTuning:          false,
		},
		{
			name: "Invalid SKU",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_invalid_sku",
				Count:        pointerToInt(1),
			},
			runtime:        model.RuntimeNameVLLM,
			errContent:     "Unsupported instance",
			expectErrs:     true,
			validateTuning: false,
		},
		{
			name: "Only Template set",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(1),
			},
			preset:         false,
			runtime:        model.RuntimeNameVLLM,
			errContent:     "",
			expectErrs:     false,
			validateTuning: false,
		},
		{
			name: "N-Prefix SKU",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_Nsku",
				Count:        pointerToInt(1),
			},
			runtime:        model.RuntimeNameVLLM,
			errContent:     "",
			expectErrs:     false,
			validateTuning: false,
		},

		{
			name: "D-Prefix SKU",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_Dsku",
				Count:        pointerToInt(1),
			},
			runtime:        model.RuntimeNameVLLM,
			errContent:     "",
			expectErrs:     false,
			validateTuning: false,
		},
		{
			name: "Tuning validation with single node",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(1),
			},
			runtime:        model.RuntimeNameVLLM,
			errContent:     "",
			expectErrs:     false,
			validateTuning: true,
		},
		{
			name: "Tuning validation with multinode",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(2),
			},
			runtime:        model.RuntimeNameVLLM,
			errContent:     "Tuning does not currently support multinode configurations",
			expectErrs:     true,
			validateTuning: true,
		},
		{
			name: "Invalid Preset Name",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(2),
			},
			errContent:         "",
			preset:             true,
			presetNameOverride: "Invalid-Preset-Name",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         false,
		},
		{
			name: "vLLM + Distributed Inference",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(4),
			},
			preset:             true,
			presetNameOverride: "test-validation-download",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         false,
		},
		// BYO (Bring Your Own) Node Tests - moved from TestValidateBYONodes
		{
			name: "Valid single A100 node with sufficient GPU memory",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"gpu": "a100",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static", // 16Gi requirement
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         false,
			testNodes: []v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-a100-1",
						Labels: map[string]string{
							"gpu":                    "a100",
							"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-80GB",
							"nvidia.com/gpu.count":   "1",
							"nvidia.com/gpu.memory":  "81920", // 80GB * 1024 = 81920 MiB
						},
					},
				},
			},
			useFeatureGate: true, // Enable BYO mode
		},
		{
			name: "Valid multiple H100 nodes with uniform configuration",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(2),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"gpu": "h100",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static", // 16Gi requirement
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         false,
			testNodes: []v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-h100-1",
						Labels: map[string]string{
							"gpu":                    "h100",
							"nvidia.com/gpu.product": "NVIDIA-H100-SXM5-94GB",
							"nvidia.com/gpu.count":   "2",
							"nvidia.com/gpu.memory":  "96256", // 94GB * 1024 = 96256 MiB
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-h100-2",
						Labels: map[string]string{
							"gpu":                    "h100",
							"nvidia.com/gpu.product": "NVIDIA-H100-SXM5-94GB",
							"nvidia.com/gpu.count":   "2",
							"nvidia.com/gpu.memory":  "96256", // 94GB * 1024 = 96256 MiB
						},
					},
				},
			},
			useFeatureGate: true,
		},
		{
			name: "Invalid - no nodes matching label selector in BYO",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"gpu": "nonexistent",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         true,
			errContent:         "No nodes found matching the specified label selector",
			testNodes:          []v1.Node{}, // No nodes available
			useFeatureGate:     true,
		},
		{
			name: "Invalid - missing GPU product label",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"gpu": "v100",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         true,
			errContent:         "Failed to get GPU config from known instance type or nvidia labels",
			testNodes: []v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-missing-gpu-product",
						Labels: map[string]string{
							"gpu":                   "v100",
							"nvidia.com/gpu.count":  "1",
							"nvidia.com/gpu.memory": "16384", // 16GB * 1024 = 16384 MiB
							// Missing nvidia.com/gpu.product
						},
					},
				},
			},
			useFeatureGate: true,
		},
		{
			name: "Invalid - missing GPU count label",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"gpu": "v100",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         true,
			errContent:         "Failed to get GPU config from known instance type or nvidia labels",
			testNodes: []v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-missing-gpu-count",
						Labels: map[string]string{
							"gpu":                    "v100",
							"nvidia.com/gpu.product": "NVIDIA-V100-SXM2-16GB",
							"nvidia.com/gpu.memory":  "16384", // 16GB * 1024 = 16384 MiB
							// Missing nvidia.com/gpu.count
						},
					},
				},
			},
			useFeatureGate: true,
		},
		{
			name: "Invalid - missing GPU memory label",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"gpu": "v100",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         true,
			errContent:         "Failed to get GPU config from known instance type or nvidia labels",
			testNodes: []v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-missing-gpu-memory",
						Labels: map[string]string{
							"gpu":                    "v100",
							"nvidia.com/gpu.product": "NVIDIA-V100-SXM2-16GB",
							"nvidia.com/gpu.count":   "1",
							// Missing nvidia.com/gpu.memory
						},
					},
				},
			},
			useFeatureGate: true,
		},
		{
			name: "Invalid - non-uniform GPU products",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(2),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"workload": "gpu",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         true,
			errContent:         "Non-uniform GPU product",
			testNodes: []v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-v100",
						Labels: map[string]string{
							"workload":               "gpu",
							"nvidia.com/gpu.product": "NVIDIA-V100-SXM2-16GB",
							"nvidia.com/gpu.count":   "1",
							"nvidia.com/gpu.memory":  "16384", // 16GB * 1024 = 16384 MiB
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-a100",
						Labels: map[string]string{
							"workload":               "gpu",
							"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-80GB",
							"nvidia.com/gpu.count":   "1",
							"nvidia.com/gpu.memory":  "81920", // 80GB * 1024 = 81920 MiB
						},
					},
				},
			},
			useFeatureGate: true,
		},
		{
			name: "Valid - known SKU and GFD labels describe the same GPU product",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(2),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"workload": "gpu",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         false,
			testNodes: []v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-known-a100",
						Labels: map[string]string{
							"workload":                 "gpu",
							v1.LabelInstanceTypeStable: "Standard_NC24ads_A100_v4",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-gfd-a100",
						Labels: map[string]string{
							"workload":               "gpu",
							"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-80GB",
							"nvidia.com/gpu.count":   "1",
							"nvidia.com/gpu.memory":  "81920", // 80GB * 1024 = 81920 MiB
						},
					},
				},
			},
			useFeatureGate: true,
		},
		{
			name: "Invalid - insufficient GPU memory for non-distributed model",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"gpu": "t4",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static",                 // Needs 16Gi, doesn't support distributed
			runtime:            model.RuntimeNameHuggingfaceTransformers, // Use non-vLLM runtime to get resource validation
			expectErrs:         true,
			errContent:         "Insufficient total GPU memory",
			testNodes: []v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-t4",
						Labels: map[string]string{
							"gpu":                    "t4",
							"nvidia.com/gpu.product": "NVIDIA-T4-16GB",
							"nvidia.com/gpu.count":   "1",
							"nvidia.com/gpu.memory":  "8192", // Only 8GB * 1024 = 8192 MiB, but model needs 16Gi
						},
					},
				},
			},
			useFeatureGate: true,
		},
		{
			name: "Valid - distributed model on nodes with sufficient combined memory",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(2),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"gpu": "v100",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-download", // Supports distributed inference
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         false,
			testNodes: []v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-v100-1",
						Labels: map[string]string{
							"gpu":                    "v100",
							"nvidia.com/gpu.product": "NVIDIA-V100-SXM2-16GB",
							"nvidia.com/gpu.count":   "1",
							"nvidia.com/gpu.memory":  "16384", // 16GB * 1024 = 16384 MiB
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-v100-2",
						Labels: map[string]string{
							"gpu":                    "v100",
							"nvidia.com/gpu.product": "NVIDIA-V100-SXM2-16GB",
							"nvidia.com/gpu.count":   "1",
							"nvidia.com/gpu.memory":  "16384", // 16GB * 1024 = 16384 MiB
						},
					},
				},
			},
			useFeatureGate: true,
		},
		{
			name: "Valid - empty labelSelector auto-selects SKU in BYO mode",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // Empty instanceType indicates BYO mode
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{}, // Empty match labels are treated like nil
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         false,
			testNodes:          []v1.Node{},
			useFeatureGate:     true,
		},
		{
			name: "Invalid - matchLabels only contains reserved KAITO labels",
			resourceSpec: &ResourceSpec{
				InstanceType: "", // BYO mode
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						LabelWorkspaceName:      "ws1",
						LabelWorkspaceNamespace: "ns1",
					},
				},
			},
			preset:             true,
			presetNameOverride: "test-validation-static",
			runtime:            model.RuntimeNameVLLM,
			expectErrs:         true,
			errContent:         "matchLabels must contain at least one non-reserved label",
			testNodes:          []v1.Node{},
			useFeatureGate:     true,
		},
		{
			name: "Empty TotalSafeTensorFileSize skips GPU memory validation",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(1),
			},
			modelPerGPUMemory:       "0",
			totalSafeTensorFileSize: "",
			preset:                  true,
			runtime:                 model.RuntimeNameHuggingfaceTransformers,
			errContent:              "",
			expectErrs:              false,
			validateTuning:          false,
		},
		{
			name: "Malformed TotalSafeTensorFileSize returns validation error",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(1),
			},
			modelPerGPUMemory:       "0",
			totalSafeTensorFileSize: "not-a-quantity",
			preset:                  true,
			runtime:                 model.RuntimeNameHuggingfaceTransformers,
			errContent:              "invalid TotalSafeTensorFileSize",
			expectErrs:              true,
			validateTuning:          false,
		},
		{
			name: "Valid TotalSafeTensorFileSize with sufficient memory passes",
			resourceSpec: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(1),
			},
			modelPerGPUMemory:       "16Gi",
			totalSafeTensorFileSize: "1Gi",
			preset:                  true,
			runtime:                 model.RuntimeNameHuggingfaceTransformers,
			errContent:              "",
			expectErrs:              false,
			validateTuning:          false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mods []func(*env.Env)
			if tc.useFeatureGate {
				mods = append(mods, withNodeProvisioner(env.NodeProvisionerBYO))
			}

			// Set up fake client with test nodes if provided
			if len(tc.testNodes) > 0 || tc.useFeatureGate {
				scheme := runtime.NewScheme()
				_ = v1.AddToScheme(scheme)

				// Convert []v1.Node to []runtime.Object
				objects := make([]runtime.Object, len(tc.testNodes))
				for i, node := range tc.testNodes {
					nodeCopy := node.DeepCopy()
					objects[i] = nodeCopy
				}

				client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build()
				mods = append(mods, withClient(client))
			}

			if tc.validateTuning {
				tuningSpec := &TuningSpec{}
				errs := tc.resourceSpec.validateCreateWithTuning(tuningSpec)
				hasErrs := errs != nil
				if hasErrs != tc.expectErrs {
					t.Errorf("validateCreateWithTuning() errors = %v, expectErrs %v", errs, tc.expectErrs)
				}

				if hasErrs && tc.errContent != "" {
					errMsg := errs.Error()
					if !strings.Contains(errMsg, tc.errContent) {
						t.Errorf("validateCreateWithTuning() error message = %v, expected to contain = %v", errMsg, tc.errContent)
					}
				}
			} else {
				var spec InferenceSpec

				if tc.preset {
					presetName := ModelName("test-validation")
					if tc.presetNameOverride != "" {
						presetName = ModelName(tc.presetNameOverride)
					}

					spec = InferenceSpec{
						Preset: &PresetSpec{
							PresetMeta: PresetMeta{
								Name: presetName,
							},
						},
					}
				} else {
					spec = InferenceSpec{
						Template: &v1.PodTemplateSpec{}, // Assuming a non-nil TemplateSpec implies it's set
					}
				}

				totalSafeTensorFileSize = tc.totalSafeTensorFileSize
				perGPUMemoryRequirement = tc.modelPerGPUMemory

				errs := tc.resourceSpec.validateCreateWithInference(testCtx(mods...), &spec, false, tc.runtime, "")
				hasErrs := errs != nil
				if hasErrs != tc.expectErrs {
					t.Errorf("validateCreate() errors = %v, expectErrs %v", errs, tc.expectErrs)
				}

				// If there is an error and errContent is not empty, check that the error contains the expected content.
				if hasErrs && tc.errContent != "" {
					errMsg := errs.Error()
					if !strings.Contains(errMsg, tc.errContent) {
						t.Errorf("validateCreate() error message = %v, expected to contain = %v", errMsg, tc.errContent)
					}
				}
			}
		})
	}
}

func TestValidateMIGModelFit(t *testing.T) {
	RegisterValidationTestModels()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	ctx := testCtx(
		withClient(fake.NewClientBuilder().WithScheme(scheme).Build()),
		withNodeProvisioner(env.NodeProvisionerBYO),
		withFeatures(env.Features{EnableMIG: true}),
	)

	tests := []struct {
		name                    string
		presetName              string
		profile                 string
		totalSafeTensorFileSize string // only used by the "test-validation" preset
		bypass                  bool
		expectErrs              bool
		errContent              string
	}{
		{
			name:                    "model fits within the MIG slice",
			presetName:              "test-validation",
			profile:                 "2g.24gb",
			totalSafeTensorFileSize: "8Gi",
			expectErrs:              false,
		},
		{
			name:       "model exceeds the MIG slice",
			presetName: "test-large-model", // 131Gi weights
			profile:    "1g.10gb",
			expectErrs: true,
			errContent: "exceeds the 1g.10gb MIG slice",
		},
		{
			name:       "bypass annotation allows an oversized model",
			presetName: "test-large-model",
			profile:    "1g.10gb",
			bypass:     true,
			expectErrs: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			totalSafeTensorFileSize = tc.totalSafeTensorFileSize

			resourceSpec := &ResourceSpec{
				InstanceType: "", // BYO
				Count:        pointerToInt(1),
				Partition:    &PartitionSpec{Mode: PartitionModeMIG, Profile: tc.profile},
			}
			spec := &InferenceSpec{
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName(tc.presetName)}},
			}

			errs := resourceSpec.validateCreateWithInference(ctx, spec, tc.bypass, model.RuntimeNameVLLM, "")
			hasErrs := errs != nil
			if hasErrs != tc.expectErrs {
				t.Errorf("validateCreateWithInference() errors = %v, expectErrs %v", errs, tc.expectErrs)
			}
			if hasErrs && tc.errContent != "" && !strings.Contains(errs.Error(), tc.errContent) {
				t.Errorf("validateCreateWithInference() error = %v, expected to contain %q", errs, tc.errContent)
			}
		})
	}
}

func TestValidatePartition(t *testing.T) {
	ctx := testCtx(withFeatures(env.Features{EnableMIG: true, EnableAccelerator: true}))

	tests := []struct {
		name       string
		partition  *PartitionSpec
		expectErrs bool
		errContent string
	}{
		{
			name:       "accelerator with valid count",
			partition:  &PartitionSpec{Mode: PartitionModeAccelerator, Count: pointerToInt(2)},
			expectErrs: false,
		},
		{
			name:       "accelerator missing count",
			partition:  &PartitionSpec{Mode: PartitionModeAccelerator},
			expectErrs: true,
			errContent: "partition.count",
		},
		{
			name:       "accelerator with profile set",
			partition:  &PartitionSpec{Mode: PartitionModeAccelerator, Count: pointerToInt(2), Profile: "1g.10gb"},
			expectErrs: true,
			errContent: "profile is not valid for accelerator mode",
		},
		{
			name:       "mig with valid profile",
			partition:  &PartitionSpec{Mode: PartitionModeMIG, Profile: "1g.10gb"},
			expectErrs: false,
		},
		{
			name:       "mig with count set",
			partition:  &PartitionSpec{Mode: PartitionModeMIG, Profile: "1g.10gb", Count: pointerToInt(2)},
			expectErrs: true,
			errContent: "count is only valid for accelerator mode",
		},
		{
			name:       "unsupported mode",
			partition:  &PartitionSpec{Mode: PartitionMode("bogus")},
			expectErrs: true,
			errContent: "unsupported partition mode",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &ResourceSpec{Partition: tc.partition}
			errs := r.validatePartition(ctx)
			hasErrs := errs != nil
			if hasErrs != tc.expectErrs {
				t.Errorf("validatePartition() errors = %v, expectErrs %v", errs, tc.expectErrs)
			}
			if hasErrs && tc.errContent != "" && !strings.Contains(errs.Error(), tc.errContent) {
				t.Errorf("validatePartition() error = %v, expected to contain %q", errs, tc.errContent)
			}
		})
	}
}

func TestResourceSpecValidateUpdate(t *testing.T) {

	tests := []struct {
		name        string
		newResource *ResourceSpec
		oldResource *ResourceSpec
		provisioner env.NodeProvisioner // NodeProvisionerBYO disables node auto-provisioning
		errContent  string              // Content expected error to include, if any
		expectErrs  bool
	}{
		{
			name: "Immutable Count",
			newResource: &ResourceSpec{
				Count: pointerToInt(10),
			},
			oldResource: &ResourceSpec{
				Count: pointerToInt(5),
			},
			errContent: "field is immutable",
			expectErrs: true,
		},
		// NAP Enabled Cases
		{
			name: "NAP enabled - change instanceType (invalid)",
			newResource: &ResourceSpec{
				InstanceType: "new_type",
				Count:        pointerToInt(1),
			},
			oldResource: &ResourceSpec{
				InstanceType: "old_type",
				Count:        pointerToInt(1),
			},
			provisioner: env.NodeProvisionerAzureGPU,
			errContent:  "instanceType cannot be changed once set when node auto-provisioning is enabled",
			expectErrs:  true,
		},
		{
			name: "NAP enabled - clear instanceType (invalid)",
			newResource: &ResourceSpec{
				InstanceType: "", // Trying to clear instanceType
				Count:        pointerToInt(1),
			},
			oldResource: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(1),
			},
			provisioner: env.NodeProvisionerAzureGPU,
			errContent:  "instanceType is required when node auto-provisioning is enabled",
			expectErrs:  true,
		},
		{
			name: "NAP enabled - set instanceType initially (valid)",
			newResource: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5", // Setting for first time
				Count:        pointerToInt(1),
			},
			oldResource: &ResourceSpec{
				InstanceType: "", // Was empty
				Count:        pointerToInt(1),
			},
			provisioner: env.NodeProvisionerAzureGPU,
			errContent:  "",
			expectErrs:  false,
		},
		{
			name: "NAP enabled - keep same instanceType (valid)",
			newResource: &ResourceSpec{
				InstanceType: "same_type",
				Count:        pointerToInt(1),
			},
			oldResource: &ResourceSpec{
				InstanceType: "same_type",
				Count:        pointerToInt(1),
			},
			provisioner: env.NodeProvisionerAzureGPU,
			errContent:  "",
			expectErrs:  false,
		},
		// NAP Disabled Cases
		{
			name: "NAP disabled - clear instanceType (valid upgrade path)",
			newResource: &ResourceSpec{
				InstanceType: "", // Clearing instanceType
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"gpu": "v100"},
				},
			},
			oldResource: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5", // Had instanceType from v0.7
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"gpu": "v100"}, // Same labelSelector
				},
			},
			provisioner: env.NodeProvisionerBYO, // NAP disabled (BYO mode)
			errContent:  "",
			expectErrs:  false,
		},
		{
			name: "NAP disabled - keep instanceType set (backward compatibility)",
			newResource: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5", // Still has instanceType
				Count:        pointerToInt(1),
			},
			oldResource: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5", // Had instanceType from v0.7
				Count:        pointerToInt(1),
			},
			provisioner: env.NodeProvisionerBYO, // NAP disabled (BYO mode)
			expectErrs:  false,
		},
		{
			name: "NAP disabled - change to different instanceType (invalid, immutable once set)",
			newResource: &ResourceSpec{
				InstanceType: "new_type",
				Count:        pointerToInt(1),
			},
			oldResource: &ResourceSpec{
				InstanceType: "old_type",
				Count:        pointerToInt(1),
			},
			provisioner: env.NodeProvisionerBYO,
			errContent:  "instanceType cannot be changed once set",
			expectErrs:  true,
		},
		{
			name: "NAP disabled - instanceType already empty (valid)",
			newResource: &ResourceSpec{
				InstanceType: "",
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"gpu": "v100"},
				},
			},
			oldResource: &ResourceSpec{
				InstanceType: "",
				Count:        pointerToInt(1),
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"gpu": "v100"},
				},
			},
			provisioner: env.NodeProvisionerBYO, // NAP disabled (BYO mode)
			errContent:  "",
			expectErrs:  false,
		},
		{
			name: "NAP disabled - add instanceType on update (valid, immutable-once-set allows adding)",
			newResource: &ResourceSpec{
				InstanceType: "Standard_NV36ads_A10_v5",
				Count:        pointerToInt(1),
			},
			oldResource: &ResourceSpec{
				InstanceType: "",
				Count:        pointerToInt(1),
			},
			provisioner: env.NodeProvisionerBYO,
			errContent:  "",
			expectErrs:  false,
		},
		// LabelSelector immutability
		{
			name: "Immutable LabelSelector",
			newResource: &ResourceSpec{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"key1": "value1"}},
			},
			oldResource: &ResourceSpec{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"key2": "value2"}},
			},
			errContent: "field is immutable",
			expectErrs: true,
		},
		{
			name: "Valid Update with all fields unchanged",
			newResource: &ResourceSpec{
				Count:         pointerToInt(5),
				InstanceType:  "same_type",
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"key": "value"}},
			},
			oldResource: &ResourceSpec{
				Count:         pointerToInt(5),
				InstanceType:  "same_type",
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"key": "value"}},
			},
			provisioner: env.NodeProvisionerAzureGPU,
			errContent:  "",
			expectErrs:  false,
		},
	}

	// Run the tests
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := tc.newResource.validateUpdate(testCtx(withNodeProvisioner(tc.provisioner)), tc.oldResource)
			hasErrs := errs != nil
			if hasErrs != tc.expectErrs {
				t.Errorf("validateUpdate() errors = %v, expectErrs %v", errs, tc.expectErrs)
			}

			// If there is an error and errContent is not empty, check that the error contains the expected content.
			if hasErrs && tc.errContent != "" {
				errMsg := errs.Error()
				if !strings.Contains(errMsg, tc.errContent) {
					t.Errorf("validateUpdate() error message = %v, expected to contain = %v", errMsg, tc.errContent)
				}
			}
		})
	}
}

func TestInferenceSpecValidateCreate(t *testing.T) {
	RegisterValidationTestModels()

	// Create fake client with default ConfigMap
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
		defaultInferenceConfigMapManifest(),
		&v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valid-config",
				Namespace: DefaultReleaseNamespace,
			},
			Data: map[string]string{
				"inference_config.yaml": "a: b",
			},
		},
		&v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "missing-key-config",
				Namespace: DefaultReleaseNamespace,
			},
			Data: map[string]string{
				"other_key": "some value",
			},
		},
	).Build()
	ctx := testCtx(withClient(client))

	tests := []struct {
		name          string
		inferenceSpec *InferenceSpec
		runtimeName   model.RuntimeName
		errContent    string // Content expected error to include, if any
		expectErrs    bool
	}{
		{
			name: "Invalid Preset Name",
			inferenceSpec: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("Invalid-Preset-Name"),
					},
				},
			},
			errContent: "Unsupported inference preset name",
			expectErrs: true,
		},
		{
			name: "Reserved custom- Preset Name",
			inferenceSpec: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("custom-deadbeef"),
					},
				},
			},
			errContent: "is reserved",
			expectErrs: true,
		},
		{
			name: "Only Template set",
			inferenceSpec: &InferenceSpec{
				Template: &v1.PodTemplateSpec{}, // Assuming a non-nil TemplateSpec implies it's set
			},
			errContent: "",
			expectErrs: false,
		},
		{
			name:          "Preset and Template Unset",
			inferenceSpec: &InferenceSpec{},
			errContent:    "Preset or Template must be specified",
			expectErrs:    true,
		},
		{
			name: "Preset and Template Set",
			inferenceSpec: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("test-validation"),
					},
				},
				Template: &v1.PodTemplateSpec{}, // Assuming a non-nil TemplateSpec implies it's set
			},
			errContent: "Preset and Template cannot be set at the same time",
			expectErrs: true,
		},
		{
			name: "Adapeters more than 10",
			inferenceSpec: func() *InferenceSpec {
				spec := &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation"),
						},
					},
				}
				for i := 1; i <= 11; i++ {
					spec.Adapters = append(spec.Adapters, AdapterSpec{
						Source: &DataSource{
							Name:  fmt.Sprintf("adapter-%d", i),
							Image: fmt.Sprintf("fake.kaito.com/kaito-image:0.0.%d", i),
						},
						Strength: &ValidStrength,
					})
				}
				return spec
			}(),
			errContent: "Number of Adapters exceeds the maximum limit, maximum of 10 allowed",
			expectErrs: true,
		},
		{
			name: "Valid with adapters/vllm",
			inferenceSpec: func() *InferenceSpec {
				spec := &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation"),
						},
					},
				}
				for i := 1; i <= 2; i++ {
					spec.Adapters = append(spec.Adapters, AdapterSpec{
						Source: &DataSource{
							Name:  fmt.Sprintf("adapter-%d", i),
							Image: fmt.Sprintf("fake.kaito.com/kaito-image:0.0.%d", i),
						},
					})
				}
				return spec
			}(),
		},
		{
			name: "Valid with adapters/transformers",
			inferenceSpec: func() *InferenceSpec {
				spec := &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation"),
						},
					},
				}
				for i := 1; i <= 2; i++ {
					spec.Adapters = append(spec.Adapters, AdapterSpec{
						Source: &DataSource{
							Name:  fmt.Sprintf("adapter-%d", i),
							Image: fmt.Sprintf("fake.kaito.com/kaito-image:0.0.%d", i),
						},
						Strength: &ValidStrength,
					})
				}
				return spec
			}(),
			runtimeName: model.RuntimeNameHuggingfaceTransformers,
		},
		{
			name: "Valid with volume adapters/vllm",
			inferenceSpec: func() *InferenceSpec {
				spec := &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation"),
						},
					},
				}
				for i := 1; i <= 2; i++ {
					spec.Adapters = append(spec.Adapters, AdapterSpec{
						Source: &DataSource{
							Name: fmt.Sprintf("adapter-%d", i),
							Volume: &v1.VolumeSource{
								PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
									ClaimName: fmt.Sprintf("pvc-adapter-%d", i),
								},
							},
						},
					})
				}
				return spec
			}(),
		},
		{
			name: "Adapters with strength/vllm",
			inferenceSpec: func() *InferenceSpec {
				spec := &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation"),
						},
					},
				}
				for i := 1; i <= 2; i++ {
					spec.Adapters = append(spec.Adapters, AdapterSpec{
						Source: &DataSource{
							Name:  fmt.Sprintf("adapter-%d", i),
							Image: fmt.Sprintf("fake.kaito.com/kaito-image:0.0.%d", i),
						},
						Strength: &ValidStrength,
					})
				}
				return spec
			}(),
			errContent: "vLLM does not support adapter strength",
			expectErrs: true,
		},
		{
			name: "Adapters names are duplicated",
			inferenceSpec: func() *InferenceSpec {
				spec := &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation"),
						},
					},
				}
				for i := 1; i <= 2; i++ {
					spec.Adapters = append(spec.Adapters, AdapterSpec{
						Source: &DataSource{
							Name:  "Adapter",
							Image: fmt.Sprintf("fake.kaito.com/kaito-image:0.0.%d", i),
						},
						Strength: &ValidStrength,
					})
				}
				return spec
			}(),
			errContent: "",
			expectErrs: true,
		},
		{
			name: "Valid Preset",
			inferenceSpec: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("test-validation"),
					},
				},
			},
			errContent: "Duplicate adapter source name found:",
			expectErrs: false,
		},
		{
			name: "Config specified with valid ConfigMap",
			inferenceSpec: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("test-validation"),
					},
				},
				Config: "valid-config",
			},
			errContent: "",
			expectErrs: false,
		},
		{
			name: "download model at runtime with access secret",
			inferenceSpec: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("test-validation-download"),
					},
					PresetOptions: PresetOptions{
						ModelAccessSecret: "test-secret",
					},
				},
			},
		},
		{
			name: "download model at runtime but no access secret",
			inferenceSpec: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("test-validation-download"),
					},
				},
			},
			errContent: "This preset requires authentication and needs a modelAccessSecret with HF_TOKEN key under presetOptions to download the model",
			expectErrs: true,
		},
		{
			name: "public preset with optional access secret",
			inferenceSpec: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("test-validation"),
					},
					PresetOptions: PresetOptions{
						ModelAccessSecret: "test-secret",
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// If the test expects an error, setup defer function to catch the panic.
			if tc.expectErrs {
				defer func() {
					if r := recover(); r != nil {
						// Check if the recovered panic matches the expected error content.
						if errContent, ok := r.(string); ok && strings.Contains(errContent, tc.errContent) {
							return
						}
						t.Errorf("unexpected panic: %v", r)
					}
				}()
			}
			runtime := model.RuntimeNameVLLM
			if tc.runtimeName != "" {
				runtime = tc.runtimeName
			}
			errs := tc.inferenceSpec.validateCreate(ctx, runtime, DefaultReleaseNamespace)
			hasErrs := errs != nil
			if hasErrs != tc.expectErrs {
				t.Errorf("validateCreate() errors = %v, expectErrs %v", errs, tc.expectErrs)
			}

			// If there is an error and errContent is not empty, check that the error contains the expected content.
			if hasErrs && tc.errContent != "" {
				errMsg := errs.Error()
				if !strings.Contains(errMsg, tc.errContent) {
					t.Errorf("validateCreate() error message = %v, expected to contain = %v", errMsg, tc.errContent)
				}
			}
		})
	}
}

func TestAdapterSpecValidateCreateorUpdate(t *testing.T) {
	RegisterValidationTestModels()
	tests := []struct {
		name        string
		adapterSpec *AdapterSpec
		errContent  string // Content expected error to include, if any
		expectErrs  bool
	}{
		{
			name: "Missing Source",
			adapterSpec: &AdapterSpec{
				Strength: &ValidStrength,
			},
			errContent: "Source",
			expectErrs: true,
		},
		{
			name: "Missing Source Name",
			adapterSpec: &AdapterSpec{
				Source: &DataSource{
					Image: "fake.kaito.com/kaito-image:0.0.1",
				},
				Strength: &ValidStrength,
			},
			errContent: "Name of Adapter field must be specified",
			expectErrs: true,
		},
		{
			name: "Invalid Strength, not a number",
			adapterSpec: &AdapterSpec{
				Source: &DataSource{
					Name:  "Adapter-1",
					Image: "fake.kaito.com/kaito-image:0.0.1",
				},
				Strength: &InvalidStrength1,
			},
			errContent: "Invalid strength value for Adapter 'Adapter-1'",
			expectErrs: true,
		},
		{
			name: "Invalid Strength, larger than 1",
			adapterSpec: &AdapterSpec{
				Source: &DataSource{
					Name:  "Adapter-1",
					Image: "fake.kaito.com/kaito-image:0.0.1",
				},
				Strength: &InvalidStrength2,
			},
			errContent: "Strength value for Adapter 'Adapter-1' must be between 0 and 1",
			expectErrs: true,
		},
		{
			name: "Invalid Source Name, longer than 253",
			adapterSpec: &AdapterSpec{
				Source: &DataSource{
					Name:  invalidSourceName,
					Image: "fake.kaito.com/kaito-image:0.0.1",
				},
				Strength: &ValidStrength,
			},
			errContent: "invalid value",
			expectErrs: true,
		},
		{
			name: "Valid Adapter",
			adapterSpec: &AdapterSpec{
				Source: &DataSource{
					Name:  "adapter-1",
					Image: "fake.kaito.com/kaito-image:0.0.1",
				},
			},
			errContent: "",
			expectErrs: false,
		},
		{
			name: "Valid Adapter with Volume source",
			adapterSpec: &AdapterSpec{
				Source: &DataSource{
					Name: "adapter-1",
					Volume: &v1.VolumeSource{
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
							ClaimName: "test-pvc",
						},
					},
				},
				Strength: &ValidStrength,
			},
			errContent: "",
			expectErrs: false,
		},
		{
			name: "Missing both Image and Volume",
			adapterSpec: &AdapterSpec{
				Source: &DataSource{
					Name: "adapter-1",
				},
				Strength: &ValidStrength,
			},
			errContent: "Either Image or Volume must be specified for adapter source",
			expectErrs: true,
		},
		{
			name: "Adapter with unsupported URLs source",
			adapterSpec: &AdapterSpec{
				Source: &DataSource{
					Name: "adapter-1",
					URLs: []string{"https://example.com/adapter.bin"},
				},
				Strength: &ValidStrength,
			},
			errContent: "URLs are not supported as adapter source",
			expectErrs: true,
		},
	}

	// Run the tests
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := tc.adapterSpec.validateCreateorUpdate()
			hasErrs := errs != nil
			if hasErrs != tc.expectErrs {
				t.Errorf("validateUpdate() errors = %v, expectErrs %v", errs, tc.expectErrs)
			}

			// If there is an error and errContent is not empty, check that the error contains the expected content.
			if hasErrs && tc.errContent != "" {
				errMsg := errs.Error()
				if !strings.Contains(errMsg, tc.errContent) {
					t.Errorf("validateUpdate() error message = %v, expected to contain = %v", errMsg, tc.errContent)
				}
			}
		})
	}
}

func TestInferenceSpecValidateUpdate(t *testing.T) {
	tests := []struct {
		name         string
		newInference *InferenceSpec
		oldInference *InferenceSpec
		errContent   string // Content expected error to include, if any
		expectErrs   bool
	}{
		{
			name: "Preset Immutable",
			newInference: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("new-preset"),
					},
				},
			},
			oldInference: &InferenceSpec{
				Preset: &PresetSpec{
					PresetMeta: PresetMeta{
						Name: ModelName("old-preset"),
					},
				},
			},
			errContent: "field is immutable",
			expectErrs: true,
		},
		{
			name: "Template Unset",
			newInference: &InferenceSpec{
				Template: nil,
			},
			oldInference: &InferenceSpec{
				Template: &v1.PodTemplateSpec{},
			},
			errContent: "field cannot be unset/set if it was set/unset",
			expectErrs: true,
		},
		{
			name: "Template Set",
			newInference: &InferenceSpec{
				Template: &v1.PodTemplateSpec{},
			},
			oldInference: &InferenceSpec{
				Template: nil,
			},
			errContent: "field cannot be unset/set if it was set/unset",
			expectErrs: true,
		},
		{
			name: "Template Set",
			newInference: &InferenceSpec{
				Template: &v1.PodTemplateSpec{},
				Adapters: []AdapterSpec{
					{
						Source: &DataSource{
							Name:  "Adapter-1",
							Image: "fake.kaito.com/kaito-image:0.0.1",
						},
					},
					{
						Source: &DataSource{
							Name:  "Adapter-1",
							Image: "fake.kaito.com/kaito-image:0.0.6",
						},
					},
				},
			},
			oldInference: &InferenceSpec{
				Template: nil,
			},
			errContent: "field cannot be unset/set if it was set/unset",
			expectErrs: true,
		},
		{
			name: "Valid Update",
			newInference: &InferenceSpec{
				Template: &v1.PodTemplateSpec{},
			},
			oldInference: &InferenceSpec{
				Template: &v1.PodTemplateSpec{},
			},
			errContent: "",
			expectErrs: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := tc.newInference.validateUpdate(tc.oldInference)
			hasErrs := errs != nil
			if hasErrs != tc.expectErrs {
				t.Errorf("validateUpdate() errors = %v, expectErrs %v", errs, tc.expectErrs)
			}

			// If there is an error and errContent is not empty, check that the error contains the expected content.
			if hasErrs && tc.errContent != "" {
				errMsg := errs.Error()
				if !strings.Contains(errMsg, tc.errContent) {
					t.Errorf("validateUpdate() error message = %v, expected to contain = %v", errMsg, tc.errContent)
				}
			}
		})
	}
}

func TestWorkspaceValidateCreate(t *testing.T) {
	tests := []struct {
		name      string
		workspace *Workspace
		wantErr   bool
		errField  string
	}{
		{
			name: "Neither Inference nor Tuning specified",
			workspace: &Workspace{
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5",
					Count:        pointerToInt(1),
				},
			},
			wantErr:  true,
			errField: "neither",
		},
		{
			name: "Both Inference and Tuning specified",
			workspace: &Workspace{
				Inference: &InferenceSpec{},
				Tuning:    &TuningSpec{},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5",
					Count:        pointerToInt(1),
				},
			},
			wantErr:  true,
			errField: "both",
		},
		{
			name: "Only Inference specified",
			workspace: &Workspace{
				Inference: &InferenceSpec{},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5",
					Count:        pointerToInt(1),
				},
			},
			wantErr:  false,
			errField: "",
		},
		{
			name: "Only Tuning specified",
			workspace: &Workspace{
				Tuning: &TuningSpec{Input: &DataSource{}},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5",
					Count:        pointerToInt(1),
				},
			},
			wantErr:  false,
			errField: "",
		},
		{
			name: "Unsupported node image family annotation",
			workspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						AnnotationNodeImageFamily: "CustomLinux",
					},
				},
				Inference: &InferenceSpec{},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5",
					Count:        pointerToInt(1),
				},
			},
			wantErr:  true,
			errField: AnnotationNodeImageFamily,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.workspace.validateCreate(testCtx())
			if (errs != nil) != tt.wantErr {
				t.Errorf("validateCreate() error = %v, wantErr %v", errs, tt.wantErr)
			}
			if errs != nil && !strings.Contains(errs.Error(), tt.errField) {
				t.Errorf("validateCreate() expected error to contain field %s, but got %s", tt.errField, errs.Error())
			}
		})
	}
}

func TestWorkspaceValidateName(t *testing.T) {
	RegisterValidationTestModels()

	// Create fake client with default ConfigMap
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
		defaultInferenceConfigMapManifest(),
	).Build()
	ctx := testCtx(withClient(client))

	testWorkspace := &Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "testWorkspace",
			Namespace: "kaito",
		},
		Resource: ResourceSpec{
			InstanceType: "Standard_NV36ads_A10_v5",
			Count:        pointerToInt(1),
		},
		Inference: &InferenceSpec{
			Preset: &PresetSpec{
				PresetMeta: PresetMeta{
					Name: ModelName("test-validation-static"),
				},
			},
		},
	}

	tests := []struct {
		name          string
		workspaceName string
		wantErr       bool
		errField      string
		// update validates the Workspace as an update of itself.
		update bool
	}{
		{
			name:          "Valid name",
			workspaceName: "valid-name",
			wantErr:       false,
		},
		{
			name:          "Name with invalid characters",
			workspaceName: "phi-3.5-mini",
			wantErr:       true,
			errField:      "name",
		},
		{
			name:          "Name start with invalid character",
			workspaceName: "-mini",
			wantErr:       true,
			errField:      "name",
		},
		{
			name:          "Name at the maximum length",
			workspaceName: strings.Repeat("a", 52),
			wantErr:       false,
		},
		{
			name:          "Name over the maximum length on create",
			workspaceName: strings.Repeat("a", 53),
			wantErr:       true,
			errField:      "name",
		},
		{
			name:          "Existing name over the maximum length can still be updated",
			workspaceName: strings.Repeat("a", 63),
			wantErr:       false,
			update:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := testWorkspace.DeepCopy()
			workspace.Name = tt.workspaceName
			ctx := ctx
			if tt.update {
				ctx = apis.WithinUpdate(ctx, workspace.DeepCopy())
			}
			errs := workspace.Validate(ctx)
			if (errs != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", errs, tt.wantErr)
			}
			if errs != nil && !strings.Contains(errs.Error(), tt.errField) {
				t.Errorf("Validate() expected error to contain field %s, but got %s", tt.errField, errs.Error())
			}
		})
	}
}

func TestWorkspaceValidatePerformanceModeAnnotation(t *testing.T) {
	RegisterValidationTestModels()

	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
		defaultInferenceConfigMapManifest(),
	).Build()
	ctx := testCtx(withClient(client))

	baseWorkspace := &Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-workspace",
			Namespace: "kaito",
		},
		Resource: ResourceSpec{
			InstanceType: "Standard_NV36ads_A10_v5",
			Count:        pointerToInt(1),
		},
		Inference: &InferenceSpec{
			Preset: &PresetSpec{
				PresetMeta: PresetMeta{
					Name: ModelName("test-validation-static"),
				},
			},
		},
	}

	tests := []struct {
		name        string
		annotations map[string]string
		wantErr     bool
	}{
		{
			name:        "no annotation is valid",
			annotations: nil,
			wantErr:     false,
		},
		{
			name:        "balanced is valid",
			annotations: map[string]string{AnnotationPerformanceMode: "balanced"},
			wantErr:     false,
		},
		{
			name:        "interactivity is valid",
			annotations: map[string]string{AnnotationPerformanceMode: "interactivity"},
			wantErr:     false,
		},
		{
			name:        "throughput is valid",
			annotations: map[string]string{AnnotationPerformanceMode: "throughput"},
			wantErr:     false,
		},
		{
			name:        "unknown value is invalid",
			annotations: map[string]string{AnnotationPerformanceMode: "fast"},
			wantErr:     true,
		},
		{
			name:        "use local weights true is valid",
			annotations: map[string]string{AnnotationUseLocalWeights: "true"},
			wantErr:     false,
		},
		{
			name:        "use local weights false is valid",
			annotations: map[string]string{AnnotationUseLocalWeights: "false"},
			wantErr:     false,
		},
		{
			name:        "use local weights non-boolean is invalid",
			annotations: map[string]string{AnnotationUseLocalWeights: "yes"},
			wantErr:     true,
		},
		{
			name:        "termination grace period of 1 is valid",
			annotations: map[string]string{AnnotationTerminationGracePeriodSeconds: "1"},
			wantErr:     false,
		},
		{
			name:        "termination grace period of 300 is valid",
			annotations: map[string]string{AnnotationTerminationGracePeriodSeconds: "300"},
			wantErr:     false,
		},
		{
			name:        "termination grace period of 0 is invalid",
			annotations: map[string]string{AnnotationTerminationGracePeriodSeconds: "0"},
			wantErr:     true,
		},
		{
			name:        "negative termination grace period is invalid",
			annotations: map[string]string{AnnotationTerminationGracePeriodSeconds: "-1"},
			wantErr:     true,
		},
		{
			name:        "non-integer termination grace period is invalid",
			annotations: map[string]string{AnnotationTerminationGracePeriodSeconds: "5m"},
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := baseWorkspace.DeepCopy()
			ws.Annotations = tt.annotations
			errs := ws.Validate(ctx)
			if (errs != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", errs, tt.wantErr)
			}
		})
	}
}

func TestWorkspaceValidateNodeClassNameAnnotation(t *testing.T) {
	RegisterValidationTestModels()

	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
		defaultInferenceConfigMapManifest(),
	).Build()
	nodeClasses := func(e *env.Env) {
		e.NodeClassNames = func() []string { return []string{"image-family-azure-linux", "image-family-ubuntu"} }
	}
	ctx := testCtx(withClient(client), withNodeProvisioner(env.NodeProvisionerKarpenter), nodeClasses)

	baseWorkspace := &Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-workspace",
			Namespace: "kaito",
		},
		Resource: ResourceSpec{
			InstanceType: "Standard_NV36ads_A10_v5",
			Count:        pointerToInt(1),
		},
		Inference: &InferenceSpec{
			Preset: &PresetSpec{
				PresetMeta: PresetMeta{
					Name: ModelName("test-validation-static"),
				},
			},
		},
	}

	tests := []struct {
		name        string
		annotations map[string]string
		wantErr     bool
	}{
		{
			name:        "no annotation is valid",
			annotations: nil,
			wantErr:     false,
		},
		{
			name:        "empty annotation falls back to the default",
			annotations: map[string]string{AnnotationNodeClassName: ""},
			wantErr:     false,
		},
		{
			name:        "KAITO-managed NodeClass is valid",
			annotations: map[string]string{AnnotationNodeClassName: "image-family-azure-linux"},
			wantErr:     false,
		},
		{
			name:        "NodeClass outside the managed set is rejected",
			annotations: map[string]string{AnnotationNodeClassName: "someone-elses-nodeclass"},
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := baseWorkspace.DeepCopy()
			ws.Annotations = tt.annotations
			errs := ws.Validate(ctx)
			if (errs != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", errs, tt.wantErr)
			}
		})
	}

	// The annotation is inert unless karpenter is provisioning nodes, so it must not
	// block Workspaces on other provisioners.
	t.Run("annotation is ignored when the provisioner is not karpenter", func(t *testing.T) {
		byoCtx := testCtx(withClient(client), withNodeProvisioner(env.NodeProvisionerBYO), nodeClasses)

		ws := baseWorkspace.DeepCopy()
		ws.Annotations = map[string]string{AnnotationNodeClassName: "someone-elses-nodeclass"}
		if errs := ws.Validate(byoCtx); errs != nil {
			t.Errorf("Validate() unexpected error for non-karpenter provisioner: %v", errs)
		}
	})

	// A Workspace that predates this validation must stay updatable — otherwise its
	// finalizer can never be removed and it becomes undeletable.
	t.Run("unchanged pre-existing annotation is allowed on update", func(t *testing.T) {
		old := baseWorkspace.DeepCopy()
		old.Annotations = map[string]string{AnnotationNodeClassName: "legacy-nodeclass"}
		ws := old.DeepCopy()
		errs := ws.Validate(apis.WithinUpdate(ctx, old))
		if errs != nil {
			t.Errorf("Validate() unexpected error for unchanged annotation: %v", errs)
		}
	})

	t.Run("changing to a disallowed annotation is rejected on update", func(t *testing.T) {
		old := baseWorkspace.DeepCopy()
		ws := old.DeepCopy()
		ws.Annotations = map[string]string{AnnotationNodeClassName: "someone-elses-nodeclass"}
		errs := ws.Validate(apis.WithinUpdate(ctx, old))
		if errs == nil || !strings.Contains(errs.Error(), AnnotationNodeClassName) {
			t.Errorf("Validate() expected a %s error when the annotation changes to a disallowed value, got %v",
				AnnotationNodeClassName, errs)
		}
	})
}

func TestWorkspaceCapacityTypeAnnotation(t *testing.T) {
	ctx := testCtx(withNodeProvisioner(env.NodeProvisionerKarpenter))

	for _, value := range []string{"", CapacityTypeOnDemand, CapacityTypeSpot} {
		ws := &Workspace{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{AnnotationCapacityType: value},
		}}
		if errs := ws.validateCapacityTypeAnnotation(ctx); errs != nil {
			t.Errorf("validateCapacityTypeAnnotation() rejected %q: %v", value, errs)
		}
	}

	invalid := &Workspace{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{AnnotationCapacityType: "reserved"},
	}}
	if errs := invalid.validateCapacityTypeAnnotation(ctx); errs == nil {
		t.Fatal("validateCapacityTypeAnnotation() accepted an unsupported value")
	}

	t.Run("valid value is immutable", func(t *testing.T) {
		old := &Workspace{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{AnnotationCapacityType: CapacityTypeOnDemand},
		}}
		updated := old.DeepCopy()
		updated.Annotations[AnnotationCapacityType] = CapacityTypeSpot
		if errs := updated.validateCapacityTypeAnnotationUpdate(ctx, old); errs == nil {
			t.Fatal("validateCapacityTypeAnnotationUpdate() allowed a valid capacity type to change")
		}
	})

	t.Run("invalid legacy value can be repaired", func(t *testing.T) {
		old := invalid.DeepCopy()
		updated := old.DeepCopy()
		updated.Annotations[AnnotationCapacityType] = CapacityTypeOnDemand
		if errs := updated.validateCapacityTypeAnnotationUpdate(ctx, old); errs != nil {
			t.Errorf("validateCapacityTypeAnnotationUpdate() rejected legacy repair: %v", errs)
		}
	})

	t.Run("annotation is inert outside karpenter", func(t *testing.T) {
		if errs := invalid.validateCapacityTypeAnnotation(testCtx(withNodeProvisioner(env.NodeProvisionerBYO))); errs != nil {
			t.Errorf("validateCapacityTypeAnnotation() rejected inert annotation: %v", errs)
		}
	})
}

func TestWorkspaceValidateNAPFeatureGate(t *testing.T) {
	RegisterValidationTestModels()

	// Create fake client with default ConfigMap
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
		defaultInferenceConfigMapManifest(),
	).Build()

	tests := []struct {
		name        string
		workspace   *Workspace
		provisioner env.NodeProvisioner // NodeProvisionerBYO disables node auto-provisioning
		expectErrs  bool
		errContains string
	}{
		{
			name: "NAP enabled - instanceType required",
			workspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace-nap-enabled",
					Namespace: "kaito",
				},
				Resource: ResourceSpec{
					InstanceType: "", // Missing instanceType when NAP enabled
					Count:        pointerToInt(1),
				},
				Inference: &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation-static"),
						},
					},
				},
			},
			provisioner: env.NodeProvisionerAzureGPU,
			expectErrs:  true,
			errContains: "instanceType is required when node auto-provisioning is enabled",
		},
		{
			name: "NAP enabled - instanceType provided (valid)",
			workspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace-nap-enabled-valid",
					Namespace: "kaito",
				},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5", // Valid instanceType when NAP enabled
					Count:        pointerToInt(1),
				},
				Inference: &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation-static"),
						},
					},
				},
			},
			provisioner: env.NodeProvisionerAzureGPU,
			expectErrs:  false,
			errContains: "",
		},
		{
			name: "NAP disabled - instanceType allowed as BYO preference",
			workspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace-nap-disabled",
					Namespace: "kaito",
				},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5",
					Count:        pointerToInt(1),
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"gpu": "v100",
						},
					},
				},
				Inference: &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation-static"),
						},
					},
				},
			},
			provisioner: env.NodeProvisionerBYO,
			expectErrs:  false,
			errContains: "",
		},
		{
			name: "NAP disabled - instanceType empty (valid)",
			workspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace-nap-disabled-valid",
					Namespace: "kaito",
				},
				Resource: ResourceSpec{
					InstanceType: "", // Valid: empty instanceType when NAP disabled
					Count:        pointerToInt(1),
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"gpu": "v100",
						},
					},
				},
				Inference: &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation-static"),
						},
					},
				},
			},
			provisioner: env.NodeProvisionerBYO, // NAP disabled (BYO mode)
			expectErrs:  false,
			errContains: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(withClient(client), withNodeProvisioner(tc.provisioner))

			// For BYO scenarios, set up fake nodes if needed
			if tc.provisioner == env.NodeProvisionerBYO && tc.workspace.Resource.LabelSelector != nil {
				// Create a test node that matches the label selector
				testNode := v1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-node",
						Labels: map[string]string{
							"gpu":                    "v100",
							"nvidia.com/gpu.product": "NVIDIA-V100-SXM2-16GB",
							"nvidia.com/gpu.count":   "1",
							"nvidia.com/gpu.memory":  "16384",
						},
					},
				}

				// Create new fake client with the test node
				scheme := runtime.NewScheme()
				_ = v1.AddToScheme(scheme)
				client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
					defaultInferenceConfigMapManifest(),
					&testNode,
				).Build()
				ctx = testCtx(withClient(client), withNodeProvisioner(tc.provisioner))
			}

			// Call the full Validate method
			errs := tc.workspace.Validate(ctx)
			hasErrs := errs != nil

			if hasErrs != tc.expectErrs {
				t.Errorf("Validate() errors = %v, expectErrs %v", errs, tc.expectErrs)
			}

			if hasErrs && tc.errContains != "" {
				errMsg := errs.Error()
				if !strings.Contains(errMsg, tc.errContains) {
					t.Errorf("Validate() error message = %v, expected to contain = %v", errMsg, tc.errContains)
				}
			}
		})
	}
}

func TestWorkspaceValidateDeletingSkipsValidation(t *testing.T) {
	old := &Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-workspace",
			Namespace:   "default",
			Annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "invalid"},
			Finalizers:  []string{"workspace.kaito.sh/finalizer"},
		},
	}
	deleting := old.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = nil

	if errs := deleting.Validate(apis.WithinUpdate(context.Background(), old)); errs != nil {
		t.Fatalf("Validate() should allow finalizer removal during deletion, got %v", errs)
	}
}

func TestWorkspaceValidateUpdate(t *testing.T) {
	RegisterValidationTestModels()

	// Create fake client
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
		defaultInferenceConfigMapManifest(),
	).Build()

	tests := []struct {
		name         string
		oldWorkspace *Workspace
		newWorkspace *Workspace
		provisioner  env.NodeProvisioner // NodeProvisionerBYO disables node auto-provisioning
		expectErrs   bool
		errFields    []string // Fields we expect to have errors
		errContent   string
	}{
		{
			name:         "Inference toggled on",
			oldWorkspace: &Workspace{},
			newWorkspace: &Workspace{
				Inference: &InferenceSpec{},
			},
			expectErrs: true,
			errFields:  []string{"inference"},
		},
		{
			name: "Inference toggled off",
			oldWorkspace: &Workspace{
				Inference: &InferenceSpec{Preset: &PresetSpec{}},
			},
			newWorkspace: &Workspace{},
			expectErrs:   true,
			errFields:    []string{"inference"},
		},
		{
			name:         "Tuning toggled on",
			oldWorkspace: &Workspace{},
			newWorkspace: &Workspace{
				Tuning: &TuningSpec{Input: &DataSource{}},
			},
			expectErrs: true,
			errFields:  []string{"tuning"},
		},
		{
			name: "Tuning toggled off",
			oldWorkspace: &Workspace{
				Tuning: &TuningSpec{Input: &DataSource{}},
			},
			newWorkspace: &Workspace{},
			expectErrs:   true,
			errFields:    []string{"tuning"},
		},
		{
			name: "No toggling",
			oldWorkspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "kaito",
				},
				Tuning: &TuningSpec{Input: &DataSource{}, Output: &DataDestination{Image: "test-image:latest", ImagePushSecret: "secret"}},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5",
					Count:        pointerToInt(1),
				},
			},
			newWorkspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-workspace",
					Namespace: "kaito",
				},
				Tuning: &TuningSpec{Input: &DataSource{}, Output: &DataDestination{Image: "test-image:latest", ImagePushSecret: "secret"}},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5",
					Count:        pointerToInt(1),
				},
			},
			expectErrs: false,
		},
		{
			name: "Upgrade scenario - v0.7 workspace with instanceType when disableNAP=true",
			oldWorkspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "v07-workspace",
					Namespace: "kaito",
				},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV36ads_A10_v5", // Created in v0.7 with instanceType
					Count:        pointerToInt(1),
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"gpu": "nvidia",
						},
					},
				},
				Inference: &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation-static"),
						},
					},
				},
			},
			newWorkspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "v07-workspace",
					Namespace: "kaito",
				},
				Resource: ResourceSpec{
					InstanceType: "", // CLEARED when upgrading to v0.8 with disableNAP=true
					Count:        pointerToInt(1),
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"gpu": "nvidia",
						},
					},
				},
				Inference: &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation-static"),
						},
					},
				},
			},
			provisioner: env.NodeProvisionerBYO, // Upgrading to v0.8 with disableNAP=true
			expectErrs:  false,                  // Should NOT fail during UPDATE when clearing instanceType
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Call Validate with baseline to simulate UPDATE operation
			ctx := apis.WithinUpdate(testCtx(withClient(client), withNodeProvisioner(tt.provisioner)), tt.oldWorkspace)
			errs := tt.newWorkspace.Validate(ctx)
			hasErrs := errs != nil

			if hasErrs != tt.expectErrs {
				t.Errorf("validateUpdate() errors = %v, expectErrs %v", errs, tt.expectErrs)
			}

			if hasErrs {
				for _, field := range tt.errFields {
					if !strings.Contains(errs.Error(), field) {
						t.Errorf("validateUpdate() expected errors to contain field %s, but got %s", field, errs.Error())
					}
				}
				if tt.errContent != "" && !strings.Contains(errs.Error(), tt.errContent) {
					t.Errorf("validateUpdate() expected errors to contain %q, but got %s", tt.errContent, errs.Error())
				}
			}
		})
	}
}

func TestTuningSpecValidateCreate(t *testing.T) {
	RegisterValidationTestModels()

	// Create fake client with default ConfigMap
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(defaultConfigMapManifest(), qloraConfigMapManifest()).Build()
	ctx := testCtx(withClient(client))

	tests := []struct {
		name       string
		tuningSpec *TuningSpec
		wantErr    bool
		errFields  []string // Fields we expect to have errors
	}{
		{
			name: "All fields valid",
			tuningSpec: &TuningSpec{
				Input:  &DataSource{Name: "valid-input", Image: "kaito.azurecr.io/test:0.0.0"},
				Output: &DataDestination{Image: "kaito.azurecr.io/test:0.0.0", ImagePushSecret: "secret"},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
				Method: TuningMethodLora,
			},
			wantErr:   false,
			errFields: nil,
		},
		{
			name: "Verify QLoRA Config",
			tuningSpec: &TuningSpec{
				Input:  &DataSource{Name: "valid-input", Image: "kaito.azurecr.io/test:0.0.0"},
				Output: &DataDestination{Image: "kaito.azurecr.io/test:0.0.0", ImagePushSecret: "secret"},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
				Method: TuningMethodQLora,
			},
			wantErr:   false,
			errFields: nil,
		},
		{
			name: "Missing Input",
			tuningSpec: &TuningSpec{
				Output: &DataDestination{Image: "kaito.azurecr.io/test:0.0.0", ImagePushSecret: ""},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
				Method: TuningMethodLora,
			},
			wantErr:   true,
			errFields: []string{"Input"},
		},
		{
			name: "Missing Output",
			tuningSpec: &TuningSpec{
				Input:  &DataSource{Name: "valid-input"},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
				Method: TuningMethodLora,
			},
			wantErr:   true,
			errFields: []string{"Output"},
		},
		{
			name: "Missing Preset",
			tuningSpec: &TuningSpec{
				Input:  &DataSource{Name: "valid-input"},
				Output: &DataDestination{Image: "kaito.azurecr.io/test:0.0.0", ImagePushSecret: ""},
				Method: TuningMethodLora,
			},
			wantErr:   true,
			errFields: []string{"Preset"},
		},
		{
			name: "Invalid Preset",
			tuningSpec: &TuningSpec{
				Input:  &DataSource{Name: "valid-input"},
				Output: &DataDestination{Image: "kaito.azurecr.io/test:0.0.0", ImagePushSecret: ""},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("invalid-preset")}},
				Method: TuningMethodLora,
			},
			wantErr:   true,
			errFields: []string{"presetName"},
		},
		{
			name: "Invalid Method",
			tuningSpec: &TuningSpec{
				Input:  &DataSource{Name: "valid-input"},
				Output: &DataDestination{Image: "kaito.azurecr.io/test:0.0.0", ImagePushSecret: ""},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
				Method: "invalid-method",
			},
			wantErr:   true,
			errFields: []string{"Method"},
		},
		{
			name: "Invalid Input Source Casing",
			tuningSpec: &TuningSpec{
				Input:  &DataSource{Name: "valid-input", Image: "kaito.azurecr.io/INPUT:0.0.0"},
				Output: &DataDestination{Image: "kaito.azurecr.io/output:0.0.0", ImagePushSecret: "secret"},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
				Method: TuningMethodLora,
			},
			wantErr:   true,
			errFields: []string{"Image"},
		},
		{
			name: "Invalid Output Destination Casing",
			tuningSpec: &TuningSpec{
				Input:  &DataSource{Name: "valid-input", Image: "kaito.azurecr.io/input:0.0.0"},
				Output: &DataDestination{Image: "kaito.azurecr.io/OUTPUT:0.0.0", ImagePushSecret: "secret"},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
				Method: TuningMethodLora,
			},
			wantErr:   true,
			errFields: []string{"Image"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.tuningSpec.validateCreate(ctx, "WORKSPACE_NAMESPACE")
			hasErrs := errs != nil

			if hasErrs != tt.wantErr {
				t.Errorf("validateCreate() errors = %v, wantErr %v", errs, tt.wantErr)
			}

			if hasErrs {
				for _, field := range tt.errFields {
					if !strings.Contains(errs.Error(), field) {
						t.Errorf("validateCreate() expected errors to contain field %s, but got %s", field, errs.Error())
					}
				}
			}
		})
	}
}

func TestTuningSpecValidateUpdate(t *testing.T) {
	RegisterValidationTestModels()
	tests := []struct {
		name       string
		oldTuning  *TuningSpec
		newTuning  *TuningSpec
		expectErrs bool
		errFields  []string // Fields we expect to have errors
	}{
		{
			name: "No changes",
			oldTuning: &TuningSpec{
				Input:  &DataSource{Name: "input1"},
				Output: &DataDestination{Image: "kaito.azurecr.io/test:0.0.0"},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
				Method: TuningMethodLora,
			},
			newTuning: &TuningSpec{
				Input:  &DataSource{Name: "input1"},
				Output: &DataDestination{Image: "kaito.azurecr.io/test:0.0.0"},
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
				Method: TuningMethodLora,
			},
			expectErrs: false,
		},
		{
			name: "Preset changed",
			oldTuning: &TuningSpec{
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}},
			},
			newTuning: &TuningSpec{
				Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("invalid-preset")}},
			},
			expectErrs: true,
			errFields:  []string{"Preset"},
		},
		{
			name: "Method changed",
			oldTuning: &TuningSpec{
				Method: TuningMethodLora,
			},
			newTuning: &TuningSpec{
				Method: TuningMethodQLora,
			},
			expectErrs: true,
			errFields:  []string{"Method"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.newTuning.validateUpdate(tt.oldTuning)
			hasErrs := errs != nil

			if hasErrs != tt.expectErrs {
				t.Errorf("validateUpdate() errors = %v, expectErrs %v", errs, tt.expectErrs)
			}

			if hasErrs {
				for _, field := range tt.errFields {
					if !strings.Contains(errs.Error(), field) {
						t.Errorf("validateUpdate() expected errors to contain field %s, but got %s", field, errs.Error())
					}
				}
			}
		})
	}
}

func TestDataSourceValidateCreate(t *testing.T) {
	tests := []struct {
		name       string
		dataSource *DataSource
		wantErr    bool
		errField   string // The field we expect to have an error on
	}{
		{
			name: "URLs specified only",
			dataSource: &DataSource{
				URLs: []string{"http://example.com/data"},
			},
			wantErr: false,
		},
		{
			name: "Unsupported URL scheme",
			dataSource: &DataSource{
				URLs: []string{"ftp://example.com/data"},
			},
			wantErr:  true,
			errField: "must use HTTP or HTTPS",
		},
		{
			name: "Loopback URL",
			dataSource: &DataSource{
				URLs: []string{"http://127.0.0.1/data"},
			},
			wantErr:  true,
			errField: "loopback, private, or link-local",
		},
		{
			name: "Private URL",
			dataSource: &DataSource{
				URLs: []string{"http://10.0.0.1/data"},
			},
			wantErr:  true,
			errField: "loopback, private, or link-local",
		},
		{
			name: "Link-local URL",
			dataSource: &DataSource{
				URLs: []string{"http://169.254.169.254/latest/meta-data"},
			},
			wantErr:  true,
			errField: "loopback, private, or link-local",
		},
		{
			name: "IPv6 loopback URL",
			dataSource: &DataSource{
				URLs: []string{"http://[::1]/data"},
			},
			wantErr:  true,
			errField: "loopback, private, or link-local",
		},
		{
			name: "Metadata hostname URL",
			dataSource: &DataSource{
				URLs: []string{"http://metadata.google.internal/computeMetadata/v1"},
			},
			wantErr:  true,
			errField: "local or metadata endpoint",
		},
		{
			name: "Volume specified only",
			dataSource: &DataSource{
				Volume: &v1.VolumeSource{},
			},
			wantErr: false,
		},
		{
			name: "Image specified only",
			dataSource: &DataSource{
				Image: "aimodels.azurecr.io/data-image:latest",
			},
			wantErr: false,
		},
		{
			name: "Image without URL Specified",
			dataSource: &DataSource{
				Image:            "data-image:latest",
				ImagePullSecrets: []string{"imagePushSecret"},
			},
			wantErr: false,
		},
		{
			name: "Image without Tag Specified",
			dataSource: &DataSource{
				Image:            "aimodels.azurecr.io/data-image",
				ImagePullSecrets: []string{"imagePushSecret"},
			},
			wantErr: false,
		},
		{
			name: "Invalid image",
			dataSource: &DataSource{
				Image:            "!ValidImage",
				ImagePullSecrets: []string{"imagePushSecret"},
			},
			wantErr:  true,
			errField: "invalid reference format",
		},
		{
			name:       "None specified",
			dataSource: &DataSource{},
			wantErr:    true,
			errField:   "Exactly one of URLs, Volume, or Image must be specified",
		},
		{
			name: "URLs and Volume specified",
			dataSource: &DataSource{
				URLs:   []string{"http://example.com/data"},
				Volume: &v1.VolumeSource{},
			},
			wantErr:  true,
			errField: "Exactly one of URLs, Volume, or Image must be specified",
		},
		{
			name: "All fields specified",
			dataSource: &DataSource{
				URLs:  []string{"http://example.com/data"},
				Image: "aimodels.azurecr.io/data-image:latest",
			},
			wantErr:  true,
			errField: "Exactly one of URLs, Volume, or Image must be specified",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.dataSource.validateCreate()
			hasErrs := errs != nil

			if hasErrs != tt.wantErr {
				t.Errorf("validateCreate() error = %v, wantErr %v", errs, tt.wantErr)
			}

			if hasErrs && tt.errField != "" && !strings.Contains(errs.Error(), tt.errField) {
				t.Errorf("validateCreate() expected error to contain %s, but got %s", tt.errField, errs.Error())
			}
		})
	}
}

func TestDataSourceValidateUpdate(t *testing.T) {
	tests := []struct {
		name      string
		oldSource *DataSource
		newSource *DataSource
		wantErr   bool
		errFields []string // Fields we expect to have errors
	}{
		{
			name: "No changes",
			oldSource: &DataSource{
				URLs: []string{"http://example.com/data1", "http://example.com/data2"},
				// Volume:           &v1.VolumeSource{},
				Image:            "data-image:latest",
				ImagePullSecrets: []string{"secret1", "secret2"},
			},
			newSource: &DataSource{
				URLs: []string{"http://example.com/data2", "http://example.com/data1"}, // Note the different order, should not matter
				// Volume:           &v1.VolumeSource{},
				Image:            "data-image:latest",
				ImagePullSecrets: []string{"secret2", "secret1"}, // Note the different order, should not matter
			},
			wantErr: false,
		},
		{
			name: "Name changed",
			oldSource: &DataSource{
				Name: "original-dataset",
			},
			newSource: &DataSource{
				Name: "new-dataset",
			},
			wantErr:   true,
			errFields: []string{"Name"},
		},
		{
			name:      "Invalid image",
			oldSource: &DataSource{},
			newSource: &DataSource{
				Image:            "!ValidImage",
				ImagePullSecrets: []string{"imagePushSecret"},
			},
			wantErr:   true,
			errFields: []string{"invalid reference format"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.newSource.validateUpdate(tt.oldSource, true)
			hasErrs := errs != nil

			if hasErrs != tt.wantErr {
				t.Errorf("validateUpdate() error = %v, wantErr %v", errs, tt.wantErr)
			}

			if hasErrs {
				for _, field := range tt.errFields {
					if !strings.Contains(errs.Error(), field) {
						t.Errorf("validateUpdate() expected errors to contain field %s, but got %s", field, errs.Error())
					}
				}
			}
		})
	}
}

func TestDataDestinationValidateCreate(t *testing.T) {
	tests := []struct {
		name            string
		dataDestination *DataDestination
		wantErr         bool
		errField        string // The field we expect to have an error on
	}{
		{
			name:            "No fields specified",
			dataDestination: &DataDestination{},
			wantErr:         true,
			errField:        "Exactly one of Volume or Image must be specified",
		},
		{
			name: "Volume specified only",
			dataDestination: &DataDestination{
				Volume: &v1.VolumeSource{},
			},
			wantErr: false,
		},
		{
			name: "Image specified only",
			dataDestination: &DataDestination{
				Image:           "aimodels.azurecr.io/data-image:latest",
				ImagePushSecret: "imagePushSecret",
			},
			wantErr: false,
		},
		{
			name: "Image without URL Specified",
			dataDestination: &DataDestination{
				Image:           "data-image:latest",
				ImagePushSecret: "imagePushSecret",
			},
			wantErr: false,
		},
		{
			name: "Image without Tag Specified",
			dataDestination: &DataDestination{
				Image:           "aimodels.azurecr.io/data-image",
				ImagePushSecret: "imagePushSecret",
			},
			wantErr: false,
		},
		{
			name: "Invalid image",
			dataDestination: &DataDestination{
				Image:           "!ValidImage",
				ImagePushSecret: "imagePushSecret",
			},
			wantErr:  true,
			errField: "invalid reference format",
		},
		{
			name: "Both fields specified",
			dataDestination: &DataDestination{
				Volume:          &v1.VolumeSource{},
				Image:           "aimodels.azurecr.io/data-image:latest",
				ImagePushSecret: "imagePushSecret",
			},
			wantErr:  true,
			errField: "Exactly one of Volume or Image must be specified",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.dataDestination.validateCreate()
			hasErrs := errs != nil

			if hasErrs != tt.wantErr {
				t.Errorf("validateCreate() error = %v, wantErr %v", errs, tt.wantErr)
			}

			if hasErrs && tt.errField != "" && !strings.Contains(errs.Error(), tt.errField) {
				t.Errorf("validateCreate() expected error to contain %s, but got %s", tt.errField, errs.Error())
			}
		})
	}
}

func TestDataDestinationValidateUpdate(t *testing.T) {
	tests := []struct {
		name      string
		oldDest   *DataDestination
		newDest   *DataDestination
		wantErr   bool
		errFields []string // Fields we expect to have errors
	}{
		{
			name: "No changes",
			oldDest: &DataDestination{
				// Volume:          &v1.VolumeSource{},
				Image:           "old-image:latest",
				ImagePushSecret: "old-secret",
			},
			newDest: &DataDestination{
				// Volume:          &v1.VolumeSource{},
				Image:           "old-image:latest",
				ImagePushSecret: "old-secret",
			},
			wantErr: false,
		},
		{
			name:    "Invalid image",
			oldDest: &DataDestination{},
			newDest: &DataDestination{
				Image:           "!ValidImage",
				ImagePushSecret: "imagePushSecret",
			},
			wantErr:   true,
			errFields: []string{"invalid reference format"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.newDest.validateUpdate()
			hasErrs := errs != nil

			if hasErrs != tt.wantErr {
				t.Errorf("validateUpdate() error = %v, wantErr %v", errs, tt.wantErr)
			}

			if hasErrs {
				for _, field := range tt.errFields {
					if !strings.Contains(errs.Error(), field) {
						t.Errorf("validateUpdate() expected errors to contain field %s, but got %s", field, errs.Error())
					}
				}
			}
		})
	}
}

func TestInferenceConfigMapValidation(t *testing.T) {
	RegisterValidationTestModels()

	// Create fake client with test ConfigMaps
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
		// ConfigMap with max-model-len that exceeds ModelTokenLimit (20480 > 4096)
		&v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "invalid-config-exceeds-token-limit",
				Namespace: DefaultReleaseNamespace,
			},
			Data: map[string]string{
				"inference_config.yaml": `
vllm:
  max-model-len: 20480
  gpu-memory-utilization: 0.84
`,
			},
		},
		// ConfigMap with max-model-len set
		&v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valid-config-with-max-model-len",
				Namespace: DefaultReleaseNamespace,
			},
			Data: map[string]string{
				"inference_config.yaml": `
vllm:
  max-model-len: 2048
  gpu-memory-utilization: 0.84
`,
			},
		},
	).Build()
	ctx := testCtx(withClient(client))

	tests := []struct {
		name       string
		workspace  *Workspace
		errContent string // Content expected error to include, if any
		expectErrs bool
	}{
		{
			name: "Valid max-model-len within ModelTokenLimit",
			workspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: DefaultReleaseNamespace,
				},
				Inference: &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation"),
						},
					},
					Config: "valid-config-with-max-model-len",
				},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV72ads_A10_v5", // 2 GPUs with 24GB each (48GB total)
					Count:        pointerToInt(1),
				},
			},
			errContent: "",
			expectErrs: false,
		},
		{
			name: "max-model-len exceeds ModelTokenLimit",
			workspace: &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: DefaultReleaseNamespace,
				},
				Inference: &InferenceSpec{
					Preset: &PresetSpec{
						PresetMeta: PresetMeta{
							Name: ModelName("test-validation"),
						},
					},
					Config: "invalid-config-exceeds-token-limit",
				},
				Resource: ResourceSpec{
					InstanceType: "Standard_NV72ads_A10_v5", // 2 GPUs with 24GB each (48GB total)
					Count:        pointerToInt(1),
				},
			},
			errContent: "max-model-len 20480 exceeds model's maximum supported context window 4096 (ModelTokenLimit)",
			expectErrs: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Call validateInferenceConfig directly
			errs := tc.workspace.validateInferenceConfig(ctx)
			hasErrs := errs != nil

			if hasErrs != tc.expectErrs {
				t.Errorf("validateInferenceConfig() errors = %v, expectErrs %v", errs, tc.expectErrs)
			}

			if hasErrs && tc.errContent != "" {
				errMsg := errs.Error()
				if !strings.Contains(errMsg, tc.errContent) {
					t.Errorf("validateInferenceConfig() error message = %v, expected to contain = %v", errMsg, tc.errContent)
				}
			}
		})
	}
}

func TestWorkspaceValidateStreamingCSIDriver(t *testing.T) {
	RegisterValidationTestModels()

	// Fake client with NO CSIDriver object -> streaming (vllm) workspaces should be rejected,
	// transformers/disabled workspaces should pass (they short-circuit before the lookup).
	scheme := runtime.NewScheme()
	_ = storagev1.AddToScheme(scheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := testCtx(withClient(cl), withFeatures(env.Features{ModelStreaming: true}))

	presetSpec := &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: ModelName("test-validation")}}}

	tests := []struct {
		name         string
		runtimeAnn   string // value for kaito.sh/runtime
		streamingAnn string // value for kaito.sh/model-streaming ("" = unset)
		wantErr      bool
	}{
		{"vllm streaming, no CSI driver -> reject", "vllm", "", true},
		{"transformers -> skip (no reject)", "transformers", "", false},
		{"disabled annotation -> skip (no reject)", "vllm", "disabled", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			anns := map[string]string{AnnotationWorkspaceRuntime: tc.runtimeAnn}
			if tc.streamingAnn != "" {
				anns[AnnotationModelStreaming] = tc.streamingAnn
			}
			w := &Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "ws", Namespace: "default", Annotations: anns},
				Inference:  presetSpec,
			}
			err := w.validateStreamingCSIDriver(ctx)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateStreamingCSIDriver() err=%v wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestWorkspaceValidateSpeculativeDecoding(t *testing.T) {
	intPtr := func(i int) *int { return &i }
	tests := []struct {
		name        string
		annotations map[string]string
		inference   *InferenceSpec
		count       *int
		wantErr     bool
	}{
		{
			name:        "no annotation - pass",
			annotations: map[string]string{},
			inference:   &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "deepseek-r1-0528"}}},
			wantErr:     false,
		},
		{
			name:        "false annotation - pass",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "false"},
			inference:   &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "deepseek-r1-0528"}}},
			wantErr:     false,
		},
		{
			name:        "invalid annotation value",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "yes"},
			inference:   &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "deepseek-r1-0528"}}},
			wantErr:     true,
		},
		{
			name:        "true with supported preset - pass",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "true"},
			inference:   &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "deepseek-r1-0528"}}},
			wantErr:     false,
		},
		{
			name:        "true with second supported preset - pass",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "true"},
			inference:   &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "deepseek-v3-0324"}}},
			wantErr:     false,
		},
		{
			name:        "true with unsupported preset - accepted (falls back to ngram)",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "true"},
			inference:   &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "llama-3.1-8b-instruct"}}},
			wantErr:     false,
		},
		{
			name:        "true with no preset",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "true"},
			inference:   nil,
			wantErr:     true,
		},
		{
			name:        "true with tuning only (no inference)",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "true"},
			inference:   nil,
			wantErr:     true,
		},
		{
			name:        "true with resource.count>1 + mtp preset allowed (PP-compatible)",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "true"},
			inference:   &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "deepseek-r1-0528"}}},
			count:       intPtr(2),
			wantErr:     false,
		},
		{
			name:        "true with resource.count>1 + ngram fallback allowed (PP-compatible)",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "true"},
			inference:   &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "llama-3.1-8b-instruct"}}},
			count:       intPtr(2),
			wantErr:     false,
		},
		{
			name:        "true with resource.count=1 pass",
			annotations: map[string]string{AnnotationEnableSpeculativeDecoding: "true"},
			inference:   &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "deepseek-r1-0528"}}},
			count:       intPtr(1),
			wantErr:     false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := &Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "ws",
					Namespace:   "default",
					Annotations: tc.annotations,
				},
				Inference: tc.inference,
			}
			if tc.count != nil {
				//nolint:staticcheck //SA1019: deprecate Resource.Count field
				w.Resource.Count = tc.count
			}
			errs := w.validateSpeculativeDecoding(context.Background())
			if (errs != nil) != tc.wantErr {
				t.Errorf("validateSpeculativeDecoding() err=%v wantErr=%v", errs, tc.wantErr)
			}
		})
	}
}

func TestValidateCreate_InvalidSpeculativeDecodingValueReportedOnce(t *testing.T) {
	w := &Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ws",
			Namespace: "default",
			Annotations: map[string]string{
				AnnotationEnableSpeculativeDecoding: "yes",
			},
		},
		Resource:  ResourceSpec{InstanceType: "Standard_NC24ads_A100_v4"},
		Inference: &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "deepseek-r1-0528"}}},
	}

	errs := w.ValidateCreate(context.Background())
	if errs == nil {
		t.Fatal("ValidateCreate() expected error, got nil")
	}
	fieldRef := fmt.Sprintf("metadata.annotations[%s]", AnnotationEnableSpeculativeDecoding)
	if got := strings.Count(errs.Error(), fieldRef); got != 1 {
		t.Fatalf("expected exactly one validation error for %s, got %d: %v", fieldRef, got, errs)
	}
}

// Existing label-only workloads must not depend on the admission-time node inventory
// for metadata changes or ordinary same-runtime image upgrades.
func TestValidateUpdateLabelOnlyDoesNotRevalidateNodeInventory(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*v1.NodeList); ok {
			t.Error("update must not list nodes for create-time CPU validation")
		}
		return fmt.Errorf("node inventory unavailable")
	}}).Build()
	for _, preset := range []bool{false, true} {
		t.Run(fmt.Sprintf("preset=%t", preset), func(t *testing.T) {
			one := 1
			old := &Workspace{ObjectMeta: metav1.ObjectMeta{Name: "cpu", Namespace: "default", Annotations: map[string]string{AnnotationWorkspaceRuntime: "vllm"}}, Resource: ResourceSpec{Count: &one, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "cpu"}}}, Inference: &InferenceSpec{Template: &v1.PodTemplateSpec{Spec: v1.PodSpec{Containers: []v1.Container{{Name: "cpu", Image: "example.com/cpu:v1"}}}}}}
			if preset {
				old.Inference = &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "phi-3-mini-4k-instruct"}}}
			}
			updated := old.DeepCopy()
			updated.Labels = map[string]string{"owner": "team"}
			if !preset {
				updated.Inference.Template.Spec.Containers[0].Image = "example.com/cpu:v2"
			}
			if errs := updated.ValidateUpdate(testCtx(withClient(kubeClient), withNodeProvisioner(env.NodeProvisionerBYO)), old); errs != nil {
				t.Fatalf("ordinary CPU update rejected: %v", errs)
			}
		})
	}
}

func TestTuningSpecValidateCreateUnknownReleaseNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	ctx := testCtx(
		withClient(fake.NewClientBuilder().WithScheme(scheme).Build()),
		func(e *env.Env) { e.ReleaseNamespace = "" },
	)
	spec := &TuningSpec{Method: TuningMethodLora}
	errs := spec.validateCreate(ctx, "default")
	if errs == nil || !strings.Contains(errs.Error(), "Failed to determine release namespace") {
		t.Fatalf("validateCreate() error = %v, want release namespace error", errs)
	}
}

func TestValidateCreateWithInferenceBYOWithoutClient(t *testing.T) {
	RegisterValidationTestModels()
	r := &ResourceSpec{
		Count:         pointerToInt(1),
		LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "gpu"}},
	}
	spec := &InferenceSpec{Preset: &PresetSpec{PresetMeta: PresetMeta{Name: "test-validation"}}}
	errs := r.validateCreateWithInference(testCtx(withNodeProvisioner(env.NodeProvisionerBYO)), spec, false, model.RuntimeNameVLLM, "")
	if errs == nil || !strings.Contains(errs.Error(), env.ErrNoClient.Error()) {
		t.Fatalf("validateCreateWithInference() error = %v, want missing client error", errs)
	}
}

func TestValidateTrainingArgsOutputDir(t *testing.T) {
	tests := []struct {
		name      string
		outputDir string
		wantErr   bool
	}{
		{name: "relative dir", outputDir: "out"},
		{name: "absolute dir under base", outputDir: "/mnt/out"},
		{name: "absolute path sharing base prefix is joined under base", outputDir: "/mnt-evil/x"},
		{name: "sibling of base via traversal", outputDir: "../mnt-evil", wantErr: true},
		{name: "sibling of base via traversal from base", outputDir: "/mnt/../mnt-evil", wantErr: true},
		{name: "outside base via traversal from base", outputDir: "/mnt/../etc", wantErr: true},
		{name: "base itself", outputDir: "/mnt", wantErr: true},
		{name: "empty", outputDir: "", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cm := &v1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "ns"},
				Data: map[string]string{
					"training_config.yaml": fmt.Sprintf("training_config:\n  TrainingArguments:\n    output_dir: %q\n", tc.outputDir),
				},
			}
			if err := validateTrainingArgsViaConfigMap(cm); (err != nil) != tc.wantErr {
				t.Errorf("validateTrainingArgsViaConfigMap(%q) err=%v wantErr=%v", tc.outputDir, err, tc.wantErr)
			}
		})
	}
}

const (
	childImmutableMsg = "adapters are immutable on a Workspace created by an InferenceSet"
	servedNameMsg     = "must not set served-model-name"
)

func imageAdapter(name string) AdapterSpec {
	return AdapterSpec{Source: &DataSource{Name: name, Image: "registry.example.com/" + name + ":1"}}
}

func volumeAdapter(name string, vs *v1.VolumeSource) AdapterSpec {
	return AdapterSpec{Source: &DataSource{Name: name, Volume: vs}}
}

var (
	pvcVolume      = &v1.VolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: "adapters"}}
	hostPathVolume = &v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/adapters"}}
)

func prefixWorkspace(preset string, annotations map[string]string, adapters ...AdapterSpec) *Workspace {
	return &Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws", Namespace: "kaito", Annotations: annotations},
		Resource:   ResourceSpec{InstanceType: "Standard_NC24ads_A100_v4", Count: pointerToInt(1)},
		Inference: &InferenceSpec{
			Preset:   &PresetSpec{PresetMeta: PresetMeta{Name: ModelName(preset)}},
			Adapters: adapters,
		},
	}
}

func inferenceConfigMap(name, vllmYAML string) *v1.ConfigMap {
	return &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kaito"},
		Data:       map[string]string{"inference_config.yaml": "vllm:\n" + vllmYAML},
	}
}

func adapterTestCtx(t *testing.T) context.Context {
	t.Helper()
	RegisterValidationTestModels()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
		inferenceConfigMap("override-dash", "  served-model-name: other\n"),
		inferenceConfigMap("override-underscore", "  served_model_name: other\n"),
		inferenceConfigMap("plain", "  max-model-len: \"2048\"\n"),
	).Build()
	return testCtx(withClient(cl))
}

func errString(err *apis.FieldError) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func assertContains(t *testing.T, err *apis.FieldError, want string, expect bool) {
	t.Helper()
	if got := strings.Contains(errString(err), want); got != expect {
		t.Fatalf("error containing %q = %v, want %v; err: %v", want, got, expect, err)
	}
}

func TestWorkspaceValidateAdapterCreateRules(t *testing.T) {
	ctx := adapterTestCtx(t)
	t.Run("invalid adapter name rejected on create", func(t *testing.T) {
		ws := prefixWorkspace("test-vllm-only", nil, imageAdapter("Bad_Name"))
		assertContains(t, ws.Validate(ctx), "adapters.source.name", true)
	})
	t.Run("nil adapter source rejected on create without panic", func(t *testing.T) {
		ws := prefixWorkspace("test-vllm-only", nil, AdapterSpec{}, imageAdapter("a"))
		assertContains(t, ws.Validate(ctx), "missing field(s): inference.Source", true)
	})
	t.Run("nil adapter source rejected on update without panic", func(t *testing.T) {
		old := prefixWorkspace("test-vllm-only", nil, imageAdapter("a"))
		ws := prefixWorkspace("test-vllm-only", nil, AdapterSpec{}, imageAdapter("a"))
		assertContains(t, ws.Validate(apis.WithinUpdate(ctx, old)), "missing field(s): inference.Source", true)
	})
}

func TestWorkspaceValidateAdapterVolumeAllowlist(t *testing.T) {
	ctx := adapterTestCtx(t)
	const notSupported = `adapter volume type "hostPath" is not supported`
	t.Run("hostPath rejected on create", func(t *testing.T) {
		ws := prefixWorkspace("test-vllm-only", nil, volumeAdapter("a", hostPathVolume))
		err := ws.Validate(ctx)
		assertContains(t, err, notSupported, true)
		assertContains(t, err, "inference.adapters[0].source.volumeSource", true)
	})
	t.Run("pvc accepted on create", func(t *testing.T) {
		ws := prefixWorkspace("test-vllm-only", nil, volumeAdapter("a", pvcVolume))
		assertContains(t, ws.Validate(ctx), "adapter volume", false)
	})
	t.Run("existing hostPath adapter stays updatable", func(t *testing.T) {
		old := prefixWorkspace("test-vllm-only", nil, volumeAdapter("a", hostPathVolume))
		ws := prefixWorkspace("test-vllm-only", map[string]string{"unrelated": "x"}, volumeAdapter("a", hostPathVolume))
		assertContains(t, ws.Validate(apis.WithinUpdate(ctx, old)), notSupported, false)
	})
	t.Run("new hostPath adapter rejected on update", func(t *testing.T) {
		old := prefixWorkspace("test-vllm-only", nil, volumeAdapter("a", pvcVolume))
		ws := prefixWorkspace("test-vllm-only", nil, volumeAdapter("a", pvcVolume), volumeAdapter("b", hostPathVolume))
		assertContains(t, ws.Validate(apis.WithinUpdate(ctx, old)), notSupported, true)
	})
}

func TestWorkspaceValidateInferenceSetChildAdapterUpdate(t *testing.T) {
	ctx := adapterTestCtx(t)
	childMeta := func(ws *Workspace) *Workspace {
		ws.Labels = map[string]string{WorkspaceCreatedByInferenceSetLabel: "is1"}
		return ws
	}
	tests := []struct {
		name   string
		old    *Workspace
		new    *Workspace
		reject bool
	}{
		{
			name:   "child adapter added",
			old:    childMeta(prefixWorkspace("test-vllm-only", nil, imageAdapter("a"))),
			new:    childMeta(prefixWorkspace("test-vllm-only", nil, imageAdapter("a"), imageAdapter("b"))),
			reject: true,
		},
		{
			name:   "child label removed in the same update",
			old:    childMeta(prefixWorkspace("test-vllm-only", nil, imageAdapter("a"))),
			new:    prefixWorkspace("test-vllm-only", nil, imageAdapter("b")),
			reject: true,
		},
		{
			name: "child owned by InferenceSet owner reference only",
			old: func() *Workspace {
				ws := prefixWorkspace("test-vllm-only", nil, imageAdapter("a"))
				ws.OwnerReferences = []metav1.OwnerReference{{APIVersion: GroupVersion.String(), Kind: "InferenceSet", Name: "is1"}}
				return ws
			}(),
			new:    prefixWorkspace("test-vllm-only", nil),
			reject: true,
		},
		{
			name: "child metadata update by controller",
			old:  childMeta(prefixWorkspace("test-vllm-only", nil, imageAdapter("a"))),
			new: func() *Workspace {
				ws := childMeta(prefixWorkspace("test-vllm-only", map[string]string{AnnotationEnableSpeculativeDecoding: "true"}, imageAdapter("a")))
				ws.Labels["team"] = "x"
				return ws
			}(),
		},
		{
			name: "standalone adapter update",
			old:  prefixWorkspace("test-vllm-only", nil, imageAdapter("a")),
			new:  prefixWorkspace("test-vllm-only", nil, imageAdapter("b")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertContains(t, tt.new.Validate(apis.WithinUpdate(ctx, tt.old)), childImmutableMsg, tt.reject)
		})
	}
}

func TestWorkspaceValidateAdapterNamePrefixConfig(t *testing.T) {
	ctx := adapterTestCtx(t)
	withConfig := func(ws *Workspace, cm string) *Workspace {
		ws.Inference.Config = cm
		return ws
	}
	t.Run("create rejects served-model-name override", func(t *testing.T) {
		for _, cm := range []string{"override-dash", "override-underscore"} {
			ws := withConfig(prefixWorkspace("test-vllm-only", nil, imageAdapter("a")), cm)
			assertContains(t, ws.Validate(ctx), servedNameMsg, true)
		}
	})
	t.Run("create allows override without adapters", func(t *testing.T) {
		ws := withConfig(prefixWorkspace("test-vllm-only", nil), "override-dash")
		assertContains(t, ws.Validate(ctx), servedNameMsg, false)
	})
	t.Run("create allows override on the transformers runtime", func(t *testing.T) {
		ws := withConfig(prefixWorkspace("test-validation",
			map[string]string{AnnotationWorkspaceRuntime: string(model.RuntimeNameHuggingfaceTransformers)}, imageAdapter("a")), "override-dash")
		assertContains(t, ws.Validate(ctx), servedNameMsg, false)
	})
	t.Run("create allows config without the override", func(t *testing.T) {
		ws := withConfig(prefixWorkspace("test-vllm-only", nil, imageAdapter("a")), "plain")
		assertContains(t, ws.Validate(ctx), servedNameMsg, false)
	})
	t.Run("update adding adapters rejects override", func(t *testing.T) {
		old := withConfig(prefixWorkspace("test-vllm-only", nil), "override-dash")
		ws := withConfig(prefixWorkspace("test-vllm-only", nil, imageAdapter("a")), "override-dash")
		assertContains(t, ws.Validate(apis.WithinUpdate(ctx, old)), servedNameMsg, true)
	})
	t.Run("update switching config to an override is rejected", func(t *testing.T) {
		old := withConfig(prefixWorkspace("test-vllm-only", nil, imageAdapter("a")), "plain")
		ws := withConfig(prefixWorkspace("test-vllm-only", nil, imageAdapter("a")), "override-underscore")
		assertContains(t, ws.Validate(apis.WithinUpdate(ctx, old)), servedNameMsg, true)
	})
	t.Run("unrelated update is not blocked by a later ConfigMap override", func(t *testing.T) {
		old := withConfig(prefixWorkspace("test-vllm-only", nil, imageAdapter("a")), "override-dash")
		ws := withConfig(prefixWorkspace("test-vllm-only", nil, imageAdapter("a")), "override-dash")
		ws.Labels = map[string]string{"team": "x"}
		assertContains(t, ws.Validate(apis.WithinUpdate(ctx, old)), servedNameMsg, false)
	})
}

func TestValidateAdapterVolumeSources(t *testing.T) {
	twoTypes := &v1.VolumeSource{
		PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: "c"},
		NFS:                   &v1.NFSVolumeSource{Server: "s", Path: "/p"},
	}
	tests := []struct {
		name    string
		volume  *v1.VolumeSource
		wantErr string
	}{
		{name: "csi", volume: &v1.VolumeSource{CSI: &v1.CSIVolumeSource{Driver: "d"}}},
		{name: "azureFile", volume: &v1.VolumeSource{AzureFile: &v1.AzureFileVolumeSource{}}},
		{name: "nfs", volume: &v1.VolumeSource{NFS: &v1.NFSVolumeSource{}}},
		{name: "emptyDir rejected", volume: &v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}, wantErr: `"emptyDir" is not supported`},
		{name: "no type", volume: &v1.VolumeSource{}, wantErr: "must set one of"},
		{name: "two types", volume: twoTypes, wantErr: "exactly one volume type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAdapterVolumeSources([]AdapterSpec{volumeAdapter("a", tt.volume)}, nil)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			assertContains(t, err, tt.wantErr, true)
		})
	}
	t.Run("changed to hostPath rejected on update", func(t *testing.T) {
		err := validateAdapterVolumeSources(
			[]AdapterSpec{volumeAdapter("a", hostPathVolume)}, []AdapterSpec{volumeAdapter("a", pvcVolume)})
		assertContains(t, err, "hostPath", true)
	})
	t.Run("error path keeps the index after a nil-source adapter", func(t *testing.T) {
		err := validateAdapterVolumeSources(
			[]AdapterSpec{{}, volumeAdapter("a", hostPathVolume)}, nil)
		if err == nil {
			t.Fatal("expected hostPath to be rejected")
		}
		if msg := err.Error(); !strings.Contains(msg, "adapters[1].source.volumeSource") || strings.Contains(msg, "adapters[0]") {
			t.Errorf("want the error at adapters[1], got: %s", msg)
		}
	})
}

func TestIsInferenceSetOwned(t *testing.T) {
	tests := []struct {
		name string
		obj  metav1.ObjectMeta
		want bool
	}{
		{name: "plain", obj: metav1.ObjectMeta{}},
		{name: "label", obj: metav1.ObjectMeta{Labels: map[string]string{WorkspaceCreatedByInferenceSetLabel: "is1"}}, want: true},
		{name: "kaito owner", obj: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{APIVersion: "kaito.sh/v1alpha1", Kind: "InferenceSet"}}}, want: true},
		{name: "foreign group owner", obj: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{APIVersion: "other.io/v1", Kind: "InferenceSet"}}}},
		{name: "other kind", obj: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{APIVersion: "kaito.sh/v1beta1", Kind: "MultiRoleInference"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isInferenceSetOwned(&tt.obj); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasServedModelNameOverride(t *testing.T) {
	for k, want := range map[string]bool{
		"served-model-name":   true,
		"served_model_name":   true,
		"--served-model-name": true,
		"max-model-len":       false,
		"served-model":        false,
	} {
		if got := hasServedModelNameOverride(map[string]string{k: "x"}); got != want {
			t.Errorf("%q: got %v, want %v", k, got, want)
		}
	}
}
