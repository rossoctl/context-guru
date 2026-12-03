"""Tests of the shared login-service module. They use a temporary HOME and a fake `subprocess.run`, so
nothing here starts a real service. The cases come from the Pi tests of the same code
(pi-package/scripts/test_pi_plugin.py), which still run it through pi_plugin."""
import os
from pathlib import Path
import plistlib
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import cg_service as service  # noqa: E402

MARKER = "# Managed by a test."
PI_LABEL = "io.rossoctl.context-guru-pi"
OPENCODE_LABEL = "dev.context-guru.opencode"


class Sandbox(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        root = Path(self.tmp.name)
        env = mock.patch.dict(os.environ, {"HOME": str(root), "XDG_CONFIG_HOME": str(root / "config")})
        env.start()
        self.addCleanup(env.stop)
        self.state = root / "state"
        self.state.mkdir()
        self.calls = []
        # Each command's answers in order, as (exit code, stderr); the last one repeats.
        self.answers = {"print": [(113, b"")]}

        def run(cmd, **kwargs):
            self.calls.append(cmd)
            answers = self.answers.get(cmd[1] if cmd[0] == "launchctl" else cmd[2], [(0, b"")])
            code, err = answers.pop(0) if len(answers) > 1 else answers[0]
            if code and kwargs.get("check"):
                raise subprocess.CalledProcessError(code, cmd, b"", err)
            return subprocess.CompletedProcess(cmd, code, b"", err)
        for patch in (mock.patch.object(service.subprocess, "run", side_effect=run),
                      mock.patch.object(service.time, "sleep")):
            patch.start()
            self.addCleanup(patch.stop)

    def make(self, kind="launchd", label=PI_LABEL, unit_name="context-guru-pi"):
        return service.Service(label, self.state, self.state / "proxy.log", unit_name=unit_name, marker=MARKER,
                               description="context-guru for a test", kind=lambda: kind)

    def verbs(self):
        return [c[1] if c[0] == "launchctl" else " ".join(c[2:4]) for c in self.calls]

    def write_plist(self, svc, managed=True):
        plist = svc.launchd_plist()
        plist.parent.mkdir(parents=True, exist_ok=True)
        with open(plist, "wb") as handle:
            plistlib.dump({"Label": svc.label, "ContextGuruManaged": managed}, handle)
        return plist

    def write_unit(self, svc, text=None):
        unit = svc.systemd_unit()
        unit.parent.mkdir(parents=True, exist_ok=True)
        unit.write_text(text if text is not None else MARKER + "\n[Service]\n")
        return unit


class Start(Sandbox):
    def test_launchd_start_loads_the_plist_once_and_does_not_kickstart_it(self):
        svc = self.make()
        self.assertTrue(svc.start("/bin/proxy", ["--listen", "127.0.0.1:8800"]))
        self.assertEqual(self.verbs(), ["bootout", "print", "bootstrap"])
        self.assertEqual(self.calls[1], ["launchctl", "print", f"gui/{os.getuid()}/{PI_LABEL}"])
        with open(svc.launchd_plist(), "rb") as handle:
            job = plistlib.load(handle)
        self.assertEqual(job["ProgramArguments"], ["/bin/proxy", "--listen", "127.0.0.1:8800"])
        self.assertEqual((job["Label"], job["ContextGuruManaged"], job["RunAtLoad"], job["KeepAlive"]),
                         (PI_LABEL, True, True, True))
        self.assertNotIn("EnvironmentVariables", job)

    def test_launchd_start_waits_until_bootout_has_removed_the_job(self):
        self.answers["print"] = [(0, b""), (0, b""), (113, b"")]
        self.assertTrue(self.make().start("/bin/proxy", []))
        self.assertEqual(self.verbs(), ["bootout", "print", "print", "print", "bootstrap"])

    def test_launchd_start_retries_a_bootstrap_that_fails_with_error_5(self):
        self.answers["bootstrap"] = [(5, b"Bootstrap failed: 5: Input/output error\n"), (0, b"")]
        self.assertTrue(self.make().start("/bin/proxy", []))
        self.assertEqual(self.verbs(), ["bootout", "print", "bootstrap", "bootstrap"])

    def test_launchd_start_that_fails_writes_launchctls_error_to_the_log(self):
        self.answers["bootstrap"] = [(5, b"Bootstrap failed: 5: Input/output error\n")]
        self.assertFalse(self.make().start("/bin/proxy", []))
        self.assertEqual(self.verbs().count("bootstrap"), 3)
        self.assertIn("context-guru-pi: launchctl bootstrap failed (exit 5): Bootstrap failed: 5: Input/output error",
                      (self.state / "proxy.log").read_text())

    def test_launchd_start_does_not_retry_another_bootstrap_error(self):
        self.answers["bootstrap"] = [(113, b"Bootstrap failed: 113\n")]
        self.assertFalse(self.make().start("/bin/proxy", []))
        self.assertEqual(self.verbs().count("bootstrap"), 1)

    def test_systemd_start_enables_and_restarts_once_without_a_second_start(self):
        self.assertTrue(self.make("systemd").start("/bin/proxy", []))
        self.assertEqual(self.verbs(), ["daemon-reload", "enable context-guru-pi.service",
                                        "restart context-guru-pi.service"])

    def test_systemd_start_that_fails_writes_systemctls_error_to_the_log(self):
        self.answers["restart"] = [(1, b"Job failed.\n")]
        self.assertFalse(self.make("systemd").start("/bin/proxy", []))
        self.assertIn("systemctl restart failed (exit 1): Job failed.", (self.state / "proxy.log").read_text())

    def test_a_log_that_cannot_be_written_still_gives_a_failed_start_not_a_crash(self):
        self.answers["bootstrap"] = [(113, b"no\n")]
        (self.state / "proxy.log").mkdir(parents=True)  # opening it to append fails
        self.assertFalse(self.make().start("/bin/proxy", []))

    def test_the_unit_carries_the_arguments_literally(self):
        svc = self.make("systemd")
        self.assertTrue(svc.start("/bin/proxy", ["--anthropic-upstream", "https://gw.example/team%b$x"]))
        unit = svc.systemd_unit().read_text()
        self.assertTrue(unit.startswith(MARKER + "\n[Unit]\nDescription=context-guru for a test\n"))
        self.assertIn('"--anthropic-upstream" "https://gw.example/team%%b$$x"', unit)
        self.assertIn(f'StandardOutput="append:{self.state / "proxy.log"}"', unit)

    def test_systemd_quoting_keeps_percent_and_dollar_literal(self):
        self.assertEqual(service._systemd_quote('https://gw.example/team%b/$HOME"\\'),
                         '"https://gw.example/team%%b/$$HOME\\"\\\\"')
        # Only Exec lines expand `$`; other settings resolve `%` specifiers alone.
        self.assertEqual(service._systemd_quote("append:/a%h/$x", exec_line=False), '"append:/a%%h/$x"')

    def test_the_environment_reaches_the_plist_and_the_unit(self):
        launchd = self.make()
        launchd.start("/bin/proxy", [], {"B": "2", "A": "1"})
        with open(launchd.launchd_plist(), "rb") as handle:
            self.assertEqual(plistlib.load(handle)["EnvironmentVariables"], {"A": "1", "B": "2"})
        systemd = self.make("systemd")
        systemd.start("/bin/proxy", [], {"B": "2%", "A": "1", "C": "x$y"})
        self.assertIn('Environment="A=1"\nEnvironment="B=2%%"\nEnvironment="C=x$y"\n', systemd.systemd_unit().read_text())

    def test_a_file_we_do_not_own_is_not_overwritten(self):
        svc = self.make()
        plist = self.write_plist(svc, managed=False)
        before = plist.read_bytes()
        self.assertFalse(svc.start("/bin/proxy", []))
        self.assertEqual((plist.read_bytes(), self.calls), (before, []))
        unit = self.write_unit(self.make("systemd"), "[Service]\nforeign\n")
        self.assertFalse(self.make("systemd").start("/bin/proxy", []))
        self.assertEqual((unit.read_text(), self.calls), ("[Service]\nforeign\n", []))

    def test_an_unsupported_platform_starts_nothing(self):
        self.assertFalse(self.make(None).start("/bin/proxy", []))
        self.assertEqual(self.calls, [])


class Restart(Sandbox):
    def test_launchd_kickstarts_our_label(self):
        svc = self.make()
        self.write_plist(svc)
        self.answers["kickstart"] = [(0, b"")]
        self.assertEqual(svc.restart(), "restarted")
        self.assertEqual(self.calls, [["launchctl", "kickstart", "-k", f"gui/{os.getuid()}/{PI_LABEL}"]])

    def test_launchd_bootstraps_a_plist_that_is_not_loaded(self):
        svc = self.make()
        plist = self.write_plist(svc)
        self.answers["kickstart"] = [(113, b"")]
        self.assertEqual(svc.restart(), "restarted")
        self.assertEqual(self.verbs(), ["kickstart", "print", "bootstrap"])
        self.assertEqual(self.calls[2], ["launchctl", "bootstrap", f"gui/{os.getuid()}", str(plist)])

    def test_a_failed_bootstrap_at_restart_writes_launchctls_error_to_the_log(self):
        svc = self.make()
        self.write_plist(svc)
        self.answers["kickstart"] = [(113, b"")]
        self.answers["bootstrap"] = [(113, b"launchctl said no\n")]
        self.assertEqual(svc.restart(), "failed")
        self.assertIn("launchctl bootstrap failed (exit 113): launchctl said no", (self.state / "proxy.log").read_text())

    def test_systemd_restarts_our_unit(self):
        svc = self.make("systemd")
        self.write_unit(svc)
        self.assertEqual(svc.restart(), "restarted")
        self.assertEqual(self.calls, [["systemctl", "--user", "restart", "context-guru-pi.service"]])

    def test_a_file_we_do_not_own_is_left_alone(self):
        self.write_plist(self.make(), managed=False)
        self.assertEqual(self.make().restart(), "not_owned")
        self.write_unit(self.make("systemd"), "[Service]\nforeign\n")
        self.assertEqual(self.make("systemd").restart(), "not_owned")
        self.assertEqual(self.calls, [])

    def test_no_service_file_means_no_restart(self):
        self.assertEqual(self.make().restart(), "no_service")
        self.assertEqual(self.make("systemd").restart(), "no_service")
        self.assertEqual(self.calls, [])

    def test_an_unsupported_platform_restarts_nothing(self):
        self.assertEqual(self.make(None).restart(), "unsupported")
        self.assertEqual(self.calls, [])

    def test_a_failed_systemctl_restart_gives_failed_and_logs_it(self):
        svc = self.make("systemd")
        self.write_unit(svc)
        self.answers["restart"] = [(1, b"Job failed.\n")]
        self.assertEqual(svc.restart(), "failed")
        self.assertIn("systemctl restart failed (exit 1): Job failed.", (self.state / "proxy.log").read_text())


class Stop(Sandbox):
    def test_a_hung_launchctl_print_does_not_block_stop(self):
        svc = self.make()
        plist = self.write_plist(svc)

        def run(cmd, **kwargs):
            if cmd[:2] == ["launchctl", "print"]:
                self.assertIsNotNone(kwargs.get("timeout"))
                raise subprocess.TimeoutExpired(cmd, kwargs["timeout"])
            return subprocess.CompletedProcess(cmd, 0, b"", b"")
        with mock.patch.object(service.subprocess, "run", side_effect=run):
            self.assertEqual(svc.stop(), "stopped")
        self.assertFalse(plist.exists())

    def test_launchd_stop_waits_until_the_job_is_gone_before_it_returns(self):
        svc = self.make()
        plist = self.write_plist(svc)
        self.answers["print"] = [(0, b""), (113, b"")]
        self.assertEqual(svc.stop(), "stopped")
        self.assertEqual(self.verbs(), ["bootout", "print", "print"])
        self.assertFalse(plist.exists())

    def test_systemd_stop_disables_and_removes_our_unit(self):
        svc = self.make("systemd")
        unit = self.write_unit(svc)
        self.assertEqual(svc.stop(), "stopped")
        self.assertEqual(self.verbs(), ["disable --now", "daemon-reload"])
        self.assertFalse(unit.exists())

    def test_a_file_we_do_not_own_is_kept(self):
        plist = self.write_plist(self.make(), managed=False)
        self.assertEqual(self.make().stop(), "not_owned")
        unit = self.write_unit(self.make("systemd"), "[Service]\nforeign\n")
        self.assertEqual(self.make("systemd").stop(), "not_owned")
        self.assertTrue(plist.exists() and unit.exists())
        self.assertEqual(self.calls, [])

    def test_nothing_installed_is_gone(self):
        self.assertEqual(self.make().stop(), "gone")


class Questions(Sandbox):
    def test_installed_and_owned_follow_the_file_of_this_platform(self):
        svc = self.make()
        self.assertEqual((svc.installed(), svc.owned()), (False, False))
        self.write_plist(svc, managed=False)
        self.assertEqual((svc.installed(), svc.owned()), (True, False))
        self.write_plist(svc)
        self.assertEqual((svc.installed(), svc.owned()), (True, True))

    def test_a_unit_is_ours_only_with_the_marker(self):
        svc = self.make("systemd")
        self.write_unit(svc, "[Service]\nforeign\n")
        self.assertEqual((svc.installed(), svc.owned()), (True, False))
        self.write_unit(svc)
        self.assertEqual((svc.installed(), svc.owned()), (True, True))

    def test_an_unsupported_platform_has_nothing_installed(self):
        svc = self.make(None)
        self.write_plist(svc)
        self.assertEqual((svc.installed(), svc.owned()), (False, False))

    def test_unit_name_defaults_to_the_label(self):
        svc = service.Service(OPENCODE_LABEL, self.state, self.state / "proxy.log", marker=MARKER,
                              description="d", kind=lambda: "systemd")
        self.assertEqual(svc.systemd_unit().name, f"{OPENCODE_LABEL}.service")

    def test_two_labels_never_share_a_file_or_a_command(self):
        pi = self.make()
        opencode = self.make(label=OPENCODE_LABEL, unit_name=OPENCODE_LABEL)
        self.write_plist(pi)
        self.assertEqual((pi.installed(), opencode.installed()), (True, False))
        self.assertEqual(opencode.stop(), "gone")
        self.assertTrue(pi.launchd_plist().exists())
        self.assertNotEqual(pi.systemd_unit(), opencode.systemd_unit())


if __name__ == "__main__":
    unittest.main()
