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

from __future__ import annotations

import tempfile
import unittest
from pathlib import Path

from preset_regression_test_utils import (
    coverage_gaps,
    deployment_key,
    find_baseline,
    format_duration,
    load_yaml,
    phase_timings,
    related_baselines,
    summary_footer,
    summary_header,
    summary_row,
    validate_coverage,
)


def _workspace(resource_ready="2026-01-01T00:05:00Z", inference_ready=None):
    conditions = []
    if resource_ready:
        conditions.append(
            {
                "type": "ResourceReady",
                "status": "True",
                "lastTransitionTime": resource_ready,
            }
        )
    conditions.append(
        {
            "type": "InferenceReady",
            "status": "True" if inference_ready else "False",
            "lastTransitionTime": inference_ready or "2026-01-01T00:00:01Z",
        }
    )
    return {
        "metadata": {"creationTimestamp": "2026-01-01T00:00:00Z"},
        "status": {"conditions": conditions},
    }


def _pod(scheduled, started, restarts=0):
    state = {"running": {"startedAt": started}} if started else {"waiting": {}}
    return {
        "status": {
            "conditions": [
                {
                    "type": "PodScheduled",
                    "status": "True",
                    "lastTransitionTime": scheduled,
                }
            ],
            "containerStatuses": [{"state": state, "restartCount": restarts}],
        }
    }


