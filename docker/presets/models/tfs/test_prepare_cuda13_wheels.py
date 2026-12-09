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

"""Unit tests use synthetic wheels; integration mode verifies real upstream bytes.

LMCACHE_UPSTREAM_WHEELS=/path/to/downloads python -m unittest discover \
    -s docker/presets/models/tfs -p 'test_prepare_cuda13_wheels.py'
"""

import base64
import csv
import hashlib
import io
import os
import subprocess
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest.mock import patch

import prepare_cuda13_wheels as build


class CompatibilityWheelTests(unittest.TestCase):
    def test_lmcache_otel_security_pins_match_runtime_requirements(self):
        root = Path(__file__).resolve().parents[4]
        requirements = (
            (root / "presets/workspace/dependencies/requirements.txt")
            .read_text()
            .splitlines()
        )
        spec = build.WHEELS["lmcache"]
        self.assertIn("lmcache==0.5.9+kaito.2", requirements)
        for package, version in {
            "opentelemetry-api": "1.45.2",
            "opentelemetry-sdk": "1.45.2",
            "opentelemetry-exporter-otlp": "1.45.2",
            "opentelemetry-exporter-prometheus": "0.66b2",
        }.items():
            pin = f"{package}=={version}"
            self.assertIn(pin, requirements)
            self.assertIn("Requires-Dist: " + pin, spec["replacements"].values())

    def test_patches_are_reproducible_and_preserve_payload(self):
        for name, spec in build.WHEELS.items():
            with self.subTest(name=name), tempfile.TemporaryDirectory() as tmp:
                info = f"{name}-{spec['version']}.dist-info/"
                data = io.BytesIO()
                with zipfile.ZipFile(data, "w") as upstream:
                    upstream.writestr(
                        info + "METADATA",
                        "\n".join(
                            [
                                "Metadata-Version: 2.4",
                                "Name: " + name,
                                "Version: " + spec["version"],
                                *spec["replacements"],
                                "Requires-Dist: preserved-dependency==1.0",
                                "",
                            ]
                        ),
                    )
                    upstream.writestr(info + "RECORD", "old record")
                    upstream.writestr(
                        info + "WHEEL", "\n".join(spec.get("wheel_replacements", {}))
                    )
                    native = zipfile.ZipInfo(name + "/native.so")
                    native.create_system = 3
                    native.external_attr = 0o100755 << 16
                    upstream.writestr(native, b"unchanged-native-library")
                data = data.getvalue()
                with patch.dict(spec, sha256=hashlib.sha256(data).hexdigest()):
                    first = build.patch_wheel(name, data, Path(tmp) / "first")
                    second = build.patch_wheel(name, data, Path(tmp) / "second")
                    self.assertEqual(first.read_bytes(), second.read_bytes())
                    self.verify_wheel(first, name, spec)
                    with zipfile.ZipFile(first) as wheel:
                        self.assertEqual(
                            wheel.read(name + "/native.so"), b"unchanged-native-library"
                        )
                        self.assertEqual(
                            wheel.getinfo(name + "/native.so").external_attr,
                            native.external_attr,
                        )
                        metadata = wheel.read(
                            info.replace(
                                spec["version"], spec["version"] + "+" + spec["local"]
                            )
                            + "METADATA"
                        ).decode()
                        self.assertIn(
                            "Requires-Dist: preserved-dependency==1.0", metadata
                        )

    def test_cached_toolkit_must_match_cuda_minor(self):
        script = Path(__file__).with_name("cuda-provision.sh")
        for release, returncode in (("13.0", 0), ("12.9", 1), ("13.1", 1)):
            with self.subTest(release=release), tempfile.TemporaryDirectory() as tmp:
                nvcc = Path(tmp) / "bin/nvcc"
                nvcc.parent.mkdir()
                nvcc.write_text(
                    f"#!/bin/sh\necho 'Cuda compilation tools, release {release}, V{release}.88'\n"
                )
                nvcc.chmod(0o755)
                result = subprocess.run(
                    ["bash", str(script), tmp],
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(result.returncode, returncode, result.stderr)
                self.assertTrue(nvcc.exists())

    def test_hash_mismatch_fails_closed(self):
        with self.assertRaisesRegex(ValueError, "SHA256 mismatch"):
            build.patch_wheel("lmcache", b"modified upstream bytes", "/unused")

    def test_metadata_drift_fails_closed(self):
        spec = build.WHEELS["lmcache"]
        data = io.BytesIO()
        with zipfile.ZipFile(data, "w") as wheel:
            wheel.writestr("lmcache-0.5.9.dist-info/METADATA", "Version: 0.5.9\n")
        data = data.getvalue()
        with (
            patch.dict(spec, sha256=hashlib.sha256(data).hexdigest()),
            self.assertRaisesRegex(ValueError, "expected exactly one"),
        ):
            build.patch_wheel("lmcache", data, "/unused")

    @unittest.skipUnless(
        os.environ.get("LMCACHE_UPSTREAM_WHEELS"),
        "set LMCACHE_UPSTREAM_WHEELS for real wheel verification",
    )
    def test_real_upstream_wheels(self):
        for name, spec in build.WHEELS.items():
            source = (
                Path(os.environ["LMCACHE_UPSTREAM_WHEELS"])
                / spec["url"].rsplit("/", 1)[1]
            )
            with self.subTest(name=name), tempfile.TemporaryDirectory() as tmp:
                destination = build.patch_wheel(name, source.read_bytes(), tmp)
                self.verify_wheel(destination, name, spec)
                with (
                    zipfile.ZipFile(source) as upstream,
                    zipfile.ZipFile(destination) as wheel,
                ):
                    # All Python, native, license, and entrypoint payloads are identical.
                    for member in upstream.namelist():
                        if member.endswith(("/METADATA", "/RECORD")) or (
                            member.endswith("/WHEEL") and spec.get("wheel_replacements")
                        ):
                            continue
                        renamed = member.replace(
                            f"{name}-{spec['version']}.dist-info/",
                            f"{name}-{spec['version']}+{spec['local']}.dist-info/",
                            1,
                        )
                        self.assertEqual(
                            upstream.read(member), wheel.read(renamed), member
                        )
                        self.assertEqual(
                            upstream.getinfo(member).external_attr,
                            wheel.getinfo(renamed).external_attr,
                        )
                        self.assertEqual(
                            upstream.getinfo(member).create_system,
                            wheel.getinfo(renamed).create_system,
                        )

    def verify_wheel(self, path, name, spec):
        info = f"{name}-{spec['version']}+{spec['local']}.dist-info/"
        with zipfile.ZipFile(path) as wheel:
            metadata = wheel.read(info + "METADATA").decode().splitlines()
            self.assertIn("Version: " + spec["version"] + "+" + spec["local"], metadata)
            for old, new in spec["replacements"].items():
                self.assertNotIn(old, metadata)
                if new:
                    self.assertIn(new, metadata)
            for old, new in spec.get("wheel_replacements", {}).items():
                wheel_metadata = wheel.read(info + "WHEEL").decode().splitlines()
                self.assertNotIn(old, wheel_metadata)
                self.assertIn(new, wheel_metadata)
            rows = list(csv.reader(io.StringIO(wheel.read(info + "RECORD").decode())))
            self.assertEqual({row[0] for row in rows}, set(wheel.namelist()))
            for member, digest, size in rows:
                if member == info + "RECORD":
                    self.assertEqual((digest, size), ("", ""))
                    continue
                content = wheel.read(member)
                expected = (
                    base64.urlsafe_b64encode(hashlib.sha256(content).digest())
                    .rstrip(b"=")
                    .decode()
                )
                self.assertEqual(digest, "sha256=" + expected)
                self.assertEqual(int(size), len(content))


if __name__ == "__main__":
    unittest.main()
