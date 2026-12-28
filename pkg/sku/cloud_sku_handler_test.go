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
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

func TestAzureSKUHandler(t *testing.T) {
	handler := NewAzureSKUHandler()

	// Test GetSupportedSKUs
	skus := handler.GetSupportedSKUs()
	if len(skus) == 0 {
		t.Errorf("GetSupportedSKUs returned an empty array")
	}

	// Test GetGPUConfigs with a SKU that is supported
	sku := "Standard_NV36ads_A10_v5"
	gpuConfig1 := handler.GetGPUConfigBySKU(sku)
	if gpuConfig1 == nil {
		t.Fatalf("Supported SKU missing from GPUConfigs")
	}
	if gpuConfig1.SKU != sku {
		t.Errorf("Incorrect config returned for a supported SKU")
	}

	// Test GetGPUConfigs with a SKU that is not supported
	sku = "Unsupported_SKU"
	gpuConfig2 := handler.GetGPUConfigBySKU(sku)
	if gpuConfig2 != nil {
		t.Errorf("Unsupported SKU found in GPUConfigs")
	}
}

func TestGetGPUConfigBySKUCaseInsensitive(t *testing.T) {
	handler := NewAzureSKUHandler()

	canonical := "Standard_NV36ads_A10_v5"
	cases := []string{canonical, "standard_nv36ads_a10_v5", "STANDARD_NV36ADS_A10_V5"}
	for _, input := range cases {
		config := handler.GetGPUConfigBySKU(input)
		if config == nil {
			t.Fatalf("Expected GPUConfig for %q, got nil", input)
		}
		if config.SKU != canonical {
			t.Errorf("GetGPUConfigBySKU(%q): expected SKU %s, got %s", input, canonical, config.SKU)
		}
	}
}

func TestHasSKUNamePrefix(t *testing.T) {
	tests := []struct {
		name     string
		skuName  string
		prefixes []string
		expected bool
	}{
		{"exact case match", "Standard_NV36ads_A10_v5", []string{"Standard_N"}, true},
		{"lowercase sku", "standard_nv36ads_a10_v5", []string{"Standard_N"}, true},
		{"uppercase sku", "STANDARD_NV36ADS_A10_V5", []string{"Standard_N"}, true},
		{"d-series match", "standard_d2s_v6", []string{"Standard_D"}, true},
		{"multiple prefixes first match", "Standard_NV36ads_A10_v5", []string{"Standard_N", "Standard_D"}, true},
		{"multiple prefixes second match", "Standard_D2s_v6", []string{"Standard_N", "Standard_D"}, true},
		{"no match", "Standard_E4s_v3", []string{"Standard_N", "Standard_D"}, false},
		{"empty sku", "", []string{"Standard_N"}, false},
		{"empty prefixes", "Standard_NV36ads_A10_v5", []string{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := HasSKUNamePrefix(tt.skuName, tt.prefixes...)
			if result != tt.expected {
				t.Errorf("HasSKUNamePrefix(%q, %v) = %v, want %v", tt.skuName, tt.prefixes, result, tt.expected)
			}
		})
	}
}

func TestAwsSKUHandler(t *testing.T) {
	handler := NewAwsSKUHandler()

	// Test GetSupportedSKUs
	skus := handler.GetSupportedSKUs()
	if len(skus) == 0 {
		t.Errorf("GetSupportedSKUs returned an empty array")
	}

	// Test GetGPUConfigs with a SKU that is supported
	sku := "p4d.24xlarge"
	gpuConfig1 := handler.GetGPUConfigBySKU(sku)
	if gpuConfig1 == nil {
		t.Fatalf("Supported SKU missing from GPUConfigs")
	}
	if gpuConfig1.SKU != sku {
		t.Errorf("Incorrect config returned for a supported SKU")
	}

	// Test GetGPUConfigs with a SKU that is not supported
	sku = "Unsupported_SKU"
	gpuConfig2 := handler.GetGPUConfigBySKU(sku)
	if gpuConfig2 != nil {
		t.Errorf("Unsupported SKU found in GPUConfigs")
	}
}

