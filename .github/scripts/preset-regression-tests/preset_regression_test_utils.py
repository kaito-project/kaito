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

"""Load, validate, compare, and report preset regression data."""

from __future__ import annotations

import argparse
import json
import sys
from datetime import datetime
from pathlib import Path
from typing import Any

import yaml


def load_yaml(path: Path) -> dict[str, Any]:
    value = yaml.safe_load(path.read_text(encoding="utf-8"))
    if not isinstance(value, dict):
        raise ValueError(f"{path} must contain a YAML object")
    return value


def deployment_key(target: dict[str, Any]) -> tuple[str, str, int]:
    try:
        return (
            str(target["model"]),
            str(target["instanceType"]),
            int(target["nodes"]),
        )
    except (KeyError, TypeError, ValueError) as error:
        raise ValueError(f"invalid target identity: {target}") from error


def find_baseline(
    baselines: dict[str, Any], model: str, instance_type: str, nodes: int
) -> dict[str, Any] | None:
    wanted = (model, instance_type, nodes)
    return next(
        (
            target
            for target in baselines.get("targets", [])
            if deployment_key(target) == wanted
        ),
        None,
    )


def related_baselines(
    baselines: dict[str, Any], model: str, instance_type: str
) -> list[dict[str, Any]]:
    return [
        target
        for target in baselines.get("targets", [])
        if str(target.get("model")) == model
        and str(target.get("instanceType")) == instance_type
    ]


def coverage_gaps(
    targets: list[dict[str, Any]], baselines: dict[str, Any]
) -> list[tuple[str, str]]:
    covered = {
        (str(item["model"]), str(item["instanceType"]))
        for item in baselines.get("targets", [])
    }
    expected = {
        (str(item["model"]), str(item["instanceType"]))
        for item in targets
        if not item.get("skipReason")
    }
    return sorted(expected - covered)


def validate_coverage(
    targets: list[dict[str, Any]],
    baselines: dict[str, Any],
    require_baselines: bool,
) -> list[tuple[str, str]]:
    gaps = coverage_gaps(targets, baselines)
    if require_baselines and gaps:
        raise ValueError(f"missing required baseline entries: {gaps}")
    return gaps


def _parse_time(value: Any) -> datetime | None:
    if not isinstance(value, str) or not value:
        return None
    try:
        return datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return None


def _seconds(start: datetime | None, end: datetime | None) -> int | None:
    if start is None or end is None or end < start:
        return None
    return int((end - start).total_seconds())


def _condition_time(obj: dict[str, Any], condition_type: str) -> datetime | None:
    """Return when a condition last became True, or None if it is not True."""
    for condition in obj.get("status", {}).get("conditions") or []:
        if condition.get("type") == condition_type:
            if condition.get("status") != "True":
                return None
            return _parse_time(condition.get("lastTransitionTime"))
    return None


def phase_timings(workspace: dict[str, Any], pods: dict[str, Any]) -> dict[str, int]:
    """Split time-to-ready into phases; a phase that was not reached is omitted.

    Multi-node workspaces report the slowest pod.
    """
    created = _parse_time(workspace.get("metadata", {}).get("creationTimestamp"))
    resource_ready = _condition_time(workspace, "ResourceReady")
    inference_ready = _condition_time(workspace, "InferenceReady")

    pulls: list[int] = []
    starts: list[datetime] = []
    for pod in pods.get("items") or []:
        statuses = pod.get("status", {}).get("containerStatuses") or []
        started = [
            _parse_time(item.get("state", {}).get("running", {}).get("startedAt"))
            for item in statuses
        ]
        # A restarted container no longer reflects the image pull.
        if (
            not statuses
            or None in started
            or any(item.get("restartCount", 0) for item in statuses)
        ):
            continue
        pod_started = max(started)
        starts.append(pod_started)
        pull = _seconds(_condition_time(pod, "PodScheduled"), pod_started)
        if pull is not None:
            pulls.append(pull)

    all_started = max(starts) if starts and len(starts) == len(pods["items"]) else None
    timings = {
        "nodeProvisionSeconds": _seconds(created, resource_ready),
        "imagePullSeconds": max(pulls) if all_started and pulls else None,
        "modelStartupSeconds": _seconds(all_started, inference_ready),
        "readyTotalSeconds": _seconds(created, inference_ready),
    }
    return {key: value for key, value in timings.items() if value is not None}


