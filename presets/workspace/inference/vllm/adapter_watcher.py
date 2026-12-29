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

"""Keep vLLM's LoRA adapters in sync with the adapter list KAITO mounts.

KAITO writes the desired adapters to adapters.json in a ConfigMap mounted at
/mnt/adapter-config. A background thread notices changes (inotify, with polling
as a fallback, plus a periodic pass), downloads new or changed adapters,
checks their rank, and loads or unloads them through vLLM's runtime LoRA API
on localhost. Each adapter's state is kept in an in-memory store that
lora_admin serves at GET /kaito/adapters.
"""

import concurrent.futures
import contextlib
import ctypes
import ctypes.util
import hashlib
import json
import logging
import os
import re
import select
import shutil
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from dataclasses import dataclass
from typing import get_args

import adapter_sources
from adapter_sources import AdapterSourceError, SizeLimitExceeded
from adapter_sources.download import sanitize
from vllm.config.lora import MaxLoRARanks
from vllm.lora.peft_helper import PEFTHelper

logger = logging.getLogger(__name__)

ENABLED_ENV = "KAITO_LORA_ADAPTERS"
CONFIG_DIR = "/mnt/adapter-config"
CONFIG_FILE = "adapters.json"

PENDING = "pending"
READY = "ready"
FAILED = "failed"

GIB = 1 << 30
ADAPTER_LIMIT_BYTES = 2 * GIB
# Kept below the 64 GiB sizeLimit of the adapter emptyDir, which evicts the
# whole pod when exceeded.
STORAGE_BUDGET_BYTES = 60 * GIB
PASS_INTERVAL_SECONDS = 10
STALL_SECONDS = 60
VLLM_TIMEOUT_SECONDS = 30
DOWNLOAD_WORKERS = 2
RETRY_DELAYS_SECONDS = (30, 60, 120, 300, 600)
# Transient failures are reported as pending for this many attempts, then as
# failed while retries continue.
PENDING_ATTEMPTS = 3
# vLLM answers 500 for most adapters it cannot load, so a 500 is retried once.
# Unreachable (0), throttled (429) and unavailable (503) are always retried.
LOAD_ATTEMPTS = 2
_TRANSIENT_LOAD_STATUSES = frozenset((0, 429, 503))

_NAME_RE = re.compile(r"^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$")
_TMP_PREFIX = ".tmp-"


def enabled() -> bool:
    return os.environ.get(ENABLED_ENV, "").lower() == "true"


class StatusStore:
    """Thread-safe adapter states plus the watcher's progress timestamp."""

    def __init__(self, clock=time.monotonic):
        self._lock = threading.Lock()
        self._clock = clock
        self._version = ""
        self._adapters: dict[str, tuple[str, str]] = {}
        self._progress_at = clock()

    def touch(self) -> None:
        with self._lock:
            self._progress_at = self._clock()

    def progress_age(self) -> float:
        with self._lock:
            return self._clock() - self._progress_at

    def set_version(self, version: str) -> None:
        with self._lock:
            self._version = version

    def set(self, name: str, state: str, message: str = "") -> None:
        with self._lock:
            if self._adapters.get(name) != (state, message):
                logger.info("Adapter %s is %s %s", name, state, message)
            self._adapters[name] = (state, message)

    def get(self, name: str) -> tuple[str, str] | None:
        with self._lock:
            return self._adapters.get(name)

    def replace(
        self, name: str, expected: tuple[str, str], new: tuple[str, str]
    ) -> None:
        """Set name to new only if its state is still expected."""
        with self._lock:
            if self._adapters.get(name) != expected:
                return
            self._adapters[name] = new
        logger.info("Adapter %s is %s %s", name, *new)

    def remove(self, name: str) -> None:
        with self._lock:
            self._adapters.pop(name, None)

    def names(self) -> list[str]:
        with self._lock:
            return list(self._adapters)

    def snapshot(self) -> dict:
        with self._lock:
            return {
                "version": self._version,
                "adapters": [
                    {"name": name, "state": state, "message": message}
                    for name, (state, message) in sorted(self._adapters.items())
                ],
            }


@dataclass(frozen=True)
class DesiredAdapter:
    name: str
    source: dict
    key: str


@dataclass
class DesiredList:
    version: str
    adapters: dict[str, DesiredAdapter]
    invalid: dict[str, str]


