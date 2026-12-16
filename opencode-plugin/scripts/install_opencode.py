#!/usr/bin/env python3
"""Install or remove OpenCode's context-guru plugin, and OpenCode itself when it is missing, in one run.

install-opencode.sh downloads the release's plugin, checks its SHA-256, and runs this file from it, with the
user's answers on the terminal. See docs/superpowers/specs/2026-11-23-opencode-one-command-installer-design.md
and docs/superpowers/specs/2026-11-25-opencode-installer-provider-setup-design.md.

  * OpenCode changes only after a yes. The config files change only after the consent yes.
  * Directly: the installer never sees a key; OpenCode's own login does. A gateway: the installer asks for its key,
    checks it with the gateway's model list, and writes it to OpenCode's key file only. It never shows, logs or
    records it.
  * A record lists what this file added, so uninstall removes that and nothing else.
"""
import argparse
from dataclasses import dataclass
import getpass
import hashlib
import json
import os
import re
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from typing import Optional
from urllib.error import HTTPError
from urllib.parse import urlsplit, urlunsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener

OPENCODE_NPM = "opencode-ai"
TESTED_OPENCODE = "1.19.6"  # only named in a note: the installer installs the latest, as the Pi installer does
MIN_OPENCODE = (1, 18, 29)  # the first release that calls the plugin's v1 server() export
PUBLIC_REGISTRY = "https://registry.npmjs.org/"
INSTALL_PAGE = "https://opencode.ai/docs"
# index.js and tui.js both carry it. A local plugin entry whose file has it is a copy of this plugin.
MARKER = "opencode-context-guru"
# (config file, plugin file in the copy, $schema for a file the installer creates)
CONFIGS = (("opencode.json", "index.js", "https://opencode.ai/config.json"),
           ("tui.json", "tui.js", "https://opencode.ai/tui.json"))
DOWNLOAD_STEP = "Download context-guru for OpenCode"
INSTALL_STEPS = ("Check this computer", "Your models", "OpenCode", "Your consent", "The context-guru plugin",
                 "Login", "Check that it works")
DIRECT = ("anthropic", "openai")  # the built-in provider ids that the plugin routes
# API format -> (provider id, AI SDK package, display name). A gateway gets its own id, so a direct login's key
# never goes to it. The plugin routes any id that contains "anthropic" or "openai" (index.js providerDialect).
GATEWAYS = {"anthropic": ("anthropic-gateway", "@ai-sdk/anthropic", "Anthropic gateway"),
            "openai": ("openai-gateway", "@ai-sdk/openai", "OpenAI gateway")}
MODELS_TEXT = """context-guru works with Anthropic and OpenAI models only.
It can reach them directly, or through a gateway that
speaks the Anthropic or OpenAI API (for example LiteLLM).
Other providers (Google, Groq, local models, ...) are not routed.

How do you reach your models?
  1) Anthropic or OpenAI directly
  2) A custom base URL (a company gateway)
  3) Another provider: exit, change nothing"""
NOT_SUPPORTED = "Nothing was changed. context-guru supports Anthropic and OpenAI models."
ABSENT = {"absent": True}  # in the record: the key was not there before the install
UNINSTALL_STEPS = ("Stop the proxies", "Remove the plugin", "Local data", "OpenCode itself")


class Stop(Exception):
    """A step cannot go on. The message says why, and what to do."""


@dataclass(frozen=True)
class Connection:
    """How OpenCode reaches the models. Directly: all None. A gateway: its provider id, `<url>/v1`, the 2 picked
    models, and the models in the gateway's list (empty when the installer cannot read it)."""
    provider: Optional[str]
    base_url: Optional[str]
    model: Optional[str]
    small_model: Optional[str]
    listed: tuple = ()


def config_dir():
    return Path(os.environ.get("XDG_CONFIG_HOME") or Path.home() / ".config") / "opencode"


def auth_path():
    """OpenCode's own key file, which `opencode auth login` writes."""
    return Path(os.environ.get("XDG_DATA_HOME") or Path.home() / ".local/share") / "opencode/auth.json"


def read_keys():
    path = auth_path()
    if not path.exists() or not path.read_text().strip():
        return {}
    try:
        keys = json.loads(path.read_text())
    except ValueError:
        raise Stop(f"{path}, OpenCode's key file, is not valid JSON. Fix or move it, then run this again.") from None
    return keys if isinstance(keys, dict) else {}


def save_keys(keys):
    """OpenCode's key file, as `opencode auth login` writes it: atomic, mode 0600. A symlink stays: the write goes
    to the file it points to."""
    path = Path(os.path.realpath(auth_path()))
    path.parent.mkdir(parents=True, exist_ok=True)
    descriptor, temp = tempfile.mkstemp(dir=path.parent, prefix=".auth.json.")  # mkstemp makes 0600
    with os.fdopen(descriptor, "w") as handle:
        handle.write(json.dumps(keys, indent=2) + "\n")
    os.replace(temp, path)


def write_key(provider, key):
    """Add one API key to OpenCode's key file. The other entries stay."""
    save_keys({**read_keys(), provider: {"type": "api", "key": key}})


def remove_key(provider):
    """Remove one entry from OpenCode's key file, the inverse of write_key. The other entries stay."""
    keys = read_keys()
    if provider in keys:
        del keys[provider]
        save_keys(keys)


