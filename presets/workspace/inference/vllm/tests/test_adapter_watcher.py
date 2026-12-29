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

"""Tests for the LoRA adapter watcher."""

import concurrent.futures
import json
import os
import sys
import threading
import time
from pathlib import Path

import pytest

_PARENT = str(Path(__file__).resolve().parent.parent)
if _PARENT not in sys.path:
    sys.path.insert(0, _PARENT)

import adapter_watcher  # noqa: E402
from adapter_sources import AdapterSourceError, SizeLimitExceeded  # noqa: E402
from adapter_watcher import FAILED, PENDING, READY  # noqa: E402


class SyncExecutor(concurrent.futures.Executor):
    def submit(self, fn, *args, **kwargs):
        future = concurrent.futures.Future()
        try:
            future.set_result(fn(*args, **kwargs))
        except BaseException as err:
            future.set_exception(err)
        return future


class ManualExecutor(concurrent.futures.Executor):
    """Queues submitted work until run_all, like a pool with no free slot."""

    def __init__(self):
        self.queue = []

    def submit(self, fn, *args, **kwargs):
        future = concurrent.futures.Future()
        self.queue.append((future, fn, args, kwargs))
        return future

    def run_all(self):
        while self.queue:
            future, fn, args, kwargs = self.queue.pop(0)
            future.set_running_or_notify_cancel()
            try:
                future.set_result(fn(*args, **kwargs))
            except BaseException as err:
                future.set_exception(err)


class FakeVLLM:
    def __init__(self):
        self.calls = []
        self.responses = {}
        self.is_ready = True

    def ready(self):
        return self.is_ready

    def post(self, path, payload):
        self.calls.append((path, dict(payload)))
        queue = self.responses.get((path, payload["lora_name"]))
        if queue:
            return queue.pop(0)
        return 200, ""

    def loads(self):
        return [p for path, p in self.calls if path == "/v1/load_lora_adapter"]

    def unloads(self):
        return [p for path, p in self.calls if path == "/v1/unload_lora_adapter"]


class Clock:
    def __init__(self):
        self.now = 1000.0

    def __call__(self):
        return self.now


class Env:
    def __init__(self, tmp_path, executor=None):
        self.config_dir = tmp_path / "config"
        self.adapters_dir = tmp_path / "adapters"
        self.config_dir.mkdir()
        self.adapters_dir.mkdir()
        self.vllm = FakeVLLM()
        self.clock = Clock()
        self.fetched = []
        self.errors = {}
        self.on_fetch = None
        self.watcher = adapter_watcher.AdapterWatcher(
            self.vllm,
            max_lora_rank=16,
            adapters_dir=str(self.adapters_dir),
            config_dir=str(self.config_dir),
            fetch=self.fetch,
            executor=executor or SyncExecutor(),
            clock=self.clock,
        )

    def fetch(self, source, dest, limit):
        self.fetched.append((source, limit))
        if self.on_fetch is not None:
            self.on_fetch(source)
        error = self.errors.get(source["url"])
        if error is not None:
            raise error
        if source.get("size", 10) > limit:
            raise SizeLimitExceeded(limit)
        config = source.get(
            "config",
            {
                "r": source.get("rank", 8),
                "lora_alpha": 16,
                "target_modules": ["q_proj"],
            },
        )
        with open(os.path.join(dest, "adapter_config.json"), "w") as f:
            json.dump(config, f)
        with open(os.path.join(dest, "adapter_model.safetensors"), "wb") as f:
            f.write(b"w" * source.get("size", 10))

    def write(self, adapters, version="v1"):
        entries = [
            {"name": name, "source": {"type": "test", **source}}
            for name, source in adapters.items()
        ]
        (self.config_dir / "adapters.json").write_text(
            json.dumps({"version": version, "adapters": entries})
        )

    def state(self, name):
        return self.watcher.store.get(name)

    def run(self):
        """Run passes the way the watcher thread does: a finished download sets
        the wake event, which starts the next pass right away."""
        self.watcher.run_pass()
        while self.watcher._wake.is_set():
            self.watcher._wake.clear()
            self.watcher.run_pass()


@pytest.fixture
def env(tmp_path):
    return Env(tmp_path)


