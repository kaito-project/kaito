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

// The environment variables that hold the tags of the base images. The Helm
// chart sets them on the Workspace controller, next to PRESET_REGISTRY_NAME.
const (
	BaseImageTagEnv    = "BASE_IMAGE_TAG"
	BaseCPUImageTagEnv = "BASE_CPU_IMAGE_TAG"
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
// that does not pin its own tag takes it from the environment.
func BaseImage(name string) model.Metadata {
	m := catalog.MustGet(name)
	if m.Tag == "" {
		m.Tag = os.Getenv(TagEnv(name))
	}
	return m
}
