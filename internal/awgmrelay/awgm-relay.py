#!/usr/bin/env python3
import base64
import datetime
import hashlib
import hmac
import http.client
import http.cookiejar
import ipaddress
import json
import os
import re
import secrets
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

MARKER = "__WG_MONITOR_DONE__"
JSON_MARKER = "__WG_MONITOR_JSON__"
DEFERRED_CONFIRM_TIMEOUT_SECONDS = 180
DEFERRED_CONFIRM_POLL_SECONDS = 5
DEFERRED_HEARTBEAT_FRESH_SECONDS = 300
DEFERRED_HEARTBEAT_FUTURE_SKEW_SECONDS = 120
WS_MAX_HEADER_BYTES = 64 * 1024
WS_MAX_FRAME_BYTES = 32 * 1024 * 1024  # Match x/net/websocket.DefaultMaxPayloadBytes.
WS_READ_CHUNK_BYTES = 64 * 1024
WS_READ_TIMEOUT_SECONDS = 20
SHELL_MAX_OUTPUT_CHARS = 64 * 1024
BOOTSTRAP_MAX_OUTPUT_BYTES = 32 * 1024 * 1024

# Match the Revive Go probe: exclude special-use ranges, including IPv6
# transition ranges that can translate the destination address.
GLOBAL_IPV6 = ipaddress.ip_network("2000::/3")
NON_PUBLIC_PANEL_NETWORKS = tuple(ipaddress.ip_network(prefix) for prefix in (
    "0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
    "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
    "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
))

class RelayError(Exception):
    pass

def load_config(path):
    with open(path, "r", encoding="utf-8") as f:
        return json.load(f)

def base_url(cfg):
    return cfg["base_url"].rstrip("/")

def auth_header(cfg):
    api_key = (cfg.get("api_key") or "").strip()
    if api_key:
        return "Bearer " + api_key
    login = cfg.get("login") or ""
    password = cfg.get("password") or ""
    if not login and not password:
        return ""
    token = base64.b64encode((login + ":" + password).encode("utf-8")).decode("ascii")
    return "Basic " + token

def require_public_panel(cfg):
    required = cfg.get("require_public_panel", False)
    if not isinstance(required, bool):
        raise RelayError("invalid AWG Manager public destination setting")
    if required and urllib.parse.urlsplit(base_url(cfg)).scheme != "https":
        raise RelayError("public AWG Manager panel requires HTTPS")
    return required

def is_public_panel_address(family, address):
    if family not in (socket.AF_INET, socket.AF_INET6) or (family == socket.AF_INET6 and address[3]):
        return False
    try:
        ip = ipaddress.ip_address(socket.inet_pton(family, address[0]))
    except OSError:
        return False
    if ip.version == 6 and ip.ipv4_mapped is not None:
        ip = ip.ipv4_mapped
    if not ip.is_global or ip.is_multicast or (ip.version == 6 and ip not in GLOBAL_IPV6):
        return False
    return not any(ip in prefix for prefix in NON_PUBLIC_PANEL_NETWORKS)

def connect_public_panel(host, port, timeout):
    last_error = None
    endpoints = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM, proto=socket.IPPROTO_TCP)
    for family, kind, proto, _, address in endpoints:
        if not is_public_panel_address(family, address):
            continue
        sock = None
        try:
            sock = socket.socket(family, kind, proto)
            sock.settimeout(timeout)
            # Use the checked numeric sockaddr. The caller retains the original
            # hostname for TLS and Host; connecting must not resolve it again.
            sock.connect(address)
            return sock
        except OSError as e:
            if sock is not None:
                sock.close()
            last_error = e
    if last_error is not None:
        raise last_error
    raise RelayError("AWG Manager relay requires a public destination")

def tls_fingerprint(cfg):
    fingerprint = cfg.get("tls_fingerprint", "")
    if not isinstance(fingerprint, str) or (fingerprint and not re.fullmatch(r"sha256:[0-9a-fA-F]{64}", fingerprint)):
        raise RelayError("invalid AWG Manager TLS certificate pin")
    if fingerprint and urllib.parse.urlsplit(base_url(cfg)).scheme != "https":
        raise RelayError("AWG Manager TLS certificate pin requires HTTPS")
    return fingerprint.lower()

def tls_context(fingerprint):
    if not fingerprint:
        return ssl.create_default_context()
    # Pinned connections verify the leaf on the connected socket before any
    # application data is sent. The operator supplies a previously recorded pin.
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.check_hostname = False
    context.verify_mode = ssl.CERT_NONE
    return context

def verify_tls_peer(sock, fingerprint):
    leaf = sock.getpeercert(binary_form=True)
    if not leaf or not hmac.compare_digest("sha256:" + hashlib.sha256(leaf).hexdigest(), fingerprint):
        raise RelayError("AWG Manager TLS certificate pin mismatch")

def wrap_tls_socket(raw, context, host, fingerprint):
    try:
        raw = context.wrap_socket(raw, server_hostname=host)
        if fingerprint:
            verify_tls_peer(raw, fingerprint)
        return raw
    except Exception:
        raw.close()
        raise

class RelayHTTPSConnection(http.client.HTTPSConnection):
    def __init__(self, host, *, fingerprint, public_only, **kwargs):
        self.tls = tls_context(fingerprint)
        super().__init__(host, context=self.tls, **kwargs)
        self.fingerprint = fingerprint
        self.public_only = public_only

    def connect(self):
        if self.public_only:
            if self._tunnel_host:
                raise RelayError("public AWG Manager panel requires a direct connection")
            raw = connect_public_panel(self.host, self.port, self.timeout)
            self.sock = wrap_tls_socket(raw, self.tls, self.host, self.fingerprint)
            return
        super().connect()
        try:
            verify_tls_peer(self.sock, self.fingerprint)
        except Exception:
            self.close()
            raise

class RelayHTTPSHandler(urllib.request.HTTPSHandler):
    def __init__(self, fingerprint, public_only):
        super().__init__()
        self.fingerprint = fingerprint
        self.public_only = public_only

    def https_open(self, req):
        return self.do_open(RelayHTTPSConnection, req, fingerprint=self.fingerprint, public_only=self.public_only)

class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None

def build_http_opener(*handlers):
    return urllib.request.build_opener(NoRedirect(), *handlers)

def opener(cfg):
    jar = http.cookiejar.CookieJar()
    fingerprint = tls_fingerprint(cfg)
    public_only = require_public_panel(cfg)
    if fingerprint or public_only:
        https = RelayHTTPSHandler(fingerprint, public_only)
    else:
        https = urllib.request.HTTPSHandler(context=tls_context(""))
    handlers = [urllib.request.HTTPCookieProcessor(jar), https]
    if public_only:
        handlers.append(urllib.request.ProxyHandler({}))
    return build_http_opener(*handlers), jar