def plugin_dir():
    return Path(os.environ.get("XDG_DATA_HOME") or Path.home() / ".local/share") / "context-guru-opencode/plugin"


def state_root():
    """The plugin's own state root (index.js stateRoot)."""
    if os.environ.get("CONTEXT_GURU_STATE"):
        return Path(os.environ["CONTEXT_GURU_STATE"])
    return Path(os.environ.get("XDG_STATE_HOME") or Path.home() / ".local/state") / "context-guru-opencode"


def record_path():
    return state_root() / "installer.json"


def backup_dir():
    return state_root() / "installer-backup"


def version_tuple(text):
    """(major, minor, patch) from `1.19.5`, `opencode v1.19.5` or `1.20.0-beta.1` (a suffix is ignored, so a
    pre-release counts as its release); None when there is no version."""
    for word in text.split():
        found = re.match(r"v?(\d+)\.(\d+)\.(\d+)(?![.\d])", word)
        if found:
            return tuple(int(part) for part in found.groups())
    return None


def load_json(path):
    if not path.exists() or not path.read_text().strip():
        return {}
    try:
        value = json.loads(path.read_text())
    except ValueError:
        raise Stop(f"{path} is not plain JSON (it may have comments). The installer does not change it.\n"
                   f"{manual_steps()}") from None
    if not isinstance(value, dict):
        raise Stop(f"{path} is not a JSON object. Fix or move it, then run this again.")
    return value


def write_json(path, value):
    """Atomic: a temp file in the same folder, then a rename. The file keeps its mode (mkstemp makes 0600). A
    symlink (a dotfiles repo) stays: the write goes to the file it points to."""
    path = Path(os.path.realpath(path))
    path.parent.mkdir(parents=True, exist_ok=True)
    mode = path.stat().st_mode & 0o777 if path.exists() else 0o644
    descriptor, temp = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}.")
    with os.fdopen(descriptor, "w") as handle:
        handle.write(json.dumps(value, indent=2) + "\n")
    os.chmod(temp, mode)
    os.replace(temp, path)


def gateway_url(text):
    """`<url>/v1` for a gateway base URL: https, or http on this computer only."""
    # The message never repeats the text: a pasted URL can hold a key.
    try:
        url = urlsplit(text.strip())
        host = url.hostname
    except ValueError:
        host = None
    if not host or not (url.scheme == "https" or (url.scheme == "http" and host in ("127.0.0.1", "localhost"))):
        raise Stop("the base URL must start with https:// (http:// only on 127.0.0.1 or localhost). "
                   "Nothing was changed.")
    if "@" in url.netloc or url.query or url.fragment:
        raise Stop("the base URL must not hold a user name, a password, a query or a fragment. OpenCode's login "
                   "keeps the key. Nothing was changed.")
    path = url.path.rstrip("/").removesuffix("/v1")
    return urlunsplit((url.scheme, url.netloc, path + "/v1", "", ""))


def dialect(provider_id):
    """The API format the plugin routes a provider id as (index.js providerDialect), or None."""
    lower = str(provider_id).lower()
    return "anthropic" if "anthropic" in lower else "openai" if "openai" in lower else None


def slot(document, key):
    """(the object that holds `key`, the name in it). `provider.<id>` is nested; the other keys are top level."""
    head, _, rest = key.partition(".")
    return (document.get(head), rest) if rest else (document, head)


def logged_in(text):
    """The provider ids with a login, from `opencode auth list`: the first word of each `●` line, lower case. A key
    in the environment (the Environment block) counts too."""
    plain = re.sub(r"\x1b\[[0-9;]*m", "", text)
    return {line.split("●", 1)[1].split()[0].lower() for line in plain.splitlines()
            if "●" in line and line.split("●", 1)[1].split()}


def manual_steps():
    lines = ["To install it by hand, add these entries to the \"plugin\" list:"]
    for name, file, _ in CONFIGS:
        lines.append(f"  {config_dir() / name}: \"{plugin_dir() / file}\"")
    return "\n".join(lines)


def project_state(folder):
    """The plugin's state folder for an OpenCode project folder (index.js stateDirectory)."""
    return state_root() / hashlib.sha256(folder.encode()).hexdigest()[:16]


def entry_path(entry):
    return entry[0] if isinstance(entry, list) and entry and isinstance(entry[0], str) else entry


def is_ours(entry, known=()):
    """A local path to a file that is a copy of this plugin, or a path the installer wrote (`known`, for a copy
    that is gone). npm names and URLs are never ours."""
    path = entry_path(entry)
    if not isinstance(path, str) or not path.startswith(("/", "~", "file://")):
        return False
    if path in known:
        return True
    try:
        return MARKER in Path(path.removeprefix("file://")).expanduser().read_text(errors="replace")
    except OSError:
        return False


def facts(text):
    return dict(line.split("=", 1) for line in text.splitlines() if "=" in line)


