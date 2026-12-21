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

"""Fetch a LoRA adapter from a Microsoft Foundry model version.

The source URL is a Foundry project model version, in the form also used by
model streaming:
https://<account>.services.ai.azure.com/api/projects/<project>/models/<model>/versions/<version>?api-version=...

The flow matches the bring-your-own path of fetch_sas.py: get a workload
identity token, read the version's blobUri, POST <url>/credentials for a
container SAS, then list and download the blobs under the version's prefix.
"""

import json
import os
import threading
import time
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET

from azure.identity import WorkloadIdentityCredential

from adapter_sources.download import (
    AdapterSourceError,
    SizeLimitExceeded,
    download_file,
    http_error,
    open_url,
    require_https,
    safe_join,
    sanitize,
)

FOUNDRY_HOST_SUFFIX = ".services.ai.azure.com"
CLIENT_ID_ENV = "KAITO_AZURE_CLIENT_ID"
_TOKEN_SCOPE = "https://ai.azure.com/.default"
# Refresh a cached token this long before it expires.
_TOKEN_REFRESH_SECONDS = 300
_API_TIMEOUT_SECONDS = 30
_BLOB_TIMEOUT_SECONDS = 60
_MAX_API_RESPONSE_BYTES = 16 << 20


class _TokenCache:
    def __init__(self):
        self._lock = threading.Lock()
        self._credential = None
        self._client_id = None
        self._token = None

    def get(self) -> str:
        client_id = os.environ.get(CLIENT_ID_ENV, "")
        if not client_id:
            raise AdapterSourceError(
                "no workload identity is configured for Foundry adapters; set "
                "inference.kaito.sh/stream-identity-client-id on the workload"
            )
        with self._lock:
            if self._credential is None or client_id != self._client_id:
                self._credential = WorkloadIdentityCredential(client_id=client_id)
                self._client_id = client_id
                self._token = None
            if (
                self._token is None
                or self._token.expires_on - time.time() < _TOKEN_REFRESH_SECONDS
            ):
                try:
                    self._token = self._credential.get_token(_TOKEN_SCOPE)
                except Exception as err:
                    first_line = str(err).strip().splitlines()[:1]
                    raise AdapterSourceError(
                        "workload identity token request failed: "
                        + (first_line[0] if first_line else type(err).__name__),
                        transient=True,
                    ) from None
            return self._token.token


_tokens = _TokenCache()


def _check_source_url(url: str) -> urllib.parse.SplitResult:
    parts = require_https(url, "Foundry adapter URL")
    if not parts.hostname.lower().endswith(FOUNDRY_HOST_SUFFIX):
        raise AdapterSourceError(
            f"Foundry adapter URL host must end in {FOUNDRY_HOST_SUFFIX}"
        )
    return parts


def _version_and_credentials_urls(url: str) -> tuple[str, str]:
    parts = _check_source_url(url)
    path = parts.path.rstrip("/")
    if path.endswith("/credentials"):
        path = path[: -len("/credentials")]

    def build(p: str) -> str:
        return urllib.parse.urlunsplit((parts.scheme, parts.netloc, p, parts.query, ""))

    return build(path), build(path + "/credentials")


def _api_json(url: str, token: str, what: str, body: dict | None = None) -> dict:
    _check_source_url(url)
    request = urllib.request.Request(
        url,
        data=None if body is None else json.dumps(body).encode(),
        method="GET" if body is None else "POST",
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
            "Accept": "application/json",
        },
    )
    try:
        with open_url(request, _API_TIMEOUT_SECONDS) as resp:
            raw = resp.read(_MAX_API_RESPONSE_BYTES + 1)
    except Exception as err:
        raise http_error(err, what) from None
    if len(raw) > _MAX_API_RESPONSE_BYTES:
        raise AdapterSourceError(f"{what} returned too large a response")
    try:
        payload = json.loads(raw)
    except ValueError:
        payload = None
    if not isinstance(payload, dict):
        raise AdapterSourceError(f"{what} returned an invalid response")
    return payload


