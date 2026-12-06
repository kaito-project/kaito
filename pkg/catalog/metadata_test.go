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

package catalog

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

// A tag pinned in base_images.yaml would override the tag that the deployment configures.
func TestBaseImagesAreNotPinned(t *testing.T) {
	catalog := BaseImageCatalog{}
	require.NoError(t, yaml.Unmarshal(baseImagesYAML, &catalog))
	require.NotEmpty(t, catalog.Images)
	for _, image := range catalog.Images {
		assert.Empty(t, image.Tag, image.Name)
		assert.Empty(t, image.Registry, image.Name)
	}
}