def test_new_adapter_is_loaded_under_its_bare_name(env):
    env.write({"sql": {"url": "u1"}})

    env.run()

    (load,) = env.vllm.loads()
    assert load["lora_name"] == "sql"
    assert load["load_inplace"] is False
    assert Path(load["lora_path"]).parent == env.adapters_dir
    assert (Path(load["lora_path"]) / "adapter_config.json").exists()
    assert env.state("sql") == (READY, "")
    assert env.watcher.store.snapshot() == {
        "version": "v1",
        "adapters": [{"name": "sql", "state": READY, "message": ""}],
    }


def test_unchanged_adapter_is_not_reloaded(env):
    env.write({"sql": {"url": "u1"}})
    env.run()
    env.run()

    assert len(env.vllm.loads()) == 1
    assert len(env.fetched) == 1


def test_changed_source_reloads_in_place_and_removes_old_files(env):
    env.write({"sql": {"url": "u1"}})
    env.run()
    old_path = env.vllm.loads()[0]["lora_path"]

    env.write({"sql": {"url": "u2"}}, version="v2")
    env.run()

    new = env.vllm.loads()[1]
    assert new["load_inplace"] is True
    assert new["lora_path"] != old_path
    assert not os.path.exists(old_path)
    assert os.path.exists(new["lora_path"])
    assert env.state("sql") == (READY, "")


def test_removed_adapter_is_unloaded_then_deleted(env):
    env.write({"sql": {"url": "u1"}, "chat": {"url": "u2"}})
    env.run()
    sql_path = next(p["lora_path"] for p in env.vllm.loads() if p["lora_name"] == "sql")

    env.write({"chat": {"url": "u2"}}, version="v2")
    env.run()

    assert env.vllm.unloads() == [{"lora_name": "sql"}]
    assert not os.path.exists(sql_path)
    assert env.state("sql") is None
    assert env.state("chat") == (READY, "")


def test_failed_unload_keeps_files_and_retries(env):
    env.write({"sql": {"url": "u1"}})
    env.run()
    path = env.vllm.loads()[0]["lora_path"]
    env.vllm.responses[("/v1/unload_lora_adapter", "sql")] = [(500, "busy")]

    env.write({}, version="v2")
    env.run()
    assert os.path.exists(path)

    env.run()
    assert not os.path.exists(path)
    assert len(env.vllm.unloads()) == 2


def test_rank_above_ceiling_fails_with_the_annotation_value(env):
    env.write({"big": {"url": "u1", "rank": 64}, "sql": {"url": "u2"}})

    env.run()

    state, message = env.state("big")
    assert state == FAILED
    assert "rank 64 exceeds max-lora-rank 16" in message
    assert 'kaito.sh/max-lora-rank: "64"' in message
    assert [p["lora_name"] for p in env.vllm.loads()] == ["sql"]
    assert env.state("sql") == (READY, "")
    assert sorted(os.listdir(env.adapters_dir)) == [
        os.path.basename(env.vllm.loads()[0]["lora_path"])
    ]


def test_rank_pattern_counts_toward_the_rank(env):
    config = {
        "r": 8,
        "lora_alpha": 16,
        "target_modules": ["q"],
        "rank_pattern": {"q": 20},
    }
    env.write({"sql": {"url": "u1", "config": config}})

    env.run()

    state, message = env.state("sql")
    assert state == FAILED
    assert 'max-lora-rank: "32"' in message


def test_rank_above_vllm_maximum_names_the_maximum(env):
    env.write({"huge": {"url": "u1", "rank": 1024}})

    env.run()

    assert env.state("huge") == (
        FAILED,
        "rank 1024 exceeds the largest LoRA rank vLLM supports (512)",
    )


@pytest.mark.parametrize(
    "config, expected",
    [
        ({"lora_alpha": 16, "target_modules": ["q"]}, "invalid adapter_config.json"),
        ("not-a-dict", "must contain a JSON object"),
    ],
)
def test_invalid_adapter_config_fails(env, config, expected):
    env.write({"sql": {"url": "u1", "config": config}})

    env.run()

    state, message = env.state("sql")
    assert state == FAILED and expected in message
    assert env.vllm.loads() == []


def test_download_discarded_when_source_changes_meanwhile(env):
    env.write({"sql": {"url": "u1"}})

    def change(source):
        if source["url"] == "u1":
            env.write({"sql": {"url": "u2"}}, version="v2")

    env.on_fetch = change
    env.run()

    # u1 is discarded without loading; u2 is then downloaded and loaded.
    assert [s["url"] for s, _ in env.fetched] == ["u1", "u2"]
    (load,) = env.vllm.loads()
    assert env.state("sql") == (READY, "")
    assert [d for d in os.listdir(env.adapters_dir)] == [
        os.path.basename(load["lora_path"])
    ]


