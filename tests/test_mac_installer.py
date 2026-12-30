"""Private-by-default installer contract, tested with a disposable HOME."""
import os
import pathlib
import plistlib
import shutil
import stat
import subprocess
import tempfile
import unittest

REPO = pathlib.Path(__file__).resolve().parents[1]
TOKEN = "test-token-installer-fixture-not-a-real-credential"


class MacInstallerTest(unittest.TestCase):
    def test_loopback_and_token_not_printed_or_replaced(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            checkout = root / "repo"
            shutil.copytree(REPO / "deploy/mac-mini", checkout / "deploy/mac-mini")
            binary = checkout / "server/sleep-sync-server"
            binary.parent.mkdir()
            binary.write_text(f"#!/bin/sh\n[ \"$1\" = gen-token ] || exit 1\nprintf '%s\\n' '{TOKEN}'\n")
            binary.chmod(0o700)
            home = root / "home"
            home.mkdir()
            env = dict(os.environ, HOME=str(home))
            installer = checkout / "deploy/mac-mini/install.sh"
            first = subprocess.run(["bash", str(installer)], env=env, capture_output=True, text=True, check=True)
            data = home / "Library/Application Support/SleepSync"
            token_file = data / "token"
            self.assertEqual(token_file.read_text().strip(), TOKEN)
            self.assertNotIn(TOKEN, first.stdout + first.stderr)
            inode = token_file.stat().st_ino
            second = subprocess.run(["bash", str(installer)], env=env, capture_output=True, text=True, check=True)
            self.assertNotIn(TOKEN, second.stdout + second.stderr)
            self.assertEqual(token_file.stat().st_ino, inode)
            self.assertEqual(token_file.read_text().strip(), TOKEN)
            plist = home / "Library/LaunchAgents/studio.jamesrobertson.sleep-sync.plist"
            cfg = plistlib.loads(plist.read_bytes())
            args = cfg["ProgramArguments"]
            self.assertEqual(args[args.index("--bind") + 1], "127.0.0.1")
            self.assertEqual(cfg["Umask"], 0o077)
            for path, mode in ((data, 0o700), (token_file, 0o600), (plist, 0o600)):
                self.assertEqual(stat.S_IMODE(path.stat().st_mode), mode)


if __name__ == "__main__":
    unittest.main()
