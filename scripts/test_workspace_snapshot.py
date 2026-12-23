import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest


class WorkspaceSnapshot(unittest.TestCase):
    def test_roundtrip(self):
        with tempfile.TemporaryDirectory() as root:
            base = Path(root)
            ws = base / "workspace"
            sessions = ws / ".diablet/sessions"
            sessions.mkdir(parents=True)
            (sessions / "index.json").write_bytes(b"{}")
            (ws / "script").write_bytes(b"test")
            (ws / "script").chmod(0o755)
            (ws / "link").symlink_to("script")
            (base / "config").write_text("privado")
            archive = base / "backup.tar.gz"
            copy = base / "restore"

            def run(action, src, dest, ok=True):
                script = Path(__file__).with_name("workspace_snapshot.py")
                result = subprocess.run([sys.executable, script, action, src, dest], capture_output=True)
                self.assertEqual(result.returncode == 0, ok, result.stderr)

            run("save", ws, ws / "loop.tar.gz", False)
            run("save", ws, archive)
            self.assertEqual(archive.stat().st_mode & 0o777, 0o600)
            run("save", ws, archive, False)
            run("restore", archive, ws, False)
            run("restore", archive, copy)
            self.assertEqual((copy / ".diablet/sessions/index.json").read_bytes(), b"{}")
            self.assertEqual((copy / "link").read_bytes(), b"test")
            self.assertTrue(os.access(copy / "script", os.X_OK))
            self.assertFalse((copy / "config").exists())
            broken = base / "broken.tar.gz"
            broken.write_bytes(archive.read_bytes()[:-5])
            run("restore", broken, base / "incomplete", False)
            (ws / "escape").symlink_to("../config")
            run("save", ws, base / "bad.tar.gz", False)
            with tarfile.open(base / "malicious.tar.gz", "w:gz") as tar:
                tar.addfile(tarfile.TarInfo("../outside"))
            run("restore", base / "malicious.tar.gz", base / "empty", False)
            self.assertFalse((base / "outside").exists())
