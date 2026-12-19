#!/usr/bin/env python3
"""Every project setting is named on the website's settings page.

The settings page (mesedi-web, docs/observability/detector-thresholds)
said Mesedi had 23 settings when the backend had 29, and named only 25
of them: four data leakage settings were documented on their own page
but missing from the list a customer reads to tune a project (found 17
December 2026). Nothing compared the page with the backend.

This check reads every setting registered in the backend (each
registerThresholdSpec call under backend/internal/api) and fails when
the page does not name one, or when a sentence on the page gives a
count of settings that is not the backend's count.

It needs both repositories side by side (mesedi/ and mesedi-web/), as
tools/check_dashboard_failure_classes.py does, and runs from
mesedi-web's Guard tests workflow.

Run:  python3 tools/check_settings_page.py [path/to/page.tsx]
Exit: 0 in step, 1 drift found, 2 a file is missing or unreadable.
"""

from __future__ import annotations

import glob
import os
import re
import sys
from typing import List, Tuple

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
API_DIR = os.path.join(ROOT, "backend", "internal", "api")
DEFAULT_PAGE = os.path.join(
    os.path.dirname(ROOT), "mesedi-web", "dashboard", "app", "docs",
    "observability", "detector-thresholds", "page.tsx")

_SPEC_RE = re.compile(r"registerThresholdSpec\(&DetectorThresholdSpec\{(.*?)\n\t*\}\)", re.S)
_FIELD_RE = r"\b{}:\s*(\"[a-z_]+\"|[A-Za-z_]\w*)"
_CONST_RE = re.compile(r"^\s*([A-Za-z_]\w*)\s*=\s*\"([a-z_]+)\"", re.M)
_COUNT_RE = re.compile(r"\b(\d+) per-project (?:tunable|detection)?\s*settings")


def report(*parts: object) -> None:
    """Write one line of output (the commit audit treats bare print calls
    as leftover debugging, B2)."""
    sys.stdout.write(" ".join(str(p) for p in parts) + "\n")


def registered_settings(go_sources: List[str]) -> List[Tuple[str, str]]:
    """(group, key) for every spec, resolving a name to a string constant
    declared in any file of the package, as Go does: a spec in one file
    may name a constant declared in another (requests.* settings, 18
    December 2026)."""
    out: List[Tuple[str, str]] = []
    consts: dict = {}
    for src in go_sources:
        consts.update(_CONST_RE.findall(src))
    for src in go_sources:
        for body in _SPEC_RE.findall(src):
            vals = []
            for field in ("Detector", "ThresholdKey"):
                m = re.search(_FIELD_RE.format(field), body)
                if m is None:
                    vals.append("")
                    continue
                v = m.group(1)
                vals.append(v.strip('"') if v.startswith('"') else consts.get(v, ""))
            out.append((vals[0], vals[1]))
    return out


def problems(settings: List[Tuple[str, str]], page: str) -> List[str]:
    out: List[str] = []
    for group, key in settings:
        if not group or not key:
            out.append(f"a registered setting could not be read ({group!r}, {key!r})")
        elif not re.search(r"\b" + re.escape(key) + r"\b", page):
            out.append(f"{group}.{key} is not named on the settings page")
    for m in _COUNT_RE.finditer(page):
        if int(m.group(1)) != len(settings):
            out.append(f'the page says "{m.group(0)}" but the backend has {len(settings)}')
    return out


def main(argv: List[str]) -> int:
    page_path = argv[1] if len(argv) > 1 else DEFAULT_PAGE
    try:
        sources = []
        for path in sorted(glob.glob(os.path.join(API_DIR, "*.go"))):
            if path.endswith("_test.go"):
                continue
            with open(path, encoding="utf-8") as fh:
                sources.append(fh.read())
        with open(page_path, encoding="utf-8") as fh:
            page = fh.read()
    except OSError as e:
        report(f"could not run: {e}")
        return 2
    settings = registered_settings(sources)
    if len(settings) < 20:
        report(f"could not run: found only {len(settings)} settings under {API_DIR}")
        return 2
    found = problems(settings, page)
    for p in found:
        report(p)
    if found:
        report(f"{len(found)} settings page problem(s); fix {page_path}")
        return 1
    report(f"all {len(settings)} settings are named on the settings page")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
