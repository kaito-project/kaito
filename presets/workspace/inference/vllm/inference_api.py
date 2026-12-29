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

import argparse
import collections
import json
import logging
import os
import socket
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from typing import get_args

import adapter_watcher
import rate_limit
import uvloop
import vllm.entrypoints.launchers.api_server.entry as api_server_entry
import vllm.entrypoints.launchers.cli_args as launcher_cli_args
from _workarounds import model_asset_prefetch
from huggingface_hub import HfFileSystem, scan_cache_dir
from kaito_inference_config import KaitoInferenceConfig
from prometheus_client import CONTENT_TYPE_LATEST, Gauge, generate_latest
from vllm.config.lora import MaxLoRARanks
from vllm.entrypoints.openai.models.protocol import LoRAModulePath
from vllm.lora.peft_helper import PEFTHelper
from vllm.utils.argparse_utils import FlexibleArgumentParser
from vllm.v1.metrics.prometheus import get_prometheus_registry
from vllm_kv_transfer import configure_kv_transfer_and_lmcache, is_cpu_runtime

# Initialize logger
logger = logging.getLogger(__name__)
debug_mode = os.environ.get("DEBUG_MODE", "false").lower() == "true"
logging.basicConfig(
    level=logging.DEBUG if debug_mode else logging.INFO,
    format="%(levelname)s %(asctime)s %(filename)s:%(lineno)d] %(message)s",
    datefmt="%m-%d %H:%M:%S",
)

# Prometheus metrics for model download monitoring.
# Explicitly registered in vLLM's prometheus registry so they appear at the
# /metrics endpoint served by vLLM's FastAPI app.
_registry = get_prometheus_registry()
kaito_model_download_speed_bytes_per_second = Gauge(
    "kaito_model_download_speed_bytes_per_second",
    "Current model download speed in bytes per second",
    registry=_registry,
)
kaito_model_download_remaining_seconds = Gauge(
    "kaito_model_download_remaining_seconds",
    "Estimated remaining time for model download in seconds; -1 when unknown",
    registry=_registry,
)
kaito_max_concurrent_requests = Gauge(
    "kaito_max_concurrent_requests",
    "Resolved vLLM maximum number of concurrent sequences",
    registry=_registry,
)


