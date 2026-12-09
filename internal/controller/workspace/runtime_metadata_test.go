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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/kaito-project/kaito/api/v1beta1"
	"github.com/kaito-project/kaito/internal/k8s/k8sclient"
	"github.com/kaito-project/kaito/internal/testutil"
	"github.com/kaito-project/kaito/pkg/catalog"
	"github.com/kaito-project/kaito/pkg/consts"
	pkgmodel "github.com/kaito-project/kaito/pkg/model"
)

func TestRuntimeMetadataConfig(t *testing.T) {
	base := catalog.MustGet("base")
	t.Run("vllm engine", func(t *testing.T) {
		cfg := RuntimeMetadataConfig(pkgmodel.RuntimeNameVLLM, "base", base)
		require.NotNil(t, cfg)
		assert.Equal(t, string(pkgmodel.RuntimeNameVLLM), cfg[ConfigKeyEngine])
		assert.Equal(t, base.RuntimeVersion.VLLM, cfg[ConfigKeyEngineVersion])
		assert.NotEmpty(t, cfg[ConfigKeyEngineVersion])
		// base is not quantized.
		assert.Empty(t, cfg[ConfigKeyQuantization])
	})

	t.Run("transformers engine", func(t *testing.T) {
		cfg := RuntimeMetadataConfig(pkgmodel.RuntimeNameHuggingfaceTransformers, "base", base)
		assert.Equal(t, string(pkgmodel.RuntimeNameHuggingfaceTransformers), cfg[ConfigKeyEngine])
		assert.Equal(t, base.RuntimeVersion.Transformers, cfg[ConfigKeyEngineVersion])
		assert.NotEmpty(t, cfg[ConfigKeyEngineVersion])
	})

	t.Run("unknown preset yields empty quantization", func(t *testing.T) {
		cfg := RuntimeMetadataConfig(pkgmodel.RuntimeNameVLLM, "does-not-exist", base)
		assert.Empty(t, cfg[ConfigKeyQuantization])
	})
}

func TestWorkspaceBenchmarkSelectedRuntimeMetadata(t *testing.T) {
	t.Setenv("CLOUD_PROVIDER", consts.AzureCloudName)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `KAITO_BENCHMARK_RESULT 2026-12-09T00:00:00Z {"vllm_total_tpm":42}`)
	}))
	t.Cleanup(server.Close)
	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)
	previous := k8sclient.GetGlobalClientGoClient()
	k8sclient.SetGlobalClientGoClient(clientset)
	t.Cleanup(func() { k8sclient.SetGlobalClientGoClient(previous) })
	for _, tc := range []struct {
		name, sku, base, runtime string
		wantErr                  bool
	}{
		{name: "CPU vllm", sku: "Standard_D8s_v5", base: "base-cpu", runtime: "vllm"},
		{name: "GPU vllm", sku: "Standard_NC24ads_A100_v4", base: "base", runtime: "vllm"},
		{name: "CPU transformers rejected", sku: "Standard_D8s_v5", runtime: "transformers", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := testutil.MockWorkspaceWithPresetVLLM.DeepCopy()
			ws.Resource.InstanceType = tc.sku
			ws.Inference.Preset.Name = "base"
			ws.Annotations = map[string]string{v1beta1.AnnotationWorkspaceRuntime: tc.runtime}
			result, err := reconcileBenchmarkResult(t.Context(), ws)
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			cfg := result.Metrics[BenchmarkMetricPeakTPM].Config
			require.Equal(t, catalog.MustGet(tc.base).RuntimeVersion.VLLM, cfg[ConfigKeyEngineVersion])
			require.Equal(t, "vllm", cfg[ConfigKeyEngine])
		})
	}
}