class Terminal:
    """Questions and messages on the user's terminal."""

    def __init__(self, stream_in=sys.stdin, stream_out=sys.stdout):
        self.stream_in, self.stream_out = stream_in, stream_out

    def say(self, text):
        print(text, file=self.stream_out, flush=True)

    def secret(self, question):
        """Hidden input, for a key."""
        try:
            return getpass.getpass(question + " ", stream=self.stream_out).strip()
        except EOFError:
            raise Stop("no answer (the input ended). Nothing more was changed.") from None

    def ask(self, question, default=""):
        self.stream_out.write(question + " ")
        self.stream_out.flush()
        line = self.stream_in.readline()
        if not line:
            raise Stop("no answer (the input ended). Nothing more was changed.")
        return line.strip() or default


class Shell:
    """Runs a program."""

    def which(self, name):
        return shutil.which(name)

    def interactive(self, cmd):
        """Runs a program on the user's terminal (a login), and returns its exit code."""
        try:
            return subprocess.run(cmd).returncode
        except FileNotFoundError:
            return 127

    def run(self, cmd, cwd=None):
        try:
            # OpenCode takes its project folder from PWD as well, so PWD must name the same folder as cwd.
            env = dict(os.environ, PWD=cwd) if cwd else None
            return subprocess.run(cmd, capture_output=True, text=True, timeout=600, cwd=cwd, env=env,
                                  stdin=subprocess.DEVNULL)
        except FileNotFoundError:
            return subprocess.CompletedProcess(cmd, 127, "", f"{cmd[0]}: not found")
        except subprocess.TimeoutExpired:
            return subprocess.CompletedProcess(cmd, 124, "", f"{cmd[0]}: no answer in 10 minutes")


class _NoRedirect(HTTPRedirectHandler):
    """A redirect would copy the key headers to the new host, also over http. So a 3xx stays a 3xx."""

    def redirect_request(self, *args, **kwargs):
        return None


class Web:
    """One HTTPS GET to the gateway. TLS is always checked. A redirect is not followed."""

    def get(self, url, headers):
        try:
            with build_opener(_NoRedirect).open(Request(url, headers=headers), timeout=20) as answer:
                return answer.status, answer.read().decode(errors="replace")
        except HTTPError as error:
            return error.code, ""