class KAITOArgumentParser(argparse.ArgumentParser):
    vllm_parser = FlexibleArgumentParser(description="vLLM serving server")

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)

        # Initialize vllm parser
        self.vllm_parser = launcher_cli_args.make_arg_parser(self.vllm_parser)
        self._reset_vllm_defaults()

        # KAITO only args
        # They should start with "kaito-" prefix to avoid conflict with vllm args
        self.add_argument(
            "--kaito-adapters-dir",
            type=str,
            default="/mnt/adapter",
            help="Directory where adapters are stored in KAITO preset.",
        )
        self.add_argument(
            "--kaito-config-file",
            type=str,
            default="",
            help="Additional args for KAITO preset.",
        )
        self.add_argument(
            "--kaito-max-probe-steps",
            type=int,
            help="Maximum number of steps to find the max available seq len fitting in the GPU memory.",
        )
        # Default is applied after file-config merging in parse_args so the
        # YAML config can still override an unspecified CLI value.
        self.add_argument(
            "--kaito-kv-cache-cpu-memory-utilization",
            type=float,
            default=None,
            help="GPU KV cache offload utilization of CPU memory. Defaults to 0.5 on GPU when neither this flag nor the kaito config file set it. Ignored on CPU runtimes.",
        )
        self.add_argument(
            "--kaito-disable-rate-limit",
            action="store_true",
            default=False,
            help="Disable the queue-depth rate limit guard (which otherwise returns HTTP 429 when the waiting queue exceeds max-num-seqs).",
        )
        self.add_argument(
            "--kaito-disable-benchmark-control",
            action="store_true",
            default=False,
            help="Disable the loopback endpoint used to abort startup benchmark requests.",
        )
        model_asset_prefetch.register_args(self)

    def _reset_vllm_defaults(self):
        local_rank = int(os.environ.get("LOCAL_RANK", 0))  # Default to 0 if not set
        port = 5000 + local_rank  # Adjust port based on local rank

        server_default_args = {
            "disable_frontend_multiprocessing": False,
            "port": port,
        }
        self.vllm_parser.set_defaults(**server_default_args)

        # See https://docs.vllm.ai/en/stable/serving/engine_args.html for more args
        engine_default_args = {
            "model": "/workspace/vllm/weights",
            "cpu_offload_gb": 0,
            "disable_log_stats": False,
            "uvicorn_log_level": "error",
        }
        # Resolve the implicit memory budget only after CLI/YAML device parsing.
        # None is a sentinel; explicit utilization values bypass the GPU probe.
        engine_default_args["gpu_memory_utilization"] = None
        self.vllm_parser.set_defaults(**engine_default_args)

    def parse_args(self, *args, **kwargs):
        args = super().parse_known_args(*args, **kwargs)
        kaito_args = args[0]
        runtime_args = args[1]  # Remaining args

        # Load KAITO config
        kaito_args.kaito_config_vllm_keys = set()
        if kaito_args.kaito_config_file:
            # Defer the offload default until the runtime device is known.
            file_config = KaitoInferenceConfig.from_yaml(
                kaito_args.kaito_config_file, default_cpu_memory_utilization=None
            )
            if kaito_args.kaito_max_probe_steps is None:
                kaito_args.kaito_max_probe_steps = file_config.max_probe_steps
            if kaito_args.kaito_kv_cache_cpu_memory_utilization is None:
                kaito_args.kaito_kv_cache_cpu_memory_utilization = (
                    file_config.kv_cache_cpu_memory_utilization
                )

            for key, value in file_config.vllm.items():
                kaito_args.kaito_config_vllm_keys.add(str(key).replace("_", "-"))
                runtime_args.append(f"--{key}")
                runtime_args.append(str(value))

        if _expected_adapters() and not adapter_watcher.enabled():
            # None marks LoRA sizing the user did not set, so it can be derived
            # from the adapters without overriding explicit CLI or config values.
            saved = {
                dest: self.vllm_parser.get_default(dest) for dest in _LORA_SIZING_ARGS
            }
            self.vllm_parser.set_defaults(**dict.fromkeys(_LORA_SIZING_ARGS))
            try:
                vllm_args = self.vllm_parser.parse_args(runtime_args, **kwargs)
            finally:
                self.vllm_parser.set_defaults(**saved)
        else:
            vllm_args = self.vllm_parser.parse_args(runtime_args, **kwargs)
        if adapter_watcher.enabled():
            # Applied after the config file's vLLM args so the workload's
            # max-lora-rank annotation takes precedence over the config file.
            raw_rank = os.environ.get(MAX_LORA_RANK_ENV, "").strip()
            if raw_rank:
                accepted = _accepted_lora_ranks()
                if not raw_rank.isdigit() or int(raw_rank) not in accepted:
                    self.error(
                        f"{MAX_LORA_RANK_ENV}={raw_rank!r} is not a supported LoRA "
                        f"rank; use one of {', '.join(map(str, accepted))}"
                    )
                vllm_args.max_lora_rank = int(raw_rank)
        if vllm_args.gpu_memory_utilization is None:
            # Despite its name, this is also the native CPU memory budget.
            # vLLM 0.25.1's 0.92 default can exceed available RAM; leave OS and
            # startup headroom without overriding explicit CLI/YAML settings.
            vllm_args.gpu_memory_utilization = (
                0.8 if is_cpu_runtime(vllm_args) else get_max_gpu_memory_utilization()
            )
        # This is a GPU-to-host offload default, not a native CPU KV cache
        # budget. Apply it after config merging, and only for GPU inference.
        if (
            not is_cpu_runtime(vllm_args)
            and kaito_args.kaito_kv_cache_cpu_memory_utilization is None
        ):
            kaito_args.kaito_kv_cache_cpu_memory_utilization = 0.5

        # Merge KAITO and vLLM args
        return argparse.Namespace(**vars(kaito_args), **vars(vllm_args))

    def print_help(self, file=None):
        super().print_help(file)
        print("\norignal vLLM server arguments:\n")
        self.vllm_parser.print_help(file)


def _model_repo_path(model_id: str | None, cache_dir: str) -> str | None:
    """Return the HF cache repo directory for *model_id*, or None if not present."""
    if not model_id:
        return None
    try:
        for repo in scan_cache_dir(cache_dir=cache_dir).repos:
            if repo.repo_id == model_id:
                return str(repo.repo_path)
    except Exception as exc:
        logger.debug("Could not determine cache path for %s: %s", model_id, exc)
    return None