def request(op, cfg, method, api_path, body=None):
    data = None
    headers = {
        "Accept": "application/json",
        "X-Requested-With": "XMLHttpRequest",
    }
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    elif method == "POST":
        data = b""
    ah = auth_header(cfg)
    if ah:
        headers["Authorization"] = ah
    req = urllib.request.Request(base_url(cfg) + api_path, data=data, headers=headers, method=method)
    try:
        with op.open(req, timeout=20) as resp:
            raw = resp.read(1024 * 1024)
    except urllib.error.HTTPError as e:
        raw = e.read(65536)
        raise RelayError("awgm %s %s: HTTP %d: %s" % (method, api_path, e.code, raw.decode("utf-8", "replace")))
    if not raw:
        return {}
    try:
        return json.loads(raw.decode("utf-8"))
    except json.JSONDecodeError as e:
        raise RelayError("awgm %s %s decode: %s: %s" % (method, api_path, e, raw[:200].decode("utf-8", "replace")))

def login_if_needed(op, cfg):
    if (cfg.get("api_key") or "").strip():
        return
    if not ((cfg.get("login") or "") or (cfg.get("password") or "")):
        return
    try:
        env = request(op, cfg, "POST", "/api/auth/login", {
            "login": cfg.get("login") or "",
            "password": cfg.get("password") or "",
        })
    except RelayError as e:
        # awg-manager с выключенным входом (authEnabled=false) отвечает на
        # /api/auth/login 405, панель без этой ручки — 404. Это «входа нет»,
        # а не «пароль не подошёл»: установка шла дальше бы и без логина, а
        # падала на первом шаге. Неверный пароль (401) — по-прежнему отказ.
        msg = str(e)
        if "HTTP 405" in msg or "HTTP 404" in msg:
            print("WARN awgm login skipped (auth disabled): %s" % msg[:200], file=sys.stderr)
            return
        raise
    if env and env.get("success") is False:
        raise RelayError("awgm login: success=false")

def ensure_terminal(op, cfg):
    env = request(op, cfg, "GET", "/api/terminal/status")
    data = env.get("data") or {}
    if data.get("sessionActive"):
        raise RelayError("AWG Manager terminal already has an active session; close it in the web UI and retry")
    if not data.get("installed"):
        request(op, cfg, "POST", "/api/terminal/install")
    if not data.get("running"):
        request(op, cfg, "POST", "/api/terminal/start")
        deadline = time.monotonic() + 6.0
        while time.monotonic() < deadline:
            env = request(op, cfg, "GET", "/api/terminal/status")
            if (env.get("data") or {}).get("running"):
                return
            getattr(time, "sleep", lambda _: None)(0.5)

def ws_target(cfg):
    parsed = urllib.parse.urlparse(base_url(cfg))
    scheme = "wss" if parsed.scheme == "https" else "ws"
    ws_path = (parsed.path.rstrip("/") if parsed.path else "") + "/api/terminal/ws"
    return urllib.parse.urlunparse((scheme, parsed.netloc, ws_path, "", "", ""))

def cookie_header(jar):
    parts = []
    for c in jar:
        if c.name and c.value:
            parts.append("%s=%s" % (c.name, c.value))
    return "; ".join(parts)

def read_until(sock, needle):
    data = bytearray()
    deadline = time.monotonic() + WS_READ_TIMEOUT_SECONDS
    for _ in range(WS_MAX_HEADER_BYTES):
        if time.monotonic() >= deadline:
            raise RelayError("awgm terminal ws handshake timed out")
        # A larger read could consume the first WebSocket frame after the headers.
        chunk = sock.recv(1)
        if not chunk:
            raise RelayError("awgm terminal ws handshake incomplete")
        data.extend(chunk)
        if data.endswith(needle):
            return data
    raise RelayError("awgm terminal ws handshake headers exceed limit")

def ws_connect(cfg, jar):
    fingerprint = tls_fingerprint(cfg)
    public_only = require_public_panel(cfg)
    target = urllib.parse.urlparse(ws_target(cfg))
    host = target.hostname
    port = target.port or (443 if target.scheme == "wss" else 80)
    context = tls_context(fingerprint) if target.scheme == "wss" else None
    raw = connect_public_panel(host, port, 20) if public_only else socket.create_connection((host, port), timeout=20)
    if context is not None:
        raw = wrap_tls_socket(raw, context, host, fingerprint)
    raw.settimeout(20)
    key = base64.b64encode(os.urandom(16)).decode("ascii")
    path_q = target.path or "/"
    if target.query:
        path_q += "?" + target.query
    headers = [
        "GET %s HTTP/1.1" % path_q,
        "Host: %s" % target.netloc,
        "Upgrade: websocket",
        "Connection: Upgrade",
        "Sec-WebSocket-Key: %s" % key,
        "Sec-WebSocket-Version: 13",
        "Origin: %s" % base_url(cfg),
        "X-Requested-With: XMLHttpRequest",
    ]
    ah = auth_header(cfg)
    if ah:
        headers.append("Authorization: " + ah)
    ch = cookie_header(jar)
    if ch:
        headers.append("Cookie: " + ch)
    try:
        raw.sendall(("\r\n".join(headers) + "\r\n\r\n").encode("ascii"))
        response = read_until(raw, b"\r\n\r\n")
    except Exception:
        raw.close()
        raise
    first = response.split(b"\r\n", 1)[0].decode("ascii", "replace")
    if " 101 " not in first:
        try:
            raw.close()
        except Exception:
            pass
        # v0.62 T10: 401/403 на рукопожатии -- отказ входа в панель, та же
        # форма, что у request(), чтобы err_code дал auth_failed.
        parts = first.split(" ", 2)
        if len(parts) >= 2 and parts[1] in ("401", "403"):
            raise RelayError("awgm GET %s: HTTP %s: terminal ws handshake refused: %s" % (target.path or "/", parts[1], first))
        raise RelayError("awgm terminal ws handshake failed: " + response[:500].decode("utf-8", "replace"))
    raw.settimeout(1.0)
    return raw

def ws_connect_with_retry(cfg, jar, attempts=3):
    last_err = None
    for idx in range(max(1, attempts)):
        try:
            return ws_connect(cfg, jar)
        except RelayError as e:
            msg = str(e)
            if _AWGM_AUTH_HTTP.match(msg) or "public destination" in msg or "TLS certificate" in msg or "public AWG Manager" in msg:
                raise
            last_err = e
        except (OSError, ssl.SSLError) as e:
            if isinstance(e, ssl.SSLCertVerificationError):
                raise
            last_err = e
        if idx + 1 < attempts:
            getattr(time, "sleep", lambda _: None)(1.0)
    raise last_err


def ws_send(sock, opcode, payload):
    if isinstance(payload, str):
        payload = payload.encode("utf-8")
    first = 0x80 | opcode
    length = len(payload)
    if length < 126:
        header = struct.pack("!BB", first, 0x80 | length)
    elif length < 65536:
        header = struct.pack("!BBH", first, 0x80 | 126, length)
    else:
        header = struct.pack("!BBQ", first, 0x80 | 127, length)
    mask = os.urandom(4)
    masked = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
    sock.sendall(header + mask + masked)

def recv_exact(sock, n, deadline, *, allow_idle_timeout=False):
    data = bytearray()
    while len(data) < n:
        if time.monotonic() >= deadline:
            raise RelayError("websocket read timed out")
        try:
            chunk = sock.recv(min(n - len(data), WS_READ_CHUNK_BYTES))
        except socket.timeout:
            if allow_idle_timeout and not data:
                raise
            # A frame is already in progress. Resume it within the read deadline.
            continue
        if not chunk:
            raise RelayError("websocket closed")
        data.extend(chunk)
    return data

