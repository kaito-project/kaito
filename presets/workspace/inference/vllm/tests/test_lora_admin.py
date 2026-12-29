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

"""Unit tests for the LoRA adapter admin middleware."""

import asyncio
import sys
import types
from pathlib import Path
from types import SimpleNamespace

import pytest


class _StubBaseHTTPMiddleware:
    def __init__(self, app=None):
        self.app = app


class _StubJSONResponse:
    def __init__(self, status_code, content):
        self.status_code = status_code
        self.content = content


_starlette_base = types.ModuleType("starlette.middleware.base")
_starlette_base.BaseHTTPMiddleware = _StubBaseHTTPMiddleware
_starlette_responses = types.ModuleType("starlette.responses")
_starlette_responses.JSONResponse = _StubJSONResponse

for _name, _module in {
    "starlette": types.ModuleType("starlette"),
    "starlette.middleware": types.ModuleType("starlette.middleware"),
    "starlette.middleware.base": _starlette_base,
    "starlette.responses": _starlette_responses,
}.items():
    sys.modules.setdefault(_name, _module)

_PARENT = str(Path(__file__).resolve().parent.parent)
if _PARENT not in sys.path:
    sys.path.insert(0, _PARENT)

import adapter_watcher  # noqa: E402
import lora_admin  # noqa: E402

PASSED = object()


def _request(path, method="GET", host="10.0.0.5"):
    return SimpleNamespace(
        url=SimpleNamespace(path=path),
        method=method,
        client=None if host is None else SimpleNamespace(host=host),
    )


def _dispatch(request):
    async def call_next(_request):
        return PASSED

    middleware = lora_admin.LoRAAdminMiddleware(app=None)
    return asyncio.run(middleware.dispatch(request, call_next))


class FakeWatcher:
    def __init__(self, problem=None):
        self.problem = problem
        self.store = adapter_watcher.StatusStore()
        self.store.set_version("v1")
        self.store.set("sql", adapter_watcher.READY)
        self.store.set(
            "big", adapter_watcher.FAILED, "rank 64 exceeds max-lora-rank 16"
        )

    def health_problem(self):
        return self.problem


@pytest.fixture
def watcher(monkeypatch):
    fake = FakeWatcher()
    monkeypatch.setattr(adapter_watcher, "current", lambda: fake)
    return fake


@pytest.fixture
def termination_log(tmp_path, monkeypatch):
    path = tmp_path / "termination-log"
    monkeypatch.setattr(lora_admin, "TERMINATION_LOG_PATH", str(path))
    monkeypatch.setattr(lora_admin, "_termination_written", False)
    return path


@pytest.mark.parametrize("path", [lora_admin.LOAD_PATH, lora_admin.UNLOAD_PATH])
@pytest.mark.parametrize("host", ["10.0.0.5", "0.0.0.0", None])
def test_load_and_unload_reject_non_loopback(watcher, path, host):
    response = _dispatch(_request(path, "POST", host))

    assert response.status_code == 403


@pytest.mark.parametrize("path", [lora_admin.LOAD_PATH, lora_admin.UNLOAD_PATH])
@pytest.mark.parametrize("host", ["127.0.0.1", "::1"])
def test_load_and_unload_pass_through_from_loopback(watcher, path, host):
    assert _dispatch(_request(path, "POST", host)) is PASSED


def test_status_returns_the_watcher_snapshot(watcher):
    response = _dispatch(_request(lora_admin.STATUS_PATH))

    assert response.status_code == 200
    assert response.content == {
        "version": "v1",
        "adapters": [
            {
                "name": "big",
                "state": "failed",
                "message": "rank 64 exceeds max-lora-rank 16",
            },
            {"name": "sql", "state": "ready", "message": ""},
        ],
    }


def test_status_is_read_only(watcher):
    assert _dispatch(_request(lora_admin.STATUS_PATH, "POST")).status_code == 405


def test_status_before_the_watcher_starts(monkeypatch):
    monkeypatch.setattr(adapter_watcher, "current", lambda: None)

    assert _dispatch(_request(lora_admin.STATUS_PATH)).status_code == 503


def test_health_passes_through_while_the_watcher_is_healthy(watcher, termination_log):
    assert _dispatch(_request(lora_admin.HEALTH_PATH)) is PASSED
    assert not termination_log.exists()


def test_health_passes_through_before_the_watcher_starts(monkeypatch, termination_log):
    monkeypatch.setattr(adapter_watcher, "current", lambda: None)

    assert _dispatch(_request(lora_admin.HEALTH_PATH)) is PASSED


def test_unhealthy_watcher_fails_health_and_writes_termination_message_once(
    watcher, termination_log
):
    watcher.problem = "adapter watcher made no progress for 75s"

    first = _dispatch(_request(lora_admin.HEALTH_PATH))
    watcher.problem = "adapter watcher stopped: RuntimeError: later"
    second = _dispatch(_request(lora_admin.HEALTH_PATH))

    assert first.status_code == 503 and second.status_code == 503
    assert termination_log.read_text() == (
        "LoRAAdapterWatcherFailed: adapter watcher made no progress for 75s"
    )


def test_termination_message_is_one_line_within_4kib(termination_log):
    lora_admin.write_termination_message("line one\nline two " + "é" * 5000)

    data = termination_log.read_bytes()
    assert len(data) <= 4096
    assert b"\n" not in data
    data.decode("utf-8")


def test_other_paths_pass_through(watcher):
    watcher.problem = "broken"

    assert _dispatch(_request("/v1/chat/completions", "POST")) is PASSED
