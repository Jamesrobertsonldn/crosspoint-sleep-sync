"""device.json schema validation against the firmware's actual parser.

The allowed keys below are not taken from the marketing docs: they are the
keys crosspoint-reader's src/util/PluginEvents.cpp (develop branch) reads
when it loads a plugin — refreshSubscriptions()/loadPlugin() read "events",
per-handler "require_meta", "connect", "download", "request", "toast", plus
"config"/"file" and the top-level "auth" request — cross-checked against
docs/plugin-events.md and docs/sd-plugins.md (see docs/research.md). If the
firmware grows a key, add it here AND to docs/research.md in the same commit.
"""
from __future__ import annotations

import json
import re
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
PLUGIN = ROOT / "plugin"

TOP_LEVEL_KEYS = {"title", "description", "config", "events", "auth"}
CONFIG_KEYS = {"file"}
HANDLER_KEYS = {"request", "download", "toast", "require_meta", "connect"}
DOWNLOAD_KEYS = {"url", "method", "headers", "dest"}
REQUEST_KEYS = {"url", "method", "headers", "body"}
DOCUMENTED_EVENTS = {"sleep.enter", "reader.exit", "reader.session", "book.downloaded"}
DOCUMENTED_TEMPLATES = {"event.id", "event.ts", "event.book", "event.percent", "event.end_percent"}


class PluginSchemaTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.device = json.loads((PLUGIN / "device.json").read_text(encoding="utf-8"))
        cls.manifest = json.loads((PLUGIN / "manifest.json").read_text(encoding="utf-8"))
        cls.config_example = json.loads((PLUGIN / "config.example.json").read_text(encoding="utf-8"))

    def test_top_level_keys_are_all_read_by_the_firmware(self):
        self.assertLessEqual(set(self.device), TOP_LEVEL_KEYS)

    def test_manifest_carries_title_description_version(self):
        for key in ("title", "description", "version"):
            self.assertIn(key, self.manifest)

    def test_config_points_at_config_json(self):
        self.assertLessEqual(set(self.device["config"]), CONFIG_KEYS)
        self.assertEqual(self.device["config"]["file"], "config.json")

    def test_every_event_is_documented_and_every_handler_well_formed(self):
        self.assertTrue(self.device["events"])
        for event, handler in self.device["events"].items():
            self.assertIn(event, DOCUMENTED_EVENTS)
            self.assertLessEqual(set(handler), HANDLER_KEYS)
            actions = [k for k in ("request", "download") if k in handler]
            self.assertEqual(len(actions), 1, f"{event}: exactly one action required")
            if "download" in handler:
                self.assertLessEqual(set(handler["download"]), DOWNLOAD_KEYS)
            if "request" in handler:
                self.assertLessEqual(set(handler["request"]), REQUEST_KEYS)

    def test_sleep_enter_download_shape(self):
        dl = self.device["events"]["sleep.enter"]["download"]
        self.assertTrue(dl["url"].startswith("{cfg.server}/"))
        dest = dl["dest"]
        self.assertTrue(dest.startswith("/"), "dest must be absolute")
        self.assertNotIn("..", dest)
        self.assertTrue(dest.endswith(".epub"))

    def test_templates_used_are_documented_and_config_keys_exist(self):
        blob = json.dumps(self.device)
        used = set(re.findall(r"\{([a-zA-Z0-9_.]+)\}", blob))
        for name in used:
            if name.startswith("cfg."):
                self.assertIn(name[4:], self.config_example,
                              f"{name} has no key in config.example.json")
            else:
                self.assertIn(name, DOCUMENTED_TEMPLATES, f"undocumented template {name}")


if __name__ == "__main__":
    unittest.main()