def _blob_uri(payload: dict) -> str:
    if payload.get("blobUri"):
        return payload["blobUri"]
    ref = (
        payload.get("blobReference") or payload.get("blobReferenceForConsumption") or {}
    )
    return ref.get("blobUri", "")


def _sas_uri(payload: dict) -> str:
    ref = (
        payload.get("blobReferenceForConsumption") or payload.get("blobReference") or {}
    )
    return (ref.get("credential") or {}).get("sasUri", "")


def _blob_prefix(blob_uri: str) -> str:
    """Return the version's path inside its container, without slashes."""
    path = urllib.parse.unquote(require_https(blob_uri, "model blobUri").path)
    _container, _, prefix = path.strip("/").partition("/")
    return prefix.strip("/")


def _with_query(sas: urllib.parse.SplitResult, path: str, extra: str = "") -> str:
    query = sas.query + (f"&{extra}" if extra else "")
    return urllib.parse.urlunsplit((sas.scheme, sas.netloc, path, query, ""))


def _list_blobs(sas: urllib.parse.SplitResult, prefix: str) -> list[tuple[str, int]]:
    """List (name, size) of the files under prefix, skipping directory markers."""
    params = "restype=container&comp=list&include=metadata"
    if prefix:
        params += "&prefix=" + urllib.parse.quote(prefix + "/", safe="")
    blobs, marker = [], ""
    while True:
        query = params + ("&marker=" + urllib.parse.quote(marker) if marker else "")
        request = urllib.request.Request(_with_query(sas, sas.path, query))
        try:
            with open_url(request, _API_TIMEOUT_SECONDS) as resp:
                raw = resp.read(_MAX_API_RESPONSE_BYTES + 1)
        except Exception as err:
            raise http_error(err, "listing adapter files") from None
        if len(raw) > _MAX_API_RESPONSE_BYTES:
            raise AdapterSourceError("listing adapter files returned too large a page")
        try:
            root = ET.fromstring(raw)
        except ET.ParseError:
            raise AdapterSourceError(
                "listing adapter files returned an invalid response"
            ) from None
        for blob in root.iterfind("./Blobs/Blob"):
            name = blob.findtext("Name") or ""
            folder = (blob.findtext("Metadata/hdi_isfolder") or "").lower() == "true"
            if not name or name.endswith("/") or folder:
                continue
            size = blob.findtext("Properties/Content-Length") or "0"
            blobs.append((name, int(size) if size.isdigit() else 0))
        marker = root.findtext("NextMarker") or ""
        if not marker:
            return blobs


def fetch(source: dict, dest: str, limit: int) -> None:
    version_url, credentials_url = _version_and_credentials_urls(source.get("url", ""))
    token = _tokens.get()

    blob_uri = _blob_uri(_api_json(version_url, token, "reading the model version"))
    if not blob_uri:
        raise AdapterSourceError("the model version has no blobUri")
    prefix = _blob_prefix(blob_uri)

    minted = _api_json(
        credentials_url, token, "requesting a SAS", body={"blobUri": blob_uri}
    )
    sas_uri = _sas_uri(minted)
    if not sas_uri:
        raise AdapterSourceError("the credentials response has no SAS")
    sas = require_https(sas_uri, "SAS URL")
    container_path = sas.path.rstrip("/")

    blobs = _list_blobs(sas, prefix)
    if not blobs:
        raise AdapterSourceError("the model version has no files")
    if sum(size for _, size in blobs) > limit:
        raise SizeLimitExceeded(limit)

    written = 0
    for name, _size in blobs:
        relative = name[len(prefix) + 1 :] if prefix else name
        path = safe_join(dest, relative)
        # No Authorization header: the SAS in the query authorizes the read.
        request = urllib.request.Request(
            _with_query(sas, f"{container_path}/{urllib.parse.quote(name)}")
        )
        try:
            written += download_file(
                request, path, limit - written, _BLOB_TIMEOUT_SECONDS
            )
        except AdapterSourceError:
            raise
        except Exception as err:
            raise http_error(err, f"downloading {sanitize(relative)}") from None