def test_download_discarded_when_adapter_removed_meanwhile(env):
    env.write({"sql": {"url": "u1"}})
    env.on_fetch = lambda source: env.write({}, version="v2")

    env.run()

    assert env.vllm.loads() == []
    assert os.listdir(env.adapters_dir) == []
    assert env.state("sql") is None


def test_size_limit_fails_permanently(env):
    env.errors["u1"] = SizeLimitExceeded(1)
    env.write({"sql": {"url": "u1"}})

    env.run()
    env.clock.now += 3600
    env.run()

    assert env.state("sql") == (FAILED, "adapter files exceed the 2 GiB limit")
    assert len(env.fetched) == 1


def test_storage_budget(env, monkeypatch):
    monkeypatch.setattr(adapter_watcher, "ADAPTER_LIMIT_BYTES", 100)
    monkeypatch.setattr(adapter_watcher, "STORAGE_BUDGET_BYTES", 150)
    env.write({"a": {"url": "u1", "size": 90}})
    env.run()

    env.write({"a": {"url": "u1", "size": 90}, "b": {"url": "u2"}}, version="v2")
    env.run()
    # 150 - ~100 used leaves less than one adapter's limit, so b gets the rest.
    _source, limit = env.fetched[-1]
    assert 0 < limit < 100

    env.write(
        {"a": {"url": "u1", "size": 90}, "b": {"url": "u2"}, "c": {"url": "u3"}},
        version="v3",
    )
    env.run()
    assert env.state("c") == (FAILED, "adapter storage budget exceeded")

    # Removing an adapter frees space; c is retried without a source change.
    env.write({"c": {"url": "u3"}}, version="v4")
    env.run()
    assert env.state("c") == (READY, "")


def test_transient_errors_retry_with_backoff(env):
    env.errors["u1"] = AdapterSourceError("throttled", transient=True)
    env.write({"sql": {"url": "u1"}})

    env.run()
    assert env.state("sql") == (PENDING, "download failed: throttled (retrying)")

    env.run()  # backoff not elapsed
    assert len(env.fetched) == 1

    for attempt in range(2, adapter_watcher.PENDING_ATTEMPTS + 1):
        env.clock.now += adapter_watcher.RETRY_DELAYS_SECONDS[-1]
        env.run()
        assert len(env.fetched) == attempt
    assert env.state("sql")[0] == FAILED

    del env.errors["u1"]  # the source recovers
    env.clock.now += adapter_watcher.RETRY_DELAYS_SECONDS[-1]
    env.run()
    assert env.state("sql") == (READY, "")


def test_permanent_errors_wait_for_a_source_change(env):
    env.errors["u1"] = AdapterSourceError("HTTP 404")
    env.write({"sql": {"url": "u1"}})
    env.run()
    env.clock.now += 3600
    env.run()

    assert env.state("sql") == (FAILED, "download failed: HTTP 404")
    assert len(env.fetched) == 1

    env.write({"sql": {"url": "u2"}}, version="v2")
    env.run()
    assert env.state("sql") == (READY, "")


def test_unexpected_fetch_error_is_isolated(env):
    env.errors["u1"] = RuntimeError("boom")
    env.write({"bad": {"url": "u1"}, "sql": {"url": "u2"}})

    env.run()

    assert env.state("bad")[0] == PENDING
    assert env.state("sql") == (READY, "")


def test_load_failure_is_retried_once_then_failed(env):
    env.vllm.responses[("/v1/load_lora_adapter", "sql")] = [
        (500, "engine busy"),
        (400, "unsupported target modules"),
    ]
    env.write({"sql": {"url": "u1"}})

    env.run()
    assert env.state("sql") == (PENDING, "engine busy (retrying)")
    assert os.listdir(env.adapters_dir) == []

    env.clock.now += adapter_watcher.RETRY_DELAYS_SECONDS[0]
    env.run()
    assert env.state("sql") == (FAILED, "unsupported target modules")


