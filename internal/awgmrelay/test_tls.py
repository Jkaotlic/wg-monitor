import io
import os
import socket
import ssl
import unittest
import urllib.error
from unittest.mock import patch

from test_err_marker import load_relay


LEAF = b"fixture DER leaf"
FINGERPRINT = "sha256:38ff821a9d11297990904404efcf3f379b199c9d8136c29492536ff18279e71b"
WRONG_FINGERPRINT = "sha256:" + "0" * 64
HTTP_OK = b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"
WS_OK = b"HTTP/1.1 101 Switching Protocols\r\n\r\n"


def redirect_response(status):
    return ("HTTP/1.1 %d Redirect\r\nLocation: /other\r\nContent-Length: 0\r\n\r\n" % status).encode("ascii")


class TestSocket:
    def __init__(self, response):
        self.response = io.BytesIO(response)
        self.events = []
        self.connected_address = None
        self.host_header = None

    def connect(self, address):
        self.connected_address = address

    def getpeercert(self, *, binary_form):
        if not binary_form:
            raise AssertionError("pin must use the DER leaf")
        self.events.append("peer certificate")
        return LEAF

    def sendall(self, data):
        self.events.append("application data")
        for line in data.split(b"\r\n"):
            if line.startswith(b"Host: "):
                self.host_header = line[len(b"Host: "):]

    def close(self):
        self.events.append("close")

    def makefile(self, mode):
        return self.response

    def recv(self, size):
        return self.response.read(size)

    def setsockopt(self, *args):
        pass

    def settimeout(self, seconds):
        pass


