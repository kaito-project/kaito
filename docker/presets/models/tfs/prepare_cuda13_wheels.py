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

"""Reproducible, fail-closed compatibility wheels for Python 3.12 Linux amd64.

LMCache 0.5.9's upstream wheel is built with torch 2.14 / CUDA 13.0 (see its
pinned release pyproject.toml). Its stale OTel caps conflict with vLLM 0.34.
Only the tested OTel family is allowed here; native extensions are unchanged.
NIXL's dispatcher unnecessarily requires BOTH CUDA majors. Keep its actual
CUDA-13 dependency, rather than bypassing the resolver with --no-deps.

Decord corrects a stale internal CPython-3.6 tag to its published py3-none tag.
All patches get local versions, truthful installed metadata, and regenerated
wheel RECORD hashes. No source files or native libraries are modified.
"""

import argparse
import base64
import csv
import hashlib
import io
import zipfile
from pathlib import Path
from urllib.request import urlopen

WHEELS = {
    "decord": {
        "url": "https://files.pythonhosted.org/packages/11/79/936af42edf90a7bd4e41a6cac89c913d4b47fa48a26b042d5129a9242ee3/decord-0.6.0-py3-none-manylinux2010_x86_64.whl",
        "sha256": "51997f20be8958e23b7c4061ba45d0efcd86bffd5fe81c695d0befee0d442976",
        "version": "0.6.0",
        "local": "kaito.1",
        "replacements": {},
        # The ctypes library has no CPython extension ABI. Match the published
        # filename's py3-none tag; upstream WHEEL erroneously says cp36-cp36m.
        "wheel_replacements": {
            "Tag: cp36-cp36m-manylinux2010_x86_64": "Tag: py3-none-manylinux2010_x86_64"
        },
    },
    "lmcache": {
        "url": "https://files.pythonhosted.org/packages/00/d8/12c46d1e11178fa18a4fb7a099f259028e8cda54eeccb53f2d7c379496c8/lmcache-0.5.9-cp312-cp312-manylinux_2_27_x86_64.manylinux_2_28_x86_64.whl",
        "sha256": "d22edce38b41bbd793ecbac5c50ea2429b2e3d9dca30ebced4df2d64385a6dc9",
        "version": "0.5.9",
        "local": "kaito.2",
        "replacements": {
            "Requires-Dist: opentelemetry-api<=1.40.0,>=1.20.0": "Requires-Dist: opentelemetry-api==1.45.2",
            "Requires-Dist: opentelemetry-sdk>=1.20.0": "Requires-Dist: opentelemetry-sdk==1.45.2",
            "Requires-Dist: opentelemetry-exporter-otlp>=1.20.0": "Requires-Dist: opentelemetry-exporter-otlp==1.45.2",
            "Requires-Dist: opentelemetry-exporter-prometheus<=0.61b0,>=0.50b0": "Requires-Dist: opentelemetry-exporter-prometheus==0.66b2",
        },
    },
    "nixl": {
        "url": "https://files.pythonhosted.org/packages/07/25/670a0913285e12d3682520ecb10e50fb4fc01cbbb107e192a6666b6f5731/nixl-1.5.2-py3-none-any.whl",
        "sha256": "e4ef5e16f60be11622030e23333387bd73101102fc9f62efa1c99021d51550a6",
        "version": "1.5.2",
        "local": "kaito.1",
        "replacements": {
            "Requires-Dist: nixl-cu12==1.5.2": None,
        },
    },
}


def patch_wheel(name, data, output):
    spec = WHEELS[name]
    if hashlib.sha256(data).hexdigest() != spec["sha256"]:
        raise ValueError(f"{name}: upstream wheel SHA256 mismatch")
    version = spec["version"]
    local_version = version + "+" + spec["local"]
    old_info = f"{name}-{version}.dist-info/"
    new_info = f"{name}-{local_version}.dist-info/"
    replacements = {
        "Version: " + version: "Version: " + local_version,
        **spec["replacements"],
    }
    with zipfile.ZipFile(io.BytesIO(data)) as upstream:
        metadata = upstream.read(old_info + "METADATA").decode().splitlines()
        for old, new in replacements.items():
            if metadata.count(old) != 1:
                raise ValueError(f"{name}: expected exactly one metadata line: {old}")
            index = metadata.index(old)
            if new is None:
                metadata.pop(index)
            else:
                metadata[index] = new
        files = {}
        attributes = {}
        for member in upstream.namelist():
            if member == old_info + "RECORD":
                continue
            new_name = member.replace(old_info, new_info, 1)
            entry = upstream.getinfo(member)
            attributes[new_name] = (entry.create_system, entry.external_attr)
            content = upstream.read(member)
            if member == old_info + "METADATA":
                content = ("\n".join(metadata) + "\n").encode()
            if member == old_info + "WHEEL":
                for old, new in spec.get("wheel_replacements", {}).items():
                    lines = content.decode().splitlines()
                    if lines.count(old) != 1:
                        raise ValueError(
                            f"{name}: expected exactly one WHEEL line: {old}"
                        )
                    lines[lines.index(old)] = new
                    content = ("\n".join(lines) + "\n").encode()
            files[new_name] = content
    record = io.StringIO(newline="")
    writer = csv.writer(record, lineterminator="\n")
    for member, content in sorted(files.items()):
        digest = (
            base64.urlsafe_b64encode(hashlib.sha256(content).digest())
            .rstrip(b"=")
            .decode()
        )
        writer.writerow([member, "sha256=" + digest, len(content)])
    writer.writerow([new_info + "RECORD", "", ""])
    files[new_info + "RECORD"] = record.getvalue().encode()
    filename = (
        spec["url"]
        .rsplit("/", 1)[1]
        .replace("-" + version + "-", "-" + local_version + "-", 1)
    )
    destination = Path(output) / filename
    destination.parent.mkdir(parents=True, exist_ok=True)
    with zipfile.ZipFile(destination, "w", compression=zipfile.ZIP_DEFLATED) as wheel:
        for member, content in sorted(files.items()):
            info = zipfile.ZipInfo(member, date_time=(2026, 1, 1, 0, 0, 0))
            info.compress_type = zipfile.ZIP_DEFLATED
            info.create_system, info.external_attr = attributes.get(
                member, (3, 0o100644 << 16)
            )
            wheel.writestr(info, content)
    return destination


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument(
        "--upstream-dir",
        type=Path,
        help="Use previously downloaded, hash-verified inputs",
    )
    args = parser.parse_args()
    for name, spec in WHEELS.items():
        if args.upstream_dir:
            data = (args.upstream_dir / spec["url"].rsplit("/", 1)[1]).read_bytes()
        else:
            with urlopen(spec["url"], timeout=120) as response:
                data = response.read()
        print(patch_wheel(name, data, args.output))


if __name__ == "__main__":
    main()
