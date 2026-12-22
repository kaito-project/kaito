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

"""Raise dependencies to the versions that fix the findings in Trivy reports.

Usage: bump_vulnerable_deps.py --requirements <file> [--exclude <name>]...
                               <report.json>...
       bump_vulnerable_deps.py --go-module <dir> <report.json>...

A report is the output of "trivy image --format json". Only findings with a
fixed version are acted on, and each package moves to the lowest version that
fixes all of its findings.

With --requirements, a Python package the file does not list gets a ">="
floor at the end of the file, with its findings in a comment. Pins capped
below the fix are reported and left alone.

With --go-module, each Go module found in the image's binaries is raised with
"go get" in that directory, followed by "go mod tidy". The standard library
is left to the toolchain bump.

When running in GitHub Actions, "changes" and "skipped" are written to
$GITHUB_OUTPUT as Markdown lists.
"""

import argparse
import json
import os
import re
import subprocess
import sys
from dataclasses import dataclass, field

FLOORS_HEADER = (
    "# Security floors for transitive dependencies. Drop a line once a direct\n"
    "# dependency requires the fixed version.\n"
)
REQUIREMENT_RE = re.compile(
    r"^(?P<name>[A-Za-z0-9][A-Za-z0-9._-]*)(?P<extras>\[[^\]]*\])?"
    r"(?P<spec>[^#;]*?)(?P<rest>\s*(?:[;#].*)?)$"
)
VERSION_RE = re.compile(r"^v?(\d+(?:\.\d+)*)(\+incompatible)?$")


@dataclass
class Fix:
    installed: str
    version: str = ""
    ids: list[str] = field(default_factory=list)


def parse(version: str) -> tuple[int, ...] | None:
    match = VERSION_RE.match(version.strip())
    return tuple(int(part) for part in match.group(1).split(".")) if match else None


def normalize(name: str) -> str:
    return re.sub(r"[-_.]+", "-", name).lower()


def collect(reports: list[str], kind: str) -> dict[str, Fix]:
    """Maps each vulnerable package to the lowest version fixing its findings."""
    rename = normalize if kind == "python-pkg" else str
    fixes: dict[str, Fix] = {}
    for path in reports:
        with open(path) as f:
            report = json.load(f)
        for result in report.get("Results") or []:
            if result.get("Type") != kind:
                continue
            for vuln in result.get("Vulnerabilities") or []:
                if not vuln.get("FixedVersion"):
                    continue
                name = rename(vuln["PkgName"])
                fix = fixes.setdefault(name, Fix(installed=vuln["InstalledVersion"]))
                vuln_id = vuln["VulnerabilityID"]
                installed = parse(vuln["InstalledVersion"])
                candidates = [
                    v.strip().removeprefix("v")
                    for v in vuln["FixedVersion"].split(",")
                    if installed and (parse(v) or ()) > installed
                ]
                if not candidates:
                    continue
                lowest = min(candidates, key=parse)
                if vuln_id not in fix.ids:
                    fix.ids.append(vuln_id)
                if not fix.version or parse(lowest) > parse(fix.version):
                    fix.version = lowest
    return fixes


def raise_pin(spec: str, version: str) -> str | None:
    """Returns the specifier raised to at least version, or None when it cannot be."""
    target = parse(version)
    clauses = [c.strip() for c in spec.split(",") if c.strip()]
    lower = None
    for clause in clauses:
        match = re.match(r"^(==|>=|<=|<|>)\s*([^\s*]+)$", clause)
        bound = parse(match.group(2)) if match else None
        if bound is None:
            return None
        op = match.group(1)
        if (op == "<" and target >= bound) or (op == "<=" and target > bound):
            return None
        if op in ("==", ">=", ">"):
            lower = clause
    if lower is None:
        return f">={version}" + (f",{spec.strip()}" if clauses else "")
    op = "==" if lower.startswith("==") else ">="
    return spec.replace(lower, f"{op}{version}", 1)