def _model_cache_size_bytes(repo_path: str | None) -> int:
    """Return bytes currently on disk under *repo_path*.

    Walks the repo dir counting only non-symlink files so HF Hub's snapshots/
    symlinks into blobs/ are not double-counted.  In-progress ``*.incomplete``
    blobs in blobs/ are included.
    """
    if repo_path is None:
        return 0
    try:
        return sum(
            f.stat().st_size
            for f in Path(repo_path).rglob("*")
            if f.is_file() and not f.is_symlink()
        )
    except OSError:
        return 0


def _download_in_progress(repo_path: str | None) -> bool:
    """True when HF Hub has in-progress ``*.incomplete`` blobs under *repo_path*.

    HF Hub writes blobs to ``blobs/<hash>.incomplete`` and atomically renames
    them once a file finishes downloading, so the presence of any such file
    is the authoritative signal that a download is still running.
    """
    if repo_path is None:
        return False
    blobs_dir = Path(repo_path) / "blobs"
    if not blobs_dir.is_dir():
        return False
    try:
        return any(p.name.endswith(".incomplete") for p in blobs_dir.iterdir())
    except OSError:
        return False


def _hf_model_total_bytes(
    model_id: str,
    token: str | None = None,
) -> int | None:
    """Return the total size in bytes of all files in *model_id* on HuggingFace Hub.

    Uses HfFileSystem so the result reflects the actual remote file sizes
    regardless of what is already cached locally.
    Returns None when the size cannot be determined.
    """
    try:
        fs = HfFileSystem(token=token)
        entries = fs.ls(model_id, detail=True)
        total = sum(
            info["size"]
            for info in entries
            if info.get("type") == "file" and info.get("size")
        )
        logger.debug("Model %s remote size: %.2f GiB", model_id, total / 1024**3)
        return total if total > 0 else None
    except Exception as exc:
        logger.warning("Could not fetch remote size for %s: %s", model_id, exc)
        return None


class ModelDownloadMonitor:
    """Background daemon thread that tracks HuggingFace model download progress.

    Polls *watch_dir* every ``_SAMPLE_INTERVAL`` seconds, maintains a rolling
    average speed over ``_WINDOW_SIZE`` samples (~10 s), and updates the two
    module-level Prometheus gauges:
      - kaito_model_download_speed_bytes_per_second
      - kaito_model_download_remaining_seconds  (-1 when total size is unknown)
    """

    _SAMPLE_INTERVAL: float = 2.0
    _WINDOW_SIZE: int = 5  # rolling window → ~10 s of history

    def __init__(self, watch_dir: str) -> None:
        self._watch_dir = watch_dir
        self._stop = threading.Event()

    def start(self, model_id: str | None = None, hf_token: str | None = None) -> None:
        t = threading.Thread(
            target=self._run,
            args=(model_id, hf_token),
            daemon=True,
            name="kaito-download-monitor",
        )
        t.start()

    def stop(self) -> None:
        kaito_model_download_speed_bytes_per_second.set(0)
        kaito_model_download_remaining_seconds.set(0)
        self._stop.set()

    def _run(self, model_id: str | None, hf_token: str | None) -> None:
        # For local model paths nothing is downloaded; publish zero immediately.
        if not model_id or os.path.isabs(model_id):
            kaito_model_download_speed_bytes_per_second.set(0)
            kaito_model_download_remaining_seconds.set(0)
            return

        expected_bytes: int | None = None
        if model_id:
            expected_bytes = _hf_model_total_bytes(model_id, token=hf_token)
            if expected_bytes:
                logger.info(
                    "Expected model size: %.2f GiB",
                    expected_bytes / 1024**3,
                )

        samples: collections.deque[float] = collections.deque(maxlen=self._WINDOW_SIZE)
        repo_path = _model_repo_path(model_id, self._watch_dir)
        last_size = _model_cache_size_bytes(repo_path)
        start_ts = time.monotonic()
        last_ts = start_ts

        while not self._stop.wait(self._SAMPLE_INTERVAL):
            now = time.monotonic()
            # Re-resolve the repo path until it exists; HF creates it lazily
            # on first download.
            if repo_path is None:
                repo_path = _model_repo_path(model_id, self._watch_dir)
            current_size = _model_cache_size_bytes(repo_path)
            elapsed = now - last_ts

            if elapsed > 0:
                samples.append((current_size - last_size) / elapsed)

            avg_speed = sum(samples) / len(samples) if samples else 0.0
            kaito_model_download_speed_bytes_per_second.set(max(0.0, avg_speed))

            # Authoritative completion signal: HF Hub no longer has any
            # *.incomplete blobs. This avoids relying on expected_bytes,
            # which is over-counted when the repo ships duplicate weight
            # formats (e.g. *.bin AND *.safetensors) but vLLM only fetches
            # one set.
            if (
                repo_path is not None
                and current_size > 0
                and not _download_in_progress(repo_path)
            ):
                kaito_model_download_remaining_seconds.set(0)
                logger.info(
                    "Model %s download complete: %.2f GiB on disk in %.1fs",
                    model_id,
                    current_size / 1024**3,
                    now - start_ts,
                )
                break
            elif expected_bytes is not None:
                remaining_bytes = max(0, expected_bytes - current_size)
                if remaining_bytes == 0:
                    kaito_model_download_remaining_seconds.set(0)
                elif avg_speed > 0:
                    kaito_model_download_remaining_seconds.set(
                        remaining_bytes / avg_speed
                    )
                else:
                    kaito_model_download_remaining_seconds.set(-1)
            else:
                kaito_model_download_remaining_seconds.set(-1)

            last_size = current_size
            last_ts = now


