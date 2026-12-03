"""Best-effort hardware readings for detector RPC trailers.

Unavailable sensors are omitted; many platforms do not expose temperatures or
GPU utilization without vendor-specific drivers or elevated privileges.
"""

import math
import os
from pathlib import Path


def _number(path, scale=1.0):
    try:
        value = float(path.read_text(encoding="ascii").strip()) * scale
        return value if math.isfinite(value) else None
    except (OSError, UnicodeError, ValueError):
        return None


def hardware_metadata():
    readings = []
    try:
        load = os.getloadavg()[0] / (os.cpu_count() or 1)
        if math.isfinite(load):
            readings.append(("cpu-load", str(load)))
    except (AttributeError, OSError):
        pass

    for zone in sorted(Path("/sys/class/thermal").glob("thermal_zone*")):
        try:
            kind = (zone / "type").read_text(encoding="ascii").strip().lower()
        except (OSError, UnicodeError):
            continue
        if any(name in kind for name in ("cpu", "x86_pkg", "soc")):
            temp = _number(zone / "temp", 0.001)
            if temp is not None:
                readings.append(("cpu-temperature-c", str(temp)))
                break

    for device in sorted(Path("/sys/class/drm").glob("card[0-9]*/device")):
        load = _number(device / "gpu_busy_percent", 0.01)
        if load is not None and not 0 <= load <= 1:
            load = None
        if load is not None:
            readings.append(("gpu-load", str(load)))
        for path in sorted((device / "hwmon").glob("hwmon*/temp1_input")):
            temp = _number(path, 0.001)
            if temp is not None:
                readings.append(("gpu-temperature-c", str(temp)))
                break
        if load is not None or any(k == "gpu-temperature-c" for k, _ in readings):
            break
    return readings