func TestGCPSKUHandler(t *testing.T) {
	handler := NewGCPSKUHandler()

	tests := []struct {
		sku      string
		gpuCount int
		gpuMem   string
		gpuModel string
	}{
		{"a2-highgpu-1g", 1, "40Gi", "NVIDIA A100"},
		{"a2-megagpu-16g", 16, "640Gi", "NVIDIA A100"},
		{"a2-ultragpu-1g", 1, "80Gi", "NVIDIA A100"},
		{"a3-highgpu-8g", 8, "640Gi", "NVIDIA H100"},
		{"a3-ultragpu-8g", 8, "1128Gi", "NVIDIA H200"},
		{"a4-highgpu-8g", 8, "1440Gi", "NVIDIA B200"},
		{"g2-standard-8", 1, "24Gi", "NVIDIA L4"},
		{"g2-standard-24", 2, "48Gi", "NVIDIA L4"},
		{"g2-standard-32", 1, "24Gi", "NVIDIA L4"},
		{"g4-standard-48", 1, "96Gi", "NVIDIA RTX PRO 6000"},
		{"g4-standard-384", 8, "768Gi", "NVIDIA RTX PRO 6000"},
	}
	for _, tt := range tests {
		t.Run(tt.sku, func(t *testing.T) {
			config := handler.GetGPUConfigBySKU(tt.sku)
			if config == nil {
				t.Fatalf("SKU %s not found", tt.sku)
			}
			if config.GPUCount != tt.gpuCount {
				t.Errorf("GPUCount = %d, want %d", config.GPUCount, tt.gpuCount)
			}
			if config.GPUMem.Cmp(resource.MustParse(tt.gpuMem)) != 0 {
				t.Errorf("GPUMem = %s, want %s", config.GPUMem.String(), tt.gpuMem)
			}
			if config.GPUModel != tt.gpuModel {
				t.Errorf("GPUModel = %s, want %s", config.GPUModel, tt.gpuModel)
			}
		})
	}

	// Fractional-GPU and CPU-only machine types are not in the table.
	for _, name := range []string{"g4-standard-6", "g4-standard-12", "g4-standard-24", "e2-standard-4"} {
		if handler.GetGPUConfigBySKU(name) != nil {
			t.Errorf("SKU %s should not be supported", name)
		}
	}
}

func TestGPUConfigMemoryIsQuantity(t *testing.T) {
	tests := []struct {
		name           string
		handler        CloudSKUHandler
		sku            string
		expectedMemGiB string
	}{
		{
			name:           "Azure Standard_NV36ads_A10_v5",
			handler:        NewAzureSKUHandler(),
			sku:            "Standard_NV36ads_A10_v5",
			expectedMemGiB: "24Gi",
		},
		{
			name:           "Azure Standard_NC24ads_A100_v4",
			handler:        NewAzureSKUHandler(),
			sku:            "Standard_NC24ads_A100_v4",
			expectedMemGiB: "80Gi",
		},
		{
			name:           "AWS p4d.24xlarge",
			handler:        NewAwsSKUHandler(),
			sku:            "p4d.24xlarge",
			expectedMemGiB: "320Gi",
		},
		{
			name:           "AWS p5.48xlarge",
			handler:        NewAwsSKUHandler(),
			sku:            "p5.48xlarge",
			expectedMemGiB: "640Gi",
		},
		{
			name:           "Arc Standard_NC4_A2",
			handler:        NewArcSKUHandler(),
			sku:            "Standard_NC4_A2",
			expectedMemGiB: "16Gi",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := tt.handler.GetGPUConfigBySKU(tt.sku)
			if config == nil {
				t.Fatalf("SKU %s not found", tt.sku)
			}
			expected := resource.MustParse(tt.expectedMemGiB)
			if config.GPUMem.Cmp(expected) != 0 {
				t.Errorf("GPUMem mismatch for %s: expected %s, got %s",
					tt.sku, expected.String(), config.GPUMem.String())
			}
			// Verify the value is positive (non-zero)
			if config.GPUMem.IsZero() {
				t.Errorf("GPUMem should not be zero for SKU %s", tt.sku)
			}
		})
	}
}

func TestSKURowsNameAccelerator(t *testing.T) {
	for _, handler := range []CloudSKUHandler{NewAzureSKUHandler(), NewAwsSKUHandler(), NewArcSKUHandler(), NewGCPSKUHandler()} {
		for _, name := range handler.GetSupportedSKUs() {
			if handler.GetGPUConfigBySKU(name).Accelerator == "" {
				t.Errorf("SKU %s has no accelerator type", name)
			}
		}
	}
}