class PresetRegressionTestUtilsTest(unittest.TestCase):
    def test_load_yaml_requires_object(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "value.yaml"
            path.write_text("- item\n")
            with self.assertRaisesRegex(ValueError, "must contain a YAML object"):
                load_yaml(path)

    def test_deployment_key_normalizes_identity(self):
        self.assertEqual(
            ("org/model", "gpu", 2),
            deployment_key({"model": "org/model", "instanceType": "gpu", "nodes": "2"}),
        )

    def test_invalid_deployment_key_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "invalid target identity"):
            deployment_key({"model": "org/model"})

    def test_find_baseline_requires_complete_identity(self):
        baselines = {
            "targets": [
                {"model": "org/model", "instanceType": "gpu", "nodes": 1},
                {"model": "org/model", "instanceType": "gpu", "nodes": 2},
            ]
        }
        self.assertEqual(
            2,
            find_baseline(baselines, "org/model", "gpu", 2)["nodes"],
        )
        self.assertIsNone(find_baseline(baselines, "org/model", "other", 2))

    def test_related_baselines_match_model_and_instance_type(self):
        baselines = {
            "targets": [
                {"model": "org/model", "instanceType": "gpu", "nodes": 1},
                {"model": "org/model", "instanceType": "gpu", "nodes": 2},
                {"model": "org/other", "instanceType": "gpu", "nodes": 1},
            ]
        }
        self.assertEqual(
            [1, 2],
            [
                item["nodes"]
                for item in related_baselines(baselines, "org/model", "gpu")
            ],
        )

    def test_coverage_gaps_ignore_skipped_targets(self):
        targets = [
            {"model": "org/covered", "instanceType": "gpu", "skipReason": ""},
            {"model": "org/missing", "instanceType": "gpu", "skipReason": ""},
            {
                "model": "org/skipped",
                "instanceType": "gpu",
                "skipReason": "unsupported",
            },
        ]
        baselines = {
            "targets": [{"model": "org/covered", "instanceType": "gpu", "nodes": 1}]
        }
        self.assertEqual([("org/missing", "gpu")], coverage_gaps(targets, baselines))

    def test_required_coverage_gap_is_rejected(self):
        targets = [{"model": "org/missing", "instanceType": "gpu"}]
        with self.assertRaisesRegex(ValueError, "missing required baseline"):
            validate_coverage(targets, {"targets": []}, True)

    def test_stale_baseline_is_ignored(self):
        self.assertEqual(
            [("org/current", "gpu")],
            validate_coverage(
                [{"model": "org/current", "instanceType": "gpu"}],
                {
                    "targets": [
                        {"model": "org/removed", "instanceType": "gpu", "nodes": 1}
                    ]
                },
                False,
            ),
        )

    def test_phase_timings_use_slowest_pod(self):
        pods = {
            "items": [
                _pod("2026-01-01T00:05:10Z", "2026-01-01T00:07:10Z"),
                _pod("2026-01-01T00:05:10Z", "2026-01-01T00:09:10Z"),
            ]
        }
        self.assertEqual(
            {
                "nodeProvisionSeconds": 300,
                "imagePullSeconds": 240,
                "modelStartupSeconds": 350,
                "readyTotalSeconds": 900,
            },
            phase_timings(_workspace(inference_ready="2026-01-01T00:15:00Z"), pods),
        )

    def test_phase_timings_omit_unreached_phases(self):
        self.assertEqual({}, phase_timings(_workspace(resource_ready=None), {}))
        pods = {
            "items": [
                _pod("2026-01-01T00:05:10Z", "2026-01-01T00:07:10Z"),
                _pod("2026-01-01T00:05:10Z", None),
            ]
        }
        self.assertEqual(
            {"nodeProvisionSeconds": 300}, phase_timings(_workspace(), pods)
        )

    def test_phase_timings_skip_restarted_containers(self):
        pods = {"items": [_pod("2026-01-01T00:05:10Z", "2026-01-01T00:12:00Z", 1)]}
        self.assertEqual(
            {"nodeProvisionSeconds": 300, "readyTotalSeconds": 900},
            phase_timings(_workspace(inference_ready="2026-01-01T00:15:00Z"), pods),
        )

    def test_format_duration(self):
        self.assertEqual("12s", format_duration(12))
        self.assertEqual("4m12s", format_duration(252))
        self.assertEqual("1h04m12s", format_duration(3852))
        self.assertEqual("n/a", format_duration(None))
        self.assertEqual("n/a", format_duration(-1))

    def test_summary_header_matches_row_width(self):
        header = summary_header("a100").splitlines()
        self.assertEqual("### Preset regression: a100 pool", header[0])
        row = summary_row({"model": "org/model", "status": "passed"})
        self.assertEqual(header[2].count("|"), row.count("|"))
        self.assertEqual(header[2].count("|"), header[3].count("|"))

    def test_summary_row_for_passed_target(self):
        row = summary_row(
            {
                "model": "org/model",
                "instanceType": "Standard_NC24ads_A10_v4",
                "actualNodes": "2",
                "status": "passed",
                "reason": "",
                "retries": 1,
                "durationSeconds": 3852,
                "peakTPM": "12345",
                "timings": {
                    "nodeProvisionSeconds": 300,
                    "imagePullSeconds": 240,
                    "modelStartupSeconds": 350,
                    "readyTotalSeconds": 900,
                },
                "correctness": {"accuracy": 0.62, "delta": 0.01},
            }
        )
        self.assertEqual(
            "| org/model | Standard_NC24ads_A10_v4 × 2 | ✅ passed (1 retry) "
            "| 5m00s | 4m00s | 5m50s | 15m00s | 12345 | 0.620 (+0.010) "
            "| 1h04m12s |\n",
            row,
        )

    def test_summary_row_escapes_and_truncates_reason(self):
        row = summary_row(
            {
                "model": "org/model",
                "gpu": "h100",
                "gpusPerNode": 8,
                "status": "failed",
                "reason": "a|b <img>\n" + "x" * 200,
                "durationSeconds": 0,
                "correctness": None,
            }
        )
        self.assertIn("| 8xh100 × ? |", row)
        self.assertIn("❌ failed: a\\|b &lt;img&gt; xxx", row)
        self.assertIn("…", row)
        self.assertEqual(1, row.count("\n"))
        self.assertEqual(11, row.replace("\\|", "").count("|"))
        self.assertTrue(row.endswith("| n/a | n/a | n/a | n/a | n/a | n/a | n/a |\n"))

    def test_summary_row_without_baseline(self):
        row = summary_row(
            {"model": "m", "status": "passed", "correctness": {"accuracy": 0.5}}
        )
        self.assertIn("0.500 (no baseline)", row)

    def test_summary_footer_counts_statuses(self):
        results = [{"status": "passed"}, {"status": "failed"}, {"status": "passed"}]
        self.assertEqual(
            "\n**2 passed, 1 failed, 0 skipped**\n\n", summary_footer(results)
        )


if __name__ == "__main__":
    unittest.main()