def ws_recv(sock):
    deadline = time.monotonic() + WS_READ_TIMEOUT_SECONDS
    while True:
        head = recv_exact(sock, 2, deadline, allow_idle_timeout=True)
        b1, b2 = head[0], head[1]
        opcode = b1 & 0x0f
        masked = (b2 & 0x80) != 0
        length = b2 & 0x7f
        if opcode >= 0x8 and (length > 125 or not b1 & 0x80):
            raise RelayError("invalid websocket control frame")
        if length == 126:
            length = struct.unpack("!H", recv_exact(sock, 2, deadline))[0]
        elif length == 127:
            length = struct.unpack("!Q", recv_exact(sock, 8, deadline))[0]
        if length > WS_MAX_FRAME_BYTES:
            raise RelayError("websocket frame payload exceeds limit")
        mask = recv_exact(sock, 4, deadline) if masked else b""
        payload = recv_exact(sock, length, deadline)
        if masked:
            for i in range(len(payload)):
                payload[i] ^= mask[i % 4]
        if opcode == 0x8:
            raise RelayError("websocket closed by server")
        if opcode == 0x9:
            ws_send(sock, 0xA, payload)
            continue
        if opcode in (0x1, 0x2):
            text = payload.decode("utf-8", "replace")
            if text and text[0].isdigit():
                text = text[1:]
            return text

def send_input(sock, text):
    ws_send(sock, 0x2, b"0" + text.encode("utf-8"))

def send_input_chunked(sock, text, chunk_size=1024):
    if len(text) <= chunk_size:
        send_input(sock, text)
        return
    buf = ""
    for line in text.splitlines(keepends=True):
        if len(buf) + len(line) > chunk_size and buf:
            send_input(sock, buf)
            buf = ""
            getattr(time, "sleep", lambda _: None)(0.02)
        while len(line) > chunk_size:
            send_input(sock, line[:chunk_size])
            line = line[chunk_size:]
            getattr(time, "sleep", lambda _: None)(0.02)
        buf += line
    if buf:
        send_input(sock, buf)

def send_resize(sock, cols=120, rows=40):
    ws_send(sock, 0x2, b"1" + json.dumps({"columns": cols, "rows": rows}, separators=(",", ":")).encode("ascii"))

def shell_prompt(text):
    if re.search(r"(^|\n)[^ \n\r]+@[^\n\r]+:[^\n\r]*[#$] ?", text):
        return True
    return re.search(r"(^|\n)[#$] ?", text) is not None

def prompt_action(text):
    lower = text.lower()
    if "password:" in lower:
        return "password"
    if "login:" in lower:
        return "login"
    if shell_prompt(text):
        return "shell"
    return ""

def sh_quote(s):
    s = "" if s is None else str(s)
    return "'" + s.replace("'", "'\"'\"'") + "'"

def yaml_quote(s):
    return json.dumps("" if s is None else str(s), ensure_ascii=False)

def local_wizard_request(cfg, method, path, body=None):
    data = None
    headers = {
        "Accept": "application/json",
        "Authorization": "Bearer " + (cfg.get("wizard_token") or ""),
    }
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request("http://127.0.0.1:8080" + path, data=data, headers=headers, method=method)
    try:
        with build_http_opener().open(req, timeout=20) as resp:
            raw = resp.read(1024 * 1024)
    except urllib.error.HTTPError as e:
        raw = e.read(65536)
        raise RelayError("local wizard %s %s: HTTP %d: %s" % (method, path, e.code, raw.decode("utf-8", "replace")))
    if not raw:
        return {}
    return json.loads(raw.decode("utf-8"))

def find_local_wizard_agent(cfg, nick):
    if not nick:
        return None
    payload = local_wizard_request(cfg, "GET", "/v1/wizard/agents")
    agents = payload.get("agents") if isinstance(payload, dict) else None
    if not isinstance(agents, list):
        return None
    for item in agents:
        if isinstance(item, dict) and item.get("nickname") == nick:
            return item
    return None

def deferred_job_already_satisfied(cfg, agent):
    if not isinstance(agent, dict):
        return False
    target = cfg.get("target_version") or ""
    if not target or agent.get("last_deployed_version") != target:
        return False
    return not (agent.get("pending_version") or agent.get("pending_since"))

def parse_wizard_time(value):
    if not value:
        return None
    value = str(value).replace("Z", "+00:00")
    try:
        parsed = datetime.datetime.fromisoformat(value)
    except ValueError:
        return None
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=datetime.timezone.utc)
    return parsed.astimezone(datetime.timezone.utc)

def deferred_agent_token_valid(cfg, raw_token):
    raw_token = (raw_token or "").strip()
    backend_url = (cfg.get("backend_url") or "").strip()
    if not raw_token or not backend_url:
        return False
    if "://" not in backend_url:
        backend_url = "https://" + backend_url
    url = backend_url.rstrip("/") + "/v1/cmd?wait=0"
    req = urllib.request.Request(url, headers={
        "Accept": "application/json",
        "Authorization": "Bearer " + raw_token,
    }, method="GET")
    try:
        with build_http_opener().open(req, timeout=10) as resp:
            return resp.status in (200, 204)
    except urllib.error.HTTPError as e:
        return e.code in (200, 204)
    except Exception as e:
        print("WARN deferred AWGM auth-probe failed for %s: %s" % (cfg.get("nickname") or "unknown", e), file=sys.stderr)
        return False

def deferred_bootstrap_confirmation(cfg, nick, target, raw_token, min_heartbeat_unix):
    try:
        agent = find_local_wizard_agent(cfg, nick)
    except Exception as e:
        return False, "wizard list failed: " + str(e)
    if not isinstance(agent, dict):
        return False, "backend agent not found"
    reasons = []
    if (agent.get("last_deployed_version") or "") != target:
        reasons.append("backend version %r != %r" % (agent.get("last_deployed_version") or "", target))
    ts = parse_wizard_time(agent.get("last_seen_at"))
    if ts is None:
        reasons.append("heartbeat never")
    else:
        now = datetime.datetime.now(datetime.timezone.utc)
        age = (now - ts).total_seconds()
        if age > DEFERRED_HEARTBEAT_FRESH_SECONDS:
            reasons.append("heartbeat stale %.0fs" % age)
        if age < -DEFERRED_HEARTBEAT_FUTURE_SKEW_SECONDS:
            reasons.append("heartbeat from the future")
        if min_heartbeat_unix and ts.timestamp() < (float(min_heartbeat_unix) - 2):
            reasons.append("heartbeat before install")
    if not deferred_agent_token_valid(cfg, raw_token):
        reasons.append("auth-probe failed")
    if reasons:
        return False, "; ".join(reasons)
    return True, "backend-confirmed"