class _PreDownloadMetricsServer:
    """Thread-based HTTP server that serves /metrics on vLLM's port during
    model download, before vLLM's own HTTP server is ready.

    Running in a dedicated thread — completely separate from vLLM's asyncio
    event loop — ensures Prometheus scrapes are answered even when the event
    loop is blocked by heavy engine initialisation (CUDA setup, weight loading).
    """

    def __init__(self, sock_dup: socket.socket) -> None:
        class _Handler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                if self.path.split("?", 1)[0] != "/metrics":
                    self.send_response(404)
                    self.send_header("Content-Length", "0")
                    self.send_header("Connection", "close")
                    self.end_headers()
                    return
                output = generate_latest(_registry)
                self.send_response(200)
                self.send_header("Content-Type", CONTENT_TYPE_LATEST)
                self.send_header("Content-Length", str(len(output)))
                self.send_header("Connection", "close")
                self.end_headers()
                self.wfile.write(output)

            def log_message(self, *args) -> None:
                pass  # suppress access logs

        # bind_and_activate=False → TCPServer creates a socket but does not
        # call bind()/listen().  We close that unused socket and swap in our
        # pre-bound dup'd fd so that HTTPServer accepts on the right port.
        self._httpd = HTTPServer(("", 0), _Handler, bind_and_activate=False)
        self._httpd.socket.close()
        self._httpd.socket = sock_dup

    def start(self) -> None:
        t = threading.Thread(
            target=self._httpd.serve_forever,
            daemon=True,
            name="kaito-pre-download-metrics",
        )
        t.start()

    def stop(self) -> None:
        self._httpd.shutdown()
        self._httpd.server_close()


def load_lora_adapters(adapters_dir: str) -> LoRAModulePath | None:
    lora_list: list[LoRAModulePath] = []

    if not os.path.exists(adapters_dir):
        return lora_list

    logger.info(f"Loading LoRA adapters from {adapters_dir}")
    for adapter in os.listdir(adapters_dir):
        adapter_path = os.path.join(adapters_dir, adapter)
        if os.path.isdir(adapter_path):
            lora_list.append(LoRAModulePath(adapter, adapter_path))

    return lora_list


_LORA_SIZING_ARGS = ("max_loras", "max_lora_rank")

# Comma-separated adapter names declared on the workspace, set by the operator.
EXPECTED_ADAPTERS_ENV = "KAITO_EXPECTED_ADAPTERS"
# LoRA rank ceiling from the workload's kaito.sh/max-lora-rank annotation.
MAX_LORA_RANK_ENV = "KAITO_MAX_LORA_RANK"


