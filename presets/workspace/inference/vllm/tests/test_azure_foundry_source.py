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

"""Tests for the Microsoft Foundry adapter source."""

import io
import json
import sys
import time
import urllib.error
import urllib.parse
from pathlib import Path
from types import SimpleNamespace

import pytest

_PARENT = str(Path(__file__).resolve().parent.parent)
if _PARENT not in sys.path:
    sys.path.insert(0, _PARENT)

import adapter_sources  # noqa: E402
from adapter_sources import download  # noqa: E402
from adapter_sources.azure import foundry  # noqa: E402

VERSION_URL = (
    "https://acct.services.ai.azure.com/api/projects/proj/models/sql/versions/3"
    "?api-version=2025-11-15-preview"
)
SAS_URL = "https://store.blob.core.windows.net/container?sv=2024&sig=SECRETSIG"
BLOB_URI = "https://store.blob.core.windows.net/container/models/sql/3"


class _Resp(io.BytesIO):
    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()


def _listing(names_sizes, marker=""):
    blobs = "".join(
        f"<Blob><Name>{n}</Name><Properties><Content-Length>{s}</Content-Length>"
        f"</Properties></Blob>"
        for n, s in names_sizes
    )
    return (
        f"<EnumerationResults><Blobs>{blobs}</Blobs>"
        f"<NextMarker>{marker}</NextMarker></EnumerationResults>"
    ).encode()


class FakeAzure:
    """Routes requests by URL and records what was sent."""

    def __init__(self, files, blob_uri=BLOB_URI, pages=None):
        self.files = files
        self.blob_uri = blob_uri
        self.pages = pages
        self.requests = []

    def open(self, request, timeout):
        self.requests.append(request)
        parts = urllib.parse.urlsplit(request.full_url)
        query = urllib.parse.parse_qs(parts.query)
        if parts.hostname.endswith(".services.ai.azure.com"):
            if parts.path.endswith("/credentials"):
                return _Resp(
                    json.dumps(
                        {"blobReference": {"credential": {"sasUri": SAS_URL}}}
                    ).encode()
                )
            return _Resp(json.dumps({"blobUri": self.blob_uri}).encode())
        if query.get("comp") == ["list"]:
            if self.pages is not None:
                return _Resp(self.pages[query.get("marker", [""])[0]])
            prefix = query.get("prefix", [""])[0]
            return _Resp(
                _listing(
                    [(prefix + n, len(d)) for n, d in self.files.items()],
                )
            )
        name = urllib.parse.unquote(parts.path).split("/", 2)[2]
        rel = name[len("models/sql/3/") :]
        return _Resp(self.files[rel])


@pytest.fixture
def azure(monkeypatch):
    files = {
        "adapter_config.json": b'{"r": 8}',
        "adapter_model.safetensors": b"x" * 100,
    }
    fake = FakeAzure(files)
    monkeypatch.setattr(download, "open_url", fake.open)
    monkeypatch.setattr(foundry, "open_url", fake.open)
    monkeypatch.setenv(foundry.CLIENT_ID_ENV, "client-1")

    calls = []

    class Credential:
        def __init__(self, client_id):
            self.client_id = client_id

        def get_token(self, scope):
            calls.append((self.client_id, scope))
            return SimpleNamespace(token="TOKEN", expires_on=time.time() + 3600)

    monkeypatch.setattr(foundry, "WorkloadIdentityCredential", Credential)
    monkeypatch.setattr(foundry, "_tokens", foundry._TokenCache())
    fake.token_calls = calls
    return fake


def test_fetch_downloads_files_under_the_version_prefix(azure, tmp_path):
    adapter_sources.fetch({"type": "foundry", "url": VERSION_URL}, str(tmp_path), 1000)

    assert (tmp_path / "adapter_config.json").read_bytes() == b'{"r": 8}'
    assert (tmp_path / "adapter_model.safetensors").read_bytes() == b"x" * 100


