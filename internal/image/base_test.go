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

func TestBaseImageNames(t *testing.T) {
	assert.Equal(t, []string{"base", "base-cpu"}, BaseImageNames())
}