class TransportSecurityTest(unittest.TestCase):
    def setUp(self):
        self.relay = load_relay()
        self.cfg = {"base_url": "https://panel.example.test:8443", "api_key": "fixture-token"}
        proxies = patch.dict(os.environ, {"no_proxy": "*"})
        proxies.start()
        self.addCleanup(proxies.stop)

    def open(self, mode, cfg):
        if mode == "wss":
            self.relay.ws_connect(cfg, []).close()
        else:
            op, _ = self.relay.opener(cfg)
            self.assertEqual(self.relay.request(op, cfg, "GET", "/api/system/info"), {})

    def use_test_socket(self, response, trusted=False):
        sock = TestSocket(response)

        def wrap(ctx, raw, *, server_hostname):
            self.assertIs(raw, sock)
            self.assertEqual(server_hostname, "panel.example.test")
            if ctx.verify_mode != ssl.CERT_NONE:
                self.assertTrue(ctx.check_hostname)
                if not trusted:
                    raise ssl.SSLCertVerificationError("fixture self-signed certificate")
            sock.events.append("TLS handshake")
            return sock

        tcp = patch.object(self.relay.socket, "create_connection", return_value=sock)
        tls = patch.object(ssl.SSLContext, "wrap_socket", wrap)
        return sock, tcp, tls

    def test_self_signed_certificate_requires_a_pin(self):
        cfg = {**self.cfg, "insecure_tls": True}
        with patch.dict(os.environ, {"AWGM_INSECURE_TLS": "1"}):
            for mode in ("https", "wss"):
                with self.subTest(mode=mode):
                    sock, tcp, tls = self.use_test_socket(HTTP_OK if mode == "https" else WS_OK)
                    with tcp, tls, self.assertRaises((urllib.error.URLError, ssl.SSLCertVerificationError)):
                        self.open(mode, cfg)
                    self.assertNotIn("application data", sock.events)

    def test_pin_mismatch_disconnects_before_application_data(self):
        cfg = {**self.cfg, "tls_fingerprint": WRONG_FINGERPRINT}
        for mode in ("https", "wss"):
            with self.subTest(mode=mode):
                sock, tcp, tls = self.use_test_socket(HTTP_OK if mode == "https" else WS_OK)
                with tcp, tls, self.assertRaisesRegex(self.relay.RelayError, "certificate pin mismatch"):
                    self.open(mode, cfg)
                self.assertEqual(sock.events[:3], ["TLS handshake", "peer certificate", "close"])
                self.assertNotIn("application data", sock.events)

    def test_matching_pin_is_checked_before_application_data(self):
        cfg = {**self.cfg, "tls_fingerprint": FINGERPRINT}
        for mode in ("https", "wss"):
            with self.subTest(mode=mode):
                sock, tcp, tls = self.use_test_socket(HTTP_OK if mode == "https" else WS_OK)
                with tcp, tls:
                    self.open(mode, cfg)
                self.assertEqual(sock.events[:3], ["TLS handshake", "peer certificate", "application data"])

    def test_system_ca_validation_accepts_trusted_endpoint_without_pin(self):
        for mode in ("https", "wss"):
            with self.subTest(mode=mode):
                sock, tcp, tls = self.use_test_socket(HTTP_OK if mode == "https" else WS_OK, trusted=True)
                with tcp, tls:
                    self.open(mode, self.cfg)
                self.assertEqual(sock.events[:2], ["TLS handshake", "application data"])

    def test_explicit_lan_http_without_pin(self):
        cfg = {**self.cfg, "base_url": "http://192.0.2.1:2222"}
        sock, tcp, tls = self.use_test_socket(HTTP_OK)
        with tcp, tls:
            self.open("http", cfg)
        self.assertEqual(sock.events[0], "application data")

    def test_rejects_malformed_pin_and_pin_on_http(self):
        for cfg in ({**self.cfg, "tls_fingerprint": "abc"},
                    {**self.cfg, "base_url": "http://192.0.2.1:2222", "tls_fingerprint": FINGERPRINT}):
            for mode in ("https", "wss"):
                with self.subTest(mode=mode, url=cfg["base_url"]):
                    with patch.object(self.relay.socket, "create_connection", side_effect=AssertionError("unexpected dial")):
                        with self.assertRaisesRegex(self.relay.RelayError, "TLS certificate pin"):
                            self.open(mode, cfg)

    def test_http_redirects_are_reported_without_opening_a_second_connection(self):
        # A synthetic response exercises urllib's handler dispatch without network access.
        for method in ("GET", "POST"):
            for status in (301, 302, 303, 307, 308):
                with self.subTest(method=method, status=status):
                    _, tcp, tls = self.use_test_socket(redirect_response(status), trusted=True)
                    cfg = {"base_url": self.cfg["base_url"]}
                    op, _ = self.relay.opener(cfg)
                    with tcp as connect, tls, self.assertRaisesRegex(self.relay.RelayError, "HTTP %d" % status):
                        self.relay.request(op, cfg, method, "/api/system/info")
                    connect.assert_called_once()

    def test_deferred_wizard_does_not_follow_http_redirects(self):
        sock = TestSocket(redirect_response(302))
        with patch.object(self.relay.socket, "create_connection", return_value=sock) as connect:
            with self.assertRaisesRegex(self.relay.RelayError, "HTTP 302"):
                self.relay.local_wizard_request({"wizard_token": "fixture-token"}, "GET", "/v1/wizard/agents")
        connect.assert_called_once()

    def test_deferred_token_probe_does_not_follow_http_redirects(self):
        cfg = {"backend_url": self.cfg["base_url"], "tls_fingerprint": WRONG_FINGERPRINT}
        _, tcp, tls = self.use_test_socket(redirect_response(302), trusted=True)
        with tcp as connect, tls:
            self.assertFalse(self.relay.deferred_agent_token_valid(cfg, "fixture-token"))
        connect.assert_called_once()

    def test_public_relay_rejects_plain_http(self):
        cfg = {**self.cfg, "base_url": "http://panel.example.test:8443", "require_public_panel": True}
        with self.assertRaisesRegex(self.relay.RelayError, "requires HTTPS"):
            self.relay.opener(cfg)
        with patch.object(socket, "create_connection", side_effect=AssertionError("unexpected dial")):
            with self.assertRaisesRegex(self.relay.RelayError, "requires HTTPS"):
                self.relay.ws_connect(cfg, [])

    def test_public_relay_preserves_host_and_connects_only_to_checked_addresses(self):
        cfg = {**self.cfg, "require_public_panel": True}
        blocked = (socket.AF_INET, socket.SOCK_STREAM, socket.IPPROTO_TCP, "", ("10.0.0.1", 8443))
        allowed = (socket.AF_INET6, socket.SOCK_STREAM, socket.IPPROTO_TCP, "", ("2606:4700::1111", 8443, 0, 0))
        for mode in ("https", "wss"):
            with self.subTest(mode=mode):
                sock, _, tls = self.use_test_socket(HTTP_OK if mode == "https" else WS_OK, trusted=True)
                with patch.dict(os.environ, {"https_proxy": "http://proxy.example.test:8080"}, clear=True), \
                     patch.object(socket, "getaddrinfo", return_value=[blocked, allowed]) as resolve, \
                     patch.object(socket, "socket", return_value=sock) as connect, \
                     patch.object(socket, "create_connection", side_effect=AssertionError("unchecked dial")), tls:
                    self.open(mode, cfg)
                resolve.assert_called_once_with("panel.example.test", 8443, type=socket.SOCK_STREAM, proto=socket.IPPROTO_TCP)
                connect.assert_called_once_with(*allowed[:3])
                self.assertEqual(sock.connected_address, allowed[-1])
                self.assertEqual(sock.host_header, b"panel.example.test:8443")

    def test_public_dial_blocks_special_addresses_before_opening_a_socket(self):
        for ip in ("127.0.0.1", "10.0.0.1", "100.64.0.0", "169.254.1.1", "192.0.0.0", "192.0.2.1",
                   "192.88.99.0", "224.0.0.1", "::ffff:10.0.0.1", "::ffff:100.64.0.0", "fe80::1",
                   "fc00::1", "ff02::1", "64:ff9b::c000:201", "64:ff9b:1::1", "2001::1", "2002::1", "3fff::1"):
            with self.subTest(ip=ip):
                family = socket.AF_INET6 if ":" in ip else socket.AF_INET
                address = (ip, 443, 0, 0) if family == socket.AF_INET6 else (ip, 443)
                row = (family, socket.SOCK_STREAM, socket.IPPROTO_TCP, "", address)
                with patch.object(socket, "getaddrinfo", return_value=[row]), \
                     patch.object(socket, "socket", side_effect=AssertionError("non-public socket opened")), \
                     self.assertRaisesRegex(self.relay.RelayError, "requires a public destination"):
                    self.relay.connect_public_panel("panel.example.test", 443, 20)

    def test_public_dial_closes_failed_socket_and_tries_next_public_address(self):
        first = (socket.AF_INET, socket.SOCK_STREAM, socket.IPPROTO_TCP, "", ("8.8.8.8", 443))
        scoped = (socket.AF_INET6, socket.SOCK_STREAM, socket.IPPROTO_TCP, "", ("2606:4700::1111", 443, 0, 3))
        mapped = (socket.AF_INET6, socket.SOCK_STREAM, socket.IPPROTO_TCP, "", ("::ffff:8.8.8.8", 443, 0, 0))
        rejected, accepted = TestSocket(b""), TestSocket(b"")
        with patch.object(socket, "getaddrinfo", return_value=[first, scoped, mapped]), \
             patch.object(socket, "socket", side_effect=[rejected, accepted]), \
             patch.object(rejected, "connect", side_effect=OSError("connection failed")):
            self.assertIs(self.relay.connect_public_panel("panel.example.test", 443, 20), accepted)
        self.assertIn("close", rejected.events)
        self.assertEqual(accepted.connected_address, mapped[-1])


if __name__ == "__main__":
    unittest.main()