def test_fetch_request_sequence(azure, tmp_path):
    foundry.fetch({"url": VERSION_URL}, str(tmp_path), 1000)

    version, credentials, listing, *blobs = azure.requests
    assert version.get_method() == "GET"
    assert version.full_url == VERSION_URL
    assert version.get_header("Authorization") == "Bearer TOKEN"

    assert credentials.get_method() == "POST"
    assert urllib.parse.urlsplit(credentials.full_url).path.endswith(
        "/versions/3/credentials"
    )
    assert "api-version=2025-11-15-preview" in credentials.full_url
    assert json.loads(credentials.data) == {"blobUri": BLOB_URI}

    assert urllib.parse.parse_qs(urllib.parse.urlsplit(listing.full_url).query)[
        "prefix"
    ] == ["models/sql/3/"]
    assert len(blobs) == 2
    for request in [listing, *blobs]:
        assert request.get_header("Authorization") is None
        assert "sig=SECRETSIG" in request.full_url
    assert azure.token_calls == [("client-1", "https://ai.azure.com/.default")]


def test_credentials_url_form_is_accepted(azure, tmp_path):
    url = VERSION_URL.replace("/versions/3?", "/versions/3/credentials?")
    foundry.fetch({"url": url}, str(tmp_path), 1000)

    assert azure.requests[0].full_url == VERSION_URL


def test_token_is_cached_across_fetches(azure, tmp_path):
    foundry.fetch({"url": VERSION_URL}, str(tmp_path / "a"), 1000)
    foundry.fetch({"url": VERSION_URL}, str(tmp_path / "b"), 1000)

    assert len(azure.token_calls) == 1


@pytest.mark.parametrize(
    "url",
    [
        "http://acct.services.ai.azure.com/api/projects/p/models/m/versions/1",
        "https://evil.com/api/projects/p/models/m/versions/1",
        "https://acct.services.ai.azure.com.evil.com/api/projects/p/models/m/versions/1",
        "https://evilservices.ai.azure.com/api/projects/p/models/m/versions/1",
        "https://user:pw@acct.services.ai.azure.com/api/projects/p/models/m/versions/1",
    ],
)
def test_rejects_non_foundry_urls_before_any_request(azure, tmp_path, url):
    with pytest.raises(download.AdapterSourceError):
        foundry.fetch({"url": url}, str(tmp_path), 1000)

    assert azure.requests == []


def test_missing_client_id_names_the_annotation(azure, tmp_path, monkeypatch):
    monkeypatch.delenv(foundry.CLIENT_ID_ENV)

    with pytest.raises(download.AdapterSourceError, match="stream-identity-client-id"):
        foundry.fetch({"url": VERSION_URL}, str(tmp_path), 1000)


def test_non_https_sas_is_rejected(azure, tmp_path, monkeypatch):
    original = azure.open

    def open_(request, timeout):
        if request.full_url.split("?")[0].endswith("/credentials"):
            body = {"blobReference": {"credential": {"sasUri": "http://x/c?sig=S"}}}
            return _Resp(json.dumps(body).encode())
        return original(request, timeout)

    monkeypatch.setattr(foundry, "open_url", open_)
    with pytest.raises(download.AdapterSourceError, match="SAS URL must be an https"):
        foundry.fetch({"url": VERSION_URL}, str(tmp_path), 1000)


def test_size_limit_from_listing_fails_before_download(azure, tmp_path):
    with pytest.raises(download.SizeLimitExceeded):
        foundry.fetch({"url": VERSION_URL}, str(tmp_path), 50)

    assert not any(
        "comp=list" not in r.full_url and "blob.core" in r.full_url
        for r in azure.requests
    )


