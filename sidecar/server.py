import argparse
from concurrent import futures
import logging
import math
import os
from pathlib import Path
import signal
import tempfile
import threading
import time

import grpc

from sidecar import perception_pb2 as pb, perception_pb2_grpc as rpc
from sidecar.telemetry import hardware_metadata

MAX_FRAMES = 32
MAX_DIMENSION = 256
MAX_MESSAGE_BYTES = 4 * 1024 * 1024
MAX_SLOTS = 64
MODEL_LOCK_POLL_SECONDS = 0.01
DEFAULT_GRACE_SECONDS = 5.0
SIGNAL_POLL_SECONDS = 0.1
BRIGHT_PIXELS = bytes(int(value >= 200) for value in range(256))


def validate_frames(frames):
    if not 1 <= len(frames) <= MAX_FRAMES:
        raise ValueError(f"batch must contain 1 to {MAX_FRAMES} frames")

    ids = set()
    for frame in frames:
        if not frame.id or frame.id in ids:
            raise ValueError("frame ids must be positive and unique within a batch")
        ids.add(frame.id)
        if frame.captured_unix_nano <= 0:
            raise ValueError(f"frame {frame.id} must have a positive capture timestamp")
        if not (
            1 <= frame.width <= MAX_DIMENSION and 1 <= frame.height <= MAX_DIMENSION
        ):
            raise ValueError(f"frame {frame.id} dimensions must be 1 to {MAX_DIMENSION}")
        if len(frame.gray8) != frame.width * frame.height:
            raise ValueError(f"frame {frame.id} gray8 length differs from width * height")
        if not frame.HasField("imu"):
            raise ValueError(f"frame {frame.id} must include IMU readings")
        imu = frame.imu
        if not all(
            map(math.isfinite, (imu.accel_x, imu.accel_y, imu.accel_z,
                                imu.gyro_x, imu.gyro_y, imu.gyro_z))
        ):
            raise ValueError(f"frame {frame.id} IMU values must be finite")


def ensure_active(context):
    remaining = context.time_remaining()
    if remaining is not None and remaining <= 0:
        context.abort(grpc.StatusCode.DEADLINE_EXCEEDED, "inference deadline expired")
    if not context.is_active():
        context.abort(grpc.StatusCode.CANCELLED, "inference cancelled")


def wait_for_delay(context, delay_s):
    ensure_active(context)
    if not delay_s:
        return

    stopped = threading.Event()
    if context.add_callback(stopped.set):
        remaining = context.time_remaining()
        stopped.wait(delay_s if remaining is None else min(delay_s, remaining))
    ensure_active(context)


class SimulatedDetector:
    def detect(self, frames, context):
        for frame in frames:
            ensure_active(context)
            yield pb.FrameResult(frame_id=frame.id, detections=self.detections(frame))

    @staticmethod
    def detections(frame):
        mask = frame.gray8.translate(BRIGHT_PIXELS)
        x_min, y_min, x_max, y_max = frame.width, frame.height, 0, 0
        for y in range(frame.height):
            start = y * frame.width
            row = mask[start : start + frame.width]
            left = row.find(b"\x01")
            if left >= 0:
                x_min = min(x_min, left)
                y_min = min(y_min, y)
                x_max = max(x_max, row.rfind(b"\x01") + 1)
                y_max = y + 1
        if y_min == frame.height:
            return []
        return [
            pb.Detection(
                label="bright-object", score=1.0,
                x_min=x_min, y_min=y_min, x_max=x_max, y_max=y_max,
            )
        ]


class YoloDetector:
    def __init__(self, weights):
        weights = weights.resolve()
        if weights.suffix != ".pt" or not weights.is_file():
            raise ValueError(f"expected a local YOLOv8n .pt checkpoint at {weights}")

        import numpy as np
        from ultralytics import YOLO

        self._np = np
        self._model = YOLO(str(weights))
        if self._model.task != "detect":
            raise ValueError(f"expected an object detection checkpoint at {weights}")
        self._model_lock = threading.Lock()

    def detect(self, frames, context):
        images = [self.image(frame) for frame in frames]
        # Ultralytics keeps mutable predictor state on the model.
        while not self._model_lock.acquire(timeout=MODEL_LOCK_POLL_SECONDS):
            ensure_active(context)
        try:
            ensure_active(context)
            predictions = self._model.predict(images, device="cpu", verbose=False)
        finally:
            self._model_lock.release()
        for frame, prediction in zip(frames, predictions, strict=True):
            ensure_active(context)
            yield pb.FrameResult(
                frame_id=frame.id, detections=self.detections(frame, prediction)
            )

    def image(self, frame):
        gray = self._np.frombuffer(frame.gray8, dtype=self._np.uint8)
        return gray.reshape(frame.height, frame.width, 1).repeat(3, axis=2)

    @staticmethod
    def detections(frame, prediction):
        if prediction.boxes is None:
            return
        boxes = prediction.boxes.cpu()
        for (left, top, right, bottom), score, cls in zip(
            boxes.xyxy.tolist(), boxes.conf.tolist(), boxes.cls.tolist(), strict=True
        ):
            x_min = max(0, math.floor(left))
            y_min = max(0, math.floor(top))
            x_max = min(frame.width, math.ceil(right))
            y_max = min(frame.height, math.ceil(bottom))
            if x_min < x_max and y_min < y_max:
                yield pb.Detection(
                    label=prediction.names[int(cls)], score=score,
                    x_min=x_min, y_min=y_min, x_max=x_max, y_max=y_max,
                )