def wait_deferred_bootstrap_confirmation(cfg, nick, target, raw_token, min_heartbeat_unix):
    timeout = int(cfg.get("confirm_timeout_sec") if cfg.get("confirm_timeout_sec") is not None else DEFERRED_CONFIRM_TIMEOUT_SECONDS)
    deadline = time.time() + max(0, timeout)
    while True:
        ok, reason = deferred_bootstrap_confirmation(cfg, nick, target, raw_token, min_heartbeat_unix)
        if ok:
            return True, reason
        if time.time() >= deadline:
            return False, reason
        print("deferred AWGM waiting for backend confirmation for %s: %s" % (nick or "unknown", reason))
        sleep_for = min(DEFERRED_CONFIRM_POLL_SECONDS, max(0.1, deadline - time.time()))
        time.sleep(sleep_for)

def build_agent_config(cfg, backend_url, raw_token):
    return "\n".join([
        "backend:",
        "  url: " + yaml_quote(backend_url),
        "  token: " + yaml_quote(raw_token),
        "",
        "agent:",
        "  nickname: " + yaml_quote(cfg.get("nickname") or ""),
        "  interval_sec: 60",
        "",
        "awg_manager:",
        "  base_url: http://127.0.0.1:2222",
        "",
        "checks:",
        "  dns:",
        "    auto_discover: true",
        "    test_domain: \"example.com\"",
        "",
        "external_reach:",
        "  enabled: true",
        "  bind_to_default: true",
        "  fail_threshold: 2",
        "",
        "state:",
        "  path: /opt/var/wg-monitor/state.json",
        "",
        "maintenance:",
        "  allow_router_reboot: true",
        "  allow_firmware_install: true",
        "",
    ])

def normalize_arch(arch):
    arch = (arch or "").strip().lower()
    if arch in ("aarch64", "arm64"):
        return "arm64"
    if arch in ("mips", "mipsel", "mipsle"):
        return "mipsle"
    raise RelayError("unsupported arch: " + arch + " (supported: aarch64/arm64, mips/mipsel/mipsle)")

FETCH_HELPERS = """wget_lacks_https() {
    case "$1" in
        *"not an http or ftp url"*|*"HTTPS support not compiled in"*|*"Unsupported scheme"*|*"SSL support not compiled in"*) return 0 ;;
        *) return 1 ;;
    esac
}

install_https_downloader() {
    command -v opkg >/dev/null 2>&1 || return 1
    echo "Installing HTTPS downloader via opkg..."
    opkg update >/dev/null 2>&1 || true
    if opkg install curl; then
        hash -r 2>/dev/null || true
        if command -v curl >/dev/null 2>&1; then
            return 0
        fi
    fi
    if opkg install wget-ssl; then
        hash -r 2>/dev/null || true
        if command -v wget-ssl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1; then
            return 0
        fi
    fi
    return 1
}

fetch() {
    url=$1
    dst=$2
    if fetch_once "$url" "$dst"; then
        return 0
    else
        _rc=$?
    fi
    _need_https=0
    if [ "$_rc" -eq 127 ]; then
        _need_https=1
    elif wget_lacks_https "$_werr"; then
        case "$url" in
            https://*) _need_https=1 ;;
        esac
    fi
    if [ "$_need_https" -eq 1 ]; then
        rm -f "$dst"
        if install_https_downloader; then
            if fetch_once "$url" "$dst"; then
                return 0
            else
                _rc=$?
            fi
            if [ "$_rc" -eq 127 ] || wget_lacks_https "$_werr"; then
                [ -z "$_werr" ] || echo "$_werr" >&2
                echo "HTTPS downloader (curl/wget-ssl) unavailable" >&2
                exit 12
            fi
            [ -z "$_werr" ] || echo "$_werr" >&2
            exit "$_rc"
        fi
        [ -z "$_werr" ] || echo "$_werr" >&2
        echo "HTTPS downloader (curl/wget-ssl) unavailable" >&2
        exit 12
    fi
    [ -z "$_werr" ] || echo "$_werr" >&2
    exit "$_rc"
}"""

# PLAIN_FETCH is the default binary-download helper: whatever downloader the
# router has, fetch $url to $dst. Used when no download_resolve_ip is pinned.
PLAIN_FETCH = """fetch_once() {
    url=$1
    dst=$2
    _werr=
    if command -v curl >/dev/null 2>&1; then
        if _werr=$(curl -fsSL "$url" -o "$dst" 2>&1); then return 0; else return $?; fi
    elif command -v wget-ssl >/dev/null 2>&1; then
        if _werr=$(wget-ssl -q "$url" -O "$dst" 2>&1); then return 0; else return $?; fi
    elif command -v wget >/dev/null 2>&1; then
        if _werr=$(wget -q "$url" -O "$dst" 2>&1); then return 0; else return $?; fi
    else
        return 127
    fi
}

""" + FETCH_HELPERS

# RESOLVE_FETCH pins the download host to a fixed IP so a router whose DNS
# cannot resolve the backend still fetches the binary during repair. curl gets
# --resolve (host:port:ip); busybox wget / wget-ssl (no --resolve) gets a
# temporary /etc/hosts entry that is removed afterwards, best-effort if
# /etc/hosts is read-only. TLS stays validated against RESOLVE_HOST — no -k,
# no IP-in-URL. The three %s are sh-quoted host, ip, port. echo (not printf)
# so the template carries no bare % for the outer format. set -eu safe: wget rc
# is captured in an if-condition, and cleanup runs before returning.
RESOLVE_FETCH = """RESOLVE_HOST=%s
RESOLVE_IP=%s
RESOLVE_PORT=%s

fetch_once() {
    url=$1
    dst=$2
    _werr=
    if command -v curl >/dev/null 2>&1; then
        if _werr=$(curl --resolve "$RESOLVE_HOST:$RESOLVE_PORT:$RESOLVE_IP" -fsSL "$url" -o "$dst" 2>&1); then return 0; else return $?; fi
    elif command -v wget-ssl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1; then
        if command -v wget-ssl >/dev/null 2>&1; then _wget=wget-ssl; else _wget=wget; fi
        _hosts_line="$RESOLVE_IP $RESOLVE_HOST"
        _hosts_added=
        if ! grep -qxF "$_hosts_line" /etc/hosts 2>/dev/null; then
            if echo "$_hosts_line" >> /etc/hosts 2>/dev/null; then
                _hosts_added=1
            fi
        fi
        if _werr=$("$_wget" -q "$url" -O "$dst" 2>&1); then _rc=0; else _rc=$?; fi
        if [ -n "$_hosts_added" ]; then
            grep -vxF "$_hosts_line" /etc/hosts > /etc/hosts.wgtmp 2>/dev/null && mv /etc/hosts.wgtmp /etc/hosts 2>/dev/null || rm -f /etc/hosts.wgtmp 2>/dev/null
        fi
        return "$_rc"
    else
        return 127
    fi
}

""" + FETCH_HELPERS

def build_fetch_block(cfg, download_url):
    resolve_ip = (cfg.get("download_resolve_ip") or "").strip()
    if not resolve_ip:
        return PLAIN_FETCH
    parsed = urllib.parse.urlparse(download_url)
    host = parsed.hostname or ""
    port = parsed.port or (443 if parsed.scheme == "https" else 80)
    return RESOLVE_FETCH % (sh_quote(host), sh_quote(resolve_ip), sh_quote(str(port)))

