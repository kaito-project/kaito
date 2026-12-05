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

"""Exercise the actual compatibility import without loading the GPU runtime."""

import ast
from pathlib import Path
from types import ModuleType
from unittest.mock import Mock

import pytest

NEW_MODULE = "vllm.entrypoints.common.cli_args"
OLD_MODULE = "vllm.entrypoints.launchers.cli_args"


def _load_cli_args(importer):
    source = Path(__file__).resolve().parent.parent / "inference_api.py"
    tree = ast.parse(source.read_text())
    # Execute the production try/except, not a duplicate implementation. This
    # keeps the test independent of conftest's mocked vLLM package hierarchy.
    block = next(
        node
        for node in tree.body
        if isinstance(node, ast.Try)
        and any(
            isinstance(statement, ast.Import)
            and any(alias.name == NEW_MODULE for alias in statement.names)
            for statement in node.body
        )
    )
    namespace = {
        "__builtins__": {
            "__import__": importer,
            "ModuleNotFoundError": ModuleNotFoundError,
        }
    }
    exec(
        compile(ast.Module(body=[block], type_ignores=[]), str(source), "exec"),
        namespace,
    )
    return namespace["launcher_cli_args"]


def _module_tree(path):
    root = ModuleType("vllm")
    parent = root
    for part in path.split(".")[1:]:
        child = ModuleType(part)
        setattr(parent, part, child)
        parent = child
    return root, parent


def test_prefers_vllm_034_common_module():
    root, expected = _module_tree(NEW_MODULE)
    importer = Mock(return_value=root)
    assert _load_cli_args(importer) is expected
    assert [call.args[0] for call in importer.call_args_list] == [NEW_MODULE]


@pytest.mark.parametrize("missing", ["vllm.entrypoints.common", NEW_MODULE])
def test_falls_back_for_vllm_032_cpu(missing):
    root, expected = _module_tree(OLD_MODULE)
    importer = Mock(side_effect=[ModuleNotFoundError(name=missing), root])
    assert _load_cli_args(importer) is expected
    assert [call.args[0] for call in importer.call_args_list] == [
        NEW_MODULE,
        OLD_MODULE,
    ]


@pytest.mark.parametrize(
    "error",
    [
        ModuleNotFoundError(name="torch"),
        ModuleNotFoundError(name="vllm.entrypoints.common.internal_dependency"),
        ModuleNotFoundError(name="vllm"),
        ModuleNotFoundError(),
        ImportError("cannot import name make_arg_parser"),
    ],
)
def test_does_not_hide_broken_new_module(error):
    importer = Mock(side_effect=error)
    with pytest.raises(type(error)) as caught:
        _load_cli_args(importer)
    assert caught.value is error
    assert importer.call_count == 1


def test_fallback_import_error_propagates():
    error = ModuleNotFoundError(name="legacy_dependency")
    importer = Mock(side_effect=[ModuleNotFoundError(name=NEW_MODULE), error])
    with pytest.raises(ModuleNotFoundError) as caught:
        _load_cli_args(importer)
    assert caught.value is error
    assert importer.call_count == 2