def configure_dynamic_lora(args: argparse.Namespace) -> None:
    """Prepare vLLM for adapters loaded at runtime by adapter_watcher.

    The runtime load/unload API is restricted to loopback by lora_admin.
    """
    os.environ["VLLM_ALLOW_RUNTIME_LORA_UPDATING"] = "True"
    args.enable_lora = True
    if args.lora_modules:
        logger.error(
            "Ignoring lora-modules: adapters are loaded from the workload's "
            "adapter list"
        )
        args.lora_modules = None


class LoRAAdapterError(Exception):
    """The LoRA adapter setup cannot be served.

    adapter names the declared adapter at fault, if any; only those failures
    write a termination message.
    """

    def __init__(self, message: str, adapter: str | None = None):
        if adapter is not None:
            message = f"adapter {json.dumps(adapter)}: {message}"
        super().__init__(message)
        self.adapter = adapter


# The controller maps a termination message starting with "<reason>:" to this
# Workspace InferenceReady reason. Consumers key on it, so it must not change.
LORA_ADAPTER_INVALID_REASON = "LoRAAdapterInvalid"
TERMINATION_LOG_PATH = "/dev/termination-log"
# Kubernetes keeps at most 4096 bytes of a termination message.
_TERMINATION_MESSAGE_MAX_BYTES = 4096


def configure_lora_adapters_or_exit(args: argparse.Namespace) -> None:
    """Run configure_lora_adapters, exiting with status 1 on error.

    An unusable declared adapter also writes a termination message, so the
    controller reports it as LoRAAdapterInvalid.
    """
    try:
        configure_lora_adapters(args)
    except LoRAAdapterError as exc:
        logger.error("LoRA adapter preflight failed: %s", exc)
        if exc.adapter is not None:
            message = " ".join(f"{LORA_ADAPTER_INVALID_REASON}: {exc}".splitlines())
            message = message.encode("utf-8")[:_TERMINATION_MESSAGE_MAX_BYTES].decode(
                "utf-8", errors="ignore"
            )
            try:
                with open(TERMINATION_LOG_PATH, "w", encoding="utf-8") as f:
                    f.write(message)
            except OSError as write_exc:
                logger.warning("Cannot write %s: %s", TERMINATION_LOG_PATH, write_exc)
        sys.exit(1)


def _expected_adapters() -> list[str]:
    raw = os.environ.get(EXPECTED_ADAPTERS_ENV, "")
    return [name.strip() for name in raw.split(",") if name.strip()]


def _accepted_lora_ranks() -> tuple[int, ...]:
    ranks = tuple(sorted(r for r in get_args(MaxLoRARanks) if isinstance(r, int)))
    if not ranks:
        # MaxLoRARanks is no longer a Literal of ints in this vLLM version.
        raise LoRAAdapterError(
            "cannot read the accepted max-lora-rank values from vLLM; set max-lora-rank in the inference config"
        )
    return ranks


def _effective_rank(name: str, config: dict) -> int:
    """Return the highest rank in the adapter, as vLLM checks it on load."""
    try:
        helper = PEFTHelper.from_dict(config)
    except (TypeError, ValueError, AttributeError) as exc:
        raise LoRAAdapterError(
            f"invalid adapter_config.json: {exc}", adapter=name
        ) from None
    return max([helper.r, *helper.rank_pattern.values()])


def _round_lora_rank(name: str, rank: int) -> int:
    accepted_ranks = _accepted_lora_ranks()
    for accepted in accepted_ranks:
        if rank <= accepted:
            return accepted
    raise LoRAAdapterError(
        f"rank {rank} exceeds the maximum supported LoRA rank {accepted_ranks[-1]}",
        adapter=name,
    )


def _read_adapter_rank(adapters_dir: str, name: str) -> int:
    if name in (".", "..") or os.path.basename(name) != name:
        raise LoRAAdapterError("invalid adapter name", adapter=name)
    adapter_path = os.path.join(adapters_dir, name)
    if not os.path.isdir(adapter_path):
        raise LoRAAdapterError(f"directory {adapter_path} is missing", adapter=name)
    if not os.listdir(adapter_path):
        raise LoRAAdapterError(f"directory {adapter_path} is empty", adapter=name)
    config_path = os.path.join(adapter_path, "adapter_config.json")
    try:
        with open(config_path, encoding="utf-8") as f:
            config = json.load(f)
    except FileNotFoundError:
        raise LoRAAdapterError(f"{config_path} is missing", adapter=name) from None
    except (OSError, ValueError) as exc:
        raise LoRAAdapterError(
            f"cannot parse {config_path}: {exc}", adapter=name
        ) from None
    if not isinstance(config, dict):
        raise LoRAAdapterError(
            f"{config_path} must contain a JSON object", adapter=name
        )
    return _effective_rank(name, config)