def build_deferred_bootstrap_script(cfg, backend_url, raw_token, arch, defer_start=False):
    nickname = cfg.get("nickname") or ""
    version = cfg.get("target_version") or ""
    release_base = (cfg.get("release_base") or "").rstrip("/")
    expected_sha = (cfg.get("expected_sha") or "").strip()
    if not expected_sha:
        raise RelayError("expected_sha required for deferred bootstrap")
    arch = normalize_arch(arch)
    asset = "wg-monitor-agent-linux-" + arch
    agent_config = build_agent_config(cfg, backend_url, raw_token).rstrip()
    init_script = (cfg.get("init_script") or "").rstrip()
    download_url = release_base + "/" + version + "/" + asset
    fetch_block = build_fetch_block(cfg, download_url)
    if defer_start:
        start_block = 'echo "wg-monitor bootstrap staged; service start deferred until backend token commit"'
    else:
        start_block = '"$INIT" restart || "$INIT" start\necho __WG_STEP__ service_started\necho "wg-monitor bootstrap complete for $NICKNAME"'
    return """#!/bin/sh
set -eu
PATH="/opt/sbin:/opt/bin:${PATH:-/usr/sbin:/usr/bin:/sbin:/bin}"
export PATH

NICKNAME=%s
VERSION=%s
DOWNLOAD_URL=%s
CHECKSUM_NAME=%s
EXPECTED_SHA=%s
CONFIG=/opt/etc/wg-monitor/config.yaml
BIN=/opt/bin/wg-monitor
INIT=/opt/etc/init.d/S99wg-monitor
TMP_BIN=/opt/tmp/wg-monitor.new

if [ ! -d /opt ]; then
    echo "Entware /opt is not mounted"
    exit 10
fi

mkdir -p /opt/etc/wg-monitor /opt/var/wg-monitor /opt/var/run /opt/tmp /opt/bin /opt/etc/init.d

check_existing_config() {
    if [ -L "$CONFIG" ] || { [ -e "$CONFIG" ] && [ ! -f "$CONFIG" ]; }; then
        echo "Refusing to overwrite $CONFIG: expected a regular config file"
        exit 11
    fi
    if [ -f "$CONFIG" ]; then
        existing_nickname=$(
            sed -n 's/^[[:space:]]*nickname:[[:space:]]*//p' "$CONFIG" | head -n 1 |
                sed 's/[[:space:]]*$//' | sed 's/^"//; s/"$//' | sed "s/^'//; s/'$//"
        )
        if [ "$existing_nickname" != "$NICKNAME" ]; then
            echo "Refusing to overwrite $CONFIG: existing agent.nickname (${existing_nickname:-missing}) is not $NICKNAME"
            exit 11
        fi
    fi
}
check_existing_config

%s

echo "Installing wg-monitor $VERSION for $NICKNAME"
echo __WG_STEP__ downloading
fetch "$DOWNLOAD_URL" "$TMP_BIN"

got=$(sha256sum "$TMP_BIN" | awk '{print $1}')
if [ "$got" != "$EXPECTED_SHA" ]; then
    echo "checksum mismatch for $CHECKSUM_NAME"
    exit 14
fi
echo __WG_STEP__ checksum_ok

(
    umask 077
    config_tmp=$(mktemp "$CONFIG.XXXXXX")
    config_backup=''
    trap 'rm -f "$config_tmp"; if [ -n "$config_backup" ]; then rm -f "$config_backup"; fi' EXIT
    trap 'exit 1' HUP INT TERM
    chmod 600 "$config_tmp"
    cat > "$config_tmp" <<'WG_MONITOR_AGENT_CONFIG'
%s
WG_MONITOR_AGENT_CONFIG
    check_existing_config
    if [ -f "$CONFIG" ]; then
        config_backup=$(mktemp "$CONFIG.bak-awgm-$(date +%%Y%%m%%d%%H%%M%%S).XXXXXX")
        chmod 600 "$config_backup"
        cat "$CONFIG" > "$config_backup"
        config_backup=''
    fi
    mv -f "$config_tmp" "$CONFIG"
)
echo __WG_STEP__ config_written

cat >"$INIT.tmp" <<'WG_MONITOR_INIT'
%s
WG_MONITOR_INIT
mv "$INIT.tmp" "$INIT"
chmod 755 "$INIT"
echo __WG_STEP__ init_installed

chmod 755 "$TMP_BIN"
mv "$TMP_BIN" "$BIN"

%s
""" % (sh_quote(nickname), sh_quote(version), sh_quote(download_url), sh_quote(asset), sh_quote(expected_sha), fetch_block, agent_config, init_script, start_block)

def build_deferred_start_script(nickname):
    return """#!/bin/sh
set -eu
PATH="/opt/sbin:/opt/bin:${PATH:-/usr/sbin:/usr/bin:/sbin:/bin}"
export PATH
NICKNAME=%s
INIT=/opt/etc/init.d/S99wg-monitor
"$INIT" restart || "$INIT" start
echo "wg-monitor service started for $NICKNAME"
""" % sh_quote(nickname)

def deferred_agent_needs_two_phase(agent):
    if not isinstance(agent, dict):
        return False
    return bool((agent.get("nickname") or "").strip())

def new_deferred_agent_raw_token():
    return secrets.token_hex(32)

def hash_deferred_agent_raw_token(raw_token):
    return hashlib.sha256(raw_token.encode("utf-8")).hexdigest()

def sql_quote(s):
    return "'" + str(s).replace("'", "''") + "'"

def commit_existing_agent_token_hash(nick, raw_token):
    sql = (
        "UPDATE users SET token_hash=%s WHERE nickname=%s; SELECT changes();"
        % (sql_quote(hash_deferred_agent_raw_token(raw_token)), sql_quote(nick))
    )
    command = [
        "/usr/bin/sqlite3", "-batch", "-bail", "-init", "/dev/null",
        "-cmd", ".timeout 5000", "/var/lib/wg-monitor/state.db", sql,
    ]
    if os.geteuid() == 0:
        command = [
            "/usr/bin/setpriv", "--reuid=wgmonitor", "--regid=wgmonitor", "--init-groups",
            "--inh-caps=-all", "--bounding-set=-all", "--no-new-privs", "--",
        ] + command
    res = subprocess.run(command, text=True, capture_output=True)
    if res.returncode != 0:
        raise RelayError("sqlite3 update token_hash failed rc=%d: %s" % (res.returncode, (res.stderr or res.stdout).strip()))
    if res.stdout.strip() != "1":
        raise RelayError("agent %s is not in VPS users DB; refusing unsafe token rotation" % nick)

def write_deferred_receipt(path, content):
    fd, temp_path = tempfile.mkstemp(prefix=".receipt-", dir=os.path.dirname(path))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write(content)
        os.replace(temp_path, path)
    finally:
        try:
            os.unlink(temp_path)
        except FileNotFoundError:
            pass