def bump_python(
    fixes: dict[str, Fix], requirements: str, exclude: set[str]
) -> tuple[list[str], list[str]]:
    changes, skipped = [], []
    with open(requirements) as f:
        lines = f.read().splitlines()
    listed = {}
    for index, line in enumerate(lines):
        match = REQUIREMENT_RE.match(line)
        if match:
            listed[normalize(match.group("name"))] = (index, match)

    floors = []
    for name, fix in sorted(fixes.items()):
        ids = ", ".join(fix.ids)
        if name in exclude:
            skipped.append(f"`{name}` {fix.installed}: excluded from automatic bumps")
        elif not fix.version:
            skipped.append(f"`{name}` {fix.installed}: no usable fixed version")
        elif name not in listed:
            floors.append(f"{name}>={fix.version}  # {ids}")
            changes.append(f"`{name}` {fix.installed} -> >={fix.version}, new ({ids})")
        else:
            index, match = listed[name]
            spec = raise_pin(match.group("spec"), fix.version)
            if spec is None:
                skipped.append(
                    f"`{name}` {fix.installed}: `{match.group('spec').strip()}` "
                    f"does not allow {fix.version} ({ids})"
                )
                continue
            lines[index] = (
                match.group("name")
                + (match.group("extras") or "")
                + spec
                + match.group("rest")
            )
            changes.append(f"`{name}` {fix.installed} -> {fix.version} ({ids})")

    if floors:
        if FLOORS_HEADER.splitlines()[0] not in lines:
            lines += ["", *FLOORS_HEADER.splitlines()]
        lines += floors
    if changes:
        with open(requirements, "w") as f:
            f.write("\n".join(lines) + "\n")
    return changes, skipped


def bump_go(fixes: dict[str, Fix], directory: str) -> tuple[list[str], list[str]]:
    changes, skipped = [], []
    listed = subprocess.run(
        ["go", "list", "-m", "-f", "{{.Path}} {{.Version}}", "all"],
        cwd=directory,
        check=True,
        capture_output=True,
        text=True,
    ).stdout
    # The main module has no version.
    current = dict(p for p in map(str.split, listed.splitlines()) if len(p) == 2)
    for name, fix in sorted(fixes.items()):
        ids = ", ".join(fix.ids)
        if name == "stdlib":
            continue
        if name not in current:
            skipped.append(f"`{name}` {fix.installed}: not a dependency of this module")
        elif not fix.version:
            skipped.append(f"`{name}` {fix.installed}: no usable fixed version")
        elif (parse(current[name]) or ()) >= parse(fix.version):
            # The scanned image is older than the checkout.
            continue
        else:
            subprocess.run(
                ["go", "get", f"{name}@v{fix.version}"], cwd=directory, check=True
            )
            changes.append(f"`{name}` {current[name]} -> v{fix.version} ({ids})")
    if changes:
        subprocess.run(["go", "mod", "tidy"], cwd=directory, check=True)
    return changes, skipped


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument("--requirements")
    target.add_argument("--go-module")
    parser.add_argument("--exclude", action="append", default=[])
    parser.add_argument("reports", nargs="+")
    args = parser.parse_args()

    if args.go_module:
        changes, skipped = bump_go(collect(args.reports, "gobinary"), args.go_module)
    else:
        changes, skipped = bump_python(
            collect(args.reports, "python-pkg"),
            args.requirements,
            {normalize(name) for name in args.exclude},
        )

    for title, items in (("Bumped", changes), ("Skipped", skipped)):
        print(f"{title}:" if items else f"{title}: nothing")
        for item in items:
            print(f"  {item}")
    if os.environ.get("GITHUB_OUTPUT"):
        with open(os.environ["GITHUB_OUTPUT"], "a") as f:
            for key, items in (("changes", changes), ("skipped", skipped)):
                body = "\n".join(f"- {item}" for item in items)
                f.write(f"{key}<<__EOF__\n{body}\n__EOF__\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
