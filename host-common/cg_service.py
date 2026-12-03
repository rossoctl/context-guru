"""One user service for a host plugin's proxy: a LaunchAgent on macOS, a `systemd --user` unit on Linux.

Pi uses this class to run its own proxy; OpenCode will. Each passes its own label, state folder and
log file, so the two services never share a name, a file or a port. The class only installs, starts,
restarts and stops the service. It knows nothing about ports or health checks: the caller waits for the
proxy after `start` returns.

Every service file carries an ownership marker (a comment in the unit, `ContextGuruManaged` in the plist).
The class never changes or removes a file without it.
"""
import os
from pathlib import Path
import platform
import plistlib
import subprocess
import time


def service_kind():
    return {"Linux": "systemd", "Darwin": "launchd"}.get(platform.system())


def owned(path, marker):
    """True when the text file at `path` starts with `marker`."""
    try:
        return path.read_text().startswith(marker)
    except OSError:
        return False


def plist_owned(path):
    """True when the LaunchAgent at `path` carries our ownership key."""
    try:
        with open(path, "rb") as handle:
            return plistlib.load(handle).get("ContextGuruManaged") is True
    except (OSError, ValueError, plistlib.InvalidFileException):
        return False


def _systemd_quote(value, exec_line=True):
    """One double-quoted systemd argument. Quotes do not stop systemd's own expansion, so `%` (a
    specifier, `%h` is the home directory) becomes `%%`, and on an Exec line `$` (an environment
    variable) becomes `$$`. Other settings do not expand `$`, so there it stays as it is."""
    value = str(value).replace("\\", "\\\\").replace('"', '\\"').replace("%", "%%")
    if exec_line:
        value = value.replace("$", "$$")
    return '"' + value + '"'


def wait_launchd_gone(target, seconds=5.0):
    """`launchctl bootout` returns before launchd removes the job (#1146). Wait until it is gone."""
    deadline = time.monotonic() + seconds
    while True:
        try:
            if subprocess.run(["launchctl", "print", target], capture_output=True, timeout=seconds).returncode:
                return
        except subprocess.TimeoutExpired:
            return
        if time.monotonic() >= deadline:
            return
        time.sleep(0.1)


def launchd_bootstrap(domain, plist):
    """Load the plist. RunAtLoad starts the proxy, so no kickstart follows: a `kickstart -k` here kills
    the new process, and launchd then waits its 10 s throttle. Error 5 means the old job is still being
    removed; try again."""
    for attempt in range(3):
        try:
            subprocess.run(["launchctl", "bootstrap", domain, str(plist)], check=True, capture_output=True,
                           timeout=30)
            return
        except subprocess.CalledProcessError as error:
            if error.returncode != 5 or attempt == 2:
                raise
            time.sleep(0.5)


