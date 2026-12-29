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

"""HTTP surface for dynamic LoRA adapters.

- vLLM's runtime load/unload endpoints accept requests from loopback only, so
  only the in-pod adapter watcher can change adapters.
- GET /kaito/adapters returns each adapter's state from the watcher.
- /health fails while the watcher is dead or stalled, so the kubelet restarts
  the container; the reason is written to the termination log first.
"""

import logging
import threading

import adapter_watcher
from starlette.middleware.base import BaseHTTPMiddleware
from starlette.responses import JSONResponse

logger = logging.getLogger(__name__)

LOAD_PATH = "/v1/load_lora_adapter"
UNLOAD_PATH = "/v1/unload_lora_adapter"
STATUS_PATH = "/kaito/adapters"
HEALTH_PATH = "/health"
TERMINATION_LOG_PATH = "/dev/termination-log"
# The controller maps a termination message with this prefix to an
# InferenceReady reason.
WATCHER_FAILED_REASON = "LoRAAdapterWatcherFailed"
# Kubernetes keeps at most 4096 bytes of a termination message.
_TERMINATION_MESSAGE_MAX_BYTES = 4096
_LOOPBACK_HOSTS = frozenset(("127.0.0.1", "::1"))

_termination_lock = threading.Lock()
_termination_written = False


def write_termination_message(reason: str) -> None:
    """Record why the watcher failed, once, for the container's terminated state."""
    global _termination_written
    with _termination_lock:
        if _termination_written:
            return
        _termination_written = True
    message = " ".join(f"{WATCHER_FAILED_REASON}: {reason}".split())
    message = message.encode("utf-8")[:_TERMINATION_MESSAGE_MAX_BYTES].decode(
        "utf-8", errors="ignore"
    )
    try:
        with open(TERMINATION_LOG_PATH, "w", encoding="utf-8") as f:
            f.write(message)
    except OSError as err:
        logger.warning("Cannot write %s: %s", TERMINATION_LOG_PATH, err)


class LoRAAdminMiddleware(BaseHTTPMiddleware):
    async def dispatch(self, request, call_next):
        path = request.url.path
        if path in (LOAD_PATH, UNLOAD_PATH):
            # Uvicorn honours X-Forwarded-For only from 127.0.0.1 by default, so
            # a remote client cannot appear as loopback here.
            client_host = request.client.host if request.client is not None else ""
            if client_host not in _LOOPBACK_HOSTS:
                return JSONResponse(status_code=403, content={"error": "forbidden"})
        elif path == STATUS_PATH:
            if request.method != "GET":
                return JSONResponse(
                    status_code=405, content={"error": "method not allowed"}
                )
            watcher = adapter_watcher.current()
            if watcher is None:
                return JSONResponse(
                    status_code=503, content={"error": "adapter watcher not started"}
                )
            return JSONResponse(status_code=200, content=watcher.store.snapshot())
        elif path == HEALTH_PATH:
            watcher = adapter_watcher.current()
            problem = watcher.health_problem() if watcher is not None else None
            if problem is not None:
                logger.error("Reporting unhealthy: %s", problem)
                write_termination_message(problem)
                return JSONResponse(status_code=503, content={"error": problem})
        return await call_next(request)