def test_size_limit_enforced_while_streaming(azure, tmp_path, monkeypatch):
    # The listing understates the size; the stream must still be capped.
    original = azure.open

    def open_(request, timeout):
        if "comp=list" in request.full_url:
            return _Resp(
                _listing(
                    [
                        ("models/sql/3/adapter_config.json", 1),
                        ("models/sql/3/adapter_model.safetensors", 1),
                    ]
                )
            )
        return original(request, timeout)

    monkeypatch.setattr(foundry, "open_url", open_)
    with pytest.raises(download.SizeLimitExceeded):
        foundry.fetch({"url": VERSION_URL}, str(tmp_path), 50)
    assert not (tmp_path / "adapter_model.safetensors").exists()


def test_listing_follows_next_marker_and_skips_directories(
    azure, tmp_path, monkeypatch
):
    azure.pages = {
        "": _listing([("models/sql/3/adapter_config.json", 8)], marker="m2"),
        "m2": (
            b"<EnumerationResults><Blobs>"
            b"<Blob><Name>models/sql/3/sub</Name><Metadata><hdi_isfolder>true"
            b"</hdi_isfolder></Metadata><Properties><Content-Length>0"
            b"</Content-Length></Properties></Blob>"
            b"<Blob><Name>models/sql/3/adapter_model.safetensors</Name>"
            b"<Properties><Content-Length>100</Content-Length></Properties></Blob>"
            b"</Blobs><NextMarker></NextMarker></EnumerationResults>"
        ),
    }
    foundry.fetch({"url": VERSION_URL}, str(tmp_path), 1000)

    assert sorted(p.name for p in tmp_path.iterdir()) == [
        "adapter_config.json",
        "adapter_model.safetensors",
    ]


@pytest.mark.parametrize("name", ["../escape", "a/../../escape", "/abs"])
def test_blob_names_cannot_escape_the_destination(azure, tmp_path, name):
    azure.pages = {"": _listing([("models/sql/3/" + name.lstrip("/"), 1)])}
    if name == "/abs":
        azure.pages = {"": _listing([("models/sql/3//abs", 1)])}
    dest = tmp_path / "dest"
    dest.mkdir()

    with pytest.raises(download.AdapterSourceError, match="invalid file path"):
        foundry.fetch({"url": VERSION_URL}, str(dest), 1000)
    assert not (tmp_path / "escape").exists()


def test_empty_version_is_an_error(azure, tmp_path):
    azure.files = {}

    with pytest.raises(download.AdapterSourceError, match="no files"):
        foundry.fetch({"url": VERSION_URL}, str(tmp_path), 1000)


@pytest.mark.parametrize(
    "code,transient", [(403, False), (404, False), (429, True), (503, True)]
)
def test_http_errors_are_classified_and_never_echo_urls(
    azure, tmp_path, monkeypatch, code, transient
):
    def open_(request, timeout):
        raise urllib.error.HTTPError(
            request.full_url, code, "error", {}, io.BytesIO(b"body " + SAS_URL.encode())
        )

    monkeypatch.setattr(foundry, "open_url", open_)
    with pytest.raises(download.AdapterSourceError) as info:
        foundry.fetch({"url": VERSION_URL}, str(tmp_path), 1000)

    assert info.value.transient is transient
    assert f"HTTP {code}" in str(info.value)
    assert "http" not in str(info.value).replace("HTTP", "")


def test_token_errors_are_transient_and_sanitized(azure, tmp_path, monkeypatch):
    class Failing:
        def __init__(self, client_id):
            pass

        def get_token(self, scope):
            raise RuntimeError(
                "AADSTS70021: No matching federated identity record found. "
                "See https://login.microsoftonline.com/x?sig=abc"
            )

    monkeypatch.setattr(foundry, "WorkloadIdentityCredential", Failing)
    with pytest.raises(download.AdapterSourceError) as info:
        foundry.fetch({"url": VERSION_URL}, str(tmp_path), 1000)

    assert info.value.transient
    assert "AADSTS70021" in str(info.value)
    assert "login.microsoftonline.com" not in str(info.value)
