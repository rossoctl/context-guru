"""Tests for install_opencode.py. The terminal and the programs it runs (npm, opencode, the plugin's scripts) are
faked at their boundary; the files (opencode.json, tui.json, the plugin copy, the record) are real, in a
temporary HOME."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import install_opencode  # noqa: E402

CANARY = "CANARY-KEY-4711"
SOURCE = HERE.parent  # the real opencode-plugin folder: index.js and tui.js carry the marker


class FakeTerminal:
    """Answers in order. Each question and each line said is kept, to check what the user saw."""

    def __init__(self, answers=(), eof=False):
        self.answers, self.shown, self.eof = list(answers), [], eof

    def say(self, text):
        self.shown.append(text)

    def secret(self, question):
        self.shown.append(question)  # the question only: a hidden answer is never shown
        if not self.answers:
            raise AssertionError(f"unexpected secret question: {question}")
        return self.answers.pop(0)

    def ask(self, question, default=""):
        self.shown.append(question)
        if not self.answers and self.eof:
            raise install_opencode.Stop("no answer (the input ended). Nothing more was changed.")
        if not self.answers:
            raise AssertionError(f"unexpected question: {question}")
        return self.answers.pop(0) or default

    def text(self):
        return "\n".join(self.shown)


class FakeWeb:
    """The gateway: answers GET /v1/models, and keeps each URL and its headers."""

    def __init__(self):
        self.calls, self.status, self.error = [], 200, None
        self.models = ["aws/claude-haiku-5-5", "aws/claude-sonnet-5-5", "gpt-x"]

    def get(self, url, headers):
        self.calls.append((url, dict(headers)))
        if self.error:
            raise OSError(self.error)
        status = self.status.pop(0) if isinstance(self.status, list) else self.status
        return status, json.dumps({"data": [{"id": model} for model in self.models]})


class FakeShell:
    """Answers per program, and keeps every argv."""

    def __init__(self):
        self.calls = []
        self.opencode, self.latest = "1.19.6", "1.19.6"
        self.npm_view_error = None
        self.has_npm = True
        self.npm_install_error = None
        self.proxy = "up"
        self.requests = 1  # what the proxy's /stats counted, as the status script prints it
        self.run_fails = False  # "exit": exit 1 with an error; "error-exit-0": the error with exit 0
        self.npm_shadowed = False  # an older opencode comes first on PATH, so npm's new one does not run
        self.opencode_version_text = None
        self.logins = {"anthropic", "anthropic-gateway"}  # provider ids with an OpenCode login
        self.login_adds, self.login_fails = "anthropic-gateway", False  # what the user's login does
        self.interactive_calls = []

    def interactive(self, cmd):
        self.interactive_calls.append(list(cmd))
        if self.login_fails:
            return 1
        self.logins.add(self.login_adds)
        # As the real login does: OpenCode stores the key in its own auth file.
        auth = Path(os.environ["XDG_DATA_HOME"]) / "opencode/auth.json"
        auth.parent.mkdir(parents=True, exist_ok=True)
        auth.write_text(json.dumps({self.login_adds: {"type": "api", "key": CANARY}}))
        return 0

    def which(self, name):
        if name == "opencode":
            return "/usr/local/bin/opencode" if self.opencode else None
        if name == "npm":
            return "/usr/local/bin/npm" if self.has_npm else None
        return f"/usr/bin/{name}"

    def run(self, cmd, cwd=None):
        self.calls.append(list(cmd))
        def ok(out=""):
            return subprocess.CompletedProcess(cmd, 0, out, "")

        if cmd[:2] == ["opencode", "--version"]:
            return ok((self.opencode_version_text or self.opencode) + "\n")
        if cmd[:2] == ["npm", "view"]:
            if self.npm_view_error:
                return subprocess.CompletedProcess(cmd, 1, "", self.npm_view_error)
            return ok(self.latest + "\n")
        if cmd[:2] == ["npm", "install"]:
            if self.npm_install_error:
                return subprocess.CompletedProcess(cmd, 1, "", self.npm_install_error)
            if not self.npm_shadowed:
                self.opencode = cmd[-1].rsplit("@", 1)[1]
            return ok()
        if cmd[:2] == ["npm", "uninstall"]:
            self.opencode = None
            return ok()
        if cmd[:3] == ["opencode", "auth", "list"]:
            names = {"anthropic": "Anthropic", "openai": "OpenAI"}
            return ok("\x1b[0m┌  Credentials /x/auth.json\n│\n" + "".join(
                f"●  {names.get(login, login)} api\n" for login in sorted(self.logins)) + "└  done\n")
        if cmd[:3] == ["opencode", "auth", "logout"]:
            self.logins.discard(cmd[3])
            return ok("Logout successful\n")
        if cmd[:2] == ["opencode", "run"]:
            # The plugin starts in the folder OpenCode runs in, and writes its scripts there.
            state = install_opencode.state_root() / hashlib.sha256(cwd.encode()).hexdigest()[:16]
            state.mkdir(parents=True, exist_ok=True)
            (state / "context-guru-status").write_text("#!/bin/sh\n")
            (state / "context-guru-reset").write_text("#!/bin/sh\n")
            if self.run_fails == "exit":
                return subprocess.CompletedProcess(cmd, 1, "", "Error: Anthropic API key is missing.\n")
            if self.run_fails == "error-exit-0":
                return ok("Error: Anthropic API key is missing.\n")
            return ok("ok\n")
        if cmd[0] == "sh" and cmd[1].endswith("context-guru-status"):
            stats = f"stats_requests={self.requests}\n" if self.proxy == "up" else ""
            return ok(f"install=present\nport=8787\nproxy={self.proxy}\n{stats}")
        if cmd[0] == "sh" and cmd[1].endswith("context-guru-reset"):
            return ok("context-guru: proxy stopped\n")
        raise AssertionError(f"unexpected command: {cmd}")


class InstallerTest(unittest.TestCase):
    def setUp(self):
        self.home = tempfile.TemporaryDirectory()
        root = Path(self.home.name)
        env = {"HOME": str(root), "XDG_CONFIG_HOME": str(root / "config"), "XDG_DATA_HOME": str(root / "data"),
               "XDG_STATE_HOME": str(root / "state")}
        patcher = mock.patch.dict(os.environ, env)
        patcher.start()
        self.addCleanup(patcher.stop)
        for name in ("CONTEXT_GURU_STATE", "CG_OC_GATEWAY_URL", "CG_OC_API", "CG_OC_MODEL", "CG_OC_SMALL_MODEL"):
            os.environ.pop(name, None)
        self.addCleanup(self.home.cleanup)
        self.shell = FakeShell()
        self.web = FakeWeb()
        self.config = root / "config/opencode"
        self.plugin_copy = root / "data/context-guru-opencode/plugin"

    def installer(self, *answers, eof=False):
        self.terminal = FakeTerminal(answers, eof)
        return install_opencode.Installer(self.terminal, self.shell, SOURCE, web=self.web)

    def read(self, name):
        path = self.config / name
        return json.loads(path.read_text()) if path.exists() else None

    def write(self, name, value):
        self.config.mkdir(parents=True, exist_ok=True)
        (self.config / name).write_text(json.dumps(value, indent=2) + "\n")

    def npm_calls(self):
        return [call for call in self.shell.calls if call[0] == "npm"]

    # --------------------------------------------------------------------------- your models
    def test_choice_3_changes_nothing_and_exits_0(self):
        code = self.installer("3").install()

        self.assertEqual(code, 0)
        self.assertIsNone(self.read("opencode.json"))
        self.assertEqual(self.npm_calls(), [])
        self.assertIn("Nothing was changed. context-guru supports Anthropic and OpenAI models.", self.terminal.text())

    def test_end_of_input_at_the_first_question_changes_nothing_and_exits_0(self):
        code = self.installer(eof=True).install()

        self.assertEqual(code, 0)
        self.assertIsNone(self.read("opencode.json"))
        self.assertEqual(self.npm_calls(), [])
        self.assertIn("Nothing was changed. context-guru supports Anthropic and OpenAI models.", self.terminal.text())

    def test_the_first_question_names_the_supported_providers_first(self):
        self.installer("3").install()

        text = self.terminal.text()
        self.assertIn("context-guru works with Anthropic and OpenAI models only.", text)
        self.assertIn("3) Another provider: exit, change nothing", text)
        self.assertLess(text.index("works with Anthropic and OpenAI models only"),
                        text.index("How do you reach your models?"))

    def test_gateway_url_strips_v1_and_slash(self):
        for text in ("https://gw.example/v1", "https://gw.example/v1/", "https://gw.example/", "https://gw.example"):
            with self.subTest(text=text):
                self.assertEqual(install_opencode.gateway_url(text), "https://gw.example/v1")

    def test_gateway_url_refuses_http_to_a_remote_host(self):
        for text in ("http://gw.example", "ftp://gw.example", "gw.example", ""):
            with self.subTest(text=text), self.assertRaises(install_opencode.Stop):
                install_opencode.gateway_url(text)
        self.assertEqual(install_opencode.gateway_url("http://127.0.0.1:4000"), "http://127.0.0.1:4000/v1")
        self.assertEqual(install_opencode.gateway_url("http://localhost:4000/v1"), "http://localhost:4000/v1")

    def test_gateway_url_refuses_a_user_password_or_query_and_never_echoes_it(self):
        for text in ("https://user:SECRET-TOKEN@gw.example/v1", "https://SECRET-TOKEN@gw.example",
                     "https://gw.example/v1?key=SECRET-TOKEN", "https://gw.example/v1#SECRET-TOKEN",
                     "http://SECRET-TOKEN@gw.example"):
            with self.subTest(text=text), self.assertRaises(install_opencode.Stop) as stop:
                install_opencode.gateway_url(text)
            self.assertNotIn("SECRET-TOKEN", str(stop.exception))

    def test_path_1_gives_an_empty_connection(self):
        connection = self.installer("1").ask_connection({"opencode.json": {}})

        self.assertEqual(connection, install_opencode.Connection(None, None, None, None))

    def test_path_2_asks_url_format_model_and_small_model(self):
        connection = self.installer("2", "https://gw.example", "", "KEY", "aws/claude-sonnet-5-5",
                                    "aws/claude-haiku-5-5").ask_connection({"opencode.json": {}})

        self.assertEqual(connection, install_opencode.Connection(
            "anthropic-gateway", "https://gw.example/v1", "aws/claude-sonnet-5-5", "aws/claude-haiku-5-5",
            ("aws/claude-haiku-5-5", "aws/claude-sonnet-5-5")))

    def test_path_2_small_model_defaults_to_the_model(self):
        self.web.error = "no route to host"  # no model list, so no list default either
        connection = self.installer("2", "https://gw.example", "", "KEY", "m", "").ask_connection(
            {"opencode.json": {}})

        self.assertEqual(connection.small_model, "m")

    def test_path_2_openai_format_gives_openai_gateway(self):
        connection = self.installer("2", "https://gw.example", "openai", "KEY", "m", "").ask_connection(
            {"opencode.json": {}})

        self.assertEqual(connection.provider, "openai-gateway")

    def test_path_2_without_a_model_list_has_no_default_and_asks_again(self):
        self.web.error = "no route to host"
        connection = self.installer("2", "https://gw.example", "", "KEY", "", "m", "").ask_connection(
            {"opencode.json": {}})

        self.assertEqual(connection.model, "m")

    def test_env_variables_answer_the_questions(self):
        os.environ.update(CG_OC_GATEWAY_URL="https://gw.example", CG_OC_API="openai", CG_OC_MODEL="m",
                          CG_OC_SMALL_MODEL="s")

        connection = self.installer("KEY").ask_connection({"opencode.json": {}})  # the key is still asked

        self.assertEqual(connection, install_opencode.Connection("openai-gateway", "https://gw.example/v1", "m", "s",
                                                                 ("aws/claude-haiku-5-5", "aws/claude-sonnet-5-5", "gpt-x")))

    def test_another_provider_with_its_own_base_url_stops_before_any_change(self):
        before = {"provider": {"anthropic": {"options": {"baseURL": "https://other.example/v1"}}}}
        self.write("opencode.json", before)

        code = self.installer("2", "https://gw.example", "", "m", "").install()

        self.assertEqual(code, 1)
        self.assertEqual(self.read("opencode.json"), before)
        self.assertEqual(self.npm_calls(), [])
        self.assertIn("https://other.example/v1", self.terminal.text())

    def test_another_provider_of_the_same_format_without_a_base_url_stops_too(self):
        # The plugin routes it to the default upstream, so a gateway would be a second anthropic upstream.
        before = {"provider": {"anthropic": {"models": {"x": {}}}}}
        self.write("opencode.json", before)

        code = self.installer("2", "https://gw.example", "", "m", "").install()

        self.assertEqual(code, 1)
        self.assertEqual(self.read("opencode.json"), before)
        self.assertIn('the anthropic provider "anthropic"', self.terminal.text())

    def test_a_provider_of_the_other_format_does_not_stop_the_gateway(self):
        self.write("opencode.json", {"provider": {"openai": {"options": {"baseURL": "https://other.example/v1"}}}})

        connection = self.installer("2", "https://gw.example", "", "KEY", "m", "").ask_connection(
            {"opencode.json": self.read("opencode.json")})

        self.assertEqual(connection.provider, "anthropic-gateway")

    # ---------------------------------------------------------------------- the connection
    GATEWAY = ("2", "https://gw.example", "", "KEY", "m", "s")  # path, URL, format (default), key, model, small

    def test_path_2_writes_the_gateway_provider_the_picked_models_and_the_listed_models(self):
        code = self.installer(*self.GATEWAY, "y", "n").install()  # consent, test prompt

        self.assertEqual(code, 0)
        document = self.read("opencode.json")
        self.assertEqual(document["provider"]["anthropic-gateway"], {
            "npm": "@ai-sdk/anthropic", "name": "Anthropic gateway", "options": {"baseURL": "https://gw.example/v1"},
            "models": {"m": {"name": "m"}, "s": {"name": "s"},
                       "aws/claude-haiku-5-5": {"name": "aws/claude-haiku-5-5"},
                       "aws/claude-sonnet-5-5": {"name": "aws/claude-sonnet-5-5"}}})
        self.assertEqual((document["model"], document["small_model"]), ("anthropic-gateway/m", "anthropic-gateway/s"))

    def test_path_2_lets_opencode_use_every_model_the_gateway_lists(self):
        self.web.models = ["aws/claude-haiku-5-5", "aws/claude-opus-5-5", "aws/claude-sonnet-5-5"]
        self.installer("2", "https://gw.example", "", "KEY", "3", "1", "y", "n").install()

        models = self.read("opencode.json")["provider"]["anthropic-gateway"]["models"]

        self.assertEqual(list(models), ["aws/claude-sonnet-5-5", "aws/claude-haiku-5-5", "aws/claude-opus-5-5"])

    def test_path_2_without_a_model_list_writes_the_2_typed_models_and_says_how_to_add_more(self):
        self.web.error = "connection refused"
        self.installer(*self.GATEWAY, "y", "n").install()

        models = self.read("opencode.json")["provider"]["anthropic-gateway"]["models"]

        self.assertEqual(list(models), ["m", "s"])
        self.assertIn("To use another model of this gateway, add it to provider.anthropic-gateway.models in "
                      f"{self.config / 'opencode.json'}.", self.terminal.text())

    def test_uninstall_removes_the_gateway_with_all_its_listed_models(self):
        self.installer(*self.GATEWAY, "y", "n").install()

        self.installer("y").uninstall()

        self.assertIsNone(self.read("opencode.json"))

    def test_path_1_writes_no_provider_and_no_model(self):
        self.installer("1", "y", "n").install()

        self.assertEqual(set(self.read("opencode.json")), {"$schema", "plugin"})

    def test_uninstall_puts_back_the_old_model_and_removes_the_gateway(self):
        self.write("opencode.json", {"model": "anthropic/claude-x"})
        self.installer(*self.GATEWAY, "y", "n").install()

        code = self.installer("y").uninstall()  # delete local data

        self.assertEqual(code, 0)
        self.assertEqual(self.read("opencode.json"), {"model": "anthropic/claude-x"})

    def test_uninstall_keeps_an_empty_provider_object_the_user_had(self):
        self.write("opencode.json", {"provider": {}})
        self.installer(*self.GATEWAY, "y", "n").install()

        self.installer("y").uninstall()

        self.assertEqual(self.read("opencode.json"), {"provider": {}})

    def test_uninstall_of_a_created_config_removes_the_file(self):
        self.installer(*self.GATEWAY, "y", "n").install()

        self.installer("y").uninstall()

        self.assertIsNone(self.read("opencode.json"))

    def test_uninstall_keeps_a_model_the_user_changed_after_install(self):
        self.installer(*self.GATEWAY, "y", "n").install()
        document = self.read("opencode.json")
        document["model"] = "openai/gpt-x"
        self.write("opencode.json", document)

        self.installer("y").uninstall()

        self.assertEqual(self.read("opencode.json"), {"$schema": "https://opencode.ai/config.json",
                                                      "model": "openai/gpt-x"})

    def test_a_second_install_with_the_same_answers_changes_nothing(self):
        self.write("opencode.json", {"model": "anthropic/claude-x"})
        self.installer(*self.GATEWAY, "y", "n").install()
        first_file = (self.config / "opencode.json").read_text()
        first_before = json.loads(install_opencode.record_path().read_text())["connection"]["before"]

        self.installer(*self.GATEWAY, "y", "n").install()

        self.assertEqual((self.config / "opencode.json").read_text(), first_file)
        self.assertEqual(json.loads(install_opencode.record_path().read_text())["connection"]["before"], first_before)
        self.assertEqual(first_before["model"], "anthropic/claude-x")

    def test_an_existing_gateway_with_another_url_asks_before_replacing(self):
        before = {"provider": {"anthropic-gateway": {"options": {"baseURL": "https://old.example/v1"}}}}
        self.write("opencode.json", before)

        code = self.installer("2", "https://gw.example", "", "n").install()  # path, URL, format, replace: no

        self.assertEqual(code, 1)
        self.assertEqual(self.read("opencode.json"), before)
        self.assertEqual(self.npm_calls(), [])
        self.assertIn("https://old.example/v1", self.terminal.text())

        self.installer("2", "https://gw.example", "", "y", "KEY", "m", "s", "y", "n").install()  # replace: yes

        self.assertEqual(self.read("opencode.json")["provider"]["anthropic-gateway"]["options"]["baseURL"],
                         "https://gw.example/v1")

    # ---------------------------------------------------------------------------- the login
    def logouts(self):
        return [call for call in self.shell.calls if call[:3] == ["opencode", "auth", "logout"]]

    def test_logged_in_reads_credentials_and_environment(self):
        text = ("\x1b[0m┌  Credentials /x/auth.json\n│\n●  Anthropic api\n●  anthropic-gateway api\n└  2 credentials\n"
                "┌  Environment\n│\n●  \x1b[1mOpenAI\x1b[0m OPENAI_API_KEY\n└  1 environment variable\n")

        self.assertEqual(install_opencode.logged_in(text), {"anthropic", "anthropic-gateway", "openai"})

    def auth(self):
        path = Path(os.environ["XDG_DATA_HOME"]) / "opencode/auth.json"
        return json.loads(path.read_text()) if path.exists() else None

    def write_auth(self, value):
        path = Path(os.environ["XDG_DATA_HOME"]) / "opencode/auth.json"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(value))

    def test_path_2_asks_url_format_then_a_hidden_key(self):
        self.installer(*self.GATEWAY, "y", "n").install()

        text = self.terminal.text()
        self.assertIn("The gateway's base URL (for example https://litellm.example.com):", text)
        self.assertIn("1) Anthropic (recommended for Claude models)", text)
        self.assertIn("Your key for this gateway (the input is hidden: paste it, then press Enter):", text)
        self.assertLess(text.index("base URL (for example"), text.index("1) Anthropic (recommended"))
        self.assertLess(text.index("1) Anthropic (recommended"), text.index("Your key for this gateway"))
        self.assertNotIn("KEY\n", text + "\n")

    def test_path_2_writes_the_key_to_opencodes_key_file_with_mode_0600(self):
        self.write_auth({"anthropic": {"type": "api", "key": "DIRECT"}})

        code = self.installer(*self.GATEWAY, "y", "n").install()

        self.assertEqual(code, 0)
        self.assertEqual(self.auth(), {"anthropic": {"type": "api", "key": "DIRECT"},
                                       "anthropic-gateway": {"type": "api", "key": "KEY"}})
        path = Path(os.environ["XDG_DATA_HOME"]) / "opencode/auth.json"
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        self.assertEqual(self.shell.interactive_calls, [])
        record = install_opencode.record_path().read_text()
        self.assertEqual(json.loads(record)["key_written"], "anthropic-gateway")
        self.assertNotIn('"KEY"', record)

    def test_the_key_check_lists_the_claude_models_and_defaults_to_sonnet_and_haiku(self):
        connection = self.installer("2", "https://gw.example", "", "KEY", "", "").ask_connection(
            {"opencode.json": {}})

        self.assertEqual((connection.model, connection.small_model), ("aws/claude-sonnet-5-5", "aws/claude-haiku-5-5"))
        text = self.terminal.text()
        self.assertIn("✓ The gateway accepted the key.", text)
        self.assertIn("1) aws/claude-haiku-5-5", text)
        self.assertNotIn("gpt-x", text)
        self.assertEqual(self.web.calls[0][0], "https://gw.example/v1/models")
        self.assertEqual(self.web.calls[0][1]["x-api-key"], "KEY")

    def test_the_model_list_is_shown_once(self):
        self.installer("2", "https://gw.example", "", "KEY", "", "").ask_connection({"opencode.json": {}})

        self.assertEqual(self.terminal.text().count("Models at the gateway:"), 1)

    def test_a_model_number_picks_from_the_list(self):
        connection = self.installer("2", "https://gw.example", "", "KEY", "1", "1").ask_connection(
            {"opencode.json": {}})

        self.assertEqual((connection.model, connection.small_model), ("aws/claude-haiku-5-5", "aws/claude-haiku-5-5"))

    def test_a_refused_key_asks_again(self):
        self.web.status = [401, 200]

        connection = self.installer("2", "https://gw.example", "", "BAD", "KEY", "", "").ask_connection(
            {"opencode.json": {}})

        self.assertEqual(connection.provider, "anthropic-gateway")
        self.assertIn("The gateway refused the key.", self.terminal.text())

    def test_a_key_refused_3_times_stops_with_no_change(self):
        self.web.status = 403

        code = self.installer("2", "https://gw.example", "", "A", "B", "C").install()

        self.assertEqual(code, 1)
        self.assertIsNone(self.read("opencode.json"))
        self.assertIsNone(self.auth())
        self.assertEqual(self.npm_calls(), [])

    def test_a_network_error_names_the_host_and_asks_for_the_model_names(self):
        self.web.error = "CERTIFICATE_VERIFY_FAILED"

        connection = self.installer("2", "https://gw.example", "", "KEY", "m", "s").ask_connection(
            {"opencode.json": {}})

        self.assertEqual((connection.model, connection.small_model), ("m", "s"))
        self.assertIn("cannot read the model list from gw.example", self.terminal.text())

    def test_a_saved_gateway_key_is_offered_and_not_written_again(self):
        self.write_auth({"anthropic-gateway": {"type": "api", "key": "SAVED"}})

        code = self.installer("2", "https://gw.example", "", "y", "m", "s", "y", "n").install()  # use saved: y

        self.assertEqual(code, 0)
        self.assertEqual(self.web.calls[0][1]["x-api-key"], "SAVED")
        self.assertNotIn("Your key for this gateway", self.terminal.text())
        self.assertNotIn("login_started", json.loads(install_opencode.record_path().read_text()))

    def test_path_2_with_a_direct_anthropic_login_never_touches_that_login(self):
        self.write_auth({"anthropic": {"type": "api", "key": "DIRECT"}})
        self.installer(*self.GATEWAY, "y", "n").install()

        self.installer("y").uninstall()

        self.assertEqual(self.logouts(), [])  # the installer removes the key it wrote, from auth.json itself
        self.assertEqual(self.auth(), {"anthropic": {"type": "api", "key": "DIRECT"}})
        self.assertEqual([url for url, _ in self.web.calls], ["https://gw.example/v1/models"])

    def test_an_existing_direct_login_skips_the_login(self):
        code = self.installer("1", "y", "n").install()

        self.assertEqual(code, 0)
        self.assertEqual(self.shell.interactive_calls, [])
        self.assertNotIn("login_started", json.loads(install_opencode.record_path().read_text()))

    def test_uninstall_does_not_log_out_a_key_the_installer_did_not_write(self):
        self.write_auth({"anthropic-gateway": {"type": "api", "key": "SAVED"}})
        self.installer("2", "https://gw.example", "", "y", "m", "s", "y", "n").install()

        self.installer("y").uninstall()

        self.assertEqual(self.logouts(), [])

    def test_path_1_names_the_provider_to_pick_and_the_way_back_to_a_gateway(self):
        self.shell.logins = set()

        self.installer("1", "y", "n").install()

        text = self.terminal.text()
        self.assertIn("In OpenCode's list, pick Anthropic (or OpenAI), then follow its steps.", text)
        self.assertIn("For a company gateway, press Ctrl-C and run the installer again with choice 2.", text)

    def test_a_failed_login_offers_undo_and_exits_1(self):
        self.shell.logins, self.shell.login_fails = set(), True

        code = self.installer("1", "y", "y").install()  # path, consent, undo

        self.assertEqual(code, 1)
        self.assertIsNone(self.read("opencode.json"))
        self.assertIsNone(self.read("tui.json"))
        self.assertFalse(self.plugin_copy.exists())
        self.assertFalse(install_opencode.record_path().exists())
        self.assertNotIn("✓ The proxy started", self.terminal.text())

    def test_a_failed_login_without_undo_says_how_to_finish(self):
        self.shell.logins, self.shell.login_fails = set(), True

        code = self.installer("1", "y", "n").install()  # path, consent, undo: no

        self.assertEqual(code, 1)
        self.assertEqual(len(self.read("opencode.json")["plugin"]), 1)
        self.assertIn("opencode auth login", self.terminal.text())

    def test_ctrl_c_stops_with_exit_130_and_no_traceback(self):
        terminal = FakeTerminal(["2"])
        terminal.ask = mock.Mock(side_effect=["2", KeyboardInterrupt()])
        installer = install_opencode.Installer(terminal, self.shell, SOURCE, web=self.web)

        code = installer.install()

        self.assertEqual(code, 130)
        self.assertIn("Stopped. Nothing more was changed.", terminal.text())

    def test_the_first_step_shows_the_config_folder(self):
        self.installer("3").install()

        self.assertIn(f"OpenCode's config folder: {self.config}", self.terminal.text())

    def test_path_1_with_a_provider_it_cannot_route_offers_undo_and_exits_1(self):
        self.shell.logins, self.shell.login_adds = set(), "groq"

        code = self.installer("1", "y", "y").install()  # path, consent, undo

        self.assertEqual(code, 1)
        self.assertIn("context-guru cannot route", self.terminal.text())
        self.assertIsNone(self.read("opencode.json"))

    def test_undo_keeps_an_opencode_this_run_installed_and_says_so(self):
        self.shell.opencode = None
        self.shell.logins, self.shell.login_fails = set(), True

        code = self.installer("1", "y", "y", "y").install()  # path, install OpenCode, consent, undo

        self.assertEqual(code, 1)
        self.assertEqual([call for call in self.npm_calls() if call[1] == "uninstall"], [])
        self.assertIn("OpenCode stays", self.terminal.text())
        self.assertEqual(json.loads(install_opencode.record_path().read_text()), {"opencode_installed": True})

    # ------------------------------------------------------------------------------ the check
    def test_the_check_is_default_yes(self):
        self.installer("1", "y", "").install()  # path, consent, test prompt: Enter

        self.assertIn(["opencode", "run", "Reply with the single word: ok"], self.shell.calls)

    def test_the_check_passes_with_one_request_through_the_proxy(self):
        code = self.installer("1", "y", "y").install()

        self.assertEqual(code, 0)
        self.assertIn("✓ The proxy started, and OpenCode answered through it.", self.terminal.text())

    def test_zero_requests_fails_with_exit_1(self):
        self.shell.requests = 0

        code = self.installer("1", "y", "y").install()

        self.assertEqual(code, 1)
        self.assertNotIn("✓ The proxy started", self.terminal.text())
        self.assertIn("the proxy counted 0 requests", self.terminal.text())

    def test_no_answer_fails_with_exit_1_and_shows_the_error(self):
        for failure in ("exit", "error-exit-0"):
            with self.subTest(failure=failure):
                self.shell.run_fails = failure

                code = self.installer("1", "y", "y").install()

                self.assertEqual(code, 1)
                self.assertIn("Anthropic API key is missing", self.terminal.text())
                self.assertNotIn("✓ The proxy started", self.terminal.text())

    def test_proxy_down_fails_with_exit_1_and_names_the_log(self):
        self.shell.proxy = "down"

        code = self.installer("1", "y", "y").install()

        self.assertEqual(code, 1)
        self.assertIn(f"The proxy did not start. Its log is under {install_opencode.state_root()}",
                      self.terminal.text())

    def test_no_to_the_check_says_not_checked_and_exits_0(self):
        code = self.installer("1", "y", "n").install()

        self.assertEqual(code, 0)
        self.assertIn("Not checked.", self.terminal.text())
        self.assertNotIn(["opencode", "run", "Reply with the single word: ok"], self.shell.calls)

    def test_consent_names_the_choice(self):
        self.installer(*self.GATEWAY, "y", "n").install()
        self.assertIn("You chose: the gateway at gw.example.", self.terminal.text())

        self.installer("1", "y", "n").install()
        self.assertIn("You chose: Anthropic or OpenAI directly (no gateway).", self.terminal.text())

    def test_a_key_never_reaches_output_record_or_config(self):
        self.installer("2", "https://gw.example", "", CANARY, "m", "s", "y", "y").install()  # consent, check
        self.assertIn(CANARY, (Path(os.environ["XDG_DATA_HOME"]) / "opencode/auth.json").read_text())  # it ran
        record = install_opencode.record_path().read_text()
        shown = self.terminal.text()

        self.installer("n").uninstall()  # keep local data, so the state folder can be read
        shown += self.terminal.text()

        files = [path for root in (self.config, install_opencode.state_root()) if root.exists()
                 for path in root.rglob("*") if path.is_file()]
        self.assertNotIn(CANARY, shown)
        self.assertNotIn(CANARY, record)
        for path in files:
            self.assertNotIn(CANARY, path.read_text(errors="replace"), str(path))
        self.assertEqual({url.split("/")[2] for url, _ in self.web.calls}, {"gw.example"})

    # ------------------------------------------------------------------ projects turned off
    def turned_off(self, folder, directory):
        """A project state folder with the marker that /context-guru-uninstall writes."""
        state = install_opencode.state_root() / folder
        state.mkdir(parents=True, exist_ok=True)
        (state / "install.json").write_text(json.dumps({"directory": directory, "port": 8790}))
        (state / "disabled").write_text("disabled by context-guru-uninstall\n")
        return state

    def test_install_names_the_projects_that_are_off_and_leaves_them_off(self):
        one, two = Path(self.home.name) / "cg-try", Path(self.home.name) / "work"
        one.mkdir(); two.mkdir()
        first, second = self.turned_off("aaaa", str(one)), self.turned_off("bbbb", str(two))

        code = self.installer("1", "y", "n").install()

        self.assertEqual(code, 0)
        self.assertTrue((first / "disabled").exists())
        self.assertTrue((second / "disabled").exists())
        self.assertIn(f"context-guru is off in 2 projects, because you turned it off there:\n  {one}\n  {two}\n"
                      "To turn it on again, run /context-guru-install in that project.", self.terminal.text())

    def test_a_project_folder_that_is_gone_is_not_named(self):
        self.turned_off("aaaa", "/no/such/folder")

        self.installer("1", "y", "n").install()

        self.assertNotIn("/no/such/folder", self.terminal.text())
        self.assertNotIn("context-guru is off in", self.terminal.text())

    def test_no_project_turned_off_says_nothing_about_it(self):
        self.installer("1", "y", "n").install()

        self.assertNotIn("context-guru is off in", self.terminal.text())

    # -------------------------------------------------------------------- review round 1
    def test_the_key_check_does_not_follow_a_redirect(self):
        # A real Web, two local servers: the gateway answers 302 to a second host, which must get no key.
        import http.server, threading
        seen = []

        class Target(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                seen.append(dict(self.headers))
                self.send_response(200); self.end_headers(); self.wfile.write(b'{"data": []}')

            def log_message(self, *args):
                pass

        target = http.server.HTTPServer(("127.0.0.1", 0), Target)

        class Gateway(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(302)
                self.send_header("Location", f"http://127.0.0.1:{target.server_port}/v1/models")
                self.end_headers()

            def log_message(self, *args):
                pass

        gateway = http.server.HTTPServer(("127.0.0.1", 0), Gateway)
        for server in (target, gateway):
            threading.Thread(target=server.serve_forever, daemon=True).start()
            self.addCleanup(server.shutdown)

        status, _ = install_opencode.Web().get(f"http://127.0.0.1:{gateway.server_port}/v1/models",
                                               {"x-api-key": "SECRET", "Authorization": "Bearer SECRET"})

        self.assertEqual(status, 302)
        self.assertEqual(seen, [])

    def test_an_agent_model_of_the_same_format_stops_before_any_change(self):
        before = {"agent": {"plan": {"model": "anthropic/claude-sonnet-5-5"}}}
        self.write("opencode.json", before)

        code = self.installer("2", "https://gw.example", "").install()

        self.assertEqual(code, 1)
        self.assertEqual(self.read("opencode.json"), before)
        self.assertIn('the anthropic provider "anthropic"', self.terminal.text())

    def test_uninstall_removes_the_gateway_key_from_the_key_file_and_keeps_the_others(self):
        self.write_auth({"anthropic": {"type": "api", "key": "DIRECT"}})
        self.installer(*self.GATEWAY, "y", "n").install()

        self.installer("y").uninstall()

        self.assertEqual(self.auth(), {"anthropic": {"type": "api", "key": "DIRECT"}})

    def test_undo_removes_the_gateway_key_from_the_key_file(self):
        self.installer(*self.GATEWAY, "y", "n").install()

        installer = self.installer()
        installer.record = json.loads(install_opencode.record_path().read_text())
        installer.undo()

        self.assertEqual(self.auth(), {})

    def test_a_gateway_key_that_existed_before_stays_after_uninstall(self):
        self.write_auth({"anthropic-gateway": {"type": "api", "key": "OLD"}})
        self.installer("2", "https://gw.example", "", "n", "NEW", "m", "s", "y", "n").install()  # saved key: no

        self.installer("y").uninstall()

        self.assertEqual(self.auth(), {"anthropic-gateway": {"type": "api", "key": "NEW"}})
        self.assertIn("anthropic-gateway", self.terminal.text())

    def test_the_key_file_stays_a_symlink(self):
        real = Path(self.home.name) / "dotfiles/auth.json"
        real.parent.mkdir()
        real.write_text("{}")
        link = Path(os.environ["XDG_DATA_HOME"]) / "opencode/auth.json"
        link.parent.mkdir(parents=True)
        link.symlink_to(real)

        self.installer(*self.GATEWAY, "y", "n").install()

        self.assertTrue(link.is_symlink())
        self.assertIn("anthropic-gateway", json.loads(real.read_text()))

    def test_ctrl_c_at_the_direct_login_offers_undo(self):
        self.shell.logins = set()
        self.shell.interactive = mock.Mock(side_effect=KeyboardInterrupt())

        code = self.installer("1", "y", "y").install()  # path, consent, undo

        self.assertEqual(code, 1)
        self.assertIsNone(self.read("opencode.json"))
        self.assertNotIn("Nothing more was changed", self.terminal.text())

    def test_a_key_with_a_control_character_is_refused_and_never_shown(self):
        connection = self.installer("2", "https://gw.example", "", "BAD\rKEY", "GOOD", "m", "s").ask_connection(
            {"opencode.json": {}})

        self.assertEqual(connection.provider, "anthropic-gateway")
        self.assertNotIn("BAD", self.terminal.text())
        self.assertEqual(self.web.calls[0][1]["x-api-key"], "GOOD")

    def test_the_small_model_default_without_haiku_is_the_model(self):
        self.web.models = ["aws/claude-opus-x", "aws/claude-sonnet-x"]

        connection = self.installer("2", "https://gw.example", "", "KEY", "", "").ask_connection({"opencode.json": {}})

        self.assertEqual((connection.model, connection.small_model), ("aws/claude-sonnet-x", "aws/claude-sonnet-x"))

    # ------------------------------------------------------------------------------- install
    def test_install_adds_the_stable_copy_to_both_config_files(self):
        code = self.installer("1", "y", "n").install()

        self.assertEqual(code, 0)
        self.assertEqual(self.read("opencode.json"), {"$schema": "https://opencode.ai/config.json",
                                                      "plugin": [str(self.plugin_copy / "index.js")]})
        self.assertEqual(self.read("tui.json"), {"$schema": "https://opencode.ai/tui.json",
                                                 "plugin": [str(self.plugin_copy / "tui.js")]})
        self.assertTrue((self.plugin_copy / "index.js").is_file())
        self.assertFalse((self.plugin_copy / "test").exists())

    def test_install_keeps_other_plugins_and_keys(self):
        self.write("opencode.json", {"model": "anthropic/claude-sonnet-5-5", "plugin": ["opencode-foo"]})

        self.installer("1", "y", "n").install()

        self.assertEqual(self.read("opencode.json"), {"model": "anthropic/claude-sonnet-5-5",
                                                      "plugin": ["opencode-foo", str(self.plugin_copy / "index.js")]})

    def test_install_replaces_a_cloned_copy_and_keeps_its_options(self):
        clone = Path(self.home.name) / "src/context-guru/opencode-plugin"
        clone.mkdir(parents=True)
        (clone / "index.js").write_text('console.log("opencode-context-guru: x")\n')
        (clone / "tui.js").write_text('// opencode-context-guru\n')
        self.write("opencode.json", {"plugin": [[str(clone / "index.js"), {"preset": "medium"}]]})
        self.write("tui.json", {"plugin": [str(clone / "tui.js")]})

        self.installer("1", "y", "n").install()

        self.assertEqual(self.read("opencode.json")["plugin"], [[str(self.plugin_copy / "index.js"),
                                                                 {"preset": "medium"}]])
        self.assertEqual(self.read("tui.json")["plugin"], [str(self.plugin_copy / "tui.js")])

    def test_second_install_adds_no_second_entry(self):
        self.installer("1", "y", "n").install()
        self.installer("1", "y", "n").install()

        self.assertEqual(self.read("opencode.json")["plugin"], [str(self.plugin_copy / "index.js")])
        self.assertEqual(self.read("tui.json")["plugin"], [str(self.plugin_copy / "tui.js")])

    def test_no_consent_changes_nothing(self):
        code = self.installer("1", "n").install()

        self.assertEqual(code, 0)
        self.assertFalse(self.config.exists())
        self.assertFalse(self.plugin_copy.exists())
        self.assertIn("context-guru stays off", self.terminal.text())

    def test_consent_text_names_routing_and_keep_alive_on_the_users_credential(self):
        self.installer("1", "n").install()

        text = self.terminal.text()
        self.assertIn("Anthropic and OpenAI requests", text)
        self.assertIn("your own credential", text)

    def test_jsonc_config_stops_with_the_entries_to_add_by_hand(self):
        self.config.mkdir(parents=True)
        (self.config / "opencode.json").write_text('{\n  // my comment\n  "plugin": []\n}\n')

        code = self.installer("1").install()

        self.assertEqual(code, 1)
        self.assertEqual((self.config / "opencode.json").read_text(), '{\n  // my comment\n  "plugin": []\n}\n')
        self.assertIn("is not plain JSON", self.terminal.text())
        self.assertFalse(self.plugin_copy.exists())

    def test_an_opencode_jsonc_file_stops_the_install(self):
        self.config.mkdir(parents=True)
        (self.config / "opencode.jsonc").write_text("{}\n")

        code = self.installer("1").install()

        self.assertEqual(code, 1)
        self.assertIn("opencode.jsonc", self.terminal.text())
        self.assertFalse((self.config / "opencode.json").exists())

    def test_backs_up_an_existing_config_before_writing(self):
        self.write("opencode.json", {"plugin": ["opencode-foo"]})

        self.installer("1", "y", "n").install()

        backup = install_opencode.state_root() / "installer-backup/opencode.json"
        self.assertEqual(json.loads(backup.read_text()), {"plugin": ["opencode-foo"]})

    # ------------------------------------------------------------------------------ OpenCode
    def npm_installs(self):
        return [call for call in self.npm_calls() if call[1] == "install"]

    def test_installs_the_latest_opencode_when_missing_after_a_yes(self):
        self.shell.opencode = None

        code = self.installer("1", "y", "y", "n").install()

        self.assertEqual(code, 0)
        self.assertEqual(self.npm_calls(), [
            ["npm", "view", "opencode-ai", "version", "--registry=https://registry.npmjs.org/"],
            ["npm", "install", "-g", "--registry=https://registry.npmjs.org/", "opencode-ai@1.19.6"]])
        self.assertTrue(json.loads((install_opencode.state_root() / "installer.json").read_text())
                        ["opencode_installed"])

    def test_no_to_installing_opencode_stops_and_changes_nothing(self):
        self.shell.opencode = None

        code = self.installer("1", "n").install()

        self.assertEqual(code, 1)
        self.assertEqual(self.npm_installs(), [])
        self.assertFalse(self.config.exists())

    def test_missing_opencode_and_no_npm_names_the_install_page(self):
        self.shell.opencode, self.shell.has_npm = None, False

        code = self.installer("1").install()

        self.assertEqual(code, 1)
        self.assertIn("https://opencode.ai/docs", self.terminal.text())

    def test_an_installed_opencode_without_npm_stays(self):
        self.shell.opencode, self.shell.has_npm = "1.19.5", False

        code = self.installer("1", "y", "n").install()

        self.assertEqual(code, 0)
        self.assertEqual(self.npm_calls(), [])
        self.assertIn("OpenCode 1.19.5 is installed", self.terminal.text())

    def test_npm_that_cannot_read_the_latest_version_names_the_registry_setting(self):
        self.shell.opencode, self.shell.npm_view_error = None, "E401 Unable to authenticate"

        code = self.installer("1").install()

        self.assertEqual(code, 1)
        self.assertIn("E401 Unable to authenticate", self.terminal.text())
        self.assertIn("CG_OC_NPM_REGISTRY", self.terminal.text())
        self.assertFalse(self.config.exists())

    def test_npm_that_cannot_read_the_latest_version_keeps_a_supported_opencode(self):
        self.shell.opencode, self.shell.npm_view_error = "1.19.5", "E401 Unable to authenticate"

        code = self.installer("1", "y", "n").install()  # no OpenCode question

        self.assertEqual(code, 0)
        self.assertEqual(self.npm_installs(), [])
        text = self.terminal.text()
        self.assertIn("cannot check for a newer OpenCode", text)
        self.assertIn("CG_OC_NPM_REGISTRY", text)
        self.assertIn("OpenCode 1.19.5 stays", text)

    def test_an_npm_failure_shows_npms_message_and_never_uses_sudo(self):
        self.shell.opencode, self.shell.npm_install_error = None, "EACCES: permission denied"

        code = self.installer("1", "y").install()

        self.assertEqual(code, 1)
        self.assertIn("EACCES: permission denied", self.terminal.text())
        self.assertNotIn("sudo", [arg for call in self.shell.calls for arg in call])
        self.assertFalse(self.config.exists())

    def test_an_older_opencode_is_updated_to_the_latest_after_a_yes(self):
        self.shell.opencode = "1.19.5"

        self.installer("1", "y", "y", "n").install()

        self.assertEqual(self.npm_installs()[0][-1], "opencode-ai@1.19.6")
        record = json.loads((install_opencode.state_root() / "installer.json").read_text())
        self.assertNotIn("opencode_installed", record)  # it was there before: uninstall must not offer to remove it

    def test_no_to_the_update_keeps_a_supported_opencode(self):
        self.shell.opencode = "1.19.5"

        code = self.installer("1", "n", "y", "n").install()

        self.assertEqual(code, 0)
        self.assertEqual(self.npm_installs(), [])
        self.assertIn("OpenCode 1.19.5 stays", self.terminal.text())

    def test_no_to_the_update_of_a_too_old_opencode_stops_the_install(self):
        self.shell.opencode = "1.17.0"

        code = self.installer("1", "n").install()

        self.assertEqual(code, 1)
        self.assertIn("1.18.29", self.terminal.text())
        self.assertFalse(self.config.exists())

    def test_the_install_uses_the_latest_version_as_npm_prints_it(self):
        self.shell.opencode, self.shell.latest = None, "1.21.0-rc.1"

        self.installer("1", "y", "y", "n").install()

        self.assertEqual(self.npm_installs()[0][-1], "opencode-ai@1.21.0-rc.1")

    def test_an_older_opencode_first_on_path_is_not_reported_as_updated(self):
        self.shell.opencode, self.shell.npm_shadowed = "1.19.5", True

        code = self.installer("1", "y", "n").install()  # update yes, consent no

        self.assertEqual(code, 0)
        text = self.terminal.text()
        self.assertNotIn("✓ OpenCode 1.19.5 updated", text)
        self.assertIn("still runs OpenCode 1.19.5", text)

    def test_the_tested_opencode_line_has_no_trailing_space(self):
        self.shell.opencode = self.shell.latest = "1.19.6"

        self.installer("1", "n").install()

        self.assertIn("OpenCode 1.19.6 is installed.", self.terminal.shown)

    def test_the_tested_opencode_gets_no_untested_note(self):
        code = self.installer("1", "y", "n").install()

        self.assertEqual(code, 0)
        self.assertEqual(self.npm_installs(), [])
        self.assertIn("OpenCode 1.19.6 is installed", self.terminal.text())
        self.assertNotIn("tested on OpenCode", self.terminal.text())

    def test_a_newer_opencode_names_the_tested_version(self):
        self.shell.opencode = self.shell.latest = "1.20.0"

        self.installer("1", "y", "n").install()

        self.assertIn("The plugin is tested on OpenCode 1.19.6 only.", self.terminal.text())

    def test_a_newer_pre_release_is_never_downgraded(self):
        self.shell.opencode = "1.20.0-beta.1"

        code = self.installer("1", "y", "n").install()  # no OpenCode question

        self.assertEqual(code, 0)
        self.assertEqual(self.npm_installs(), [])
        self.assertIn("OpenCode 1.20.0 is installed", self.terminal.text())

    def test_an_opencode_whose_version_cannot_be_read_stays_after_a_yes(self):
        self.shell.opencode_version_text = "opencode dev build"

        code = self.installer("1", "y", "y", "n").install()  # go on with it, consent, no test prompt

        self.assertEqual(code, 0)
        self.assertEqual(self.npm_installs(), [])
        self.assertIn("cannot read the version", self.terminal.text())
        self.assertNotIn("opencode_installed", json.loads(install_opencode.record_path().read_text()))

    def test_an_opencode_whose_version_cannot_be_read_and_a_no_stops(self):
        self.shell.opencode_version_text = "opencode dev build"

        code = self.installer("1", "n").install()

        self.assertEqual(code, 1)
        self.assertFalse(self.config.exists())

    # -------------------------------------------------------------------------- test prompt
    def test_test_prompt_reports_the_proxy_up(self):
        code = self.installer("1", "y", "y").install()

        self.assertEqual(code, 0)
        self.assertIn("✓ The proxy started, and OpenCode answered", self.terminal.text())

    def test_test_prompt_that_fails_is_not_reported_as_working(self):
        for failure in ("exit", "error-exit-0"):
            with self.subTest(failure=failure):
                self.shell.run_fails = failure

                self.installer("1", "y", "y").install()

                text = self.terminal.text()
                self.assertNotIn("✓ The proxy started, and OpenCode answered", text)
                self.assertIn("The proxy started, but OpenCode could not answer", text)
                self.assertIn("Anthropic API key is missing", text)
                self.assertIn("opencode auth login", text)

    def test_test_prompt_stops_its_own_proxy_and_removes_its_state(self):
        self.installer("1", "y", "y").install()

        resets = [call for call in self.shell.calls if call[0] == "sh" and call[1].endswith("context-guru-reset")]
        self.assertEqual(len(resets), 1)
        project = Path(resets[0][1]).parent
        self.assertEqual(project.parent, install_opencode.state_root())
        self.assertFalse(project.exists())

    def test_an_opencode_first_on_path_that_is_still_old_stops_before_consent(self):
        self.shell.opencode, self.shell.npm_shadowed = "1.17.0", True

        code = self.installer("1", "y").install()  # one question only: the update

        self.assertEqual(code, 1)
        self.assertIn("still runs OpenCode 1.17.0", self.terminal.text())
        self.assertIn("/usr/local/bin/opencode", self.terminal.text())
        self.assertFalse(self.config.exists())

    def test_carried_options_with_a_preset_change_the_consent_text(self):
        clone = Path(self.home.name) / "src/opencode-plugin"
        clone.mkdir(parents=True)
        (clone / "index.js").write_text("// opencode-context-guru\n")
        self.write("opencode.json", {"plugin": [[str(clone / "index.js"), {"preset": "medium"}]]})

        self.installer("1", "n").install()

        self.assertIn("The preset is medium", self.terminal.text())
        self.assertNotIn("The preset is off", self.terminal.text())

    def test_install_writes_through_a_symlinked_config_and_keeps_the_link(self):
        dotfiles = Path(self.home.name) / "dotfiles/opencode.json"
        dotfiles.parent.mkdir(parents=True)
        dotfiles.write_text('{"plugin": ["opencode-foo"]}\n')
        self.config.mkdir(parents=True)
        (self.config / "opencode.json").symlink_to(dotfiles)

        self.installer("1", "y", "n").install()

        self.assertTrue((self.config / "opencode.json").is_symlink())
        self.assertEqual(json.loads(dotfiles.read_text())["plugin"],
                         ["opencode-foo", str(self.plugin_copy / "index.js")])

    def test_install_keeps_the_config_file_mode(self):
        self.write("opencode.json", {"plugin": []})
        (self.config / "opencode.json").chmod(0o644)

        self.installer("1", "y", "n").install()

        self.assertEqual((self.config / "opencode.json").stat().st_mode & 0o777, 0o644)

    # ----------------------------------------------------------------------------- uninstall
    def test_uninstall_removes_only_what_install_added(self):
        self.write("opencode.json", {"model": "x", "plugin": ["opencode-foo"]})
        self.installer("1", "y", "n").install()

        code = self.installer("y").uninstall()

        self.assertEqual(code, 0)
        self.assertEqual(self.read("opencode.json"), {"model": "x", "plugin": ["opencode-foo"]})
        self.assertFalse((self.config / "tui.json").exists())  # the installer created it
        self.assertFalse(self.plugin_copy.parent.exists())  # no empty folder is left
        self.assertFalse(install_opencode.state_root().exists())

    def test_uninstall_stops_each_projects_proxy(self):
        self.installer("1", "y", "n").install()
        project = install_opencode.state_root() / "0123456789abcdef"
        project.mkdir(parents=True)
        (project / "context-guru-reset").write_text("#!/bin/sh\n")

        self.installer("y").uninstall()

        self.assertIn(["sh", str(project / "context-guru-reset")], self.shell.calls)

    def test_uninstall_keeping_local_data_deletes_only_the_installers_files(self):
        self.installer("1", "y", "n").install()
        log = install_opencode.state_root() / "0123456789abcdef/proxy.log"
        log.parent.mkdir(parents=True)
        log.write_text("log\n")

        self.installer("n").uninstall()

        self.assertTrue(log.exists())
        self.assertFalse((install_opencode.state_root() / "installer.json").exists())
        self.assertFalse((install_opencode.state_root() / "installer-backup").exists())

    def test_uninstall_offers_to_remove_opencode_only_when_it_installed_it(self):
        self.shell.opencode = None
        self.installer("1", "y", "y", "n").install()

        self.installer("y", "y").uninstall()

        self.assertEqual(self.npm_calls()[-1], ["npm", "uninstall", "-g", "opencode-ai"])

    def test_uninstall_leaves_an_opencode_it_did_not_install(self):
        self.installer("1", "y", "n").install()

        self.installer("y").uninstall()  # one question only: the local data

        self.assertEqual([call for call in self.npm_calls() if call[1] == "uninstall"], [])

    def test_uninstall_with_a_jsonc_file_still_stops_proxies_and_removes_the_copy(self):
        self.installer("1", "y", "n").install()
        project = install_opencode.state_root() / "0123456789abcdef"
        project.mkdir(parents=True)
        (project / "context-guru-reset").write_text("#!/bin/sh\n")
        jsonc = '{\n  // mine\n  "plugin": ["%s"]\n}\n' % (self.plugin_copy / "index.js")
        (self.config / "opencode.json").write_text(jsonc)

        code = self.installer("y").uninstall()

        self.assertEqual(code, 1)  # not finished: one entry is for the user to remove
        self.assertIn(["sh", str(project / "context-guru-reset")], self.shell.calls)
        self.assertEqual((self.config / "opencode.json").read_text(), jsonc)
        self.assertFalse(self.read("tui.json"))  # the plain file is done
        self.assertFalse(self.plugin_copy.exists())
        text = self.terminal.text()
        self.assertIn(f"remove this entry by hand: \"{self.plugin_copy / 'index.js'}\"", text)
        self.assertNotIn("To install it by hand", text)

    def test_uninstall_removes_the_stable_entry_when_the_copy_is_already_gone(self):
        self.write("opencode.json", {"plugin": ["opencode-foo"]})
        self.installer("1", "y", "n").install()
        shutil.rmtree(self.plugin_copy)

        self.installer("y").uninstall()

        self.assertEqual(self.read("opencode.json"), {"plugin": ["opencode-foo"]})

    def test_uninstall_removes_a_cloned_copy_entry_too(self):
        clone = Path(self.home.name) / "src/opencode-plugin"
        clone.mkdir(parents=True)
        (clone / "index.js").write_text("// opencode-context-guru\n")
        self.write("opencode.json", {"plugin": ["opencode-foo", str(clone / "index.js")]})

        self.installer("y").uninstall()

        self.assertEqual(self.read("opencode.json"), {"plugin": ["opencode-foo"]})


if __name__ == "__main__":
    unittest.main()
