from pathlib import Path

from sidecar import perception_pb2 as pb
from sidecar import server, telemetry


class Context:
    def time_remaining(self):
        return None

    def is_active(self):
        return True

    def set_trailing_metadata(self, values):
        self.metadata = dict(values)


def test_inference_reports_duration_and_available_readings(monkeypatch):
    monkeypatch.setattr(server, "hardware_metadata", lambda: [("cpu-load", "0.5")])
    context = Context()
    frame = pb.Frame(id=1, captured_unix_nano=1, width=1, height=1, gray8=b"\x00", imu=pb.Imu())
    result = server.DetectorService(server.SimulatedDetector(), 0).Infer(
        pb.BatchRequest(frames=[frame]), context
    )
    assert len(result.results) == 1
    assert float(context.metadata["inference-duration-seconds"]) >= 0
    assert context.metadata["cpu-load"] == "0.5"
    assert "gpu-temperature-c" not in context.metadata


def test_sensor_reading_rejects_invalid_values(tmp_path: Path):
    path = tmp_path / "sensor"
    path.write_text("nan", encoding="ascii")
    assert telemetry._number(path) is None
    path.write_text("47000", encoding="ascii")
    assert telemetry._number(path, 0.001) == 47
    assert telemetry._number(tmp_path / "missing") is None


def test_invalid_thermal_text_does_not_break_other_readings(tmp_path, monkeypatch):
    thermal = tmp_path / "thermal"
    bad = thermal / "thermal_zone0"
    bad.mkdir(parents=True)
    (bad / "type").write_bytes(b"\xff")
    good = thermal / "thermal_zone1"
    good.mkdir()
    (good / "type").write_text("cpu", encoding="ascii")
    (good / "temp").write_text("48000", encoding="ascii")
    drm = tmp_path / "drm"
    drm.mkdir()
    monkeypatch.setattr(
        telemetry, "Path", lambda path: thermal if path.endswith("thermal") else drm
    )
    assert ("cpu-temperature-c", "48.0") in telemetry.hardware_metadata()


def test_invalid_gpu_load_does_not_hide_later_gpu(tmp_path, monkeypatch):
    thermal = tmp_path / "thermal"
    thermal.mkdir()
    drm = tmp_path / "drm"
    for number, load in ((0, "200"), (1, "45")):
        device = drm / f"card{number}" / "device"
        device.mkdir(parents=True)
        (device / "gpu_busy_percent").write_text(load, encoding="ascii")
    monkeypatch.setattr(
        telemetry, "Path", lambda path: thermal if path.endswith("thermal") else drm
    )
    assert ("gpu-load", "0.45") in telemetry.hardware_metadata()


def test_non_ascii_sensor_value_is_unavailable(tmp_path):
    path = tmp_path / "sensor"
    path.write_bytes(b"\xff")
    assert telemetry._number(path) is None