def read_desired(config_dir: str) -> DesiredList | None:
    """Read adapters.json; None when it is missing or unreadable."""
    path = os.path.join(config_dir, CONFIG_FILE)
    try:
        with open(path, encoding="utf-8") as f:
            data = json.load(f)
    except FileNotFoundError:
        return None
    except (OSError, ValueError) as err:
        logger.error("Cannot read %s: %s", path, err)
        return None
    if not isinstance(data, dict) or not isinstance(data.get("adapters"), list):
        logger.error("Ignoring %s: unexpected format", path)
        return None

    desired = DesiredList(str(data.get("version", "")), {}, {})
    for entry in data["adapters"]:
        name = entry.get("name") if isinstance(entry, dict) else None
        if not isinstance(name, str) or not _NAME_RE.match(name):
            logger.error("Ignoring adapter entry with an invalid name: %r", name)
            continue
        source = entry.get("source")
        if name in desired.adapters or name in desired.invalid:
            desired.invalid[name] = "adapter name is listed more than once"
            desired.adapters.pop(name, None)
        elif not isinstance(source, dict) or not source.get("type"):
            desired.invalid[name] = "adapter entry has no source type"
        else:
            key = json.dumps(source, sort_keys=True)
            desired.adapters[name] = DesiredAdapter(name, source, key)
    return desired


def adapter_rank(adapter_dir: str) -> int:
    """Return the highest rank in the adapter, as vLLM checks it on load."""
    path = os.path.join(adapter_dir, "adapter_config.json")
    try:
        with open(path, encoding="utf-8") as f:
            config = json.load(f)
    except FileNotFoundError:
        raise AdapterSourceError("adapter_config.json is missing") from None
    except (OSError, ValueError) as err:
        raise AdapterSourceError(f"cannot parse adapter_config.json: {err}") from None
    if not isinstance(config, dict):
        raise AdapterSourceError("adapter_config.json must contain a JSON object")
    try:
        helper = PEFTHelper.from_dict(config)
    except (TypeError, ValueError, AttributeError) as err:
        raise AdapterSourceError(f"invalid adapter_config.json: {err}") from None
    return max([helper.r, *helper.rank_pattern.values()])


def rank_message(rank: int, max_lora_rank: int) -> str:
    accepted = sorted(r for r in get_args(MaxLoRARanks) if isinstance(r, int))
    fitting = [r for r in accepted if r >= rank]
    if not fitting:
        return (
            f"rank {rank} exceeds the largest LoRA rank vLLM supports ({accepted[-1]})"
        )
    return (
        f"rank {rank} exceeds max-lora-rank {max_lora_rank}; recreate the workload "
        f'with annotation kaito.sh/max-lora-rank: "{fitting[0]}"'
    )


class ChangeWaiter:
    """Waits for a change in the mounted ConfigMap directory.

    The kubelet updates a ConfigMap volume by swapping the ..data symlink, so
    the directory is watched rather than the file. Uses inotify on Linux and
    falls back to polling the symlink target and file metadata.
    """

    _IN_CLOSE_WRITE = 0x8
    _IN_MOVED_TO = 0x80
    _IN_CREATE = 0x100
    _IN_DELETE = 0x200
    _POLL_SECONDS = 1.0

    def __init__(self, directory: str):
        self._directory = directory
        self._fd = self._inotify_fd()
        self._signature = self._current_signature()

    def _inotify_fd(self) -> int | None:
        if not sys.platform.startswith("linux"):
            return None
        try:
            libc = ctypes.CDLL(ctypes.util.find_library("c") or None, use_errno=True)
            fd = libc.inotify_init1(os.O_NONBLOCK | os.O_CLOEXEC)
            if fd < 0:
                return None
            mask = (
                self._IN_CLOSE_WRITE
                | self._IN_MOVED_TO
                | self._IN_CREATE
                | self._IN_DELETE
            )
            if libc.inotify_add_watch(fd, self._directory.encode(), mask) < 0:
                os.close(fd)
                return None
            return fd
        except (OSError, AttributeError):
            return None

    def _current_signature(self):
        try:
            return os.readlink(os.path.join(self._directory, "..data"))
        except OSError:
            pass
        try:
            st = os.stat(os.path.join(self._directory, CONFIG_FILE))
            return (st.st_mtime_ns, st.st_size)
        except OSError:
            return None

    def _drain(self) -> bool:
        changed = False
        while True:
            try:
                changed = bool(os.read(self._fd, 65536)) or changed
            except BlockingIOError:
                return changed

    def wait(self, timeout: float, wake: threading.Event) -> None:
        """Return on a directory change, when wake is set, or after timeout."""
        deadline = time.monotonic() + timeout
        while not wake.is_set():
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return
            step = min(remaining, self._POLL_SECONDS)
            if self._fd is not None:
                ready, _, _ = select.select([self._fd], [], [], step)
                if ready and self._drain():
                    return
            else:
                time.sleep(step)
                signature = self._current_signature()
                if signature != self._signature:
                    self._signature = signature
                    return
        wake.clear()


