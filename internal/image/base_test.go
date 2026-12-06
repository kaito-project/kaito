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

package image

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBaseImageTakesTagFromEnvironment(t *testing.T) {
	t.Setenv(BaseImageTagEnv, "1a2b")
	t.Setenv(BaseCPUImageTagEnv, "3c4d")
	assert.Equal(t, "1a2b", BaseImage("base").Tag)
	assert.Equal(t, "3c4d", BaseImage("base-cpu").Tag)

	t.Setenv(BaseImageTagEnv, "")
	assert.Empty(t, BaseImage("base").Tag)
}

// The base images have their own registry, so that pointing them at a test
// registry leaves the other preset images where they are.
func TestBaseImageRegistry(t *testing.T) {
	t.Setenv("PRESET_REGISTRY_NAME", "preset.example")
	t.Setenv(BaseImageTagEnv, "1a2b")

	t.Setenv(BaseImageRegistryEnv, "base.example")
	base := BaseImage("base")
	assert.Equal(t, "base.example/kaito-base:1a2b", PresetImageName(base.Registry, base.Name, base.Tag))
	assert.Equal(t, "preset.example/kaito-phi:1", PresetImageName("", "phi", "1"))

	t.Setenv(BaseImageRegistryEnv, "")
	base = BaseImage("base")
	assert.Equal(t, "preset.example/kaito-base:1a2b", PresetImageName(base.Registry, base.Name, base.Tag))
}

func TestBaseImageNames(t *testing.T) {
	assert.Equal(t, []string{"base", "base-cpu"}, BaseImageNames())
}