def run_deferred_bootstrap(cfg, cfg_path):
    expires = int(cfg.get("expires_at_unix") or 0)
    if expires and time.time() > expires:
        print("deferred AWGM job expired for " + (cfg.get("nickname") or "unknown"))
        os.remove(cfg_path)
        return
    nick = cfg.get("nickname") or ""
    try:
        agent = find_local_wizard_agent(cfg, nick)
    except Exception as e:
        print("WARN deferred AWGM satisfied check failed for %s: %s" % (nick or "unknown", e), file=sys.stderr)
        agent = None
    if deferred_job_already_satisfied(cfg, agent):
        print("deferred AWGM job already satisfied for %s at %s, removing" % (nick or "unknown", cfg.get("target_version") or "unknown"))
        os.remove(cfg_path)
        return
    op, jar = opener(cfg)
    login_if_needed(op, cfg)
    env = request(op, cfg, "GET", "/api/system/info")
    data = env.get("data") or {}
    arch = (data.get("goArch") or "").strip()
    if not arch:
        raise RelayError("AWG Manager system_info did not report goArch")
    two_phase = deferred_agent_needs_two_phase(agent)
    if two_phase:
        raw_token = new_deferred_agent_raw_token()
        backend_url = cfg.get("backend_url") or ""
    else:
        enroll = local_wizard_request(cfg, "POST", "/v1/wizard/enrollments", {
            "nickname": nick,
            "kind": cfg.get("kind") or "static",
            "thread_id": int(cfg.get("thread_id") or 0),
        })
        raw_token = enroll.get("raw_token") or ""
        backend_url = enroll.get("backend_url") or cfg.get("backend_url") or ""
    if not raw_token or not backend_url:
        raise RelayError("local wizard enrollment returned incomplete payload")
    script = build_deferred_bootstrap_script(cfg, backend_url, raw_token, arch, defer_start=two_phase)
    ensure_terminal(op, cfg)
    sock = None
    bootstrap_started_at = time.time()
    try:
        sock = ws_connect_with_retry(cfg, jar)
        ws_send(sock, 0x1, '{"AuthToken":""}')
        send_resize(sock)
        login_terminal(sock, cfg)
        print("__WG_STEP__ arch_detected " + normalize_arch(arch), flush=True)
        run_bootstrap(sock, {**cfg, "bootstrap_script": script})
        if two_phase:
            commit_existing_agent_token_hash(nick, raw_token)
            run_bootstrap(sock, {**cfg, "bootstrap_script": build_deferred_start_script(nick)})
    finally:
        if sock is not None:
            try:
                sock.close()
            except Exception:
                pass
        try:
            request(op, cfg, "POST", "/api/terminal/stop")
        except Exception as e:
            print("WARN terminal stop failed: %s" % e, file=sys.stderr)
    token_env = "WG_AGENT_TOKEN_%s" % nick.upper()
    token_path = cfg_path + ".token"
    write_deferred_receipt(token_path, "%s=%s\n" % (token_env, raw_token))
    confirmed, confirm_reason = wait_deferred_bootstrap_confirmation(cfg, nick, cfg.get("target_version") or "", raw_token, bootstrap_started_at)
    if not confirmed:
        print("deferred AWGM job pending for %s: %s" % (nick or "unknown", confirm_reason), file=sys.stderr)
        return
    local_wizard_request(cfg, "PUT", "/v1/wizard/agents/" + urllib.parse.quote(nick, safe=""), {
        "ssh_host": data.get("routerIP") or "0.0.0.0",
        "ssh_port": 222,
        "ssh_user": cfg.get("terminal_user") or "root",
        "arch": arch,
        "last_deployed_version": cfg.get("target_version") or "",
        "ring": "stable",
        "pending_version": "",
        "pending_since": "",
        "last_deploy": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "deploy_mode": "awgm",
        "awgm_url": cfg.get("base_url") or "",
        "awgm_auth": "api-key" if cfg.get("api_key") else "router-admin",
    })
    receipt = [
        "ok %s %s %s" % (nick, cfg.get("target_version") or "", confirm_reason),
        "token_env=%s" % token_env,
        "token_file=%s" % token_path,
        "next=import token_file into local deploy secrets before local doctor/auth-probe",
    ]
    recovery_hint = (cfg.get("recovery_hint") or "").strip()
    if recovery_hint:
        receipt.extend(["recovery_hint=<<EOF", recovery_hint, "EOF"])
    write_deferred_receipt(cfg_path + ".done", "\n".join(receipt) + "\n")
    os.remove(cfg_path)

def run_install_bootstrap(cfg):
    nick = cfg.get("nickname") or ""
    backend_url = cfg.get("backend_url") or ""
    raw_token = cfg.get("raw_token") or ""
    if not nick or not backend_url or not raw_token:
        raise RelayError("bootstrap_install requires nickname, backend_url, raw_token")
    checksums = cfg.get("checksums") or {}
    if not isinstance(checksums, dict) or not checksums:
        raise RelayError("bootstrap_install requires a non-empty checksums map")
    op, jar = opener(cfg)
    login_if_needed(op, cfg)
    env = request(op, cfg, "GET", "/api/system/info")
    data = env.get("data") or {}
    raw_arch = (data.get("goArch") or "").strip()
    if not raw_arch:
        raise RelayError("AWG Manager system_info did not report goArch")
    arch = normalize_arch(raw_arch)
    asset = "wg-monitor-agent-linux-" + arch
    expected_sha = (checksums.get(asset) or "").strip()
    if not expected_sha:
        raise RelayError("no checksum for asset %s in provided checksums map" % asset)
    cfg["expected_sha"] = expected_sha
    script = build_deferred_bootstrap_script(cfg, backend_url, raw_token, arch)
    ensure_terminal(op, cfg)
    sock = None
    try:
        sock = ws_connect_with_retry(cfg, jar)
        ws_send(sock, 0x1, '{"AuthToken":""}')
        send_resize(sock)
        login_terminal(sock, cfg)
        print("__WG_STEP__ arch_detected " + arch, flush=True)
        run_bootstrap(sock, {**cfg, "bootstrap_script": script})
    finally:
        if sock is not None:
            try:
                sock.close()
            except Exception:
                pass
        try:
            request(op, cfg, "POST", "/api/terminal/stop")
        except Exception as e:
            print("WARN terminal stop failed: %s" % e, file=sys.stderr)
    print("install bootstrap complete for %s at %s (%s)" % (nick, cfg.get("target_version") or "", arch))

# ROOT_LOGIN_REFUSED -- отказ входа root в терминал (AGENT-07). Метка
# "root_auth_failed" -- контракт с бэкендом: по ней (HintRootAuthFailed) он
# отличает неверный root-пароль от 401 панели awg-manager и только тогда
# забывает сохранённый пароль. Подстрока "auth_failed" внутри неё же держит
# и старое распознавание (terminalConnectHint).
ROOT_LOGIN_REFUSED = "root_auth_failed: router terminal refused the root login (wrong root password?)"
# Приглашение входа в конце вывода; строку «Last login: ...» не путать.
LOGIN_PROMPT_AT_END = re.compile(r"(?:^|\n)(?![Ll]ast )[^\n]*login: ?$", re.I)
SHELL_PROBE_OUTPUT = "__WG_SHELL_OK__"
# Команда печатает маркер, но сама маркером не является: эхо набора не
# засчитается за ответ оболочки.
SHELL_PROBE_COMMAND = "echo __WG_SHELL_\"\"OK__\n"

def login_refused(recent):
    low = recent.lower()
    return "incorrect" in low or LOGIN_PROMPT_AT_END.search(recent.rstrip(" ")) is not None