class VLLMClient:
    """Calls vLLM's runtime LoRA API on localhost."""

    def __init__(self, port: int):
        self._base = f"http://127.0.0.1:{port}"

    def ready(self) -> bool:
        try:
            with urllib.request.urlopen(f"{self._base}/health", timeout=5) as resp:
                return resp.status == 200
        except Exception:
            return False

    def post(self, path: str, payload: dict) -> tuple[int, str]:
        """Return (HTTP status, error message); status 0 if vLLM is unreachable."""
        request = urllib.request.Request(
            self._base + path,
            data=json.dumps(payload).encode(),
            method="POST",
            headers={"Content-Type": "application/json"},
        )
        try:
            with urllib.request.urlopen(request, timeout=VLLM_TIMEOUT_SECONDS) as resp:
                return resp.status, ""
        except urllib.error.HTTPError as err:
            return err.code, _vllm_error_message(err)
        except Exception as err:
            return 0, f"vLLM is unreachable: {type(err).__name__}"


def _vllm_error_message(err: urllib.error.HTTPError) -> str:
    try:
        body = err.read(65536).decode("utf-8", errors="replace")
    except Exception:
        body = ""
    try:
        data = json.loads(body)
    except ValueError:
        return sanitize(body) or f"HTTP {err.code}"
    error = data.get("error", data) if isinstance(data, dict) else data
    message = error.get("message") if isinstance(error, dict) else None
    return sanitize(message or body) or f"HTTP {err.code}"


@dataclass
class _Loaded:
    key: str
    path: str


@dataclass
class _Job:
    adapter: DesiredAdapter
    tmp_dir: str
    limit: int
    future: concurrent.futures.Future


@dataclass
class _Failure:
    key: str
    attempts: int = 0
    retry_at: float | None = None
    # Set for storage-budget failures: retry once more space is available.
    retry_above_bytes: int | None = None