class DetectorService(rpc.DetectorServicer):
    def __init__(self, detector, delay_s):
        self._detector = detector
        self._delay_s = delay_s

    def Infer(self, request, context):
        try:
            validate_frames(request.frames)
        except ValueError as exc:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, str(exc))

        wait_for_delay(context, self._delay_s)
        started = time.monotonic()
        try:
            results = list(self._detector.detect(request.frames, context))
        except Exception:
            ensure_active(context)
            logging.exception("inference failed")
            context.abort(grpc.StatusCode.INTERNAL, "inference failed")
        ensure_active(context)
        duration = time.monotonic() - started
        context.set_trailing_metadata(
            [("inference-duration-seconds", str(duration)), *hardware_metadata()]
        )
        return pb.BatchReply(results=results)


def start_server(listen, detector, *, delay_s=0, slots=1):
    server = grpc.server(
        futures.ThreadPoolExecutor(max_workers=slots),
        maximum_concurrent_rpcs=slots,
        options=(
            ("grpc.max_receive_message_length", MAX_MESSAGE_BYTES),
            ("grpc.max_send_message_length", MAX_MESSAGE_BYTES),
            ("grpc.so_reuseport", 0),
        ),
    )
    rpc.add_DetectorServicer_to_server(DetectorService(detector, delay_s), server)
    port = server.add_insecure_port(listen)
    if not port:
        raise RuntimeError(f"cannot bind to {listen}")
    server.start()
    return server, port


class GracefulShutdown:
    """Signal handler: the first SIGINT/SIGTERM stops new RPCs and lets in-flight
    ones finish for up to grace_s seconds; a second signal cancels them at once.

    The handler runs on the main thread between bytecodes, so it only counts
    signals. Taking locks there (logging, Event.set, server.stop) can deadlock
    against the code it interrupted; the main thread does that work instead.
    """

    def __init__(self, server, grace_s):
        self._server = server
        self._grace_s = grace_s
        self._signals = 0

    def handle(self, _signum, _frame):
        self._signals += 1

    def wait_and_stop(self):
        while not self._signals:
            time.sleep(SIGNAL_POLL_SECONDS)
        logging.info("draining in-flight RPCs for up to %.1fs", self._grace_s)
        stopped = self._server.stop(self._grace_s)
        forced = False
        while not stopped.wait(SIGNAL_POLL_SECONDS):
            if self._signals > 1 and not forced:
                logging.warning("second signal: cancelling in-flight RPCs")
                self._server.stop(None)
                forced = True
        logging.info("detector stopped")


def write_ready_file(path, port):
    with tempfile.NamedTemporaryFile(
        "w", encoding="ascii", dir=path.parent, delete=False
    ) as ready:
        tmp = Path(ready.name)
    try:
        tmp.write_text(f"{port}\n", encoding="ascii")
        os.replace(tmp, path)
    finally:
        tmp.unlink(missing_ok=True)


def main(argv=None):
    parser = argparse.ArgumentParser(description="gRPC object detection sidecar")
    parser.add_argument("--listen", default="127.0.0.1:50051")
    parser.add_argument("--backend", choices=("simulate", "yolov8"), default="simulate")
    parser.add_argument("--weights", type=Path, help="local official YOLOv8n .pt file")
    parser.add_argument("--ready-file", type=Path)
    parser.add_argument("--delay-ms", type=int, default=0)
    parser.add_argument("--slots", type=int, default=1)
    parser.add_argument(
        "--grace-s", type=float, default=DEFAULT_GRACE_SECONDS,
        help="seconds in-flight RPCs may finish after SIGINT/SIGTERM",
    )
    args = parser.parse_args(argv)
    logging.basicConfig(
        level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s"
    )
    if args.delay_ms < 0:
        parser.error("--delay-ms must be nonnegative")
    if not args.grace_s >= 0:
        parser.error("--grace-s must be nonnegative")
    if not 1 <= args.slots <= MAX_SLOTS:
        parser.error(f"--slots must be 1 to {MAX_SLOTS}")
    if (args.backend == "yolov8") != (args.weights is not None):
        parser.error("--backend yolov8 requires --weights, and --weights requires yolov8")

    try:
        detector = (
            SimulatedDetector() if args.backend == "simulate" else YoloDetector(args.weights)
        )
        server, port = start_server(
            args.listen, detector, delay_s=args.delay_ms / 1000, slots=args.slots
        )
    except Exception as exc:
        parser.exit(2, f"Could not start {args.backend} detector: {exc}\n")

    shutdown = GracefulShutdown(server, args.grace_s)
    try:
        signal.signal(signal.SIGINT, shutdown.handle)
        signal.signal(signal.SIGTERM, shutdown.handle)
        if args.ready_file:
            write_ready_file(args.ready_file, port)
        print(f"Detector ready on port {port} (backend={args.backend})", flush=True)
        shutdown.wait_and_stop()
    except OSError as exc:
        parser.exit(2, f"Could not publish readiness: {exc}\n")
    finally:
        server.stop(0).wait()


if __name__ == "__main__":
    main()