class Service:
    """`label` names the LaunchAgent. `unit_name` names the systemd unit and starts each line of the
    failure log (it defaults to `label`). `marker` is the first line of a unit we wrote. `kind` returns
    "systemd", "launchd" or None; the default reads the platform, and a caller or test may replace it."""

    def __init__(self, label, state_dir, log_path, *, unit_name=None, marker, description, kind=None):
        self.label = label
        self.state_dir = Path(state_dir)
        self.log_path = Path(log_path)
        self.unit_name = unit_name or label
        self.marker = marker
        self.description = description
        self.kind = kind or service_kind

    # ---------------------------------------------------------------------------------------- paths

    def systemd_unit(self):
        base = Path(os.environ.get("XDG_CONFIG_HOME") or Path.home() / ".config")
        return base / f"systemd/user/{self.unit_name}.service"

    def launchd_plist(self):
        return Path.home() / f"Library/LaunchAgents/{self.label}.plist"

    def _file(self):
        kind = self.kind()
        if kind == "systemd":
            return self.systemd_unit()
        if kind == "launchd":
            return self.launchd_plist()
        return None

    # ---------------------------------------------------------------------------------- questions

    def installed(self):
        """True when this platform's service file exists, ours or not."""
        path = self._file()
        return path is not None and path.exists()

    def owned(self):
        """True when this platform's service file exists and we wrote it."""
        path = self._file()
        if path is None or not path.exists():
            return False
        return plist_owned(path) if self.kind() == "launchd" else owned(path, self.marker)

    # ----------------------------------------------------------------------------------- commands

    def log_error(self, error):
        """Append a failed service command and its stderr to the log, which the failure facts name."""
        stderr = (error.stderr or b"").decode("utf-8", "replace").strip()
        try:
            with open(self.log_path, "a", encoding="utf-8") as handle:
                handle.write(f"{self.unit_name}: {error.cmd[0]} "
                             f"{error.cmd[1 if error.cmd[0] == 'launchctl' else 2]} "
                             f"failed (exit {error.returncode}): {stderr}\n")
        except OSError:
            pass  # The failed start is still reported; only its detail is lost.

    def start(self, executable, args, env=None):
        """Write the service file and start the service. Returns True when the service manager started
        it, False when it did not (a file we do not own, a failed command, an unsupported platform). It
        does not wait for the proxy to answer."""
        self.state_dir.mkdir(parents=True, exist_ok=True)
        command = [executable, *args]
        env = env or {}
        kind = self.kind()
        if kind == "systemd":
            unit = self.systemd_unit()
            unit.parent.mkdir(parents=True, exist_ok=True)
            if unit.exists() and not owned(unit, self.marker):
                return False
            environment = "".join("Environment=" + _systemd_quote(f"{key}={value}", exec_line=False) + "\n"
                                  for key, value in sorted(env.items()))
            unit.write_text(
                f"{self.marker}\n[Unit]\nDescription={self.description}\n\n[Service]\nType=simple\n"
                f"ExecStart={' '.join(_systemd_quote(item) for item in command)}\n"
                f"{environment}"
                "Restart=on-failure\nRestartSec=1\n"
                f"StandardOutput={_systemd_quote('append:' + str(self.log_path), exec_line=False)}\n"
                f"StandardError={_systemd_quote('append:' + str(self.log_path), exec_line=False)}\n\n"
                "[Install]\nWantedBy=default.target\n")
            unit.chmod(0o600)
            try:
                subprocess.run(["systemctl", "--user", "daemon-reload"], check=True, capture_output=True)
                # `restart` starts a stopped unit too; `enable --now` before it would start the proxy twice.
                subprocess.run(["systemctl", "--user", "enable", unit.name], check=True, capture_output=True)
                subprocess.run(["systemctl", "--user", "restart", unit.name], check=True, capture_output=True)
            except subprocess.CalledProcessError as error:
                self.log_error(error)
                return False
            except OSError:
                return False
        elif kind == "launchd":
            plist = self.launchd_plist()
            plist.parent.mkdir(parents=True, exist_ok=True)
            if plist.exists() and not plist_owned(plist):
                return False
            job = {"Label": self.label, "ContextGuruManaged": True, "ProgramArguments": command,
                   "RunAtLoad": True, "KeepAlive": True, "ProcessType": "Background",
                   "StandardOutPath": str(self.log_path), "StandardErrorPath": str(self.log_path)}
            if env:
                job["EnvironmentVariables"] = dict(env)
            with open(plist, "wb") as handle:
                plistlib.dump(job, handle)
            plist.chmod(0o600)
            domain = f"gui/{os.getuid()}"
            subprocess.run(["launchctl", "bootout", f"{domain}/{self.label}"], capture_output=True)
            try:
                wait_launchd_gone(f"{domain}/{self.label}")
                launchd_bootstrap(domain, plist)
            except subprocess.CalledProcessError as error:
                self.log_error(error)
                return False
            except (OSError, subprocess.TimeoutExpired):
                return False
        else:
            return False
        return True

    def restart(self):
        """Restart the user service we own, and nothing else. Returns restarted | no_service | not_owned |
        failed | unsupported. A LaunchAgent that is not loaded is bootstrapped from its plist first."""
        kind = self.kind()
        try:
            if kind == "systemd":
                unit = self.systemd_unit()
                if not unit.exists():
                    return "no_service"
                if not owned(unit, self.marker):
                    return "not_owned"
                subprocess.run(["systemctl", "--user", "restart", unit.name], check=True, capture_output=True,
                               timeout=30)
                return "restarted"
            if kind == "launchd":
                plist = self.launchd_plist()
                if not plist.exists():
                    return "no_service"
                if not plist_owned(plist):
                    return "not_owned"
                domain = f"gui/{os.getuid()}"
                target = f"{domain}/{self.label}"
                kick = ["launchctl", "kickstart", "-k", target]
                if subprocess.run(kick, capture_output=True, timeout=30).returncode != 0:
                    # Not loaded (a bootout, or a failed login start): loading the plist starts it.
                    wait_launchd_gone(target)
                    launchd_bootstrap(domain, plist)
                return "restarted"
        except subprocess.CalledProcessError as error:
            self.log_error(error)
            return "failed"
        except (OSError, subprocess.TimeoutExpired):
            return "failed"
        return "unsupported"

    def stop(self):
        """Stop and remove the user service. Returns stopped | gone | not_owned."""
        unit, plist = self.systemd_unit(), self.launchd_plist()
        if unit.exists():
            if not owned(unit, self.marker):
                return "not_owned"
            subprocess.run(["systemctl", "--user", "disable", "--now", unit.name], capture_output=True)
            unit.unlink()
            subprocess.run(["systemctl", "--user", "daemon-reload"], capture_output=True)
            return "stopped"
        if plist.exists():
            if not plist_owned(plist):
                return "not_owned"
            subprocess.run(["launchctl", "bootout", f"gui/{os.getuid()}/{self.label}"], capture_output=True)
            # Wait, or a setup right after this finds the old proxy still on the port and picks another.
            wait_launchd_gone(f"gui/{os.getuid()}/{self.label}")
            plist.unlink()
            return "stopped"
        return "gone"
