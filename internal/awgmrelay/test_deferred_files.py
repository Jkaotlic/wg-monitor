import importlib.util
import os
from pathlib import Path
import stat
import subprocess
import tempfile
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("relay", Path(__file__).with_name("awgm-relay.py"))
relay = importlib.util.module_from_spec(spec)
spec.loader.exec_module(relay)


class DeferredFilesTest(unittest.TestCase):
    def test_receipt_replaces_previous_file_with_private_permissions(self):
        with tempfile.TemporaryDirectory() as directory:
            receipt = Path(directory) / "job.json.done"
            receipt.write_text("before\n", encoding="utf-8")
            with receipt.open() as previous:
                relay.write_deferred_receipt(receipt, "after\n")
                self.assertEqual(previous.read(), "before\n")
            self.assertEqual(receipt.read_text(encoding="utf-8"), "after\n")
            self.assertEqual(stat.S_IMODE(os.stat(receipt).st_mode), 0o600)
            self.assertEqual(list(Path(directory).iterdir()), [receipt])

    def test_root_uses_backend_uid_and_fixed_database(self):
        result = subprocess.CompletedProcess([], 0, stdout="1\n", stderr="")
        with patch.object(relay.os, "geteuid", return_value=0), patch.object(
            relay.subprocess, "run", return_value=result
        ) as run:
            relay.commit_existing_agent_token_hash("router-one", "fixture")
        command = run.call_args.args[0]
        self.assertEqual(command[:9], [
            "/usr/bin/setpriv", "--reuid=wgmonitor", "--regid=wgmonitor", "--init-groups",
            "--inh-caps=-all", "--bounding-set=-all", "--no-new-privs", "--", "/usr/bin/sqlite3",
        ])
        self.assertIn("/var/lib/wg-monitor/state.db", command)


if __name__ == "__main__":
    unittest.main()
