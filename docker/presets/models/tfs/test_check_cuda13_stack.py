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

"""No-GPU regression tests for the RunAI image-build capability guard."""

import unittest
from importlib.metadata import PackageNotFoundError
from types import SimpleNamespace
from unittest.mock import patch

import check_cuda13_stack as build


class OwnedStreamer:
    def stream_files(self, paths, *, owned=True):
        pass


class LegacyStreamer:
    def stream_files(self, paths):
        pass


class KwargsStreamer:
    def stream_files(self, paths, **kwargs):
        pass


class RunAICompatibilityTests(unittest.TestCase):
    def test_owned_streamer_passes_without_loading_weights(self):
        module = SimpleNamespace(SafetensorsStreamer=OwnedStreamer)
        with (
            patch.object(build, "version", return_value="0.17.1") as versions,
            patch.object(build, "import_module", return_value=module) as importer,
        ):
            build.check_runai_streamer()
        self.assertEqual(
            [call.args[0] for call in versions.call_args_list],
            ["runai-model-streamer", "runai-model-streamer-azure"],
        )
        importer.assert_called_once_with(
            "runai_model_streamer.safetensors_streamer.safetensors_streamer"
        )

    def test_matching_version_without_owned_still_fails(self):
        for streamer in (LegacyStreamer, KwargsStreamer):
            with (
                self.subTest(streamer=streamer.__name__),
                patch.object(build, "version", return_value="0.17.1"),
                patch.object(
                    build,
                    "import_module",
                    return_value=SimpleNamespace(SafetensorsStreamer=streamer),
                ),
                self.assertRaisesRegex(AssertionError, "must support owned"),
            ):
                build.check_runai_streamer()

    def test_old_core_or_azure_plugin_fails(self):
        for old_package in ("runai-model-streamer", "runai-model-streamer-azure"):
            with (
                self.subTest(package=old_package),
                patch.object(
                    build,
                    "version",
                    side_effect=lambda package: (
                        "0.16.0" if package == old_package else "0.17.1"
                    ),
                ),
                self.assertRaisesRegex(AssertionError, "Expected .*==0.17.1"),
            ):
                build.check_runai_streamer()

    def test_missing_package_fails(self):
        with (
            patch.object(build, "version", side_effect=PackageNotFoundError),
            self.assertRaises(PackageNotFoundError),
        ):
            build.check_runai_streamer()


if __name__ == "__main__":
    unittest.main()