def append_shell_output(out, text):
    if len(text) > SHELL_MAX_OUTPUT_CHARS - len(out):
        raise RelayError("terminal shell output exceeds limit")
    return out + text

def login_terminal(sock, cfg):
    out = ""
    mark = 0  # вывод до последнего нашего ввода уже разобран
    sent_user = False
    sent_password = False
    idle_timeouts = 0
    nudged = False
    deadline = time.time() + 20
    while time.time() < deadline:
        try:
            text = ws_recv(sock)
        except socket.timeout:
            idle_timeouts += 1
            if not sent_user and not sent_password:
                # KeenDNS cloud relay can take >1s for the initial login banner.
                # Only nudge with an empty newline after repeated silence, never on the first 1s timeout.
                if idle_timeouts >= 4 and not nudged:
                    nudged = True
                    send_input(sock, "\n")
                elif idle_timeouts >= 8:
                    out = append_shell_output(out, confirm_shell(sock))
                    print("__WG_STEP__ terminal_connected", flush=True)
                    return out
            continue
        idle_timeouts = 0
        out = append_shell_output(out, text)
        recent = out[mark:]
        if sent_password and login_refused(recent):
            # AGENT-07: неверный пароль -- обрываемся сразу. Иначе скрипт с
            # токеном набрался бы в приглашение login: (оно пишется в syslog),
            # а маркер ждали бы 15 минут.
            raise RelayError(ROOT_LOGIN_REFUSED)
        action = prompt_action(recent)
        if sent_password and shell_prompt(recent):
            # После пароля «Last login: ...» не приглашение входа.
            action = "shell"
        if action == "login" and not sent_user:
            user = (cfg.get("terminal_user") or "").strip()
            if not user:
                raise RelayError("awgm terminal asks for login but terminal user is empty")
            send_input(sock, user + "\n")
            sent_user = True
            mark = len(out)
        elif action == "password" and not sent_password:
            password = cfg.get("terminal_password") or ""
            if not password:
                raise RelayError("awgm terminal asks for password but router root password is empty")
            send_input(sock, password + "\n")
            sent_password = True
            mark = len(out)
        elif action == "shell":
            print("__WG_STEP__ terminal_connected", flush=True)
            return out
    if sent_user or sent_password:
        # Вход начат, но приглашение оболочки не опознано. Прежде тут молча
        # возвращались и слали скрипт вслепую; теперь спрашиваем оболочку
        # безобидной командой и шлём скрипт, только если она ответила.
        out = append_shell_output(out, confirm_shell(sock))
        print("__WG_STEP__ terminal_connected", flush=True)
        return out
    raise RelayError("awgm terminal did not present login or shell prompt")

def confirm_shell(sock):
    send_input(sock, SHELL_PROBE_COMMAND)
    out = ""
    deadline = time.time() + 8
    while time.time() < deadline:
        try:
            text = ws_recv(sock)
        except socket.timeout:
            continue
        out = append_shell_output(out, text)
        if SHELL_PROBE_OUTPUT in out:
            return out
        if login_refused(out):
            raise RelayError(ROOT_LOGIN_REFUSED)
    raise RelayError("awgm terminal shell probe timed out")

def run_bootstrap(sock, cfg):
    script = cfg.get("bootstrap_script") or ""
    # The shell prints a complete line and a status of at most three digits.
    marker_re = re.compile(r"(?m)^" + re.escape(MARKER) + r"([0-9]{1,3})\r?\n")
    max_marker_line = len(MARKER) + 4
    payload = (
        "rc=0\n(\n"
        "PATH=\"/opt/sbin:/opt/bin:${PATH:-/usr/sbin:/usr/bin:/sbin:/bin}\"\n"
        "export PATH\n"
        "umask 077\n"
        "if command -v mktemp >/dev/null 2>&1; then\n"
        "  bootstrap=$(mktemp /tmp/wg-monitor-bootstrap.XXXXXX) || exit 1\n"
        "else\n"
        "  bootstrap=\"/tmp/wg-monitor-bootstrap.$$\"\n"
        "  (set -C; : > \"$bootstrap\") 2>/dev/null || exit 1\n"
        "fi\n"
        "trap 'rm -f \"$bootstrap\"' EXIT\n"
        "trap 'exit 1' HUP INT TERM\n"
        "chmod 600 \"$bootstrap\" || exit 1\n"
        "cat >\"$bootstrap\" <<'WG_MONITOR_BOOTSTRAP' || exit 1\n"
        + script
        + "\nWG_MONITOR_BOOTSTRAP\n"
        + "sh \"$bootstrap\"\n"
        + ") || rc=$?\n"
        + "printf '__WG_MONITOR_''DONE__%d\\n' \"$rc\"\n"
    )
    send_input_chunked(sock, payload)
    pending = ""
    output_bytes = 0
    deadline = time.time() + 900
    while time.time() < deadline:
        try:
            text = ws_recv(sock)
        except socket.timeout:
            continue
        chunk_bytes = len(text)
        if not text.isascii():
            chunk_bytes = sum(
                len(text[start:start + WS_READ_CHUNK_BYTES].encode("utf-8"))
                for start in range(0, len(text), WS_READ_CHUNK_BYTES)
            )
        if chunk_bytes > BOOTSTRAP_MAX_OUTPUT_BYTES - output_bytes:
            raise RelayError("bootstrap output exceeds limit")
        output_bytes += chunk_bytes
        sys.stdout.write(text)
        sys.stdout.flush()
        window = pending + text
        rc = None
        for match in marker_re.finditer(window):
            rc = int(match.group(1))
        if rc is not None:
            if rc == 0:
                return
            raise RelayError("bootstrap script failed: %d" % rc)
        tail_start = window.rfind("\n") + 1
        # Keep only a potential split marker. A placeholder preserves a nonempty
        # line if its start was discarded, so its continuation cannot match.
        pending = window[tail_start:] if len(window) - tail_start <= max_marker_line else "\0"
    raise RelayError("bootstrap script timeout waiting for marker")

