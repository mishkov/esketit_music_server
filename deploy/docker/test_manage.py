import contextlib
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from manage import Deployment, DeploymentError, caddyfile, public_address, release_image


class ImageBuildTests(unittest.TestCase):
    @patch("manage.run")
    def test_missing_buildx_reports_package_to_install(self, run):
        run.side_effect = subprocess.CalledProcessError(1, ["docker", "buildx", "version"])
        with self.assertRaisesRegex(DeploymentError, "sudo apt install -y docker-buildx"):
            release_image("latest", build=True)
        run.assert_called_once_with(["docker", "buildx", "version"],
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    @patch("manage.run")
    def test_source_build_loads_image_and_preserves_step_output(self, run):
        image = release_image("latest", build=True)
        version_check, build = run.call_args_list
        self.assertEqual(version_check.args[0], ["docker", "buildx", "version"])
        command = build.args[0]
        self.assertEqual(command[:4], ["docker", "buildx", "build", "--load"])
        self.assertIn("--progress=plain", command)
        self.assertEqual(command[command.index("-t") + 1], image)


class DeploymentTests(unittest.TestCase):
    def setUp(self):
        directory = self.enterContext(tempfile.TemporaryDirectory())
        self.deployment = Deployment(Path(directory))
        self.deployment.state = {
            "address": "music.example.com",
            "image": "old",
            "previous": None,
            "pending": None,
            "admin_ready": True,
        }
        self.deployment.save()
        self.events = []

        def mock_backup():
            self.events.append(("backup",))
            return "tracks_db.sqlite"

        def mock_start(image):
            saved = json.loads(self.deployment.state_path.read_text())
            self.events.append(("start", image, saved["pending"]))

        self.enterContext(patch("manage.ensure_image"))
        self.enterContext(patch.object(self.deployment, "compose",
                                       side_effect=lambda *args: self.events.append(args)))
        self.enterContext(patch.object(self.deployment, "backup", side_effect=mock_backup))
        self.enterContext(patch.object(self.deployment, "start_api", side_effect=mock_start))
        self.wait = self.enterContext(patch.object(self.deployment, "wait"))
        self.enterContext(contextlib.redirect_stdout(io.StringIO()))
        self.enterContext(contextlib.redirect_stderr(io.StringIO()))

    def test_backup_is_recorded_before_candidate_start(self):
        self.deployment.change_release("new")
        snapshot = {"image": "new", "backup": "tracks_db.sqlite"}
        self.assertEqual(self.events, [("stop", "api"), ("backup",), ("start", "new", snapshot)])
        self.wait.assert_called_once_with(public=True)
        self.assertEqual(self.deployment.state["image"], "new")
        self.assertIsNone(self.deployment.state["pending"])
        self.assertEqual(self.deployment.state["previous"],
                         {"image": "old", "backup": "tracks_db.sqlite"})

    def test_failed_backup_restarts_current_image(self):
        self.deployment.backup.side_effect = DeploymentError("missing backup")
        with self.assertRaisesRegex(DeploymentError, "missing backup"):
            self.deployment.change_release("new")
        self.assertEqual(self.events, [("stop", "api"), ("start", "old", None)])
        self.assertIsNone(self.deployment.state["pending"])

    def test_failed_health_check_retains_snapshot_for_explicit_restore(self):
        self.wait.side_effect = DeploymentError("unhealthy HTTPS")
        with self.assertRaisesRegex(DeploymentError, "unhealthy HTTPS"):
            self.deployment.change_release("new")
        self.assertEqual(self.deployment.state["image"], "old")
        pending = self.deployment.state["pending"]
        self.assertEqual(pending, {"image": "new", "backup": "tracks_db.sqlite"})
        self.assertEqual(self.events[-1], ("start", "old", pending))

        self.deployment.backups.mkdir()
        (self.deployment.backups / pending["backup"]).touch()
        with patch.object(self.deployment, "restore") as restore:
            self.wait.side_effect = None
            self.deployment.rollback(restore_db=True)
        restore.assert_called_once_with("tracks_db.sqlite")
        self.assertIsNone(self.deployment.state["pending"])

    def test_proxy_starts_after_admin_setup(self):
        self.deployment.state["admin_ready"] = False
        with patch.object(self.deployment, "configure_admin",
                          side_effect=lambda: self.events.append(("admin",))):
            self.deployment.install("music.example.com", "latest", False)
        self.assertEqual(self.events, [("start", "old", None), ("admin",),
                                       ("up", "-d", "--no-deps", "caddy")])
        self.assertTrue(json.loads(self.deployment.state_path.read_text())["admin_ready"])

    def test_genre_network_is_opt_in_and_persists_for_later_commands(self):
        command, _ = self.deployment.compose_command("ps")
        self.assertNotIn("genre.compose.yaml", [Path(arg).name for arg in command])

        self.deployment.install("music.example.com", "latest", False, genre_network=True)
        saved = json.loads(self.deployment.state_path.read_text())
        self.assertTrue(saved["genre_network"])

        later = Deployment(self.deployment.directory)
        later.state = saved
        command, _ = later.compose_command("up", "-d", "api")
        compose_files = [Path(command[index + 1]).name
                         for index, value in enumerate(command) if value == "-f"]
        self.assertEqual(compose_files, ["compose.yaml", "genre.compose.yaml"])

    def test_invalid_admin_credentials_report_validation_error_before_starting_proxy(self):
        self.deployment.state["admin_ready"] = False
        self.deployment.save()
        self.deployment.compose.side_effect = [
            subprocess.CompletedProcess(["sqlite3"], 0, stdout="0\n"),
            subprocess.CompletedProcess(["curl"], 0, stdout='{"version":1,"markdown":"# Privacy policy"}\n200'),
            subprocess.CalledProcessError(22, ["curl"],
                                          output="password must be at least 8 characters\n"),
        ]
        with (patch("manage.sys.stdin.isatty", return_value=True),
              patch("builtins.input", side_effect=["admin@example.com", "", "agree"]),
              patch("builtins.print"),
              patch("manage.getpass.getpass", return_value="short"),
              self.assertRaisesRegex(DeploymentError, "password must be at least 8 characters")):
            self.deployment.install("music.example.com", "latest", False)
        self.assertIn("--fail-with-body", self.deployment.compose.call_args.args)
        self.assertIn("X-Privacy-Policy-Version: 1", self.deployment.compose.call_args.args)
        self.assertEqual(self.deployment.compose.call_count, 3)
        self.assertFalse(json.loads(self.deployment.state_path.read_text())["admin_ready"])

    def test_first_admin_can_default_or_override_public_privacy_contact(self):
        for entered, expected in (("", "admin@example.com"),
                                  ("privacy@example.com", "privacy@example.com")):
            with self.subTest(entered=entered):
                self.deployment.compose.side_effect = [
                    subprocess.CompletedProcess(["sqlite3"], 0, stdout="0\n"),
                    subprocess.CompletedProcess(["curl"], 0, stdout='{"version":1,"markdown":"# Privacy policy"}\n200'),
                    subprocess.CompletedProcess(["curl"], 0, stdout='{"user":{"roles":[{"name":"admin"}]}}'),
                ]
                with (patch("manage.sys.stdin.isatty", return_value=True),
                      patch("builtins.input", side_effect=["admin@example.com", entered, "agree"]) as read,
                      patch("manage.getpass.getpass", return_value="testing-password")):
                    self.deployment.configure_admin()
                self.assertIn("leave empty to use admin@example.com", read.call_args_list[1].args[0])
                request = json.loads(self.deployment.compose.call_args.kwargs["input"])
                self.assertEqual(request["privacyPolicyContactEmail"], expected)

    def test_failed_https_probe_returns_unhealthy_status(self):
        with patch.object(self.deployment, "probe", side_effect=[True, False]):
            self.assertEqual(self.deployment.status(), 1)


class AddressTests(unittest.TestCase):
    def test_ip_uses_explicit_acme_profile_and_sni(self):
        for address in ("1.1.1.1", "2606:4700:4700::1111"):
            config = caddyfile(public_address(address))
            self.assertIn(f"default_sni {address}", config)
            self.assertIn("profile shortlived", config)
            self.assertIn("reverse_proxy api:8080", config)
        self.assertNotIn("profile shortlived", caddyfile(public_address("Music.example.com")))

    def test_only_accepts_hostnames_or_public_ip_literals(self):
        for address in ("http://example.com", "example.com:8443", "127.0.0.1",
                        "192.168.1.1", "[::1]", "1.1.1.1\nrespond hi"):
            with self.subTest(address=address), self.assertRaises(DeploymentError):
                public_address(address)
