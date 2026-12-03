from contextlib import contextmanager
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import unittest


ROOT = Path(__file__).resolve().parents[1]


class SchedulerE2ETests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        work = cls.enterClassContext(tempfile.TemporaryDirectory())
        cls.scheduler = Path(work) / "robot-scheduler"
        subprocess.run(
            ["go", "build", "-o", str(cls.scheduler), "./cmd/robot-scheduler"],
            cwd=ROOT, check=True, timeout=120,
        )

    @contextmanager
    def sidecar(self, delay_ms=0):
        with tempfile.TemporaryDirectory() as work:
            ready = Path(work) / "ready"
            log = Path(work) / "sidecar.log"
            args = [
                sys.executable, "-m", "sidecar.server", "--backend", "simulate",
                "--listen", "127.0.0.1:0", "--delay-ms", str(delay_ms),
                "--ready-file", str(ready),
            ]
            with log.open("w", encoding="utf-8") as output, subprocess.Popen(
                args, cwd=ROOT, stdout=output, stderr=subprocess.STDOUT,
            ) as process:
                try:
                    deadline = time.monotonic() + 10
                    while not ready.exists() and process.poll() is None:
                        if time.monotonic() >= deadline:
                            break
                        time.sleep(0.01)
                    self.assertTrue(ready.exists(), log.read_text(encoding="utf-8"))
                    yield f"127.0.0.1:{int(ready.read_text(encoding='ascii'))}"
                finally:
                    if process.poll() is None:
                        process.terminate()
                        try:
                            process.wait(timeout=5)
                        except subprocess.TimeoutExpired:
                            process.kill()
                            process.wait(timeout=5)

    def run_scheduler(
        self, address, *, frames, rate, queue, batch, batch_wait,
        attempts=1, timeout="2s", exit_code=0,
    ):
        args = [
            str(self.scheduler), "-addr", address, "-frames", str(frames),
            "-rate", str(rate), "-queue", str(queue), "-workers", "1",
            "-batch", str(batch), "-batch-wait", batch_wait,
            "-attempts", str(attempts), "-timeout", timeout,
        ]
        result = subprocess.run(
            args, cwd=ROOT, capture_output=True, text=True, timeout=20,
        )
        self.assertEqual(result.returncode, exit_code, (result.stderr, result.stdout))
        return json.loads(result.stdout)

    def assert_drained(self, stats, frames, queue):
        self.assertEqual(stats["submitted"], frames)
        self.assertEqual(stats["completed"] + stats["failed"] + stats["dropped"], frames)
        self.assertEqual(stats["pending"], 0)
        self.assertEqual(stats["in_flight"], 0)
        self.assertLessEqual(stats["peak_pending"], queue)

    def test_synthetic_stream_returns_boxes_for_nine_of_ten_frames(self):
        with self.sidecar() as address:
            stats = self.run_scheduler(
                address, frames=10, rate=120, queue=16, batch=4, batch_wait="40ms",
            )
        self.assert_drained(stats, frames=10, queue=16)
        self.assertEqual(stats["completed"], 10)
        self.assertEqual(stats["failed"], 0)
        self.assertEqual(stats["dropped"], 0)
        self.assertEqual(stats["retries"], 0)
        self.assertEqual(stats["detections"], 9)

        example = stats["example"]
        frame_id = example["frame_id"]
        self.assertTrue(1 <= frame_id <= 9)
        x, y = 3 * frame_id % 57, 2 * frame_id % 41
        self.assertEqual(
            example["detections"],
            [{
                "label": "bright-object", "score": 1,
                "x_min": x, "y_min": y, "x_max": x + 8, "y_max": y + 8,
            }],
        )

    def test_record_and_replay_through_sidecar(self):
        with tempfile.TemporaryDirectory() as work, self.sidecar() as address:
            folder = Path(work) / "session"
            copy = Path(work) / "replay"
            common = [str(self.scheduler), "-addr", address, "-workers", "1",
                      "-batch", "1", "-queue", "32", "-web=",
                      "-motion-threshold", "100", "-max-drop-interval-ms", "50"]

            def run(args):
                result = subprocess.run(common + args, cwd=ROOT, capture_output=True,
                                        text=True, timeout=15)
                self.assertEqual(result.returncode, 0, (result.stderr, result.stdout))
                return json.loads(result.stdout)

            original = run(["-frames", "10", "-rate", "60", "--record", str(folder)])
            replayed = run(["--source", "replay", "--replay", str(folder), "--record", str(copy)])
            self.assertEqual((folder / "session.rsf").read_bytes(),
                             (copy / "session.rsf").read_bytes())
            self.assert_drained(replayed, 10, 32)
            self.assertGreater(original["dropped_motion"], 0)
            for key in ("submitted", "completed", "failed", "dropped", "dropped_motion",
                        "detections", "batches", "example"):
                self.assertEqual(original[key], replayed[key], key)

    def test_slow_sidecar_triggers_drops_with_a_bounded_queue(self):
        with self.sidecar(delay_ms=80) as address:
            stats = self.run_scheduler(
                address, frames=120, rate=500, queue=4, batch=2, batch_wait="2ms",
            )
        self.assert_drained(stats, frames=120, queue=4)
        self.assertGreater(stats["completed"], 0)
        self.assertGreater(stats["dropped"], 0)
        self.assertEqual(stats["failed"], 0)

    def test_deadline_exhaustion_exits_one_and_next_request_succeeds(self):
        options = dict(frames=1, rate=120, queue=4, batch=1, batch_wait="2ms")
        with self.sidecar(delay_ms=80) as address:
            expired = self.run_scheduler(
                address, **options, attempts=2, timeout="15ms", exit_code=1,
            )
            recovered = self.run_scheduler(address, **options)

        self.assert_drained(expired, frames=1, queue=4)
        self.assertEqual(expired["failed"], 1)
        self.assertEqual(expired["retries"], 1)
        self.assert_drained(recovered, frames=1, queue=4)
        self.assertEqual(recovered["completed"], 1)
        self.assertEqual(recovered["detections"], 1)


if __name__ == "__main__":
    unittest.main()
