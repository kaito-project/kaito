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

"""HTTP and file helpers shared by adapter sources."""

import contextlib
import os
import re
import urllib.error
import urllib.parse
import urllib.request

_CHUNK_BYTES = 1 << 20
_URL_RE = re.compile(r"\b[a-z][a-z0-9+.-]*://\S+", re.IGNORECASE)
_MAX_MESSAGE_CHARS = 512


class AdapterSourceError(Exception):
    """An adapter could not be fetched.

    The message is reported in the adapter's status, so it never contains a
    URL, token or other credential. transient marks failures worth retrying,
    such as network errors and throttling.
    """

    def __init__(self, message: str, transient: bool = False):
        super().__init__(sanitize(message))
        self.transient = transient


class SizeLimitExceeded(AdapterSourceError):
    """The adapter's files would exceed the bytes allowed for it."""

    def __init__(self, limit: int):
        super().__init__(f"adapter files exceed the {limit} byte limit")
        self.limit = limit


def sanitize(text: str) -> str:
    """Remove URLs (which may carry credentials) and keep a message short."""
    text = " ".join(_URL_RE.sub("<url>", str(text)).split())
    if len(text) > _MAX_MESSAGE_CHARS:
        text = text[:_MAX_MESSAGE_CHARS] + "..."
    return text


class _RefuseRedirects(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise AdapterSourceError(f"refusing HTTP {code} redirect")


_opener = urllib.request.build_opener(_RefuseRedirects)


def open_url(request: urllib.request.Request, timeout: float):
    """Open a request without following redirects."""
    return _opener.open(request, timeout=timeout)


def require_https(url: str, what: str) -> urllib.parse.SplitResult:
    parts = urllib.parse.urlsplit(url)
    if parts.scheme != "https" or not parts.hostname:
        raise AdapterSourceError(f"{what} must be an https URL")
    if parts.username is not None or parts.password is not None:
        raise AdapterSourceError(f"{what} must not contain credentials")
    return parts


def http_error(err: Exception, what: str) -> AdapterSourceError:
    """Describe a failed request without echoing the URL or response body."""
    if isinstance(err, AdapterSourceError):
        return err
    if isinstance(err, urllib.error.HTTPError):
        transient = err.code == 429 or err.code >= 500
        return AdapterSourceError(f"{what} failed with HTTP {err.code}", transient)
    if isinstance(err, (urllib.error.URLError, TimeoutError, ConnectionError)):
        return AdapterSourceError(f"{what} failed: network error", transient=True)
    return AdapterSourceError(f"{what} failed: {type(err).__name__}")


def safe_join(root: str, relative: str) -> str:
    """Join a source-provided relative file path under root, rejecting escapes."""
    parts = relative.replace("\\", "/").split("/")
    if (
        not relative
        or "\x00" in relative
        or any(part in ("", ".", "..") for part in parts)
    ):
        raise AdapterSourceError("adapter contains an invalid file path")
    path = os.path.join(root, *parts)
    real_root = os.path.realpath(root)
    if os.path.commonpath([real_root, os.path.realpath(path)]) != real_root:
        raise AdapterSourceError("adapter contains an invalid file path")
    return path


def download_file(
    request: urllib.request.Request, path: str, limit: int, timeout: float
) -> int:
    """Stream a response to path, failing once more than limit bytes arrive.

    Returns the number of bytes written. A partial file is removed on failure.
    """
    os.makedirs(os.path.dirname(path), exist_ok=True)
    written = 0
    try:
        with open_url(request, timeout) as resp, open(path, "wb") as out:
            while chunk := resp.read(_CHUNK_BYTES):
                written += len(chunk)
                if written > limit:
                    raise SizeLimitExceeded(limit)
                out.write(chunk)
    except BaseException:
        with contextlib.suppress(OSError):
            os.remove(path)
        raise
    return written
