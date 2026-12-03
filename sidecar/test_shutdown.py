from io import StringIO
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

import grpc

from sidecar import perception_pb2 as pb, perception_pb2_grpc as rpc
from sidecar import server
from sidecar.test_server import frame


class GracefulShutdownTests(unittest.TestCase):
    def start(self, delay_s):
        listener, port = server.start_server(
            "127.0.0.1:0", server.SimulatedDetector(), delay_s=delay_s, slots=2,
        )
        self.addCleanup(lambda: listener.stop(0).wait(2))
        channel = grpc.insecure_channel(f"127.0.0.1:{port}")
        self.addCleanup(channel.close)
        grpc.channel_ready_future(channel).result(3)
        return listener, rpc.DetectorStub(channel)

    def test_first_signal_drains_in_flight_rpc(self):
        listener, stub = self.start(delay_s=0.3)
        call = stub.Infer.future(pb.BatchRequest(frames=[frame()]), timeout=5)
        time.sleep(0.05)
        shutdown = server.GracefulShutdown(listener, grace_s=5)

        shutdown.handle(signal.SIGTERM, None)
        shutdown.wait_and_stop()

        self.assertEqual([r.frame_id for r in call.result().results], [1])

    def test_second_signal_cancels_in_flight_rpc(self):
        listener, stub = self.start(delay_s=10)
        call = stub.Infer.future(pb.BatchRequest(frames=[frame()]), timeout=20)
        time.sleep(0.05)
        shutdown = server.GracefulShutdown(listener, grace_s=30)
        shutdown.handle(signal.SIGTERM, None)
        stopper = threading.Thread(target=shutdown.wait_and_stop)
        stopper.start()
        time.sleep(0.05)

        forced_at = time.monotonic()
        shutdown.handle(signal.SIGINT, None)
        stopper.join(5)

        self.assertFalse(stopper.is_alive(), "second signal did not end the drain")
        with self.assertRaises(grpc.RpcError):
            call.result()
        self.assertLess(time.monotonic() - forced_at, 5)

    def test_real_sigterm_drains_then_second_signal_forces(self):
        root = Path(__file__).resolve().parents[1]
        cases = (((signal.SIGTERM,), True), ((signal.SIGTERM, signal.SIGINT), False))
        for signals, want_ok in cases:
            with self.subTest(signals=signals), tempfile.TemporaryDirectory() as work:
                ready = Path(work) / "ready"
                process = subprocess.Popen(
                    [sys.executable, "-m", "sidecar.server", "--listen", "127.0.0.1:0",
                     "--delay-ms", "1500", "--grace-s", "10", "--ready-file", str(ready)],
                    cwd=root, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                )
                self.addCleanup(process.kill)
                deadline = time.monotonic() + 10
                while not ready.exists() and time.monotonic() < deadline:
                    time.sleep(0.01)
                channel = grpc.insecure_channel(f"127.0.0.1:{int(ready.read_text())}")
                self.addCleanup(channel.close)
                call = rpc.DetectorStub(channel).Infer.future(
                    pb.BatchRequest(frames=[frame()]), timeout=20)
                time.sleep(0.3)
                for sig in signals:
                    os.kill(process.pid, sig)
                    time.sleep(0.3)
                self.assertEqual(process.wait(timeout=10), 0)
                if want_ok:
                    self.assertEqual(len(call.result().results), 1)
                else:
                    with self.assertRaises(grpc.RpcError):
                        call.result()

    def test_cli_rejects_negative_grace(self):
        with (
            patch.object(sys, "stderr", new_callable=StringIO) as stderr,
            patch.object(server, "start_server", side_effect=AssertionError) as start,
        ):
            with self.assertRaises(SystemExit) as exc:
                server.main(["--grace-s", "-1"])
        self.assertEqual(exc.exception.code, 2)
        self.assertIn("--grace-s must be nonnegative", stderr.getvalue())
        start.assert_not_called()


if __name__ == "__main__":
    unittest.main()
