import contextlib, importlib.util, io, json, os, socket, sys, types, unittest
import hashlib
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile
from unittest.mock import MagicMock

HERE = os.path.dirname(os.path.abspath(__file__))

def load_relay():
    spec = importlib.util.spec_from_file_location("awgm_relay", os.path.join(HERE, "awgm-relay.py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod

class InstallModeTest(unittest.TestCase):
    def test_run_install_bootstrap_builds_full_install_script(self):
        relay = load_relay()
        captured = {}

        # Stub network/terminal so only orchestration + script-build runs.
        relay.opener = lambda cfg: (object(), object())
        relay.login_if_needed = lambda op, cfg: None

        # Track which api_paths were requested (for cleanup assertions).
        requested_paths = []

        def fake_request(op, cfg, method, api_path, body=None):
            requested_paths.append(api_path)
            if api_path == "/api/system/info":
                return {"data": {"goArch": "arm64"}}
            return {"data": {}}
        relay.request = fake_request

        relay.ensure_terminal = lambda op, cfg: None

        # Use a MagicMock so ws_connect returns a socket whose .close() is trackable.
        fake_sock = MagicMock()
        relay.ws_connect = lambda cfg, jar: fake_sock

        relay.ws_send = lambda sock, opcode, payload: None
        relay.send_resize = lambda sock, cols=120, rows=40: None
        relay.login_terminal = lambda sock, cfg: None

        def fake_run_bootstrap(sock, cfg):
            captured["script"] = cfg.get("bootstrap_script") or ""
        relay.run_bootstrap = fake_run_bootstrap

        cfg = {
            "mode": "bootstrap_install",
            "base_url": "https://awg.example",
            "nickname": "client-g",
            "target_version": "v0.13.8",
            "backend_url": "https://wgmon.example",
            "raw_token": "tok-deadbeef",
            "release_base": "https://wgmon.example/v1/releases/download",
            "init_script": "#!/bin/sh\necho init",
            "terminal_user": "root",
            "terminal_password": "rootpw",
            "checksums": {
                "wg-monitor-agent-linux-arm64": "aa11bb22",
                "wg-monitor-agent-linux-mipsle": "cc33dd44",
            },
        }
        stdout_buf = io.StringIO()
        with contextlib.redirect_stdout(stdout_buf):
            relay.run_install_bootstrap(cfg)

        s = captured["script"]
        self.assertIn("NICKNAME='client-g'", s)
        self.assertIn("v0.13.8/wg-monitor-agent-linux-arm64", s)
        self.assertIn("EXPECTED_SHA='aa11bb22'", s)
        self.assertIn('token: "tok-deadbeef"', s)
        self.assertIn('url: "https://wgmon.example"', s)

        # Cleanup assertions: socket must be closed and terminal must be stopped.
        fake_sock.close.assert_called()
        self.assertIn("/api/terminal/stop", requested_paths,
                      "expected /api/terminal/stop to be called in finally-cleanup")

        # --- __WG_STEP__ progress markers (Task 7 / B7) --------------------
        #
        # Router-side markers: the rendered bootstrap script must "echo" each
        # marker (never emit a bare "__WG_STEP__..." as the first token of a
        # command -- the Go parser strict-prefix-matches trimmed stdout
        # lines, and an echoed COMMAND line must not itself parse as a
        # marker), in checklist order.
        marker_lines = [
            "echo __WG_STEP__ downloading",
            "echo __WG_STEP__ checksum_ok",
            "echo __WG_STEP__ config_written",
            "echo __WG_STEP__ init_installed",
            "echo __WG_STEP__ service_started",
        ]
        for marker_line in marker_lines:
            self.assertIn(marker_line, s)
        positions = [s.index(line) for line in marker_lines]
        self.assertEqual(positions, sorted(positions),
                          "step markers must appear in checklist order in the rendered script")

        # Token safety: the raw token must appear ONLY inside the quoted
        # config heredoc, never on a __WG_STEP__ line -- the Go side stores a
        # marker's detail argument UNREDACTED in the visible job step.
        token = cfg["raw_token"]
        self.assertIn(token, s, "sanity: token should still be present in the config heredoc")
        for line in s.splitlines():
            if "__WG_STEP__" in line:
                self.assertNotIn(token, line,
                                  "raw token must never appear on a __WG_STEP__ line: %r" % line)

        # Python-side markers: terminal_connected/arch_detected are printed
        # directly by the relay process itself (not part of the router-side
        # script). login_terminal is stubbed to a no-op above, so only
        # arch_detected (printed right after normalize_arch in
        # run_install_bootstrap) is observable in this test.
        printed = stdout_buf.getvalue()
        self.assertIn("__WG_STEP__ arch_detected arm64", printed)
        self.assertNotIn(cfg["raw_token"], printed,
                          "raw token must never appear in relay stdout prints")


class ConfigPublicationTest(unittest.TestCase):
    def run_local_script(self, script, root, fail_chmod=False):
        bin_path = root / "bin"
        bin_path.mkdir()
        chmod = shutil.which("chmod")
        for name, text in {
            "curl": '#!/bin/sh\nprintf mock-binary > "$4"\n',
            "chmod": f'''#!/bin/sh
case "$1:$2" in
  600:"$TEST_ROOT"/*|0600:"$TEST_ROOT"/*)
    [ ! -s "$2" ] || exit 78
    [ "$TEST_FAIL_CHMOD" = false ] || exit 79
    ;;
esac
exec '{chmod}' "$@"
''',
        }.items():
            path = bin_path / name
            path.write_text(text)
            path.chmod(0o700)
        return subprocess.run(
            ["sh", "-c", "umask 022\n" + script],
            env={**os.environ, "PATH": str(bin_path) + os.pathsep + os.environ.get("PATH", ""),
                 "TEST_ROOT": str(root), "TEST_FAIL_CHMOD": str(fail_chmod).lower()},
            capture_output=True, text=True, timeout=10,
        )

    @unittest.skipUnless(shutil.which("sha256sum"), "sha256sum unavailable")
    def test_bootstrap_publishes_private_config_and_respects_deferred_start(self):
        for fail_chmod in (False, True):
            with self.subTest(fail_chmod=fail_chmod), tempfile.TemporaryDirectory() as temp_dir:
                root = Path(temp_dir)
                opt = root / "opt"
                config = opt / "etc/wg-monitor/config.yaml"
                old = "agent:\n  nickname: router\nbackend:\n  token: old-fixture\n"
                config.parent.mkdir(parents=True)
                config.write_text(old)
                config.chmod(0o644)
                relay = load_relay()
                script = relay.build_deferred_bootstrap_script({
                    "nickname": "router", "target_version": "v0.13.8",
                    "release_base": "https://backend.example.test/releases",
                    "expected_sha": hashlib.sha256(b"mock-binary").hexdigest(),
                    "init_script": "#!/bin/sh\ntouch \"$TEST_ROOT/service-started\"",
                }, "https://backend.example.test", "new-fixture", "arm64", defer_start=True)
                result = self.run_local_script(script.replace("/opt", str(opt)), root, fail_chmod)
                if fail_chmod:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertEqual(config.read_text(), old)
                    self.assertNotIn("__WG_STEP__ config_written", result.stdout)
                    self.assertEqual(list(config.parent.iterdir()), [config])
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn('token: "new-fixture"', config.read_text())
                    self.assertEqual(stat.S_IMODE(config.stat().st_mode), 0o600)
                    backups = list(config.parent.glob("config.yaml.bak-awgm-*"))
                    self.assertEqual(len(backups), 1)
                    self.assertEqual(backups[0].read_text(), old)
                    self.assertEqual(stat.S_IMODE(backups[0].stat().st_mode), 0o600)
                    self.assertIn("__WG_STEP__ config_written", result.stdout)
                    self.assertIn("service start deferred", result.stdout)
                self.assertFalse((root / "service-started").exists())

    def test_terminal_bootstrap_leaves_unrelated_old_script_untouched(self):
        relay = load_relay()
        for fail_chmod in (False, True):
            with self.subTest(fail_chmod=fail_chmod), tempfile.TemporaryDirectory() as temp_dir:
                root = Path(temp_dir)
                old_stage = root / "wg-monitor-bootstrap.sh"
                old_stage.write_text("unrelated fixture")

                def execute_payload(_, payload):
                    payload = payload.replace("/tmp/wg-monitor-bootstrap", str(root / "wg-monitor-bootstrap"))
                    result = self.run_local_script(payload, root, fail_chmod)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    relay.ws_recv = lambda _: result.stdout

                relay.send_input = execute_payload
                config = {"bootstrap_script": 'touch "$TEST_ROOT/payload-ran"'}
                with contextlib.redirect_stdout(io.StringIO()):
                    if fail_chmod:
                        with self.assertRaisesRegex(relay.RelayError, "bootstrap script failed: 1"):
                            relay.run_bootstrap(object(), config)
                    else:
                        relay.run_bootstrap(object(), config)
                self.assertTrue(old_stage.is_file(), "bootstrap removed an unrelated file")
                self.assertEqual(old_stage.read_text(), "unrelated fixture")
                self.assertEqual(list(root.glob("wg-monitor-bootstrap*")), [old_stage])
                self.assertEqual((root / "payload-ran").is_file(), not fail_chmod)


class LoginTerminalStepMarkerTest(unittest.TestCase):
    """login_terminal must print terminal_connected on BOTH success paths:
    the explicit shell-prompt match, and the "already at a shell, first read
    just timed out before any login/password exchange began" fast path."""

    def test_prints_terminal_connected_on_shell_prompt_match(self):
        relay = load_relay()
        relay.ws_recv = lambda sock: "root@Keenetic:~# "
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = relay.login_terminal(object(), {})
        self.assertIn("__WG_STEP__ terminal_connected", buf.getvalue())
        self.assertIn("root@Keenetic:~# ", out)

    def test_terminal_connected_confirmed_on_timeout_via_shell_probe(self):
        relay = load_relay()
        sent = []
        queue = []

        def fake_recv(sock):
            if queue:
                return queue.pop(0)
            raise socket.timeout()

        def fake_send(sock, text):
            sent.append(text)
            if "WG_SHELL" in text:
                queue.append("__WG_SHELL_OK__\n")

        clock = [0.0]
        def fake_time():
            clock[0] += 0.5
            return clock[0]

        relay.ws_recv = fake_recv
        relay.send_input = fake_send
        relay.time = types.SimpleNamespace(time=fake_time)
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = relay.login_terminal(object(), {})
        self.assertIn("__WG_STEP__ terminal_connected", buf.getvalue())
        self.assertIn("__WG_SHELL_OK__", out)
        self.assertEqual(sent[0], "\n")

    def test_slow_keendns_banner_after_timeouts_still_logs_in(self):
        relay = load_relay()
        sent = []
        frames = [socket.timeout(), socket.timeout(), "Keenetic login: ", "Password: ", "\nroot@Keenetic:~# "]

        def fake_recv(sock):
            item = frames.pop(0) if frames else socket.timeout()
            if isinstance(item, Exception):
                raise item
            return item

        relay.ws_recv = fake_recv
        relay.send_input = lambda sock, text: sent.append(text)
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            relay.login_terminal(object(), {"terminal_user": "root", "terminal_password": "secret"})
        self.assertEqual(sent, ["root\n", "secret\n"])
        self.assertIn("__WG_STEP__ terminal_connected", buf.getvalue())

    def test_run_bootstrap_exports_opt_path_and_chunks_large_payload(self):
        relay = load_relay()
        sent = []
        relay.send_input = lambda sock, text: sent.append(text)
        relay.ws_recv = lambda sock: "__WG_MONITOR_DONE__0\n"
        large_script = "\n".join(f"echo line-{i:04d}-xxxxxxxxxx" for i in range(120))
        with contextlib.redirect_stdout(io.StringIO()):
            relay.run_bootstrap(object(), {"bootstrap_script": large_script})
        self.assertGreater(len(sent), 1)
        joined = "".join(sent)
        self.assertIn('PATH="/opt/sbin:/opt/bin:', joined)
        self.assertLess(joined.index('PATH="/opt/sbin:/opt/bin:'), joined.index("mktemp /tmp/wg-monitor-bootstrap"))
        for chunk in sent:
            self.assertLessEqual(len(chunk), 1024)

    def test_terminal_connected_printed_before_arch_detected(self):
        relay = load_relay()
        relay.opener = lambda cfg: (object(), object())
        relay.login_if_needed = lambda op, cfg: None
        relay.request = lambda op, cfg, method, api_path, body=None: {"data": {"goArch": "arm64"}} if api_path == "/api/system/info" else {"data": {}}
        relay.ensure_terminal = lambda op, cfg: None
        relay.ws_connect = lambda cfg, jar: MagicMock()
        relay.ws_send = lambda sock, opcode, payload: None
        relay.send_resize = lambda sock, cols=120, rows=40: None
        relay.ws_recv = lambda sock: "root@Keenetic:~# "
        relay.run_bootstrap = lambda sock, cfg: None
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            relay.run_install_bootstrap({
                "mode": "bootstrap_install",
                "base_url": "https://awg.example",
                "nickname": "r1",
                "target_version": "v0.70.1",
                "backend_url": "https://wgmon.example",
                "raw_token": "tok",
                "release_base": "https://wgmon.example/v1/releases/download",
                "init_script": "#!/bin/sh\ntrue",
                "checksums": {"wg-monitor-agent-linux-arm64": "aa11"},
            })
        out = buf.getvalue()
        self.assertLess(out.index("__WG_STEP__ terminal_connected"), out.index("__WG_STEP__ arch_detected arm64"))


class DownloadResolveIPTest(unittest.TestCase):
    """The bootstrap fetch() must pin the download to a fixed IP (curl
    --resolve, /etc/hosts fallback for wget) when download_resolve_ip is set,
    so a router whose DNS can't resolve the backend still downloads the agent
    during repair — and must be byte-identical to the plain fetch when unset."""

    BASE = {
        "nickname": "client-c",
        "target_version": "v0.14.1",
        "release_base": "https://wgmonitor.example.com/v1/releases/download",
        "expected_sha": "ab" * 32,
        "init_script": "#!/bin/sh\ntrue",
    }

    def _script(self, **extra):
        relay = load_relay()
        cfg = dict(self.BASE, **extra)
        return relay.build_deferred_bootstrap_script(cfg, "https://wgmon.example", "tok", "arm64")

    def test_no_resolve_ip_keeps_plain_fetch(self):
        s = self._script()
        self.assertNotIn("--resolve", s)
        self.assertNotIn("RESOLVE_", s)
        self.assertIn('curl -fsSL "$url" -o "$dst"', s)

    def test_resolve_ip_pins_curl_and_wget(self):
        s = self._script(download_resolve_ip="203.0.113.207")
        self.assertIn("RESOLVE_HOST='wgmonitor.example.com'", s)
        self.assertIn("RESOLVE_IP='203.0.113.207'", s)
        self.assertIn("RESOLVE_PORT='443'", s)
        self.assertIn('curl --resolve "$RESOLVE_HOST:$RESOLVE_PORT:$RESOLVE_IP" -fsSL "$url" -o "$dst"', s)
        # wget fallback: temporary /etc/hosts entry, added then removed.
        self.assertIn("/etc/hosts", s)
        # TLS stays validated against the hostname — never curl -k / IP-in-URL.
        self.assertNotIn("curl -k", s)
        self.assertNotIn("--insecure", s)

    def test_start_script_exports_entware_path(self):
        relay = load_relay()
        s = relay.build_deferred_start_script("client-c")
        self.assertIn('PATH="/opt/sbin:/opt/bin:${PATH:-/usr/sbin:/usr/bin:/sbin:/bin}"', s)
        self.assertIn("export PATH", s)


class BootstrapHTTPSFallbackTest(unittest.TestCase):
    """End-to-end shell execution tests verifying Entware PATH precedence and
    BusyBox wget (no HTTPS) fallback via opkg install curl/wget-ssl."""

    def _setup_isolated_env(self, root):
        opt = root / "opt"
        opt_bin = opt / "bin"
        opt_sbin = opt / "sbin"
        sys_bin = root / "sysbin"
        for d in (opt_bin, opt_sbin, sys_bin):
            d.mkdir(parents=True, exist_ok=True)
        for tool in ("mkdir", "sed", "head", "sha256sum", "awk", "mktemp", "chmod", "cat", "mv", "rm", "date", "grep", "echo", "printf", "touch"):
            resolved = shutil.which(tool)
            if resolved:
                os.symlink(resolved, sys_bin / tool)
        return opt, opt_bin, sys_bin

    def _run_bootstrap(self, script, root, opt, sys_bin, env_extra=None):
        patched = script.replace("/opt", str(opt))
        # Preserve /opt path inside agent.yaml state.path only if needed; here it's harmless either way.
        env = {
            "PATH": str(sys_bin),
            "TEST_ROOT": str(root),
            "TEST_OPT_BIN": str(opt / "bin"),
        }
        if env_extra:
            env.update(env_extra)
        sh_bin = shutil.which("sh") or "/bin/sh"
        return subprocess.run(
            [sh_bin, "-c", patched],
            env=env,
            capture_output=True,
            text=True,
            timeout=10,
        )

    @unittest.skipUnless(shutil.which("sha256sum"), "sha256sum unavailable")
    def test_entware_curl_beats_firmware_busybox_wget(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            opt, opt_bin, sys_bin = self._setup_isolated_env(root)
            (sys_bin / "wget").write_text("#!/bin/sh\necho 'wget: not an http or ftp url' >&2\nexit 1\n")
            (sys_bin / "wget").chmod(0o700)
            (opt_bin / "curl").write_text('#!/bin/sh\nprintf mock-binary > "$4"\n')
            (opt_bin / "curl").chmod(0o700)

            relay = load_relay()
            script = relay.build_deferred_bootstrap_script({
                "nickname": "vvarg",
                "target_version": "v0.69.1",
                "release_base": "https://wgmon.example/v1/releases/download",
                "expected_sha": hashlib.sha256(b"mock-binary").hexdigest(),
                "init_script": "#!/bin/sh\ntouch \"$TEST_ROOT/started\"",
            }, "https://wgmon.example", "tok", "mipsle", defer_start=True)

            res = self._run_bootstrap(script, root, opt, sys_bin)
            self.assertEqual(res.returncode, 0, res.stderr + res.stdout)
            self.assertTrue((opt / "bin/wg-monitor").is_file())
            self.assertIn("__WG_STEP__ checksum_ok", res.stdout)

    @unittest.skipUnless(shutil.which("sha256sum"), "sha256sum unavailable")
    def test_busybox_wget_falls_back_to_opkg_curl(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            opt, opt_bin, sys_bin = self._setup_isolated_env(root)
            (sys_bin / "wget").write_text('#!/bin/sh\necho "wget: not an http or ftp url: $2" >&2\nexit 1\n')
            (sys_bin / "wget").chmod(0o700)
            (opt_bin / "opkg").write_text(
                '#!/bin/sh\n'
                'case "$1:$2" in\n'
                '  update:*) exit 1 ;;\n'
                '  install:curl)\n'
                '    printf \'#!/bin/sh\\nprintf mock-binary > "$4"\\n\' > "$TEST_OPT_BIN/curl"\n'
                '    chmod 700 "$TEST_OPT_BIN/curl"\n'
                '    exit 0 ;;\n'
                '  *) exit 1 ;;\n'
                'esac\n'
            )
            (opt_bin / "opkg").chmod(0o700)

            relay = load_relay()
            script = relay.build_deferred_bootstrap_script({
                "nickname": "vvarg",
                "target_version": "v0.69.1",
                "release_base": "https://wgmon.example/v1/releases/download",
                "expected_sha": hashlib.sha256(b"mock-binary").hexdigest(),
                "init_script": "#!/bin/sh\ntrue",
            }, "https://wgmon.example", "tok", "mipsle", defer_start=True)

            res = self._run_bootstrap(script, root, opt, sys_bin)
            self.assertEqual(res.returncode, 0, res.stderr + res.stdout)
            self.assertIn("Installing HTTPS downloader via opkg...", res.stdout)
            self.assertIn("__WG_STEP__ checksum_ok", res.stdout)

    @unittest.skipUnless(shutil.which("sha256sum"), "sha256sum unavailable")
    def test_resolve_ip_busybox_wget_falls_back_to_opkg_curl_resolve(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            opt, opt_bin, sys_bin = self._setup_isolated_env(root)
            hosts = root / "hosts"
            hosts.write_text("127.0.0.1 localhost\n")
            (sys_bin / "wget").write_text('#!/bin/sh\necho "wget: not an http or ftp url: $2" >&2\nexit 1\n')
            (sys_bin / "wget").chmod(0o700)
            (opt_bin / "opkg").write_text(
                '#!/bin/sh\n'
                'case "$1:$2" in\n'
                '  update:*) exit 0 ;;\n'
                '  install:curl)\n'
                '    cat > "$TEST_OPT_BIN/curl" <<\'EOF\'\n'
                '#!/bin/sh\n'
                'echo "$*" > "$TEST_ROOT/curl-args"\n'
                'printf mock-binary > "$6"\n'
                'EOF\n'
                '    chmod 700 "$TEST_OPT_BIN/curl"\n'
                '    exit 0 ;;\n'
                '  *) exit 1 ;;\n'
                'esac\n'
            )
            (opt_bin / "opkg").chmod(0o700)

            relay = load_relay()
            script = relay.build_deferred_bootstrap_script({
                "nickname": "vvarg",
                "target_version": "v0.69.1",
                "release_base": "https://wgmon.example/v1/releases/download",
                "download_resolve_ip": "203.0.113.207",
                "expected_sha": hashlib.sha256(b"mock-binary").hexdigest(),
                "init_script": "#!/bin/sh\ntrue",
            }, "https://wgmon.example", "tok", "mipsle", defer_start=True)
            script = script.replace("/etc/hosts", str(hosts))

            res = self._run_bootstrap(script, root, opt, sys_bin)
            self.assertEqual(res.returncode, 0, res.stderr + res.stdout)
            self.assertIn("--resolve wgmon.example:443:203.0.113.207", (root / "curl-args").read_text())
            self.assertEqual(hosts.read_text(), "127.0.0.1 localhost\n")

    @unittest.skipUnless(shutil.which("sha256sum"), "sha256sum unavailable")
    def test_busybox_wget_without_opkg_exits_12(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            opt, _, sys_bin = self._setup_isolated_env(root)
            (sys_bin / "wget").write_text('#!/bin/sh\necho "wget: not an http or ftp url: $2" >&2\nexit 1\n')
            (sys_bin / "wget").chmod(0o700)

            relay = load_relay()
            script = relay.build_deferred_bootstrap_script({
                "nickname": "vvarg",
                "target_version": "v0.69.1",
                "release_base": "https://wgmon.example/v1/releases/download",
                "expected_sha": "ab" * 32,
                "init_script": "#!/bin/sh\ntrue",
            }, "https://wgmon.example", "tok", "mipsle", defer_start=True)

            res = self._run_bootstrap(script, root, opt, sys_bin)
            self.assertEqual(res.returncode, 12, res.stderr + res.stdout)
            self.assertIn("not an http or ftp url", res.stderr)
            self.assertIn("HTTPS downloader (curl/wget-ssl) unavailable", res.stderr)

    def test_confirm_shell_timeout_not_root_auth_failed_and_system_info_skips_stop(self):
        relay = load_relay()

        class DummyTimeoutSock:
            def __init__(self, chunks):
                self.chunks = list(chunks)
                self.sent = []

        orig_send = relay.send_input
        orig_recv = relay.ws_recv
        orig_opener = relay.opener
        orig_request = relay.request
        try:
            # 1) Timeout without login_refused must NOT emit ROOT_LOGIN_REFUSED / root_auth_failed.
            def fake_send(sock, data):
                sock.sent.append(data)

            def fake_recv_timeout(_sock):
                raise relay.socket.timeout("timed out")

            relay.send_input = fake_send
            relay.ws_recv = fake_recv_timeout
            with self.assertRaises(relay.RelayError) as ctx_to:
                relay.confirm_shell(DummyTimeoutSock([]))
            self.assertNotEqual(str(ctx_to.exception), relay.ROOT_LOGIN_REFUSED)
            self.assertIsNone(relay.err_code(ctx_to.exception))

            # 2) Explicit Login incorrect inside confirm_shell still maps to root_auth_failed.
            chunks = ["Login incorrect\n"]
            relay.ws_recv = lambda _s: chunks.pop(0) if chunks else (_ for _ in ()).throw(relay.socket.timeout("timed out"))
            with self.assertRaises(relay.RelayError) as ctx_ref:
                relay.confirm_shell(DummyTimeoutSock([]))
            self.assertEqual(relay.err_code(ctx_ref.exception), "root_auth_failed")

            # 3) mode == "system_info" must NOT call POST /api/terminal/stop in finally.
            calls = []
            relay.opener = lambda _cfg: (object(), [])

            def fake_request(_op, _cfg, method, path, *_a, **_kw):
                calls.append((method, path))
                return {"arch": "aarch64"}

            relay.request = fake_request
            with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as tf:
                json.dump({"mode": "system_info", "base_url": "https://router.example"}, tf)
                cfg_path = tf.name
            try:
                old_argv = sys.argv
                sys.argv = ["awgm-relay.py", cfg_path]
                relay.main()
            finally:
                sys.argv = old_argv
                os.unlink(cfg_path)
            self.assertEqual(calls, [("GET", "/api/system/info")])
        finally:
            relay.send_input = orig_send
            relay.ws_recv = orig_recv
            relay.opener = orig_opener
            relay.request = orig_request

    def test_render_agent_config_matches_external_reach_and_dns_threshold(self):
        relay = load_relay()
        rendered = relay.build_agent_config(
            {"nickname": "keen-test"},
            "https://wgmon.example",
            "tok-123",
        )
        self.assertIn(
            "checks:\n  dns:\n    auto_discover: true\n    test_domain: \"example.com\"\n",
            rendered,
        )
        self.assertIn(
            "external_reach:\n  enabled: true\n  bind_to_default: true\n  fail_threshold: 2\n",
            rendered,
        )


if __name__ == "__main__":
    unittest.main()
