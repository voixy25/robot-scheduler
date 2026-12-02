from contextlib import redirect_stdout
from io import StringIO
from pathlib import Path
import sys
import tempfile
import threading
import time
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import grpc

from sidecar import perception_pb2 as pb, perception_pb2_grpc as rpc
from sidecar import server


def frame(frame_id=1, **changes):
    fields = {
        "id": frame_id,
        "captured_unix_nano": 1,
        "width": 4,
        "height": 3,
        "gray8": bytes([0, 0, 0, 0, 0, 220, 220, 0, 0, 220, 220, 0]),
        "imu": pb.Imu(),
    }
    return pb.Frame(**(fields | changes))


class DetectorTests(unittest.TestCase):
    def connect(self, *, backend=None, delay_s=0, slots=1):
        listener, port = server.start_server(
            "127.0.0.1:0", backend or server.SimulatedDetector(),
            delay_s=delay_s, slots=slots,
        )
        self.addCleanup(lambda: listener.stop(0).wait(2))
        channel = grpc.insecure_channel(f"127.0.0.1:{port}")
        self.addCleanup(channel.close)
        grpc.channel_ready_future(channel).result(3)
        return rpc.DetectorStub(channel)

    def test_batch_preserves_ids_and_reports_exact_half_open_box(self):
        detector = self.connect()
        answer = detector.Infer(
            pb.BatchRequest(frames=[frame(7), frame(2, gray8=bytes(12))]), timeout=2
        )
        self.assertEqual([result.frame_id for result in answer.results], [7, 2])
        (box,) = answer.results[0].detections
        self.assertEqual(
            (box.label, box.score, box.x_min, box.y_min, box.x_max, box.y_max),
            ("bright-object", 1.0, 1, 1, 3, 3),
        )
        self.assertFalse(answer.results[1].detections)

    def test_invalid_frame_rejects_entire_batch(self):
        detector = self.connect()
        cases = {
            "empty batch": [],
            "oversize batch": [frame(i) for i in range(1, 34)],
            "duplicate id": [frame(1), frame(1)],
            "zero id": [frame(0)],
            "invalid timestamp": [frame(captured_unix_nano=-1)],
            "invalid dimensions": [frame(width=257)],
            "truncated pixels": [frame(gray8=bytes(11))],
            "missing imu": [frame(imu=None)],
            "non-finite imu": [frame(imu=pb.Imu(gyro_x=float("nan")))],
        }
        for label, frames in cases.items():
            with self.subTest(label=label), self.assertRaises(grpc.RpcError) as err:
                detector.Infer(pb.BatchRequest(frames=frames), timeout=2)
            self.assertEqual(err.exception.code(), grpc.StatusCode.INVALID_ARGUMENT)

    def test_busy_slot_rejects_another_rpc_and_deadline_releases_it(self):
        entered = threading.Event()
        wait_for_delay = server.wait_for_delay

        def watch_delay(context, delay_s):
            entered.set()
            return wait_for_delay(context, delay_s)

        with patch.object(server, "wait_for_delay", watch_delay):
            detector = self.connect(delay_s=0.8)
            request = pb.BatchRequest(frames=[frame()])
            first = detector.Infer.future(request, timeout=0.5)
            self.assertTrue(entered.wait(2))
            with self.assertRaises(grpc.RpcError) as busy:
                detector.Infer(request, timeout=2)
            self.assertEqual(busy.exception.code(), grpc.StatusCode.RESOURCE_EXHAUSTED)
            with self.assertRaises(grpc.RpcError) as expired:
                first.result()
            self.assertEqual(expired.exception.code(), grpc.StatusCode.DEADLINE_EXCEEDED)
            limit = time.monotonic() + 1
            while True:
                try:
                    reply = detector.Infer(request, timeout=2)
                except grpc.RpcError as exc:
                    if exc.code() != grpc.StatusCode.RESOURCE_EXHAUSTED:
                        raise
                    if time.monotonic() >= limit:
                        raise
                    time.sleep(0.01)
                else:
                    self.assertEqual(reply.results[0].frame_id, 1)
                    break

    def test_backend_failure_returns_internal_error(self):
        backend = Mock()
        backend.detect.side_effect = RuntimeError("model failure")
        detector = self.connect(backend=backend)
        with self.assertLogs(level="ERROR"), self.assertRaises(grpc.RpcError) as err:
            detector.Infer(pb.BatchRequest(frames=[frame()]), timeout=2)
        self.assertEqual(err.exception.code(), grpc.StatusCode.INTERNAL)
        self.assertEqual(err.exception.details(), "inference failed")

    def test_yolo_batches_images_and_clips_boxes(self):
        boxes = SimpleNamespace(
            xyxy=Mock(**{"tolist.return_value": [[-0.1, 0.3, 5.2, 1.2], [4, 3, 7, 5]]}),
            conf=Mock(**{"tolist.return_value": [0.75, 0.5]}),
            cls=Mock(**{"tolist.return_value": [0, 0]}),
        )
        model = Mock(task="detect")
        model.predict.return_value = [
            SimpleNamespace(boxes=Mock(**{"cpu.return_value": boxes}), names={0: "cat"}),
            SimpleNamespace(boxes=None),
        ]
        yolo = Mock(return_value=model)
        numpy = Mock()
        gray = numpy.frombuffer.return_value
        image = gray.reshape.return_value.repeat.return_value
        with tempfile.TemporaryDirectory() as work:
            weights = Path(work) / "yolov8n.pt"
            weights.touch()
            modules = {"numpy": numpy, "ultralytics": SimpleNamespace(YOLO=yolo)}
            with patch.dict(sys.modules, modules):
                backend = server.YoloDetector(weights)
            yolo.assert_called_once_with(str(weights.resolve()))

        detector = self.connect(backend=backend)
        answer = detector.Infer(pb.BatchRequest(frames=[frame(7), frame(2)]), timeout=2)
        model.predict.assert_called_once_with([image, image], device="cpu", verbose=False)
        self.assertEqual(gray.reshape.call_count, 2)
        gray.reshape.assert_called_with(3, 4, 1)
        gray.reshape.return_value.repeat.assert_called_with(3, axis=2)
        self.assertEqual([result.frame_id for result in answer.results], [7, 2])
        (box,) = answer.results[0].detections
        self.assertEqual(
            (box.label, box.score, box.x_min, box.y_min, box.x_max, box.y_max),
            ("cat", 0.75, 0, 0, 4, 2),
        )
        self.assertFalse(answer.results[1].detections)

    def test_cancelled_yolo_request_releases_slot_while_model_is_busy(self):
        backend = object.__new__(server.YoloDetector)
        backend._model_lock = threading.Lock()
        backend._model = Mock()
        waiting = threading.Event()
        backend.image = Mock(side_effect=lambda _frame: waiting.set())
        detector = self.connect(backend=backend)

        with backend._model_lock:
            queued = detector.Infer.future(pb.BatchRequest(frames=[frame()]), timeout=3)
            self.assertTrue(waiting.wait(2))
            self.assertTrue(queued.cancel())

            limit = time.monotonic() + 1
            while True:
                with self.assertRaises(grpc.RpcError) as probe:
                    detector.Infer(pb.BatchRequest(), timeout=0.5)
                status = probe.exception.code()
                if status != grpc.StatusCode.RESOURCE_EXHAUSTED or time.monotonic() >= limit:
                    break
                time.sleep(0.01)

            self.assertEqual(status, grpc.StatusCode.INVALID_ARGUMENT)
        backend._model.predict.assert_not_called()

    def test_cli_writes_bound_port_and_reports_backend(self):
        def signal_shutdown(sig, handler):
            handler(sig, None)

        with tempfile.TemporaryDirectory() as work:
            ready = Path(work) / "ready"
            output = StringIO()
            with patch.object(server.signal, "signal", signal_shutdown), redirect_stdout(output):
                server.main(["--listen", "127.0.0.1:0", "--ready-file", str(ready)])
            port = int(ready.read_text())
            self.assertTrue(0 < port < 65536)
            self.assertIn(f"Detector ready on port {port} (backend=simulate)", output.getvalue())

    def test_cli_rejects_missing_weights_before_readiness(self):
        with tempfile.TemporaryDirectory() as work:
            ready = Path(work) / "ready"
            weights = Path(work) / "yolov8n.pt"
            flags = [
                "--listen", "127.0.0.1:0", "--ready-file", str(ready),
                "--backend", "yolov8", "--weights", str(weights),
            ]
            with patch.object(sys, "stderr", new_callable=StringIO) as stderr:
                with self.assertRaises(SystemExit) as exc:
                    server.main(flags)
            self.assertEqual(exc.exception.code, 2)
            self.assertIn("expected a local YOLOv8n .pt checkpoint", stderr.getvalue())
            self.assertFalse(ready.exists())

    def test_cli_bounds_slot_count(self):
        for slots in ("0", "65"):
            with (
                self.subTest(slots=slots),
                patch.object(sys, "stderr", new_callable=StringIO) as stderr,
                patch.object(server, "start_server", side_effect=AssertionError) as start,
            ):
                with self.assertRaises(SystemExit) as exc:
                    server.main(["--slots", slots])
                self.assertEqual(exc.exception.code, 2)
                self.assertIn("--slots must be 1 to 64", stderr.getvalue())
                start.assert_not_called()


if __name__ == "__main__":
    unittest.main()