def format_duration(seconds: Any) -> str:
    if isinstance(seconds, bool) or not isinstance(seconds, (int, float)):
        return "n/a"
    if seconds < 0:
        return "n/a"
    total = int(seconds)
    hours, remainder = divmod(total, 3600)
    minutes, secs = divmod(remainder, 60)
    if hours:
        return f"{hours}h{minutes:02d}m{secs:02d}s"
    if minutes:
        return f"{minutes}m{secs:02d}s"
    return f"{secs}s"


SUMMARY_COLUMNS = (
    "Model",
    "Instance × nodes",
    "Status",
    "Node provision",
    "Image pull",
    "Model startup",
    "Ready total",
    "Peak TPM",
    "GSM8K (Δ baseline)",
    "Total",
)
SUMMARY_REASON_LIMIT = 120
_STATUS_ICONS = {"passed": "✅", "failed": "❌", "skipped": "⏭️"}


def _cell(value: Any) -> str:
    """Make untrusted text safe inside a Markdown table cell."""
    text = " ".join(str(value).split())
    for old, new in (("&", "&amp;"), ("<", "&lt;"), (">", "&gt;"), ("|", "\\|")):
        text = text.replace(old, new)
    return text.replace("`", "'")


def _format_correctness(correctness: Any) -> str:
    if not isinstance(correctness, dict):
        return "n/a"
    accuracy = correctness.get("accuracy")
    if not isinstance(accuracy, (int, float)):
        return _cell(correctness.get("status") or "n/a")
    delta = correctness.get("delta")
    if isinstance(delta, (int, float)):
        return f"{accuracy:.3f} ({delta:+.3f})"
    return f"{accuracy:.3f} (no baseline)"


def summary_header(gpu: str) -> str:
    return "\n".join(
        [
            f"### Preset regression: {_cell(gpu)} pool",
            "",
            "| " + " | ".join(SUMMARY_COLUMNS) + " |",
            "|" + " --- |" * len(SUMMARY_COLUMNS),
            "",
        ]
    )


def summary_row(result: dict[str, Any]) -> str:
    instance = result.get("instanceType") or (
        f"{result.get('gpusPerNode', '?')}x{result.get('gpu', '?')}"
    )
    status = str(result.get("status") or "unknown")
    status_cell = f"{_STATUS_ICONS.get(status, '❔')} {_cell(status)}"
    retries = result.get("retries") or 0
    if retries:
        status_cell += f" ({retries} {'retry' if retries == 1 else 'retries'})"
    reason = " ".join(str(result.get("reason") or "").split())
    if reason:
        if len(reason) > SUMMARY_REASON_LIMIT:
            reason = reason[: SUMMARY_REASON_LIMIT - 1] + "…"
        status_cell += f": {_cell(reason)}"

    timings = result.get("timings") or {}
    cells = [
        _cell(result.get("model") or "?"),
        f"{_cell(instance)} × {_cell(result.get('actualNodes') or '?')}",
        status_cell,
        format_duration(timings.get("nodeProvisionSeconds")),
        format_duration(timings.get("imagePullSeconds")),
        format_duration(timings.get("modelStartupSeconds")),
        format_duration(timings.get("readyTotalSeconds")),
        _cell(result.get("peakTPM") or "n/a"),
        _format_correctness(result.get("correctness")),
        format_duration(result.get("durationSeconds") or None),
    ]
    return "| " + " | ".join(cells) + " |\n"


def summary_footer(results: list[dict[str, Any]]) -> str:
    counts = {
        status: sum(1 for item in results if item.get("status") == status)
        for status in ("passed", "failed", "skipped")
    }
    return (
        f"\n**{counts['passed']} passed, {counts['failed']} failed, "
        f"{counts['skipped']} skipped**\n\n"
    )


def _read_json(path: Path) -> Any:
    return json.loads(path.read_text(encoding="utf-8"))


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    timings = commands.add_parser("timings", help="print phase timings as JSON")
    timings.add_argument("--workspace", type=Path, required=True)
    timings.add_argument("--pods", type=Path, required=True)
    header = commands.add_parser("summary-header", help="print the table header")
    header.add_argument("--gpu", required=True)
    commands.add_parser("summary-row", help="print a row for the result on stdin")
    footer = commands.add_parser("summary-footer", help="print the result counts")
    footer.add_argument("--results", type=Path, required=True)
    args = parser.parse_args(argv)

    if args.command == "timings":
        result = phase_timings(_read_json(args.workspace), _read_json(args.pods))
        print(json.dumps(result, sort_keys=True))
    elif args.command == "summary-header":
        sys.stdout.write(summary_header(args.gpu))
    elif args.command == "summary-row":
        sys.stdout.write(summary_row(json.load(sys.stdin)))
    else:
        sys.stdout.write(summary_footer(_read_json(args.results)))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