def test_failed_in_place_reload_keeps_serving_previous_version(env):
    env.write({"sql": {"url": "u1"}})
    env.run()
    old_path = env.vllm.loads()[0]["lora_path"]
    env.vllm.responses[("/v1/load_lora_adapter", "sql")] = [(400, "bad")]

    env.write({"sql": {"url": "u2"}}, version="v2")
    env.run()

    state, message = env.state("sql")
    assert state == FAILED
    assert "previous version is still being served" in message
    assert os.path.exists(old_path)

    # Reverting to the loaded source reports ready again without a reload.
    env.write({"sql": {"url": "u1"}}, version="v3")
    env.run()
    assert env.state("sql") == (READY, "")
    assert len(env.vllm.loads()) == 2


def test_invalid_entries_are_reported(env):
    (env.config_dir / "adapters.json").write_text(
        json.dumps(
            {
                "version": "v1",
                "adapters": [
                    {"name": "dup", "source": {"type": "test", "url": "a"}},
                    {"name": "dup", "source": {"type": "test", "url": "b"}},
                    {"name": "nosrc"},
                    {"name": "Bad_Name", "source": {"type": "test"}},
                ],
            }
        )
    )

    env.run()

    assert env.state("dup") == (FAILED, "adapter name is listed more than once")
    assert env.state("nosrc") == (FAILED, "adapter entry has no source type")
    assert env.state("Bad_Name") is None
    assert env.vllm.loads() == []


@pytest.mark.parametrize("content", [None, "not json", '{"adapters": "x"}'])
def test_missing_or_bad_list_changes_nothing(env, content):
    env.write({"sql": {"url": "u1"}})
    env.run()
    path = env.config_dir / "adapters.json"
    if content is None:
        path.unlink()
    else:
        path.write_text(content)

    env.run()

    assert env.vllm.unloads() == []
    assert env.state("sql") == (READY, "")


def test_prepare_clears_leftovers_and_waits_for_vllm(env, monkeypatch):
    (env.adapters_dir / "stale").mkdir()
    (env.adapters_dir / ".tmp-x").mkdir()
    env.vllm.is_ready = False
    checks = []

    def sleep(seconds):
        checks.append(seconds)
        env.vllm.is_ready = True

    monkeypatch.setattr(adapter_watcher.time, "sleep", sleep)
    env.watcher.prepare()

    assert os.listdir(env.adapters_dir) == []
    assert checks == [1]


def test_progress_is_recorded_per_step(env):
    env.write({"a": {"url": "u1"}, "b": {"url": "u2"}})
    touches = []
    original = env.watcher.store.touch
    env.watcher.store.touch = lambda: (touches.append(1), original())

    env.run()

    # Once at the start of the pass, then per adapter and per finished download.
    assert len(touches) >= 5


def test_health_reports_stall_and_dead_thread(env, monkeypatch):
    monkeypatch.setattr(env.watcher, "is_alive", lambda: True)
    assert env.watcher.health_problem() is None

    env.clock.now += adapter_watcher.STALL_SECONDS + 1
    assert "made no progress for 61s" in env.watcher.health_problem()

    monkeypatch.setattr(env.watcher, "is_alive", lambda: False)
    env.watcher.error = RuntimeError("oops at https://x/y?sig=S")
    problem = env.watcher.health_problem()
    assert problem.startswith("adapter watcher stopped: RuntimeError: oops")
    assert "sig=S" not in problem


def test_thread_records_the_error_that_stopped_it(env, monkeypatch):
    monkeypatch.setattr(env.watcher, "prepare", lambda: None)

    def fail():
        raise RuntimeError("bug")

    monkeypatch.setattr(env.watcher, "run_pass", fail)
    monkeypatch.setattr(threading, "excepthook", lambda args: None)
    env.watcher.start()
    env.watcher.join(5)

    assert "RuntimeError: bug" in env.watcher.health_problem()


def test_change_waiter_detects_a_configmap_symlink_swap(tmp_path):
    (tmp_path / "..2024_a").mkdir()
    (tmp_path / "..2024_b").mkdir()
    os.symlink("..2024_a", tmp_path / "..data")
    waiter = adapter_watcher.ChangeWaiter(str(tmp_path))
    wake = threading.Event()

    def swap():
        time.sleep(0.3)
        os.symlink("..2024_b", tmp_path / "..data_tmp")
        os.replace(tmp_path / "..data_tmp", tmp_path / "..data")

    threading.Thread(target=swap).start()
    start = time.monotonic()
    waiter.wait(10, wake)

    assert time.monotonic() - start < 5