def run_entware_recovery(cfg):
    # This mode deliberately does not start/stop a terminal or require root login.
    # The server supplies its embedded, fixed script; never expose script input in APIs.
    import contextlib
    import io
    op = None
    path = ""
    uploaded = False
    requested = False
    finished = False
    successful = False
    cleanup_ok = False
    nonce = cfg.get("recovery_nonce", "")
    if not re.fullmatch(r"[A-Za-z0-9]{8,64}", nonce):
        raise RelayError("Entware recovery not confirmed: invalid job")
    def emit(step):
        print("__WG_RECOVERY__ " + nonce + " " + step, flush=True)
    def api(method, route, body=None):
        env = request(op, cfg, method, route, body)
        if not isinstance(env, dict) or env.get("success") is False:
            raise RelayError("operation refused")
        data = env.get("data")
        if not isinstance(data, dict):
            raise RelayError("unexpected API response")
        return data
    def read(p):
        return api("GET", "/api/system/files/read?" + urllib.parse.urlencode({"path": p})).get("content", "")
    def entries(p):
        rows = api("GET", "/api/system/files/list?" + urllib.parse.urlencode({"path": p})).get("entries")
        if not isinstance(rows, list):
            raise RelayError("directory listing unavailable")
        return {e.get("name"): e for e in rows if isinstance(e, dict)}
    def package_status(raw):
        for paragraph in raw.replace("\r", "").split("\n\n"):
            fields = dict(l.split(":", 1) for l in paragraph.splitlines() if ":" in l)
            if fields.get("Package", "").strip() == "busybox":
                state = fields.get("Status", "").split()
                installed = len(state) == 3 and state[0] == "install" and state[2] == "installed"
                return fields.get("Version", "").strip(), installed, installed and "hold" in state[1].split(",")
        return "", False, False
    count = 0
    warnings = []
    try:
        op, _ = opener(cfg)
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            login_if_needed(op, cfg)
        before = package_status(read("/opt/lib/opkg/status"))
        names = entries("/opt/bin")
        if not before[1] or "x" not in str(names.get("busybox", {}).get("mode", "")):
            raise RelayError("native BusyBox unavailable")
        script = cfg.get("recovery_script", "")
        if not isinstance(script, str) or not script.startswith("#!/opt/bin/busybox sh\n"):
            raise RelayError("fixed recovery script unavailable")
        path = "/tmp/wgm-entware-recover-" + secrets.token_hex(16) + ".run"
        if path.rsplit("/", 1)[1] in entries("/tmp"):
            raise RelayError("temporary path exists")
        emit("recovery_check")
        # Treat a lost write response as possibly uploaded; cleanup still verifies ownership.
        uploaded = True
        api("POST", "/api/system/files/write", {"path": path, "content": script})
        if read(path) != script:
            raise RelayError("uploaded script mismatch")
        api("POST", "/api/system/files/chmod", {"path": path, "mode": "0700"})
        requested = True
        result = api("POST", "/api/system/files/script-action", {"path": path, "action": "run"})
        finished = result.get("running") is False
        lines = str(result.get("output", "")).splitlines()
        if "BUSYBOX_HOLD_CONFIRMED" in lines:
            emit("recovery_hold")
        if result.get("ok") is not True or not finished or "RECOVERY_CONFIRMED" not in lines or "RESTORED_SHELL_OK" not in lines:
            raise RelayError("script outcome unconfirmed")
        after = package_status(read("/opt/lib/opkg/status"))
        fresh_entries = entries("/opt/bin")
        if after[0] != before[0] or not after[2] or not all(n in fresh_entries for n in ["df", "sh", "ash", "rm", "sleep"]):
            raise RelayError("fresh postconditions not met")
        emit("recovery_links")
        counts = [int(l.split("=", 1)[1]) for l in lines if re.fullmatch(r"LINKS_CREATED=[0-9]{1,4}", l)]
        if len(counts) != 1:
            raise RelayError("link count unconfirmed")
        count = counts[0]
        warnings = ["existing_broken_applet"] if any(l.startswith("PRESERVED_BROKEN_APPLET=") for l in lines) else []
        successful = True
    except Exception:
        # Never relay exception text: panel bodies and auth errors may contain secrets.
        successful = False
    finally:
        if uploaded and op is not None:
            if requested and not finished:
                try:
                    finished = api("GET", "/api/system/files/script-status?" + urllib.parse.urlencode({"path": path})).get("running") is False
                except Exception:
                    pass
            if not requested or finished:
                try:
                    if read(path) != script:
                        raise RelayError("cleanup ownership mismatch")
                    api("POST", "/api/system/files/remove", {"path": path})
                    cleanup_ok = path.rsplit("/", 1)[1] not in entries("/tmp")
                except Exception:
                    cleanup_ok = False
    if not successful or not cleanup_ok:
        raise RelayError("Entware recovery not confirmed; protection or links may be partially restored")
    emit("recovery_verify")
    print("__WG_RECOVERY_RESULT__ " + nonce + " " + json.dumps({"held": True, "shell_ok": True, "cleanup_ok": True, "links_created": count, "warnings": warnings}, separators=(",", ":")), flush=True)


def main():
    global ERR_NONCE
    cfg = load_config(sys.argv[1])
    ERR_NONCE = job_err_nonce(cfg)
    if cfg.get("mode") == "entware_recover":
        run_entware_recovery(cfg)
        return
    if cfg.get("mode") == "deferred_bootstrap":
        run_deferred_bootstrap(cfg, sys.argv[1])
        return
    if cfg.get("mode") == "bootstrap_install":
        run_install_bootstrap(cfg)
        return
    op, jar = opener(cfg)
    sock = None
    terminal_started = False
    try:
        login_if_needed(op, cfg)
        if cfg.get("mode") == "system_info":
            env = request(op, cfg, "GET", "/api/system/info")
            print(JSON_MARKER + json.dumps(env, separators=(",", ":")))
            return
        terminal_started = True
        ensure_terminal(op, cfg)
        sock = ws_connect_with_retry(cfg, jar)
        ws_send(sock, 0x1, '{"AuthToken":""}')
        send_resize(sock)
        login_terminal(sock, cfg)
        run_bootstrap(sock, cfg)
    finally:
        if sock is not None:
            try:
                sock.close()
            except Exception:
                pass
        if terminal_started:
            try:
                request(op, cfg, "POST", "/api/terminal/stop")
            except Exception as e:
                print("WARN terminal stop failed: %s" % e, file=sys.stderr)

# BACK-01: структурная метка отказа для backend (provision.ErrMarker). Поток
# stdout+stderr у backend один, а ошибка процесса -- голое «exit status 1»,
# поэтому класс отказа передаётся отдельной строкой. Коды -- ровно те, что
# знает provision.ParseErrLine.
#
# v0.62 T10: строка -- «__WG_ERR__ <nonce> <code>», nonce -- err_nonce из
# задания. Вывод терминала роутера идёт в тот же stdout, и роутер мог бы
# напечатать метку сам (оживление тогда стёрло бы сохранённый root-пароль).
# Нет нонса в задании -- метку не печатаем вовсе.
ERR_MARKER = "__WG_ERR__ "
ERR_NONCE = ""
_AWGM_AUTH_HTTP = re.compile(r"^awgm \S+ \S+: HTTP (401|403):")
_NONCE_RE = re.compile(r"^[0-9A-Za-z]{1,64}$")

def job_err_nonce(cfg):
    n = cfg.get("err_nonce") if isinstance(cfg, dict) else None
    if isinstance(n, str) and _NONCE_RE.match(n):
        return n
    return ""

def err_code(e):
    if not isinstance(e, RelayError):
        return None
    msg = str(e)
    if msg == ROOT_LOGIN_REFUSED:
        return "root_auth_failed"
    if msg == "awgm login: success=false" or _AWGM_AUTH_HTTP.match(msg):
        return "auth_failed"
    if "already has an active session" in msg:
        return "session_active"
    return None

def report_error(e, out=None, err=None, nonce=None):
    out = out if out is not None else sys.stdout
    err = err if err is not None else sys.stderr
    nonce = ERR_NONCE if nonce is None else nonce
    code = err_code(e)
    if code and nonce:
        # "\n" впереди: строка роутера без перевода строки не склеится с меткой.
        out.write("\n" + ERR_MARKER + nonce + " " + code + "\n")
        out.flush()
    print(str(e), file=err)

if __name__ == "__main__":
    try:
        main()
    except Exception as e:
        report_error(e)
        sys.exit(1)
