"""Unit tests for the one-shot v1 -> v2 workspace and config migration script."""
import json
from pathlib import Path
import tempfile
import unittest

from scripts.migrate_v2_workspace import migrate_config, migrate_workspace


class MigrateV2WorkspaceTest(unittest.TestCase):
    def _build_v1_fixture(self, root: Path):
        ws = root / "workspace"
        cfg = root / "config"
        (ws / "proyecto").mkdir(parents=True)
        (ws / "proyecto" / "app.py").write_text("print('hi')\n", encoding="utf-8")
        (ws / "adjuntos").mkdir(parents=True)
        (ws / "adjuntos" / "shot.png").write_bytes(b"\x89PNG\r\n\x1a\n")

        (ws / ".recamara" / "comandos").mkdir(parents=True)
        (ws / ".recamara" / "cdp.py").write_text("# cdp helper\n", encoding="utf-8")
        (ws / ".recamara" / "INDEX.md").write_text(
            "CDP=/workspace/.recamara/cdp.py\n"
            "sys.path.insert(0, '/workspace/.recamara')\n",
            encoding="utf-8",
        )
        (ws / ".recamara" / "comandos" / "lab.md").write_text("# Lab\nUse /workspace/.recamara/cdp.py\n", encoding="utf-8")
        (ws / ".recamara" / "purple-lab").mkdir(parents=True)
        key = ws / ".recamara" / "purple-lab" / "id_ed25519"
        key.write_text("-----BEGIN OPENSSH PRIVATE KEY-----\n.recamara\n-----END OPENSSH PRIVATE KEY-----\n", encoding="utf-8")
        key.chmod(0o600)
        ssh_cfg = ws / ".recamara" / "purple-lab" / "ssh_config"
        ssh_cfg.write_text("IdentityFile /workspace/.recamara/purple-lab/id_ed25519\n", encoding="utf-8")
        ssh_cfg.chmod(0o600)

        (ws / ".sistema" / "sesiones" / "archivo").mkdir(parents=True)
        (ws / ".sistema" / "sesiones" / "estado").mkdir(parents=True)
        (ws / ".sistema" / "memoria").mkdir(parents=True)
        (ws / ".sistema" / "salidas").mkdir(parents=True)
        (ws / ".sistema" / "media").mkdir(parents=True)
        (ws / ".sistema" / "oneshot").mkdir(parents=True)
        (ws / ".sistema" / "chromium").mkdir(parents=True)
        (ws / ".sistema" / "puntos" / "demo" / "refs" / "heads").mkdir(parents=True)
        (ws / ".sistema" / "puntos" / "demo" / "refs" / "heads" / "puntos").write_text("deadbeef\n", encoding="utf-8")
        (ws / ".sistema" / "puntos" / "demo" / "HEAD").write_text("ref: refs/heads/puntos\n", encoding="utf-8")
        (ws / ".sistema" / "historial.jsonl").write_text('{"role":"user","content":"legacy"}\n', encoding="utf-8")

        (ws / ".sistema" / "sesiones" / "index.json").write_text(
            json.dumps({
                "sessions": [
                    {"id": "s_1", "project_id": "workspace", "project_path": "/workspace/proyecto"},
                    {"id": "s_2", "project_id": "myrepo", "project_path": "/proyectos/myrepo"},
                ]
            }),
            encoding="utf-8",
        )
        (ws / ".sistema" / "sesiones" / "s_1.jsonl").write_text(
            json.dumps({
                "role": "user",
                "content": "[Archivo adjunto guardado sin procesar en: adjuntos/shot.png]\nCheck /workspace/.recamara/cdp.py",
            }) + "\n",
            encoding="utf-8",
        )
        (ws / ".sistema" / "memoria" / "s_1.jsonl").write_text(
            json.dumps({"role": "tool", "content": "See /workspace/.sistema/salidas/bash-1.log"}) + "\n",
            encoding="utf-8",
        )

        cfg.mkdir(parents=True)
        models = cfg / "models.json"
        models.write_text(
            json.dumps({
                "active_id": "default",
                "oneshot_profile_id": "flash",
                "oneshot_model": "gpt-mini",
                "models": [{"id": "default", "name": "Por defecto", "base_url": "http://localhost/v1", "model": "m1"}],
            }),
            encoding="utf-8",
        )
        models.chmod(0o600)
        return ws, cfg

    def test_dry_run_makes_no_changes_and_real_run_is_idempotent(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            ws, cfg = self._build_v1_fixture(root)

            # Dry run leaves everything untouched
            dry_ws = migrate_workspace(ws, dry_run=True)
            dry_cfg = migrate_config(cfg, dry_run=True)
            self.assertTrue(len(dry_ws) > 0)
            self.assertTrue(len(dry_cfg) > 0)
            self.assertTrue((ws / ".sistema").is_dir())
            self.assertFalse((ws / ".diablet").exists())

            # Real run migrates everything
            migrate_workspace(ws, dry_run=False)
            migrate_config(cfg, dry_run=False)

            self.assertFalse((ws / "proyecto").exists())
            self.assertFalse((ws / "adjuntos").exists())
            self.assertFalse((ws / ".recamara").exists())
            self.assertFalse((ws / ".sistema").exists())

            self.assertEqual((ws / "work" / "app.py").read_text(encoding="utf-8"), "print('hi')\n")
            self.assertTrue((ws / "uploads" / "shot.png").is_file())
            self.assertTrue((ws / ".toolbox" / "cdp.py").is_file())
            self.assertTrue((ws / ".toolbox" / "commands" / "lab.md").is_file())
            self.assertIn("/workspace/.toolbox/cdp.py", (ws / ".toolbox" / "INDEX.md").read_text(encoding="utf-8"))
            self.assertIn("/workspace/.toolbox/purple-lab/id_ed25519", (ws / ".toolbox" / "purple-lab" / "ssh_config").read_text(encoding="utf-8"))
            # Private keys must never be rewritten
            self.assertIn(".recamara", (ws / ".toolbox" / "purple-lab" / "id_ed25519").read_text(encoding="utf-8"))
            self.assertEqual((ws / ".toolbox" / "purple-lab" / "id_ed25519").stat().st_mode & 0o777, 0o600)

            idx = json.loads((ws / ".diablet" / "sessions" / "index.json").read_text(encoding="utf-8"))
            self.assertEqual(idx["sessions"][0]["project_path"], "/workspace/work")
            self.assertEqual(idx["sessions"][1]["project_path"], "/projects/myrepo")

            s1 = (ws / ".diablet" / "sessions" / "s_1.jsonl").read_text(encoding="utf-8")
            self.assertIn("[Uploaded file saved raw at: uploads/shot.png]", s1)
            self.assertIn("/workspace/.toolbox/cdp.py", s1)

            m1 = (ws / ".diablet" / "memory" / "s_1.jsonl").read_text(encoding="utf-8")
            self.assertIn("/workspace/.diablet/outputs/bash-1.log", m1)

            self.assertTrue((ws / ".diablet" / "sessions" / "archive").is_dir())
            self.assertTrue((ws / ".diablet" / "sessions" / "state").is_dir())
            self.assertTrue((ws / ".diablet" / "scouts").is_dir())
            self.assertTrue((ws / ".diablet" / "history.jsonl").is_file())
            self.assertEqual((ws / ".diablet" / "checkpoints" / "demo" / "HEAD").read_text(encoding="utf-8"), "ref: refs/heads/checkpoints\n")
            self.assertTrue((ws / ".diablet" / "checkpoints" / "demo" / "refs" / "heads" / "checkpoints").is_file())

            models = json.loads((cfg / "models.json").read_text(encoding="utf-8"))
            self.assertNotIn("oneshot_profile_id", models)
            self.assertNotIn("oneshot_model", models)
            self.assertEqual(models["scout_profile_id"], "flash")
            self.assertEqual(models["scout_model"], "gpt-mini")
            self.assertEqual(models["models"][0]["name"], "Default")
            self.assertEqual((cfg / "models.json").stat().st_mode & 0o777, 0o600)

            # Second run is a complete no-op
            self.assertEqual(migrate_workspace(ws, dry_run=False), [])
            self.assertEqual(migrate_config(cfg, dry_run=False), [])


if __name__ == "__main__":
    unittest.main()
