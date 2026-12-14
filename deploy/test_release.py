"""Exercise deployment ordering/failure isolation without touching a Docker host."""
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path


class ReleaseTest(unittest.TestCase):
    old_image = "ghcr.io/kenniele/imap_mcp@sha256:" + "c" * 64
    new_image = "ghcr.io/kenniele/imap_mcp@sha256:" + "b" * 64

    def run_release(self, fail="", previous_image=None, rollback_fail="", *, mode="tag"):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            release = root / "deploy/releases/test"
            release.mkdir(parents=True)
            current = root / "deploy/current"
            previous = root / "deploy/releases/old"
            if previous_image is not None:
                previous.mkdir()
                (previous / "image.digest").write_text(previous_image + "\n")
                (previous / "docker-compose.prod.yml").write_text("services: {}\n")
                current.symlink_to(previous)
            (root / ".env").write_text("MCP_SECRET_KEY=existing-encryption-key\n")
            (release / "docker-compose.prod.yml").write_text("services: {}\n")
            script_dir = release
            previous_link = root / "deploy/previous"
            if mode == "rollback":
                script_dir = root / "trusted"
                script_dir.mkdir()
                (release / "release.sh").write_text("exit 66\n")
                digest = self.new_image if fail != "foreign" else self.new_image.replace("imap_mcp", "other")
                (release / "image.digest").write_text(digest + "\n")
                if fail == "escape":
                    release.rename(root / "outside")
                    previous_link.symlink_to(root / "outside")
                elif fail == "link":
                    (release / "docker-compose.prod.yml").unlink()
                    (release / "docker-compose.prod.yml").symlink_to(previous / "docker-compose.prod.yml")
                if fail not in ("absent", "escape"):
                    previous_link.symlink_to(previous if fail == "same" else release)
            (script_dir / "release.sh").write_text(Path(__file__).with_name("release.sh").read_text())
            bin_dir = root / "bin"
            bin_dir.mkdir()
            log = root / "commands"
            docker = bin_dir / "docker"
            docker.write_text('''#!/usr/bin/env python3
import os,sys,json,signal
args=sys.argv[1:]
image=os.environ.get("MCP_IMAGE")
with open(os.environ["COMMAND_LOG"],"a") as f: f.write(json.dumps([image,args])+"\\n")
fail=os.environ["ROLLBACK_FAIL" if image==os.environ["OLD_IMAGE"] else "FAIL_STAGE"]
if args[-1]==fail or (fail=="replace" and "up" in args and args[-1]=="mail-mcp"): sys.exit(1)
if fail=="hup" and "up" in args and args[-1]=="mail-mcp":
 os.kill(os.getppid(),signal.SIGHUP)
if args[:2] == ["image","inspect"]:
 if args[2]==os.environ["OLD_IMAGE"] and fail=="missing": sys.exit(1)
 if args[2]==os.environ["NEW_IMAGE"] and os.environ["FAIL_STAGE"]=="not-cached": sys.exit(1)
 if args[2]==os.environ["NEW_IMAGE"] and "{{.Id}}" not in args: print(os.environ["OLD_IMAGE"])
 print("sha256:"+"d"*64 if "{{.Id}}" in args else os.environ["NEW_IMAGE"])
if "ps" in args and "-q" in args: print("mail-container")
if args[0]=="inspect": print("sha256:"+("e" if fail=="wrong-image" else "d")*64)
if "json" in args:
 print(json.dumps({"services":{"mail-mcp":{"image":image,"ports":[{"published":"18080"}],"environment":{"MCP_PUBLIC_URL":"https://imap-mcp.example/mcp"}}}}))
''')
            curl = bin_dir / "curl"
            curl.write_text('''#!/usr/bin/env python3
import os,sys,json
url=sys.argv[-1]
image=os.environ["MCP_IMAGE"]
with open(os.environ["COMMAND_LOG"],"a") as f: f.write(json.dumps([image,["curl",url]])+"\\n")
fail=os.environ["ROLLBACK_FAIL" if image==os.environ["OLD_IMAGE"] else "FAIL_STAGE"]
if fail=="ready" and url.endswith("/ready"): sys.exit(22)
if fail=="oauth" and "authorization-server" in url and "--proto" in sys.argv:
 print(json.dumps({"issuer":"https://wrong.example","code_challenge_methods_supported":["S256"]}))
 sys.exit(0)
if fail=="https" and url.endswith("/mcp") and "--proto" in sys.argv and "%{http_code}" in sys.argv:
 print("503",end="")
 sys.exit(0)
if "authorization-server" in url: print(json.dumps({"issuer":"https://imap-mcp.example","code_challenge_methods_supported":["S256"]}))
elif "protected-resource" in url: print(json.dumps({"resource":"https://imap-mcp.example/mcp","scopes_supported":["mail.read"]}))
elif "%{http_code}" in sys.argv: print("401",end="")
''')
            flock = bin_dir / "flock"
            flock.write_text("#!/usr/bin/env bash\nexit 0\n")
            link = bin_dir / "ln"
            link.write_text('''#!/usr/bin/env bash
/bin/ln "$@" || exit 1
if [[ "$FAIL_STAGE" == "publish-hup" && "$3" == */current ]]; then
  kill -HUP "$PPID"
fi
''')
            for program in (docker, curl, flock, link):
                program.chmod(0o700)
            env = {
                **os.environ,
                "PATH": str(bin_dir) + os.pathsep + os.environ["PATH"],
                "COMMAND_LOG": str(log),
                "FAIL_STAGE": fail,
                "ROLLBACK_FAIL": rollback_fail,
                "OLD_IMAGE": self.old_image,
                "NEW_IMAGE": self.new_image,
            }
            env.pop("MCP_IMAGE", None)
            if "oauth" in (fail, rollback_fail):
                env["PYTHONOPTIMIZE"] = "1"
            image = "ghcr.io/kenniele/imap_mcp:" + "a" * 40
            if mode == "digest":
                image = self.new_image
            elif mode == "rollback":
                image = "--rollback"
            command = ["bash", str(script_dir / "release.sh"), str(root), image]
            if fail == "hup":
                with subprocess.Popen(command, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as result:
                    result.stdout.close()
                    result.wait(timeout=20)
                self.assertIn("Previous application restored", (release / "rollback.log").read_text())
            else:
                result = subprocess.run(command, env=env, capture_output=True, text=True)
            commands = [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []
            if previous_image is not None:
                self.assertEqual((previous / "image.digest").read_text().strip(), previous_image)
            if mode == "rollback":
                if result.returncode == 0:
                    self.assertEqual(previous_link.resolve(), previous.resolve())
                elif fail in ("ready", "replace", "https", "wrong-image"):
                    self.assertEqual(previous_link.resolve(), release.resolve())
                for _, command in commands:
                    self.assertFalse(set(command) & {"pull", "run", "migrate", "postgres", "down", "build"})
            elif result.returncode:
                self.assertFalse((release / "image.digest").exists())
            else:
                self.assertEqual((release / "image.digest").read_text().strip(), self.new_image)
                if previous_image is None:
                    self.assertFalse(previous_link.is_symlink())
                else:
                    self.assertEqual(previous_link.resolve(), previous.resolve())
            return result, commands, current.resolve().name if current.is_symlink() else None

    def test_migrate_before_app_and_preserve_other_services(self):
        result, commands, current = self.run_release()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(current, "test")
        check = next(i for i, (_, c) in enumerate(commands) if c[-1] == "check-config")
        migrate = next(i for i, (_, c) in enumerate(commands) if c[-1] == "migrate")
        start = next(i for i, (_, c) in enumerate(commands) if "up" in c and c[-1] == "mail-mcp")
        self.assertLess(check, migrate)
        self.assertLess(migrate, start)
        for _, command in commands:
            if command[0] == "compose":
                self.assertIn("imap_mcp", command)
            self.assertFalse(set(command) & {"down", "--remove-orphans", "caddy", "fitlog-caddy"})

    def test_failed_preflight_or_migration_does_not_replace_app(self):
        for stage in ("check-config", "migrate"):
            with self.subTest(stage=stage):
                result, commands, current = self.run_release(stage, self.old_image)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(current, "old")
                self.assertFalse(any("up" in c and c[-1] == "mail-mcp" for _, c in commands))

    def test_failed_release_restores_only_previous_app_and_verifies_it(self):
        for stage in ("replace", "ready", "https", "oauth"):
            with self.subTest(stage=stage):
                result, commands, current = self.run_release(stage, self.old_image)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(current, "old")
                starts = [(image, c) for image, c in commands if "up" in c and c[-1] == "mail-mcp"]
                self.assertEqual([image for image, _ in starts], [self.new_image, self.old_image])
                rollback = starts[-1][1]
                self.assertTrue(rollback[rollback.index("-f") + 1].endswith("/old/docker-compose.prod.yml"))
                self.assertIn("--no-deps", rollback)
                self.assertEqual(rollback[rollback.index("--pull") + 1], "never")
                self.assertEqual(sum(c[-1] == "migrate" for _, c in commands), 1)
                self.assertEqual(sum("up" in c and c[-1] == "postgres" for _, c in commands), 1)
                checks = [c[1] for image, c in commands if image == self.old_image and c[0] == "curl"]
                self.assertIn("http://127.0.0.1:18080/ready", checks)
                self.assertIn("https://imap-mcp.example/mcp", checks)
                self.assertIn("Previous application restored", result.stderr)

    def test_rollback_failure_is_explicit(self):
        for stage in ("replace", "ready", "https", "oauth", "wrong-image"):
            with self.subTest(stage=stage):
                result, _, current = self.run_release("ready", self.old_image, stage)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(current, "old")
                self.assertIn("Application rollback failed", result.stderr)
                self.assertNotIn("Previous application restored", result.stderr)

    def test_disconnect_during_replacement_does_not_interrupt_rollback(self):
        result, commands, current = self.run_release("hup", self.old_image)
        self.assertEqual(current, "old")
        starts = [image for image, c in commands if "up" in c and c[-1] == "mail-mcp"]
        self.assertEqual(starts, [self.new_image, self.old_image])
        self.assertEqual(result.returncode, 129)

    def test_disconnect_during_promotion_keeps_published_app(self):
        result, commands, current = self.run_release("publish-hup", self.old_image)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(current, "test")
        starts = [image for image, c in commands if "up" in c and c[-1] == "mail-mcp"]
        self.assertEqual(starts, [self.new_image])

    def test_first_release_failure_has_no_rollback_target(self):
        result, commands, current = self.run_release("ready")
        self.assertNotEqual(result.returncode, 0)
        self.assertIsNone(current)
        self.assertEqual(sum("up" in c and c[-1] == "mail-mcp" for _, c in commands), 1)
        self.assertIn("No previous release", result.stderr)

    def test_bad_rollback_target_blocks_migration(self):
        for image, failure in (("ghcr.io/kenniele/imap_mcp:latest", ""), (self.old_image, "missing")):
            with self.subTest(image=image):
                result, commands, current = self.run_release(failure, image)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(current, "old")
                self.assertFalse(any("migrate" in c or "up" in c for _, c in commands))

    def test_successful_upgrade_records_previous(self):
        result, _, current = self.run_release(previous_image=self.old_image)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(current, "test")

    def test_digest_deployment_uses_requested_digest_when_image_has_multiple(self):
        result, commands, current = self.run_release(mode="digest")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(current, "test")
        self.assertEqual([image for image, c in commands if "up" in c and c[-1] == "mail-mcp"], [self.new_image])

    def test_manual_rollback_only_starts_local_target_and_swaps_links(self):
        result, commands, current = self.run_release(previous_image=self.old_image, mode="rollback")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(current, "test")
        starts = [(image, c) for image, c in commands if "up" in c]
        self.assertEqual([image for image, _ in starts], [self.new_image])
        command = starts[0][1]
        self.assertTrue(command[command.index("-f") + 1].endswith("/test/docker-compose.prod.yml"))
        self.assertIn("--no-deps", command)
        self.assertIn("--no-build", command)
        self.assertEqual(command[command.index("--pull") + 1], "never")
        checks = [c[1] for _, c in commands if c[0] == "curl"]
        self.assertIn("http://127.0.0.1:18080/ready", checks)
        self.assertIn("https://imap-mcp.example/mcp", checks)

    def test_failed_manual_rollback_restores_current(self):
        for stage in ("replace", "ready", "https", "wrong-image"):
            with self.subTest(stage=stage):
                result, commands, current = self.run_release(stage, self.old_image, mode="rollback")
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(current, "old")
                self.assertEqual([image for image, c in commands if "up" in c], [self.new_image, self.old_image])
                self.assertIn("Previous application restored", result.stderr)

    def test_manual_rollback_rejects_missing_or_invalid_local_release(self):
        for stage in ("absent", "escape", "foreign", "link", "same", "not-cached", "no-current"):
            with self.subTest(stage=stage):
                existing = None if stage == "no-current" else self.old_image
                result, commands, current = self.run_release(stage, existing, mode="rollback")
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(current, "old" if existing else None)
                self.assertFalse(any("up" in c for _, c in commands))


if __name__ == "__main__":
    unittest.main()