class Installer:
    def __init__(self, terminal, shell, source, downloaded=False, web=None):
        self.terminal, self.shell, self.source, self.downloaded = terminal, shell, Path(source), downloaded
        self.web = web or Web()
        self.key = None  # the gateway key, in memory only: never in a message, the record or opencode.json
        self.registry = os.environ.get("CG_OC_NPM_REGISTRY") or PUBLIC_REGISTRY
        self.steps, self.record = (), {}

    # ------------------------------------------------------------------------------- install
    def install(self):
        try:
            self.begin(INSTALL_STEPS)
            self.step("Check this computer", "It reads OpenCode's config files. Nothing changes in this step.")
            self.terminal.say(f"   OpenCode's config folder: {config_dir()}")
            documents = self.read_configs()
            self.record = load_json(record_path())
            self.step("Your models", "How OpenCode reaches the models. Nothing changes in this step.")
            self.connection = self.ask_connection(documents)
            if self.connection is None:
                self.terminal.say(NOT_SUPPORTED)
                return 0
            self.step("OpenCode", "OpenCode is the AI coding agent that context-guru works in. This step installs "
                                  "or updates OpenCode, after your yes.")
            self.ensure_opencode()
            self.save_record()
            self.step("Your consent", "What changes when context-guru is on.")
            if not self.consent(self.carried_options(documents["opencode.json"]).get("preset", "off")):
                self.terminal.say("context-guru stays off. Nothing else was changed.")
                return 0
            self.step("The context-guru plugin", f"It goes to {plugin_dir()}, and into OpenCode's config for every "
                                                 "project. Your config files are backed up first.")
            self.install_plugin(documents)
            self.name_projects_off()
            self.save_record()
            self.login()
            return self.finish()
        except Stop as stop:
            self.terminal.say(f"context-guru: {stop}")
            return 1
        except KeyboardInterrupt:
            self.terminal.say("\nStopped. Nothing more was changed.")
            return 130

    def read_configs(self):
        jsonc = config_dir() / "opencode.jsonc"
        if jsonc.exists():
            raise Stop(f"OpenCode reads {jsonc}, and the installer does not change JSONC files.\n{manual_steps()}")
        return {name: load_json(config_dir() / name) for name, _, _ in CONFIGS}

    def ask_connection(self, documents):
        """The connection from the user's answers (or the CG_OC_* variables); None for another provider."""
        env = os.environ.get
        if not env("CG_OC_GATEWAY_URL"):
            self.terminal.say(MODELS_TEXT)
            choice = None
            while choice not in ("1", "2", "3"):
                try:
                    choice = self.terminal.ask("Your choice [1]:", "1")
                except Stop:  # the input ended: the same as "another provider"
                    return None
            if choice == "3":
                return None
            if choice == "1":
                return Connection(None, None, None, None)
        url = gateway_url(env("CG_OC_GATEWAY_URL") or self.terminal.ask(
            "The gateway's base URL (for example https://litellm.example.com):"))
        api = env("CG_OC_API")
        if api and api not in GATEWAYS:
            raise Stop(f"CG_OC_API must be anthropic or openai, not {api!r}. Nothing was changed.")
        if not api:
            self.terminal.say("The gateway's API format:\n  1) Anthropic (recommended for Claude models)\n  2) OpenAI")
        while api not in GATEWAYS:
            answer = self.terminal.ask("API format [1]:", "1").lower()
            api = {"1": "anthropic", "2": "openai"}.get(answer, answer)
        provider = GATEWAYS[api][0]
        # The plugin refuses two upstreams of one API format, and then routes nothing.
        document = documents["opencode.json"]
        providers = document.get("provider") if isinstance(document.get("provider"), dict) else {}
        # The plugin routes each provider id of `provider` and of every agent model (index.js modelProviderIds).
        # `model` and `small_model` are not counted: the installer writes them.
        agents = document.get("agent") if isinstance(document.get("agent"), dict) else {}
        agent_ids = [agent["model"].split("/", 1)[0] for agent in agents.values()
                     if isinstance(agent, dict) and isinstance(agent.get("model"), str) and "/" in agent["model"]]
        for other in dict.fromkeys([*providers, *agent_ids]):
            if other != provider and dialect(other) == api:
                entry = providers.get(other)
                base = ((entry.get("options") or {}) if isinstance(entry, dict) else {}).get("baseURL")
                raise Stop(f"OpenCode's config already has the {api} provider \"{other}\""
                           f"{f' at {base}' if base else ''}. context-guru routes one {api} upstream only, so it "
                           f"cannot add {url} too. Remove \"{other}\" from {config_dir() / 'opencode.json'}, "
                           "then run this again. Nothing was changed.")
        old = (((documents["opencode.json"].get("provider") or {}).get(provider) or {}).get("options") or {}).get("baseURL")
        if old and old != url:
            self.terminal.say(f"OpenCode's config already has \"{provider}\" at {old}.")
            if not self.yes(f"Replace it with {url}?", default=False):
                raise Stop("Nothing was changed.")
        models = self.check_key(url, api, provider)
        if models:
            self.terminal.say("Models at the gateway:\n" + "\n".join(
                f"  {number}) {model}" for number, model in enumerate(models, 1)))
        model = env("CG_OC_MODEL") or self.pick("The model for your work", models, ("sonnet",))
        small = env("CG_OC_SMALL_MODEL") or self.pick("The small model, for session titles", models, ("haiku",),
                                                      model)
        if not models:
            self.terminal.say(f"To use another model of this gateway, add it to provider.{provider}.models in "
                              f"{config_dir() / 'opencode.json'}.")
        return Connection(provider, url, model, small, tuple(models))

    def check_key(self, url, api, provider):
        """Ask for the key (or offer OpenCode's saved one) and check it with the gateway's model list. Returns the
        model ids, or [] when the list cannot be read. The key stays in self.key."""
        saved = (read_keys().get(provider) or {}).get("key")
        self.key_existed = bool(saved)
        if saved and self.yes(f"Use the key that OpenCode has for {provider}?", default=True):
            self.key, self.key_is_new = saved, False
        else:
            self.key, self.key_is_new = None, True
        host = urlsplit(url).hostname
        for _ in range(3):
            if self.key is None:
                self.key = self.terminal.secret(
                    "Your key for this gateway (the input is hidden: paste it, then press Enter):")
            if any(ord(char) < 32 or ord(char) == 127 for char in self.key):
                # http.client would refuse the header with an error that holds the key.
                self.terminal.say("The key has a control character (for example a line break). Paste it again.")
                self.key = None
                continue
            try:
                status, body = self.web.get(f"{url}/models", {"x-api-key": self.key, "anthropic-version": "2023-06-01",
                                                               "Authorization": f"Bearer {self.key}"})
            except OSError as error:
                # str(error) names the cause (DNS, TLS); it never holds the key, which goes in a header only.
                self.terminal.say(f"The installer cannot read the model list from {host} ({error}). The final check "
                                  "tests the key.")
                return []
            if status in (401, 403):
                self.terminal.say("The gateway refused the key.")
                self.key, self.key_is_new = None, True
                continue
            try:
                ids = sorted({item["id"] for item in json.loads(body)["data"] if isinstance(item.get("id"), str)})
            except (ValueError, KeyError, TypeError, AttributeError):
                self.terminal.say(f"The installer cannot read the model list from {host} (HTTP {status}). The "
                                  "final check tests the key.")
                return []
            if status != 200:
                self.terminal.say(f"The installer cannot read the model list from {host} (HTTP {status}). The "
                                  "final check tests the key.")
                return []
            self.terminal.say("✓ The gateway accepted the key.")
            return [model for model in ids if "claude" in model.lower()] if api == "anthropic" else ids
        raise Stop("the gateway refused the key 3 times. Nothing was changed.")

    def pick(self, question, models, prefer, fallback=None):
        """A model: a number from the list, or a name. The default is the first id with a `prefer` word."""
        default = next((model for model in models for word in prefer if word in model.lower()),
                       fallback or (models[0] if models else None))
        while True:
            hint = f" [{models.index(default) + 1} = {default}]" if default in models else (
                f" [{default}]" if default else " (for example aws/claude-sonnet-5-5)")
            answer = self.terminal.ask(f"{question}: a number from the list, or a model name{hint}:"
                                       if models else f"{question}, as the gateway names it{hint}:",
                                       default or "").strip()
            if answer.isdigit() and 1 <= int(answer) <= len(models):
                return models[int(answer) - 1]
            if answer and not answer.isdigit():
                return answer

    @staticmethod
    def tested_note(shown):
        return "" if shown == TESTED_OPENCODE else f" The plugin is tested on OpenCode {TESTED_OPENCODE} only."

    def opencode_version(self):
        """(path of `opencode` on PATH, its version text); (None, None) when it is not on PATH."""
        path = self.shell.which("opencode")
        if not path:
            return None, None
        version = version_tuple(self.shell.run(["opencode", "--version"]).stdout)
        return path, ".".join(map(str, version)) if version else "of an unknown version"

    def latest_opencode(self):
        out = self.shell.run(["npm", "view", OPENCODE_NPM, "version", f"--registry={self.registry}"])
        if out.returncode != 0 or not version_tuple(out.stdout):
            raise Stop(f"npm cannot read the latest OpenCode version from {self.registry}:\n{out.stderr.strip()}\n"
                       "To use another registry, set CG_OC_NPM_REGISTRY.")
        return out.stdout.strip()

    def ensure_opencode(self):
        path, shown = self.opencode_version()
        version = version_tuple(shown) if path else None
        if path and not version:
            # A dev build: never offer npm for it, which could replace a newer OpenCode with an older one.
            self.terminal.say(f"The installer cannot read the version of {path}. The plugin needs OpenCode 1.18.29 "
                              "or later.")
            if not self.yes("Go on with this OpenCode?", default=True):
                raise Stop("Nothing was changed.")
            return
        if not self.shell.which("npm"):
            if version and version >= MIN_OPENCODE:
                self.terminal.say(f"OpenCode {shown} is installed.{self.tested_note(shown)}")
                return
            raise Stop(f"OpenCode {'is too old' if path else 'is not installed'}, and npm is not here to install "
                       f"it. Install the latest OpenCode from {INSTALL_PAGE}, then run this again.")
        try:
            latest = self.latest_opencode()
        except Stop as stop:
            if not (version and version >= MIN_OPENCODE):
                raise Stop(f"{stop} Nothing was changed.") from None
            # Nothing needs npm here: a broken registry must not block a supported OpenCode.
            self.terminal.say(f"The installer cannot check for a newer OpenCode: {stop}")
            self.terminal.say(f"OpenCode {shown} stays.{self.tested_note(shown)}")
            return
        target = latest  # as npm prints it: a pre-release tag keeps its suffix
        if version and version >= version_tuple(latest):
            self.terminal.say(f"OpenCode {shown} is installed.{self.tested_note(shown)}")
            return
        if path:
            if not self.yes(f"Update OpenCode {shown} to {target}?", default=True):
                if version >= MIN_OPENCODE:
                    self.terminal.say(f"OpenCode {shown} stays.")
                    return
                raise Stop("context-guru needs OpenCode 1.18.29 or later. Nothing was changed.")
        elif not self.yes(f"Install OpenCode {target}?", default=True):
            raise Stop("context-guru needs OpenCode. Nothing was changed.")
        self.target = target
        out = self.shell.run(["npm", "install", "-g", f"--registry={self.registry}", f"{OPENCODE_NPM}@{self.target}"])
        if out.returncode != 0:
            raise Stop(f"npm could not install OpenCode:\n{out.stderr.strip()}\n"
                       "If npm cannot write its global folder, fix npm's prefix or install OpenCode yourself. "
                       "To use another registry, set CG_OC_NPM_REGISTRY. This installer never uses sudo.")
        if not path:
            self.record["opencode_installed"] = True
            self.save_record()
        # npm's global bin can be missing from PATH, or come after an older OpenCode (Homebrew, ~/.opencode/bin).
        now, now_shown = self.opencode_version()
        if not now:
            raise Stop(f"npm installed OpenCode {self.target}, but `opencode` is not on your PATH. Add npm's global "
                       "bin folder (`npm prefix -g`, then /bin) to PATH, then run this again.")
        if not version_tuple(now_shown) or version_tuple(now_shown) < MIN_OPENCODE:
            raise Stop(f"npm installed OpenCode {self.target}, but `opencode` still runs OpenCode {now_shown} "
                       f"({now}). Remove that one, or put npm's global bin folder first on PATH, then run this again.")
        if version_tuple(now_shown) < version_tuple(target):
            self.terminal.say(f"npm installed OpenCode {target}, but `opencode` still runs OpenCode {now_shown} ({now}). "
                              "That one works with the plugin. To use the new one, put npm's global bin folder first "
                              "on PATH.")
            return
        self.terminal.say(f"✓ OpenCode {now_shown} {'updated' if path else 'installed'}.")

    @staticmethod
    def carried_options(document):
        """The options of an older entry of this plugin, which the new entry keeps."""
        entries = document.get("plugin") if isinstance(document.get("plugin"), list) else []
        return next((entry[1] for entry in entries if is_ours(entry) and isinstance(entry, list) and len(entry) == 2
                     and isinstance(entry[1], dict)), {})

    def consent(self, preset):
        self.terminal.say(
            "   • In every project, OpenCode's Anthropic and OpenAI requests go through a local context-guru proxy\n"
            "     on 127.0.0.1. Your requests and their answers pass through it.\n"
            + (f"   • You chose: the gateway at {urlsplit(self.connection.base_url).hostname}.\n"
               if self.connection.provider else "   • You chose: Anthropic or OpenAI directly (no gateway).\n")
            +
            "   • While you are away, the proxy sends short keep-alive requests with your own credential, to keep\n"
            "     the prompt cache warm. They cost a little. /context-guru-strategy none turns them off.\n"
            + ("   • The preset is off: request bodies go to the provider unchanged." if preset == "off" else
               f"   • The preset is {preset} (from your old plugin entry): context-guru trims what it sends.")
            + " /context-guru-preset changes it.\n"
            "   • If the proxy is down, requests go straight to the provider.")
        return self.yes("Turn context-guru on for OpenCode?", default=False)

    def install_plugin(self, documents):
        target = Path(os.path.abspath(plugin_dir()))
        if target.exists():
            shutil.rmtree(target)
        shutil.copytree(self.source, target, ignore=shutil.ignore_patterns(
            "test", "release", "scripts", "__pycache__", "*.pyc", ".DS_Store"))
        self.record["plugin"] = str(target)
        files = self.record.setdefault("files", {})
        for name, file, schema in CONFIGS:
            path = config_dir() / name
            document = documents[name]
            files.setdefault(name, {"created": not path.exists(), "had_plugin": "plugin" in document})
            if path.exists():
                backup_dir().mkdir(parents=True, exist_ok=True)
                shutil.copy2(path, backup_dir() / name)
            elif not document:
                document["$schema"] = schema
            if name == "opencode.json":
                self.write_connection(document)
            entries = document.get("plugin") if isinstance(document.get("plugin"), list) else []
            ours = [entry for entry in entries if is_ours(entry)]
            options = self.carried_options(document)
            new = str(target / file)
            document["plugin"] = [entry for entry in entries if not is_ours(entry)]
            document["plugin"].append([new, options] if options else new)
            write_json(path, document)
            for entry in ours:
                if entry_path(entry) != new:
                    self.terminal.say(f"Replaced another copy of the plugin in {name}: {entry_path(entry)}")
        self.terminal.say(f"✓ context-guru plugin installed for every project ({config_dir()}).")

    def name_projects_off(self):
        """/context-guru-uninstall turns context-guru off in one project, and that choice stays (owner decision,
        2026-11-25). The installer only names those projects, and how to turn each one on again."""
        folders = []
        for marker in sorted(state_root().glob("*/disabled")) if state_root().exists() else []:
            try:
                folder = json.loads((marker.parent / "install.json").read_text()).get("directory")
            except (OSError, ValueError, AttributeError):
                continue
            if isinstance(folder, str) and Path(folder).is_dir():
                folders.append(folder)
        if folders:
            count = f"{len(folders)} project{'s' if len(folders) > 1 else ''}"
            self.terminal.say(f"context-guru is off in {count}, because you turned it off there:\n  "
                              + "\n  ".join(folders) + "\nTo turn it on again, run /context-guru-install in that project.")

    def logins(self):
        return logged_in(self.shell.run(["opencode", "auth", "list"]).stdout)

    def login(self):
        gateway = self.connection.provider
        if gateway:
            self.step("Login", "The gateway key goes to OpenCode's own key file. It is shown nowhere.")
            if self.key_is_new:
                write_key(gateway, self.key)
                # A key that was there before the install stays at uninstall; only one the installer added goes.
                self.record["key_kept" if self.key_existed else "key_written"] = gateway
                self.save_record()
            self.terminal.say(f"✓ OpenCode has the key for {gateway} ({auth_path()}).")
            return
        self.step("Login", "OpenCode keeps your key in its own login store. The installer never sees the key.")
        wanted = set(DIRECT)
        if wanted & self.logins():
            self.terminal.say("✓ OpenCode already has a login for Anthropic or OpenAI.")
            return
        self.terminal.say("OpenCode asks for the provider next. In OpenCode's list, pick Anthropic (or OpenAI), then "
                          "follow its steps.\nFor a company gateway, press Ctrl-C and run the installer again with "
                          "choice 2.")
        before = self.logins()
        try:
            self.shell.interactive(["opencode", "auth", "login"])
        except KeyboardInterrupt:  # the text above tells the user to press it; then the undo offer comes
            self.terminal.say("")
        after = self.logins()
        if wanted & after:
            self.record["login_started"] = sorted(wanted & after)[0]
            self.save_record()
            self.terminal.say("✓ OpenCode has the login.")
            return
        other = sorted(after - before)
        self.terminal.say(f"context-guru cannot route {', '.join(other)}. It routes Anthropic and OpenAI only." if other
                          else "OpenCode has no login for Anthropic or OpenAI.")
        if self.yes("Undo the changes of this install?", default=True):
            self.undo()
            raise Stop("the install is undone.")
        raise Stop("to finish, run: opencode auth login. Then run this installer again.")

    def undo(self):
        """Uninstall without its questions: config entries and keys, the plugin copy, a login the installer started.
        An OpenCode that the installer installed stays, and the record keeps that fact for uninstall."""
        self.revert(self.record)
        if self.record.get("plugin"):
            shutil.rmtree(self.record["plugin"], ignore_errors=True)
        if self.record.get("login_started"):
            self.shell.run(["opencode", "auth", "logout", self.record["login_started"]])
        if self.record.get("key_written"):
            remove_key(self.record["key_written"])
        shutil.rmtree(backup_dir(), ignore_errors=True)
        if self.record.get("opencode_installed"):
            self.record = {"opencode_installed": True}
            self.save_record()
            self.terminal.say("✓ The changes are undone. OpenCode stays installed. The uninstall removes it.")
        else:
            record_path().unlink(missing_ok=True)
            self.terminal.say("✓ The changes are undone.")

    def write_connection(self, document):
        """A gateway's provider and models into opencode.json. The record keeps each key's value from before the
        first install, so uninstall can put it back."""
        connection = self.connection
        if not connection.provider:
            return
        provider, npm, name = GATEWAYS[dialect(connection.provider)]
        # OpenCode runs only the models a custom provider lists, so write every model of the gateway's list.
        models = dict.fromkeys((connection.model, connection.small_model, *connection.listed))
        wrote = {f"provider.{provider}": {"npm": npm, "name": name, "options": {"baseURL": connection.base_url},
                                          "models": {model: {"name": model} for model in models}},
                 "model": f"{provider}/{connection.model}", "small_model": f"{provider}/{connection.small_model}"}
        made_provider = "provider" not in document
        if not isinstance(document.setdefault("provider", {}), dict):
            raise Stop(f"\"provider\" in {config_dir() / 'opencode.json'} is not a JSON object. Fix it, then run "
                       "this again.")
        old = self.record.get("connection") or {}
        before = {}
        for key in wrote:
            holder, field = slot(document, key)
            before[key] = holder[field] if field in holder else ABSENT
        for key, value in wrote.items():
            holder, field = slot(document, key)
            holder[field] = value
        # A second run keeps the first run's "before", and what each run wrote.
        self.record["connection"] = {"wrote": {**old.get("wrote", {}), **wrote},
                                     "before": {**before, **old.get("before", {})},
                                     "made_provider": old.get("made_provider", made_provider)}

    @staticmethod
    def restore_connection(document, connection):
        """Put back each key the installer wrote, when it still has the installer's value. True when it changed."""
        changed = False
        for key, wrote in (connection or {}).get("wrote", {}).items():
            holder, field = slot(document, key)
            if not isinstance(holder, dict) or holder.get(field) != wrote:
                continue
            before = connection["before"].get(key, ABSENT)
            if before == ABSENT:
                del holder[field]
            else:
                holder[field] = before
            changed = True
        if changed and document.get("provider") == {} and connection.get("made_provider"):
            del document["provider"]
        return changed

    def finish(self):
        """Exit code 0 only when a real answer came through the proxy, or the user said no to the check."""
        self.step("Check that it works", "One short test prompt through OpenCode starts the proxy and checks it.")
        if not self.yes("Send one test prompt now? It costs one short request.", default=True):
            self.terminal.say("Not checked. Restart any OpenCode that is open now. Then start OpenCode with: opencode")
            return 0
        with tempfile.TemporaryDirectory(prefix="cg-opencode-check.") as folder:
            folder = os.path.realpath(folder)
            out = self.shell.run(["opencode", "run", "Reply with the single word: ok"], cwd=folder)
            self.terminal.say(f"OpenCode answered: {out.stdout.strip()[-200:] or out.stderr.strip()[-200:]}")
            state = project_state(folder)
            status, reset = state / "context-guru-status", state / "context-guru-reset"
            found = facts(self.shell.run(["sh", str(status)]).stdout) if status.exists() else {}
            # The check's own proxy would idle for 24 h (and send keep-alive) for a folder that is gone.
            if reset.exists():
                self.shell.run(["sh", str(reset)])
            shutil.rmtree(state, ignore_errors=True)
        # opencode run can print a provider error and still exit 0, so its text counts too.
        answered = out.returncode == 0 and "Error:" not in out.stdout + out.stderr
        requests = int(float(found.get("stats_requests") or 0))
        if found.get("proxy") != "up":
            self.terminal.say(f"The proxy did not start. Its log is under {state_root()}.")
        elif not answered:
            self.terminal.say("The proxy started, but OpenCode could not answer (see above). Check the key "
                              "(opencode auth login), the base URL and the model.")
        elif requests < 1:
            self.terminal.say("OpenCode answered, but not through the proxy: the proxy counted 0 requests. The "
                              "provider of OpenCode's model is not Anthropic or OpenAI.")
        else:
            self.terminal.say("✓ The proxy started, and OpenCode answered through it.")
            self.terminal.say("Done. Restart any OpenCode that is open now. Then start OpenCode with: opencode")
            return 0
        return 1

    # ----------------------------------------------------------------------------- uninstall
    def uninstall(self):
        try:
            self.begin(UNINSTALL_STEPS)
            record = load_json(record_path())
            self.step("Stop the proxies", "It stops each project's context-guru proxy.")
            resets = sorted(state_root().glob("*/context-guru-reset")) if state_root().exists() else []
            for reset in resets:
                self.shell.run(["sh", str(reset)])
            self.terminal.say(f"✓ Proxies stopped ({len(resets)} projects).")
            self.step("Remove the plugin", "It removes each context-guru entry from OpenCode's config, also one you "
                                           "added by hand. Your other entries stay.")
            by_hand = self.revert(record)
            if record.get("login_started"):
                self.shell.run(["opencode", "auth", "logout", record["login_started"]])
            if record.get("key_written"):
                try:
                    remove_key(record["key_written"])
                except Stop:
                    by_hand.append(f"{auth_path()}: remove the \"{record['key_written']}\" entry by hand")
            if record.get("key_kept"):
                self.terminal.say(f"The key for {record['key_kept']} stays in {auth_path()}: it was there before the "
                                  "install.")
            if record.get("plugin"):
                shutil.rmtree(record["plugin"], ignore_errors=True)
                try:
                    Path(record["plugin"]).parent.rmdir()  # only when it is empty
                except OSError:
                    pass
            self.terminal.say("✓ context-guru plugin removed. Restart any OpenCode that is open now.")
            self.step("Local data", f"context-guru's logs, dashboard databases and proxy binaries, in {state_root()}.")
            if self.yes("Delete context-guru's local data too?", default=True):
                shutil.rmtree(state_root(), ignore_errors=True)
            else:
                record_path().unlink(missing_ok=True)
                shutil.rmtree(backup_dir(), ignore_errors=True)
            if record.get("opencode_installed"):
                self.step("OpenCode itself", "The installer installed OpenCode, so it can remove it too. Your "
                                             "OpenCode settings stay.")
                if self.yes("Uninstall OpenCode too?", default=False):
                    out = self.shell.run(["npm", "uninstall", "-g", OPENCODE_NPM])
                    self.terminal.say("✓ OpenCode uninstalled." if out.returncode == 0 else f"npm: {out.stderr.strip()}")
            else:
                self.skip("OpenCode itself", "the installer did not install OpenCode, so it stays.")
            if by_hand:
                self.terminal.say("context-guru is stopped and its files are gone, but the installer does not change "
                                  "a file with comments or a JSONC file:\n  " + "\n  ".join(by_hand))
                return 1
            self.terminal.say("Done. context-guru is removed.")
            return 0
        except Stop as stop:
            self.terminal.say(f"context-guru: {stop}")
            return 1

    def revert(self, record):
        """Remove the plugin entries and put back the connection keys. Returns the lines to change by hand."""
        files = record.get("files") or {}
        known = {str(Path(record["plugin"]) / file) for _, file, _ in CONFIGS} if record.get("plugin") else set()
        by_hand = []
        for name, file, schema in CONFIGS:
            path = config_dir() / name
            try:
                document = load_json(path)
                changed = name == "opencode.json" and self.restore_connection(document, record.get("connection"))
                self.remove_entries(path, document, files.get(name) or {}, schema, known, changed)
            except Stop:
                by_hand.append(f"{path}: remove this entry by hand: \"{plugin_dir() / file}\"")
        jsonc = config_dir() / "opencode.jsonc"
        if jsonc.exists():
            by_hand.append(f"{jsonc}: remove a context-guru entry by hand, if it has one")
        return by_hand

    @staticmethod
    def remove_entries(path, document, record, schema, known, changed=False):
        entries = document.get("plugin")
        ours = isinstance(entries, list) and any(is_ours(entry, known) for entry in entries)
        if not ours and not changed:
            return
        if ours:
            document["plugin"] = [entry for entry in entries if not is_ours(entry, known)]
            if not document["plugin"] and record.get("had_plugin") is False:
                del document["plugin"]
        if record.get("created") and set(document) <= {"$schema"} and document.get("$schema", schema) == schema:
            path.unlink()
        else:
            write_json(path, document)

    # ------------------------------------------------------------------------------- helpers
    def begin(self, names):
        self.steps = ((DOWNLOAD_STEP,) if self.downloaded else ()) + tuple(names)
        if self.downloaded:
            self.step(DOWNLOAD_STEP, "Done: the plugin matches the release's SHA-256, so it is the file the "
                                     "release published.")

    def header(self, name):
        return f"Step {self.steps.index(name) + 1} of {len(self.steps)} · {name}"

    def step(self, name, explanation):
        self.terminal.say("")
        self.terminal.say(f"{self.header(name)}\n   {explanation}")

    def skip(self, name, why):
        self.terminal.say("")
        self.terminal.say(f"{self.header(name)} — skipped: {why}")

    def yes(self, question, default):
        answer = self.terminal.ask(f"{question} [{'Y/n' if default else 'y/N'}]", "y" if default else "n")
        return answer.lower() in ("y", "yes")

    def save_record(self):
        if self.record:
            write_json(record_path(), self.record)


def main(argv=None):
    # Python 3.9 or later. This script uses str.removeprefix/removesuffix (3.9).
    # An older interpreter fails with AttributeError part way through, so stop early with a clear line.
    if sys.version_info < (3, 9):
        sys.stderr.write(
            "context-guru needs Python 3.9 or later; this interpreter is %d.%d\n"
            % sys.version_info[:2])
        return 1
    parser = argparse.ArgumentParser(description="Install or remove context-guru for OpenCode.")
    parser.add_argument("action", choices=["install", "uninstall"], nargs="?", default="install")
    parser.add_argument("--source", default=str(Path(__file__).resolve().parent.parent),
                        help="the unpacked opencode-plugin folder to install")
    parser.add_argument("--downloaded", action="store_true",
                        help="install-opencode.sh downloaded and checked it (step 1)")
    args = parser.parse_args(argv)
    installer = Installer(Terminal(), Shell(), args.source, downloaded=args.downloaded)
    return installer.install() if args.action == "install" else installer.uninstall()


if __name__ == "__main__":
    sys.exit(main())
