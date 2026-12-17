#!/usr/bin/env python3
"""Tests for the file readers in tools/audit_detectors.py.

Until 17 December 2026 the audit read only handlers.go and only
test_detectors.py. The request handlers had moved into handlers_*.go and
detector tests into test_detectors_*.py, so six checks reported code as
missing that was present. These tests hold the readers to every file,
and hold the telemetry check to finding both words in the same file.

Run:  python3 tools/test_audit_detectors.py   (standard library only)
"""

from __future__ import annotations

import importlib.util
import os
import sys
import tempfile
import unittest
from pathlib import Path

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
_spec = importlib.util.spec_from_file_location("audit_detectors", os.path.join(HERE, "audit_detectors.py"))
mod = importlib.util.module_from_spec(_spec)
# Dataclasses look the module up by name while it loads.
sys.modules["audit_detectors"] = mod
_spec.loader.exec_module(mod)


def _repo(d: str, api: dict, integration: dict) -> Path:
    root = Path(d)
    (root / "backend" / "internal" / "api").mkdir(parents=True)
    (root / "backend" / "test" / "integration").mkdir(parents=True)
    for name, text in api.items():
        (root / "backend" / "internal" / "api" / name).write_text(text)
    for name, text in integration.items():
        (root / "backend" / "test" / "integration" / name).write_text(text)
    return root


class HandlerSourcesTests(unittest.TestCase):
    def test_reads_handlers_go_first_then_the_split_files_and_skips_tests(self):
        with tempfile.TemporaryDirectory() as d:
            root = _repo(d, {
                "handlers.go": "a", "handlers_b.go": "b", "handlers_a.go": "c",
                "handlers_a_test.go": "t", "other.go": "o",
            }, {})
            got = [p.name for p, _ in mod._handler_sources(root)]
        self.assertEqual(got, ["handlers.go", "handlers_a.go", "handlers_b.go"])

    def test_inline_detector_in_a_split_file_passes(self):
        meta = mod.DetectorMeta(backend_inline=True)
        with tempfile.TemporaryDirectory() as d:
            root = _repo(d, {"handlers.go": "package api\n",
                             "handlers_update.go": "x := FailureClassCrashes\n"}, {})
            self.assertEqual(mod.check_backend_logic("crashes", meta, root).status, mod.PASS)

    def test_inline_detector_found_nowhere_still_fails(self):
        meta = mod.DetectorMeta(backend_inline=True)
        with tempfile.TemporaryDirectory() as d:
            root = _repo(d, {"handlers.go": "package api\n",
                             "handlers_update.go": "x := FailureClassLoops\n"}, {})
            self.assertEqual(mod.check_backend_logic("crashes", meta, root).status, mod.FAIL)

    def test_telemetry_needs_both_words_in_one_file(self):
        meta = mod.DetectorMeta(config_mechanism="dedicated_endpoints")
        with tempfile.TemporaryDirectory() as d:
            root = _repo(d, {"handlers.go": "config_fallback\n",
                             "handlers_cost.go": "cost_velocity\n"}, {})
            self.assertEqual(mod.check_telemetry("cost_velocity", meta, root).status, mod.FAIL)
        with tempfile.TemporaryDirectory() as d:
            root = _repo(d, {"handlers.go": "package api\n",
                             "handlers_cost.go": "config_fallback cost_velocity\n"}, {})
            self.assertEqual(mod.check_telemetry("cost_velocity", meta, root).status, mod.PASS)


class IntegrationTestFilesTests(unittest.TestCase):
    def test_a_test_in_a_split_file_counts(self):
        meta = mod.DetectorMeta()
        with tempfile.TemporaryDirectory() as d:
            root = _repo(d, {}, {"test_detectors.py": "",
                                 "test_detectors_more.py": "def test_crashes(backend):\n    pass\n"})
            self.assertEqual(mod.check_integration_test("crashes", meta, root).status, mod.PASS)

    def test_a_missing_test_still_fails(self):
        meta = mod.DetectorMeta()
        with tempfile.TemporaryDirectory() as d:
            root = _repo(d, {}, {"test_detectors.py": "",
                                 "test_other.py": "def test_crashes(backend):\n    pass\n"})
            self.assertEqual(mod.check_integration_test("crashes", meta, root).status, mod.FAIL)


if __name__ == "__main__":
    unittest.main()