def test_change_waiter_returns_when_woken(tmp_path):
    waiter = adapter_watcher.ChangeWaiter(str(tmp_path))
    wake = threading.Event()
    threading.Timer(0.2, wake.set).start()
    start = time.monotonic()

    waiter.wait(10, wake)

    assert time.monotonic() - start < 5
    assert not wake.is_set()


def test_enabled_reads_the_env(monkeypatch):
    monkeypatch.setenv(adapter_watcher.ENABLED_ENV, "true")
    assert adapter_watcher.enabled()
    monkeypatch.setenv(adapter_watcher.ENABLED_ENV, "false")
    assert not adapter_watcher.enabled()


def test_unloads_record_progress(env):
    env.write({"a": {"url": "u1"}, "b": {"url": "u2"}, "c": {"url": "u3"}})
    env.run()
    original = env.vllm.post

    def slow_post(path, payload):
        env.clock.now += 25  # each unload takes most of its 30s timeout
        return original(path, payload)

    env.vllm.post = slow_post
    env.write({}, version="v2")
    env.run()

    assert env.watcher.store.progress_age() < adapter_watcher.STALL_SECONDS


def test_unreachable_vllm_is_retried_until_it_recovers(env):
    attempts = adapter_watcher.LOAD_ATTEMPTS + 2
    env.vllm.responses[("/v1/load_lora_adapter", "sql")] = [
        (0, "vLLM is unreachable: TimeoutError")
    ] * attempts
    env.write({"sql": {"url": "u1"}})

    env.run()
    for _ in range(attempts):
        env.clock.now += adapter_watcher.RETRY_DELAYS_SECONDS[-1]
        env.run()

    assert len(env.vllm.loads()) == attempts + 1
    assert env.state("sql") == (READY, "")


def test_partial_storage_budget_failure_retries_when_space_frees(env, monkeypatch):
    monkeypatch.setattr(adapter_watcher, "ADAPTER_LIMIT_BYTES", 100)
    monkeypatch.setattr(adapter_watcher, "STORAGE_BUDGET_BYTES", 150)
    env.write({"a": {"url": "u1", "size": 90}})
    env.run()

    env.write({"a": {"url": "u1", "size": 90}, "b": {"url": "u2", "size": 80}}, "v2")
    env.run()
    assert env.state("b") == (FAILED, "adapter storage budget exceeded")
    fetches = len(env.fetched)

    env.clock.now += 3600
    env.run()  # nothing freed: no new download
    assert len(env.fetched) == fetches

    env.write({"b": {"url": "u2", "size": 80}}, "v3")
    env.run()
    assert env.state("b") == (READY, "")


def test_status_is_queued_until_a_download_slot_starts_it(tmp_path):
    executor = ManualExecutor()
    env = Env(tmp_path, executor)
    seen = []
    env.on_fetch = lambda source: seen.append(env.state("sql"))
    env.write({"sql": {"url": "u1"}})

    env.watcher.run_pass()
    assert env.state("sql") == (PENDING, "queued for download")

    executor.run_all()
    assert seen == [(PENDING, "downloading")]
    env.run()
    assert env.state("sql") == (READY, "")


def test_new_version_status_says_new_version(tmp_path):
    executor = ManualExecutor()
    env = Env(tmp_path, executor)
    seen = []
    env.on_fetch = lambda source: seen.append(env.state("sql"))
    env.write({"sql": {"url": "u1"}})
    env.watcher.run_pass()
    executor.run_all()
    env.run()

    env.write({"sql": {"url": "u2"}}, version="v2")
    env.watcher.run_pass()
    assert env.state("sql") == (PENDING, "queued to download a new version")
    executor.run_all()
    assert seen[-1] == (PENDING, "downloading a new version")


def test_outdated_queued_download_does_not_overwrite_newer_status(tmp_path):
    executor = ManualExecutor()
    env = Env(tmp_path, executor)
    seen = []
    env.on_fetch = lambda source: seen.append(env.state("sql"))
    env.write({"sql": {"url": "u1"}})
    env.watcher.run_pass()

    env.write({"sql": {"url": "u2"}}, version="v2")
    env.watcher.run_pass()
    assert env.state("sql") == (PENDING, "waiting for an earlier download")

    executor.run_all()  # the outdated u1 download starts and finishes
    assert seen == [(PENDING, "waiting for an earlier download")]
