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
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/kaito-project/kaito/pkg/catalog"
	pkgmodel "github.com/kaito-project/kaito/pkg/model"
)

func TestGetBaseRuntimeVersion(t *testing.T) {
	for _, name := range []string{"base", "base-cpu"} {
		base := catalog.MustGet(name)

		// Each image exposes only the engine versions it ships.
		assert.NotEmpty(t, base.RuntimeVersion.VLLM, "base vllm runtime version should be set")
		if name == "base" {
			assert.NotEmpty(t, base.RuntimeVersion.Transformers, "base transformers runtime version should be set")
		}

		assert.Equal(t, base.RuntimeVersion.VLLM, GetBaseRuntimeVersion(pkgmodel.RuntimeNameVLLM, base))
		assert.Equal(t, base.RuntimeVersion.Transformers, GetBaseRuntimeVersion(pkgmodel.RuntimeNameHuggingfaceTransformers, base))
		assert.Empty(t, GetBaseRuntimeVersion(pkgmodel.RuntimeName("unknown"), base))
	}
}

func TestGetPresetQuantization(t *testing.T) {
	assert.Empty(t, GetPresetQuantization(""), "empty preset name yields empty quantization")
	assert.Empty(t, GetPresetQuantization("does-not-exist"), "unknown preset yields empty quantization")
	// The base model is not quantized.
	assert.Empty(t, GetPresetQuantization("base"))
}
