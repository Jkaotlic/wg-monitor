import contextlib
import io
import socket
import struct
import unittest
from unittest.mock import patch

from test_err_marker import load_relay


class FixtureSocket:
    def __init__(self, data):
        self.data = io.BytesIO(data)
        self.read_sizes = []

    def recv(self, size):
        self.read_sizes.append(size)
        return self.data.read(size)


class TerminalLimitsTest(unittest.TestCase):
    def setUp(self):
        self.relay = load_relay()

    def test_frame_limit_is_checked_before_payload_read(self):
        self.relay.WS_MAX_FRAME_BYTES = 4
        for header, expected_reads in (
            (b"\x82\x05", [2]),
            (b"\x82\x7e" + struct.pack("!H", 128), [2, 2]),
            (b"\x82\x7f" + struct.pack("!Q", 65536), [2, 8]),
        ):
            with self.subTest(header_length=len(header)):
                sock = FixtureSocket(header)
                with self.assertRaisesRegex(self.relay.RelayError, "frame payload exceeds limit"):
                    self.relay.ws_recv(sock)
                self.assertEqual(sock.read_sizes, expected_reads)

    def test_exact_limit_frame_is_read_in_bounded_chunks(self):
        self.relay.WS_MAX_FRAME_BYTES = 4
        self.relay.WS_READ_CHUNK_BYTES = 3
        sock = FixtureSocket(b"\x82\x04" + b"0abc")
        self.assertEqual(self.relay.ws_recv(sock), "abc")
        self.assertEqual(sock.read_sizes, [2, 3, 1])

    def test_partial_frame_resumes_after_socket_timeout(self):
        sock = FixtureSocket(b"")
        with patch.object(sock, "recv", side_effect=[b"\x82", socket.timeout(), b"\x04", b"0abc"]):
            self.assertEqual(self.relay.ws_recv(sock), "abc")

    def test_partial_frame_stops_at_read_deadline(self):
        sock = FixtureSocket(b"")
        self.relay.WS_READ_TIMEOUT_SECONDS = 1
        with patch.object(self.relay.time, "monotonic", side_effect=[0, 0, 0, 1]), \
             patch.object(sock, "recv", side_effect=[b"\x82", socket.timeout()]):
            with self.assertRaisesRegex(self.relay.RelayError, "websocket read timed out"):
                self.relay.ws_recv(sock)

    def test_oversized_control_frame_stops_before_reading_the_body(self):
        sock = FixtureSocket(b"\x89\x7e")
        with self.assertRaisesRegex(self.relay.RelayError, "invalid websocket control frame"):
            self.relay.ws_recv(sock)
        self.assertEqual(sock.read_sizes, [2])

    def test_upgrade_headers_stop_at_limit_without_reading_next_byte(self):
        self.relay.WS_MAX_HEADER_BYTES = 8
        sock = FixtureSocket(b"header-long\r\n\r\n")
        with self.assertRaisesRegex(self.relay.RelayError, "handshake headers exceed limit"):
            self.relay.read_until(sock, b"\r\n\r\n")
        self.assertEqual(sock.data.tell(), 8)

    def test_bootstrap_limits_output_before_writing_overflowing_chunk(self):
        self.relay.BOOTSTRAP_MAX_OUTPUT_BYTES = 8
        with patch.object(self.relay, "ws_recv", side_effect=["1234", "5678", "9"]), \
             patch.object(self.relay, "send_input"), contextlib.redirect_stdout(io.StringIO()) as out:
            with self.assertRaisesRegex(self.relay.RelayError, "bootstrap output exceeds limit"):
                self.relay.run_bootstrap(object(), {})
        self.assertEqual(out.getvalue(), "12345678")

    def test_bootstrap_output_limit_counts_utf8_bytes(self):
        self.relay.BOOTSTRAP_MAX_OUTPUT_BYTES = 3
        with patch.object(self.relay, "ws_recv", side_effect=["я", "э"]), \
             patch.object(self.relay, "send_input"), contextlib.redirect_stdout(io.StringIO()) as out:
            with self.assertRaisesRegex(self.relay.RelayError, "bootstrap output exceeds limit"):
                self.relay.run_bootstrap(object(), {})
        self.assertEqual(out.getvalue(), "я")

    def test_bootstrap_keeps_streaming_until_a_split_completion_marker(self):
        frames = ["x" * 80, "__WG_MONITOR_DONE__0\r\n", "__WG_MONI", "TOR_DONE__0\r", "\n"]
        with patch.object(self.relay, "ws_recv", side_effect=frames), \
             patch.object(self.relay, "send_input"), contextlib.redirect_stdout(io.StringIO()) as out:
            self.relay.run_bootstrap(object(), {})
        self.assertEqual(out.getvalue(), "".join(frames))

    def test_shell_login_and_confirmation_bound_accumulation(self):
        self.relay.SHELL_MAX_OUTPUT_CHARS = 8
        for call, args in ((self.relay.login_terminal, ({},)), (self.relay.confirm_shell, ())):
            with self.subTest(stage=call.__name__):
                with patch.object(self.relay, "ws_recv", side_effect=["abcd", "efgh", "ij"]), \
                     patch.object(self.relay, "send_input"):
                    with self.assertRaisesRegex(self.relay.RelayError, "terminal shell output exceeds limit"):
                        call(object(), *args)


if __name__ == "__main__":
    unittest.main()