def configure_lora_adapters(args: argparse.Namespace) -> None:
    """Set args.lora_modules and, for declared adapters, LoRA sizing.

    Declared adapters (KAITO_EXPECTED_ADAPTERS) are registered as
    '<served-model-name>/<adapter>', and any unusable one raises
    LoRAAdapterError so the pod never becomes Ready. Without declared adapters,
    adapters are discovered from the adapter directory under their bare names.
    """
    expected = _expected_adapters()
    if not expected:
        if args.lora_modules is None:
            args.lora_modules = load_lora_adapters(args.kaito_adapters_dir)
        return

    if args.lora_modules is not None:
        raise LoRAAdapterError(
            "lora-modules must not be set when the workspace declares adapters; "
            "KAITO registers them"
        )
    if "served-model-name" in getattr(args, "kaito_config_vllm_keys", set()):
        raise LoRAAdapterError(
            "served-model-name must not be set in the inference config when the "
            "workspace declares adapters; adapter IDs are prefixed with it"
        )
    served = args.served_model_name
    if isinstance(served, str):
        served = [served]
    if not served or not served[0]:
        raise LoRAAdapterError(
            "served-model-name is required when the workspace declares adapters"
        )
    base_name = served[0]

    adapters_dir = args.kaito_adapters_dir
    ranks = {name: _read_adapter_rank(adapters_dir, name) for name in expected}

    extra = sorted(
        entry
        for entry in os.listdir(adapters_dir)
        if entry not in ranks and os.path.isdir(os.path.join(adapters_dir, entry))
    )
    if extra:
        logger.warning("Ignoring undeclared adapter directories: %s", ", ".join(extra))

    max_name = max(ranks, key=ranks.get)
    max_rank = ranks[max_name]
    if args.max_loras is None:
        args.max_loras = len(expected)
    if args.max_lora_rank is None:
        args.max_lora_rank = _round_lora_rank(max_name, max_rank)
    elif max_rank > args.max_lora_rank:
        raise LoRAAdapterError(
            f"rank {max_rank} exceeds max-lora-rank {args.max_lora_rank}",
            adapter=max_name,
        )

    args.lora_modules = [
        LoRAModulePath(
            name=f"{base_name}/{name}", path=os.path.join(adapters_dir, name)
        )
        for name in expected
    ]
    logger.info(
        "Registering LoRA adapters %s (max_loras=%s, max_lora_rank=%s)",
        ", ".join(f"{base_name}/{name}" for name in expected),
        args.max_loras,
        args.max_lora_rank,
    )


# Snippet executed in a throwaway subprocess to read GPU memory.
# torch.cuda.mem_get_info reports per-slice memory correctly under MIG (unlike
# NVML/pynvml, which fails with NVMLError_NoPermission or reports the parent
# GPU), but the first CUDA call initializes a CUDA context that reserves
# ~200-400MB and cannot be freed until the process exits. Running it in a
# subprocess reclaims that memory immediately, instead of pinning it in the
# long-lived launcher process, which never touches CUDA again after this.
_GPU_MEM_INFO_SNIPPET = (
    "import sys, torch; "
    "free, total = torch.cuda.mem_get_info(int(sys.argv[1])); "
    "print(f'KAITO_MEM_INFO {free} {total}')"
)

# Fallback gpu_memory_utilization used when the GPU memory probe fails.
_DEFAULT_GPU_MEMORY_UTILIZATION = 0.84


