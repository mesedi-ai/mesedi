#!/usr/bin/env python3
"""Tests for tools/check_settings_page.py.

The settings page gave a stale count and missed five settings because
nothing compared it with the backend (17 December 2026). These tests
hold the check: a setting the page does not name fails, a wrong count
fails, a setting named through a string constant is read, and the real
backend and page agree.

Run:  python3 tools/test_check_settings_page.py   (standard library only)
"""

from __future__ import annotations

import importlib.util
import os
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    "check_settings_page", os.path.join(HERE, "check_settings_page.py"))
mod = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(mod)

GO = '''
const (
	groupName = "requests"
	keyName   = "body_limit_mb"
)

func init() {
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     "loops",
		ThresholdKey: "step_count_threshold",
		Default: 50,
	})
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     groupName,
		ThresholdKey: keyName,
		Default: 8,
	})
}
'''


class SettingsPageTests(unittest.TestCase):
    def test_both_spellings_are_read(self):
        self.assertEqual(mod.registered_settings([GO]),
                         [("loops", "step_count_threshold"), ("requests", "body_limit_mb")])

    def test_a_page_naming_every_setting_with_the_right_count_passes(self):
        page = "Mesedi exposes 2 per-project tunable settings: step_count_threshold and body_limit_mb."
        self.assertEqual(mod.problems(mod.registered_settings([GO]), page), [])

    def test_a_missing_setting_fails(self):
        page = "Mesedi exposes 2 per-project tunable settings: step_count_threshold."
        found = mod.problems(mod.registered_settings([GO]), page)
        self.assertEqual(found, ["requests.body_limit_mb is not named on the settings page"])

    def test_a_wrong_count_fails(self):
        page = "How to tune the 23 per-project settings: step_count_threshold, body_limit_mb."
        found = mod.problems(mod.registered_settings([GO]), page)
        self.assertEqual(len(found), 1)
        self.assertIn("backend has 2", found[0])

    def test_a_key_inside_a_longer_name_does_not_count(self):
        page = "2 per-project settings: step_count_threshold and body_limit_mb_old."
        found = mod.problems(mod.registered_settings([GO]), page)
        self.assertEqual(found, ["requests.body_limit_mb is not named on the settings page"])

    def test_an_unresolvable_name_fails(self):
        go = GO.replace('keyName   = "body_limit_mb"', "")
        found = mod.problems(mod.registered_settings([go]), "2 per-project settings: step_count_threshold")
        self.assertIn("could not be read", found[0])

    def test_a_constant_from_another_file_of_the_package_is_read(self):
        other = 'package api\n\nconst (\n\tsharedGroup = "requests"\n)\n'
        spec = ('package api\n\nfunc init() {\n\tregisterThresholdSpec(&DetectorThresholdSpec{\n'
                '\t\tDetector:     sharedGroup,\n\t\tThresholdKey: "scan_lanes",\n\t\tDefault: 1,\n\t})\n}\n')
        self.assertEqual(mod.registered_settings([spec, other]), [("requests", "scan_lanes")])

    def test_the_real_backend_and_page_agree(self):
        if not os.path.exists(mod.DEFAULT_PAGE):
            self.skipTest("mesedi-web is not checked out beside mesedi")
        self.assertEqual(mod.main(["check_settings_page.py"]), 0)


if __name__ == "__main__":
    unittest.main()
