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

"""Tests for the provider-neutral adapter source helpers."""

import io
import os
import sys
import threading
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

import pytest

_PARENT = str(Path(__file__).resolve().parent.parent)
if _PARENT not in sys.path:
    sys.path.insert(0, _PARENT)

import adapter_sources  # noqa: E402
from adapter_sources import download  # noqa: E402


class _Resp(io.BytesIO):
    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()


def test_unknown_source_type_is_an_error(tmp_path):
    with pytest.raises(download.AdapterSourceError, match="unsupported"):
        adapter_sources.fetch({"type": "nope"}, str(tmp_path), 1)


def test_sanitize_removes_urls_and_truncates():
    text = "failed at https://a.b/c?sig=SECRET and s3://bucket/key " + "x" * 600

    out = download.sanitize(text)

    assert "SECRET" not in out and "s3://" not in out
    assert len(out) <= 515


class _RedirectHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(302)
        self.send_header("Location", "http://127.0.0.1:1/elsewhere")
        self.end_headers()

    def log_message(self, *args):
        pass


def test_open_url_refuses_redirects():
    server = HTTPServer(("127.0.0.1", 0), _RedirectHandler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        url = f"http://127.0.0.1:{server.server_port}/"
        with pytest.raises(download.AdapterSourceError, match="redirect"):
            download.open_url(download.urllib.request.Request(url), timeout=5)
    finally:
        server.shutdown()


@pytest.mark.parametrize(
    "relative", ["", "/abs", "../up", "a/../../up", "a//b", "a\x00b"]
)
def test_safe_join_rejects_escapes(tmp_path, relative):
    with pytest.raises(download.AdapterSourceError, match="invalid file path"):
        download.safe_join(str(tmp_path), relative)


def test_safe_join_rejects_symlinked_escape(tmp_path):
    outside = tmp_path / "outside"
    outside.mkdir()
    root = tmp_path / "root"
    root.mkdir()
    os.symlink(outside, root / "link")

    with pytest.raises(download.AdapterSourceError, match="invalid file path"):
        download.safe_join(str(root), "link/file")


def test_safe_join_allows_nested_paths(tmp_path):
    assert download.safe_join(str(tmp_path), "a/b.json") == str(
        tmp_path / "a" / "b.json"
    )


def test_download_file_enforces_the_limit_and_removes_partial_files(
    tmp_path, monkeypatch
):
    monkeypatch.setattr(download, "open_url", lambda request, timeout: _Resp(b"x" * 10))
    path = tmp_path / "sub" / "f"

    assert (
        download.download_file(urllib.request.Request("https://h/f"), str(path), 10, 5)
        == 10
    )
    with pytest.raises(download.SizeLimitExceeded):
        download.download_file(urllib.request.Request("https://h/f"), str(path), 9, 5)
    assert not path.exists()