class AdapterWatcher(threading.Thread):
    def __init__(
        self,
        vllm: VLLMClient,
        max_lora_rank: int,
        adapters_dir: str,
        config_dir: str = CONFIG_DIR,
        store: StatusStore | None = None,
        fetch=adapter_sources.fetch,
        executor: concurrent.futures.Executor | None = None,
        clock=time.monotonic,
    ):
        super().__init__(name="adapter-watcher", daemon=True)
        self.store = store or StatusStore(clock)
        self.error: BaseException | None = None
        self._vllm = vllm
        self._max_lora_rank = max_lora_rank
        self._adapters_dir = adapters_dir
        self._config_dir = config_dir
        self._fetch = fetch
        self._executor = executor or concurrent.futures.ThreadPoolExecutor(
            max_workers=DOWNLOAD_WORKERS, thread_name_prefix="adapter-download"
        )
        self._clock = clock
        self._wake = threading.Event()
        self._loaded: dict[str, _Loaded] = {}
        self._jobs: dict[str, _Job] = {}
        self._failures: dict[str, _Failure] = {}

    def run(self) -> None:
        try:
            self.prepare()
            waiter = ChangeWaiter(self._config_dir)
            while True:
                self.run_pass()
                waiter.wait(PASS_INTERVAL_SECONDS, self._wake)
        except BaseException as err:
            self.error = err
            logger.exception("LoRA adapter watcher stopped")
            raise

    def prepare(self) -> None:
        """Start from an empty adapter directory and wait until vLLM serves."""
        # A restarted container keeps the emptyDir but vLLM has nothing loaded.
        os.makedirs(self._adapters_dir, exist_ok=True)
        for entry in os.listdir(self._adapters_dir):
            _remove(os.path.join(self._adapters_dir, entry))
        while not self._vllm.ready():
            self.store.touch()
            time.sleep(1)

    def health_problem(self) -> str | None:
        """Describe why the watcher is unhealthy, or None if it is healthy."""
        if not self.is_alive():
            if self.error is None:
                return "adapter watcher is not running"
            return f"adapter watcher stopped: {type(self.error).__name__}: " + sanitize(
                str(self.error)
            )
        age = self.store.progress_age()
        if age > STALL_SECONDS:
            return f"adapter watcher made no progress for {int(age)}s"
        return None

    def run_pass(self) -> None:
        self.store.touch()
        self._collect_finished()
        desired = read_desired(self._config_dir)
        if desired is None:
            return
        self.store.set_version(desired.version)

        for name in list(self._loaded):
            if name not in desired.adapters:
                self._unload(name)
                self.store.touch()
        for name in self.store.names():
            listed = name in desired.adapters or name in desired.invalid
            if not listed and name not in self._loaded:
                self.store.remove(name)
                self._failures.pop(name, None)
        for name, message in desired.invalid.items():
            self.store.set(name, FAILED, message)
        for adapter in desired.adapters.values():
            self._ensure(adapter)
            self.store.touch()

    def _ensure(self, adapter: DesiredAdapter) -> None:
        name = adapter.name
        loaded = self._loaded.get(name)
        job = self._jobs.get(name)
        if job is not None:
            if job.adapter.key != adapter.key:
                self.store.set(name, PENDING, "waiting for an earlier download")
            return
        if loaded is not None and loaded.key == adapter.key:
            self._failures.pop(name, None)
            self.store.set(name, READY)
            return
        failure = self._failures.get(name)
        if failure is not None and failure.key == adapter.key:
            if failure.retry_above_bytes is not None:
                if self._available_bytes() <= failure.retry_above_bytes:
                    return
            elif failure.retry_at is None or self._clock() < failure.retry_at:
                return
        self._start(adapter)

    def _available_bytes(self) -> int:
        """Storage left for a new download, reserving the limit of each running one."""
        return (
            STORAGE_BUDGET_BYTES
            - self._disk_used()
            - len(self._jobs) * ADAPTER_LIMIT_BYTES
        )

    def _start(self, adapter: DesiredAdapter) -> None:
        name = adapter.name
        available = self._available_bytes()
        if available >= ADAPTER_LIMIT_BYTES:
            limit = ADAPTER_LIMIT_BYTES
        elif self._jobs:
            self.store.set(name, PENDING, "waiting for other downloads to finish")
            return
        elif available <= 0:
            self._fail(
                adapter,
                "adapter storage budget exceeded",
                transient=False,
                retry_above_bytes=available,
            )
            return
        else:
            limit = available
        tmp_dir = tempfile.mkdtemp(prefix=_TMP_PREFIX, dir=self._adapters_dir)
        if name in self._loaded:
            queued = (PENDING, "queued to download a new version")
            downloading = (PENDING, "downloading a new version")
        else:
            queued = (PENDING, "queued for download")
            downloading = (PENDING, "downloading")
        self.store.set(name, *queued)

        def fetch() -> None:
            # Runs on a pool thread once a download slot is free. A newer state,
            # such as waiting for this outdated download, is left unchanged.
            self.store.replace(name, queued, downloading)
            self._fetch(adapter.source, tmp_dir, limit)

        future = self._executor.submit(fetch)
        self._jobs[name] = _Job(adapter, tmp_dir, limit, future)
        future.add_done_callback(lambda _: self._wake.set())

    def _collect_finished(self) -> None:
        for name, job in list(self._jobs.items()):
            if job.future.done():
                del self._jobs[name]
                try:
                    self._finish(job)
                finally:
                    _remove(job.tmp_dir)
                self.store.touch()

    def _finish(self, job: _Job) -> None:
        adapter = job.adapter
        try:
            job.future.result()
        except SizeLimitExceeded:
            if job.limit < ADAPTER_LIMIT_BYTES:
                self._fail(
                    adapter,
                    "adapter storage budget exceeded",
                    transient=False,
                    retry_above_bytes=job.limit,
                )
            else:
                message = (
                    f"adapter files exceed the {ADAPTER_LIMIT_BYTES // GIB} GiB limit"
                )
                self._fail(adapter, message, transient=False)
            return
        except AdapterSourceError as err:
            self._fail(adapter, f"download failed: {err}", transient=err.transient)
            return
        except Exception as err:
            logger.exception("Downloading adapter %s failed", adapter.name)
            self._fail(
                adapter, f"download failed: {type(err).__name__}", transient=True
            )
            return

        # The list may have changed while downloading; never load a stale source.
        current = read_desired(self._config_dir)
        wanted = current.adapters.get(adapter.name) if current is not None else None
        if wanted is None or wanted.key != adapter.key:
            logger.info("Discarding outdated download of adapter %s", adapter.name)
            if (
                current is not None
                and wanted is None
                and adapter.name not in self._loaded
            ):
                self.store.remove(adapter.name)
                self._failures.pop(adapter.name, None)
            return

        try:
            rank = adapter_rank(job.tmp_dir)
        except AdapterSourceError as err:
            self._fail(adapter, str(err), transient=False)
            return
        if rank > self._max_lora_rank:
            self._fail(
                adapter, rank_message(rank, self._max_lora_rank), transient=False
            )
            return

        digest = hashlib.sha256(adapter.key.encode()).hexdigest()[:12]
        path = os.path.join(self._adapters_dir, f"{adapter.name}-{digest}")
        _remove(path)
        os.rename(job.tmp_dir, path)

        previous = self._loaded.get(adapter.name)
        status, message = self._vllm.post(
            "/v1/load_lora_adapter",
            {
                "lora_name": adapter.name,
                "lora_path": path,
                "load_inplace": previous is not None,
            },
        )
        if status != 200:
            if previous is None or previous.path != path:
                _remove(path)
            failure = self._failures.get(adapter.name)
            attempts = failure.attempts if failure and failure.key == adapter.key else 0
            if previous is not None:
                message += "; the previous version is still being served"
            if status in _TRANSIENT_LOAD_STATUSES:
                transient = True
            elif status >= 500:
                transient = attempts + 1 < LOAD_ATTEMPTS
            else:
                transient = False
            self._fail(adapter, message, transient=transient)
            return

        if previous is not None and previous.path != path:
            _remove(previous.path)
        self._loaded[adapter.name] = _Loaded(adapter.key, path)
        self._failures.pop(adapter.name, None)
        self.store.set(adapter.name, READY)

    def _fail(
        self,
        adapter: DesiredAdapter,
        message: str,
        transient: bool,
        retry_above_bytes: int | None = None,
    ) -> None:
        failure = self._failures.get(adapter.name)
        if failure is None or failure.key != adapter.key:
            failure = self._failures[adapter.name] = _Failure(adapter.key)
        failure.attempts += 1
        failure.retry_above_bytes = retry_above_bytes
        if not transient:
            failure.retry_at = None
            self.store.set(adapter.name, FAILED, message)
            return
        delay = RETRY_DELAYS_SECONDS[
            min(failure.attempts, len(RETRY_DELAYS_SECONDS)) - 1
        ]
        failure.retry_at = self._clock() + delay
        state = PENDING if failure.attempts < PENDING_ATTEMPTS else FAILED
        self.store.set(adapter.name, state, f"{message} (retrying)")

    def _unload(self, name: str) -> None:
        status, message = self._vllm.post(
            "/v1/unload_lora_adapter", {"lora_name": name}
        )
        if status not in (200, 404):
            logger.error("Unloading adapter %s failed: %s", name, message)
            return
        _remove(self._loaded.pop(name).path)
        self._failures.pop(name, None)
        self.store.remove(name)

    def _disk_used(self) -> int:
        total = 0
        for loaded in self._loaded.values():
            for root, _dirs, files in os.walk(loaded.path):
                for file in files:
                    with contextlib.suppress(OSError):
                        total += os.path.getsize(os.path.join(root, file))
        return total


def _remove(path: str) -> None:
    if os.path.isdir(path) and not os.path.islink(path):
        shutil.rmtree(path, ignore_errors=True)
    else:
        with contextlib.suppress(FileNotFoundError):
            os.remove(path)


_watcher: AdapterWatcher | None = None


def start(port: int, max_lora_rank: int, adapters_dir: str) -> AdapterWatcher:
    """Start the process-wide watcher."""
    global _watcher
    _watcher = AdapterWatcher(VLLMClient(port), max_lora_rank, adapters_dir)
    _watcher.start()
    logger.info(
        "LoRA adapter watcher started (max_lora_rank=%d, adapters_dir=%s)",
        max_lora_rank,
        adapters_dir,
    )
    return _watcher


def current() -> AdapterWatcher | None:
    return _watcher
