"""Exercise installer and audit commands without starting containers."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from eval import suite_sota


ROOT = Path(__file__).resolve().parents[1]


class IsolationTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.env = {"PATH": f"{self.root}:/usr/bin:/bin", "HOME": str(self.root / "home"),
                    "DOCKER_HOST": "unix:///nonexistent"}
        shutil.copy(ROOT / "install.sh", self.root)
        shutil.copy(ROOT / ".env.example", self.root / ".env")
        # Record the exact command and selected mount paths at the Docker CLI boundary.
        docker = self.root / "docker"
        docker.write_text("""#!/bin/bash
echo "$*" | tr '\\n' ' ' >> calls
echo >> calls
case "$*" in
  'compose version') exit 0 ;;
  'compose up '*) printf '%s\\n' "$WORKSPACE_HOST_DIR" "$CONFIG_HOST_DIR" "$PROJECTS_HOST_DIR" > mounts ;;
  *' id -u agent'|*' id -g agent') echo 1234 ;;
  *' sh -c '*)
    # Run the actual permission checks against temporary paths.
    script="${!#}"
    script="${script//\\/config\\//.\\/config\\/}"
    script="${script//\\/workspace\\//.\\/workspace\\/}"
    script="${script//\\/run\\//.\\/run\\/}"
    /bin/sh -c "$script" ;;
  *' python3 '*) cat >/dev/null; echo '12|' ;;
  *' test -S '*) exit 0 ;;
  *' --noproxy '*) exit 1 ;;
  *'/api/models') echo 401 ;;
  *' curl '*) echo 403 ;;
  *' awk '*) echo 1 ;;
  *) exit 1 ;;
esac
""")
        docker.chmod(0o755)
        (self.root / "curl").symlink_to("/bin/true")

    def run_script(self, *args, **env):
        return subprocess.run(["bash", *args], cwd=self.root, env={**self.env, **env},
                              text=True, capture_output=True, timeout=10)

    def test_validate_exported_mounts_before_start(self):
        (self.root / "alias").symlink_to(self.root / "config")
        for key, path in [("WORKSPACE_HOST_DIR", self.env["HOME"]),
                          ("CONFIG_HOST_DIR", "./workspace/private"),
                          ("PROJECTS_HOST_DIR", "./alias")]:
            with self.subTest(key=key):
                result = self.run_script("install.sh", **{key: path})
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse((self.root / "mounts").exists())
                self.assertFalse((self.root / "workspace").exists())

    def test_flags_then_shell_then_dotenv(self):
        result = self.run_script("install.sh", "--workspace", "new work",
                                 WORKSPACE_HOST_DIR=self.env["HOME"], CONFIG_HOST_DIR="./data/../private")
        self.assertEqual(result.returncode, 0, result.stderr)
        paths = [self.root / name for name in ("new work", "private", "projects")]
        self.assertEqual((self.root / "mounts").read_text().splitlines(), list(map(str, paths)))
        self.assertTrue(all(path.is_dir() for path in paths))
        self.assertTrue((paths[0] / ".toolbox/commands/help.md").is_file())
        self.assertIn(f"WORKSPACE_HOST_DIR={paths[0]}", (self.root / ".env").read_text())

    def assert_clean_exec(self, args):
        options = args[:args.index("diablet")]
        for name in ("API_KEY", "DIABLET_AUTH_TOKEN", "PHOENIX_URL", "PHOENIX_PROJECT"):
            self.assertIn(("-e", name + "="), list(zip(options, options[1:])))

    def test_audit_clears_secrets_on_every_agent_exec(self):
        result = self.run_script(ROOT / "scripts/verify_isolation.sh")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        commands = (self.root / "calls").read_text().splitlines()
        probes = [line.split() for line in commands if " -u 1234:1234 " in line]
        self.assertEqual(len(probes), 10)
        for args in probes:
            self.assert_clean_exec(args)
        self.assertTrue(any("/config/lab-seed/models.json" in cmd for cmd in commands))

    def test_audit_fails_if_seed_is_readable(self):
        seed = self.root / "config/lab-seed/models.json"
        seed.parent.mkdir(parents=True)
        seed.write_text("{}")
        result = self.run_script(ROOT / "scripts/verify_isolation.sh")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("[FAIL] Could not confirm agent isolation", result.stdout)

    def test_verifier_clears_secrets_before_env(self):
        with patch.dict(os.environ, {"DIABLET_EVAL_CONTAINER": "diablet"}, clear=True), \
                patch.object(suite_sota, "_container_agent_uid_gid", return_value="1234:1234"), \
                patch.object(suite_sota, "_run") as run:
            suite_sota._run_untrusted(["python3", "-"], "test", "unused")
        self.assert_clean_exec(run.call_args.args[0])

    @unittest.skipUnless(shutil.which("docker"), "requires Compose CLI only")
    def test_lab_seed_is_behind_root_only_parent(self):
        # Use the real Compose parser with a dummy socket and no local .env.
        config = subprocess.check_output(
            [shutil.which("docker"), "compose", "--env-file", ROOT / ".env.example",
             "-f", ROOT / "docker-compose.lab.yml", "config", "--format", "json"],
            env=self.env, cwd=self.root, text=True)
        lab = json.loads(config)["services"]["diablet-lab"]
        seed, = [v for v in lab["volumes"] if v["source"].endswith("/eval/.lab/seed")]
        self.assertEqual(seed["target"], "/config/lab-seed")
        self.assertTrue(seed["read_only"])
        entry = lab["entrypoint"][-1]
        self.assertLess(entry.index("chmod 700 /config"), entry.index("exec /app/start.sh"))
