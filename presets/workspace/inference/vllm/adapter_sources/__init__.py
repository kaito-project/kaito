# Copyright (c) KAITO authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Fetch LoRA adapter files from the source named in the adapter list.

Each source type maps to a module with fetch(source, dest, limit), which writes
the adapter's files into the existing directory dest, using at most limit
bytes, and raises AdapterSourceError on failure.
"""

import importlib

from adapter_sources.download import AdapterSourceError, SizeLimitExceeded

__all__ = ["AdapterSourceError", "SizeLimitExceeded", "fetch"]

# Modules are imported on first use so a source's dependencies load only when
# that source is used.
_SOURCE_MODULES = {
    "foundry": "adapter_sources.azure.foundry",
}


def fetch(source: dict, dest: str, limit: int) -> None:
    module_name = _SOURCE_MODULES.get(source.get("type"))
    if module_name is None:
        raise AdapterSourceError(
            f"unsupported adapter source type {source.get('type')!r}"
        )
    importlib.import_module(module_name).fetch(source, dest, limit)