def _query_gpu_mem_info(device_index: int) -> tuple[int, int]:
    """Return (free_bytes, total_bytes) for *device_index*.

    Delegates to a short-lived subprocess so the CUDA context that
    torch.cuda.mem_get_info creates is torn down on exit rather than lingering
    in the caller for the process lifetime.
    """
    result = subprocess.run(
        [sys.executable, "-c", _GPU_MEM_INFO_SNIPPET, str(device_index)],
        capture_output=True,
        text=True,
        timeout=120,
        check=True,
    )
    for line in result.stdout.splitlines():
        if line.startswith("KAITO_MEM_INFO"):
            _, free_str, total_str = line.split()
            return int(free_str), int(total_str)
    raise RuntimeError(f"unexpected GPU mem-info output: {result.stdout!r}")


def get_max_gpu_memory_utilization(device_index: int = 0) -> float:
    # Calculate gpu_memory_utilization based on available GPU memory.
    # This ensures vLLM only uses currently free memory to avoid OOM errors.
    # See https://github.com/kaito-project/kaito/issues/1374.
    try:
        free_bytes, total_bytes = _query_gpu_mem_info(device_index)
    except Exception as exc:
        # Never fail startup (or leave a CUDA context in this process) over a
        # best-effort measurement; fall back to a conservative default.
        logger.warning(
            "Could not query GPU memory (%s); falling back to gpu_memory_utilization=%s",
            exc,
            _DEFAULT_GPU_MEMORY_UTILIZATION,
        )
        return _DEFAULT_GPU_MEMORY_UTILIZATION

    # Reserve an additional 600MiB for pytorch memory fragments, calculated based on profiling
    free_memory = free_bytes - 600 * 1024**2

    # Floor to 2 decimal places
    gpu_memory_utilization = (free_memory * 100 // total_bytes) / 100

    # The value is capped at 0.95 to maintain compatibility with previous behavior
    gpu_memory_utilization = min(0.95, gpu_memory_utilization)

    logger.info(f"Set default gpu_memory_utilization to {gpu_memory_utilization}")
    return gpu_memory_utilization


def configure_middlewares(args: argparse.Namespace) -> None:
    """Register KAITO middleware according to the parsed opt-out flags."""
    args.middleware = list(args.middleware or [])
    if args.kaito_disable_benchmark_control:
        logger.info(
            "Benchmark control middleware disabled "
            "(--kaito-disable-benchmark-control set)"
        )
    else:
        args.middleware.append("benchmark_control.BenchmarkControlMiddleware")

    if args.kaito_disable_rate_limit:
        logger.info("Rate limit guard disabled (--kaito-disable-rate-limit set)")
    else:
        args.middleware.append("rate_limit.RateLimitMiddleware")

    if adapter_watcher.enabled():
        args.middleware.append("lora_admin.LoRAAdminMiddleware")


def _wrap_build_and_serve(hook):
    """Chain a pre-serve hook onto api_server_entry.build_and_serve.

    hook(engine_client) runs after the engine is built (so
    engine_client.vllm_config is fully resolved) but before uvicorn
    starts accepting requests. Each wrap becomes the outermost layer, so
    the most recently registered hook runs first. All other arguments are
    forwarded unchanged so the wrapper keeps working when vLLM extends the
    build_and_serve signature.
    """
    prev = api_server_entry.build_and_serve

    async def wrapped(engine_client, *args, **kwargs):
        hook(engine_client)
        return await prev(engine_client, *args, **kwargs)

    api_server_entry.build_and_serve = wrapped


if __name__ == "__main__":
    parser = KAITOArgumentParser(description="KAITO wrapper of vLLM serving server")
    args = parser.parse_args()

    # set LoRA adapters
    if adapter_watcher.enabled():
        configure_dynamic_lora(args)
    else:
        configure_lora_adapters_or_exit(args)

    configure_kv_transfer_and_lmcache(args)

    logger.info(f"Starting server on port {args.port}")

    # Always start the download monitor so both metrics are always exposed.
    # For local model paths _run returns 0 immediately; for HF repo IDs it
    # tracks bandwidth throughout the download.
    watch_dir = getattr(args, "download_dir", None) or os.path.join(
        os.environ.get("HF_HOME", os.path.expanduser("~/.cache/huggingface")),
        "hub",
    )
    monitor = ModelDownloadMonitor(watch_dir=watch_dir)
    monitor.start(model_id=args.model, hf_token=os.environ.get("HF_TOKEN"))

    if not os.path.isabs(args.model):
        # --model is a HuggingFace repo ID: vLLM downloads weights at startup.
        # We pre-bind vLLM's port and serve /metrics on it so Prometheus can
        # scrape download progress before vLLM's HTTP server is ready.
        #
        # Sequence:
        #   1. We bind args.port and dup() the socket.
        #   2. Thread-based metrics server accepts on the dup — completely
        #      independent of vLLM's asyncio event loop, so it responds even
        #      when the loop is blocked by CUDA init / weight loading.
        #   3. Patched setup_server returns the original socket to vLLM
        #      (no re-bind; port stays claimed throughout).
        #   4. vLLM downloads the model — metrics server still accepting.
        #   5. Patched build_and_serve stops the thread before uvicorn starts,
        #      zeros the gauges, and hands the port to vLLM.

        # Pre-bind the port vLLM will use.
        pre_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        pre_sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        pre_sock.bind(("0.0.0.0", args.port))
        pre_sock.listen(getattr(args, "backlog", 2048))

        # Thread takes ownership of the dup'd fd; pre_sock is kept for
        # later transfer to vLLM's setup_server.
        pre_metrics = _PreDownloadMetricsServer(pre_sock.dup())
        pre_metrics.start()
        logger.info("Pre-download metrics server listening on port %d", args.port)

        # Return our already-bound socket so vLLM does not try to bind a
        # new one (which would fail with "address already in use").
        def _patched_setup(setup_args: argparse.Namespace, *args, **kwargs):
            host = getattr(setup_args, "host", "0.0.0.0")
            return f"http://{host}:{setup_args.port}", pre_sock

        api_server_entry.setup_server = _patched_setup

        # By the time build_and_serve runs, model downloading, KV cache
        # allocation, and model warmup are all complete. Stop the metrics
        # thread just before vLLM's app starts accepting connections, so
        # only one listener is active at a time.
        def _stop_pre_download_metrics(_engine_client):
            pre_metrics.stop()
            monitor.stop()
            logger.info(
                "Pre-download metrics server stopped; vLLM taking over port %d",
                args.port,
            )

        _wrap_build_and_serve(_stop_pre_download_metrics)

    # Install the queue-depth rate limit guard via vLLM's built-in --middleware
    # extension point. vLLM imports the dotted path and registers it on its
    # FastAPI app during build_app — no monkey-patching needed on our side.
    #
    # args.max_num_seqs is None here unless the user passed --max-num-seqs;
    # vLLM resolves the real value from usage_context + model_config inside
    # create_engine_config(). We read it off the built engine_client at the
    # last possible moment — the pre-serve hook fires after that resolution
    # but before uvicorn accepts any traffic. Until configure() is called
    # the middleware is a safe no-op.
    def _configure_runtime_limits(engine_client):
        max_num_seqs = engine_client.vllm_config.scheduler_config.max_num_seqs
        kaito_max_concurrent_requests.set(max_num_seqs)
        if args.kaito_disable_rate_limit:
            return
        rate_limit.configure(max_num_seqs)
        logger.info(
            "Rate limit guard active: threshold %d",
            max_num_seqs,
        )

    _wrap_build_and_serve(_configure_runtime_limits)

    def _publish_resolved_tokenizer(engine_client):
        # For Run:ai URIs vLLM sets model_config.tokenizer to the local
        # directory it pulled the tokenizer into.
        try:
            # Imported here so a broken benchmark script cannot stop serving.
            from benchmark_entrypoint import publish_resolved_tokenizer

            publish_resolved_tokenizer(engine_client.vllm_config.model_config.tokenizer)
        except Exception:
            # The benchmark falls back to its other sources; never block serving.
            logger.warning("Failed to publish resolved tokenizer", exc_info=True)

    _wrap_build_and_serve(_publish_resolved_tokenizer)

    if adapter_watcher.enabled():
        # Start once the engine is built, so the resolved max-lora-rank is known.
        def _start_adapter_watcher(engine_client):
            adapter_watcher.start(
                args.port,
                engine_client.vllm_config.lora_config.max_lora_rank,
                args.kaito_adapters_dir,
            )

        _wrap_build_and_serve(_start_adapter_watcher)

    configure_middlewares(args)

    model_asset_prefetch.prefetch_model_assets(args)

    # See https://docs.vllm.ai/en/latest/serving/openai_compatible_server.html
    uvloop.run(api_server_entry.run_server(args))
