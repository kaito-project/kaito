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
	"os"
	"sort"

	"github.com/kaito-project/kaito/pkg/catalog"
	"github.com/kaito-project/kaito/pkg/model"
)

// The environment variables that hold the registry and the tags of the base
// images. The Helm chart sets them on the Workspace controller. The registry
// is separate from PRESET_REGISTRY_NAME, which other preset images also use.
const (
	BaseImageRegistryEnv = "BASE_IMAGE_REGISTRY"
	BaseImageTagEnv      = "BASE_IMAGE_TAG"
	BaseCPUImageTagEnv   = "BASE_CPU_IMAGE_TAG"
)

var baseImageTagEnvs = map[string]string{
	"base":     BaseImageTagEnv,
	"base-cpu": BaseCPUImageTagEnv,
}

// BaseImageNames returns the names of the base images, sorted.
func BaseImageNames() []string {
	names := make([]string, 0, len(baseImageTagEnvs))
	for name := range baseImageTagEnvs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TagEnv returns the environment variable that holds the tag of the named
// base image.
func TagEnv(name string) string {
	return baseImageTagEnvs[name]
}

// BaseImage returns the catalog metadata of the named base image. An entry
// that does not pin its own tag takes the tag and the registry from the
// environment. An empty registry falls back to PRESET_REGISTRY_NAME.
func BaseImage(name string) model.Metadata {
	m := catalog.MustGet(name)
	if m.Tag == "" {
		m.Tag = os.Getenv(TagEnv(name))
		if m.Registry == "" {
			m.Registry = os.Getenv(BaseImageRegistryEnv)
		}
	}
	return m
}
