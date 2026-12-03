# Robot Scheduler

A Go perception scheduler batches camera and IMU frames for a Python YOLOv8n service. When inference falls behind, the scheduler sheds low-motion frames and keeps the camera running.

![Dashboard](./docs/dashboard.gif)

## TL;DR

**Option A: Docker** (needs only Docker):

```bash
docker compose up --build
# open http://localhost:8080
```

**Option B: local** (macOS/Linux, Go 1.24+, `uv`, `curl`):

```bash
./run.sh sim                                  # fast check: bright-pixel detector, no model download
./run.sh                                      # real YOLOv8n on 24 synthetic frames
./run.sh yolo --web 127.0.0.1:8080            # same, dashboard kept open at http://127.0.0.1:8080
./run.sh sim --source live --camera webcam:0  # live webcam
make test                                     # Go race tests + Python/e2e tests
```

The first run installs locked Python deps into `.venv` and, in YOLO mode, downloads the checksummed checkpoint. The final JSON report goes to stdout. See [Quick start](#quick-start) for details and [Docker](#docker) for container details.

## Why this exists

A turning robot can change its field of view faster than a detector can process images. Waiting for every old frame ties camera capture to inference speed. This project makes the scheduling decision observable. You can slow the detector, watch which work fits in a fixed queue, and account for every frame when the stream ends. The camera and IMU can be synthetic, live, or replayed from a recording. The default model is pretrained YOLOv8n running on CPU.

## Demo

From the repository root, run either detector. Both commands start a private Python sidecar, run the Go client, print the local dashboard URL to stderr, and write one final JSON report to stdout. Setup and server diagnostics go to stderr.

```bash
./run.sh                          # Real YOLOv8n, 24 synthetic frames at 12 Hz
./run.sh sim -frames 10 -rate 100 -workers 1 -batch 4 -batch-wait 40ms
```

An excerpt from the second command shows the first detection returned by the worker. Frame 4 had an 8 × 8 target whose top-left pixel was (12, 8). One of the ten exposures was blank.

```json
{
  "submitted": 10, "completed": 10, "dropped": 0, "failed": 0, "detections": 9, "batches": 3,
  "example": {"frame_id": 4, "detections": [{"label": "bright-object", "score": 1, "x_min": 12, "y_min": 8, "x_max": 20, "y_max": 16}]}
}
```

An earlier 24-frame YOLO run completed all frames. It labeled one square `tv` at confidence 0.286. This false positive illustrates why the synthetic scene is useful for testing transport but unsuitable for evaluating model accuracy. As a separate model check, the same endpoint processed a 192 × 256 grayscale copy of Ultralytics’ packaged bus photograph and a blank image in one batch. It returned a bus at confidence 0.858 and three people in the photograph, and zero detections in the blank image.

## Live, record, and replay

The first launcher argument selects the Python detector. `--source` selects the Go input. The following commands use the bright-pixel detector. Substitute `yolo` to run YOLOv8n.

```bash
# HTTP MJPEG and optional UDP IMU. Stop with Ctrl-C.
./run.sh sim --source live --camera http://127.0.0.1:9000/video \
  --imu udp://127.0.0.1:9001 --web 127.0.0.1:8080

# Webcam, visual motion, and a 300-frame recording in a new folder.
./run.sh sim --source live --camera webcam:0 --frames 300 --record session

# Record a synthetic session to one file, then replay at its recorded cadence.
./run.sh sim --frames 120 --rate 30 --record trial.rsf
./run.sh sim --source replay --replay trial.rsf
# Inspect real object classes and boxes from the saved camera footage.
./run.sh yolo --source replay --replay session --web 127.0.0.1:8080
```

Open the dashboard URL printed at startup. By default the OS chooses a free loopback port. Set `--web=` for a headless run. The dashboard streams the raw detector input and an annotated view with boxes matched to each completed frame. It shows throughput, queue depth, latency percentiles, drops, and frame accounting. An explicit `--web` address keeps the dashboard open after a successful run. For replay and frame-limited runs, the dashboard plays the full sequence from the start when opened after completion. Individual viewers can replay raw frames or inspect the detector’s boxes and labels. The server stores playback data in private temporary files and removes them at shutdown. Final statistics stay visible until you press Ctrl-C. The JSON report and recording are ready as soon as processing finishes. For chained commands, add `--web-exit-on-finish` to the capture command so replay starts automatically. The default ephemeral dashboard exits after the run.

| Runtime control | Initial CLI flag | Default |
| --- | --- | ---: |
| Artificial worker delay per batch (ms) | `--artificial-delay-ms` | 0 |
| Minimum motion score | `--motion-threshold` | 0 |
| Maximum drop interval (ms) | `--max-drop-interval-ms` | 1000 |
| Batch size when gyro adaptation is inactive | `--batch-size` or `--batch` | 1 |
| Low yaw-rate threshold (rad/s) | `--gyro-low-threshold` | 0.5 |
| High yaw-rate threshold (rad/s; 0 disables adaptation) | `--gyro-high-threshold` | 2.0 |
| Slow inference limit (Go duration; 0 disables feedback) | `--inference-limit` | 0 |
| Motion threshold increase per slow inference | `--motion-threshold-step` | 1 |
| Maximum automatic motion threshold | `--motion-threshold-max` | 255 |

A positive threshold drops frames whose motion score falls below it. The scheduler admits a periodic sample even in a quiet scene. A forced sample stays in the queue until dispatch or cancellation, except when the high-velocity queue limit sheds it. Worker availability still limits inference throughput. Set the interval to zero to disable periodic forced admission. The first low-motion frame is still admitted when it starts the stream. Dashboard changes apply during the current run. The worker delay applies once per batch in Go. `SIDECAR_DELAY_MS` independently sets the Python detector delay at startup.

With valid IMU readings, absolute `gyro_z` above the high threshold switches to one frame per batch and at most one pending frame. Below the low threshold, it selects batches of four. Between thresholds the previous selection remains active. The configured queue size can further limit a batch. In the absence of an IMU reading, the last selected mode remains active; before any reading, the configured batch size applies. Center pixels carry three times the weight of surrounding pixels in visual motion scores. A mean grayscale change of at least 35 in the lower-center third bypasses the motion gate and is dispatched as a single high-priority frame as soon as a worker is available.

The sidecar reports inference duration and available CPU/GPU temperature and load in gRPC trailers. Set `--inference-limit`, for example `--inference-limit 150ms`, to raise the motion threshold after a successful inference exceeding that duration. When a deadline prevents telemetry from arriving, the elapsed RPC time is used as a fallback; this includes retries and network time. Each slow call adds `--motion-threshold-step`, up to `--motion-threshold-max`. This is a one-way increase; adjust the threshold through the dashboard if needed. The gate compares this same threshold to visual intensity and absolute yaw rate, whose units differ; select the step and maximum for the stream. Sensor readings can be unavailable on some systems.

**Camera input.** Use an HTTP(S) multipart MJPEG endpoint, or install FFmpeg on the Go host for a physical webcam. On macOS, `webcam:0` uses AVFoundation and requests 30 FPS. On Linux, use `webcam:/dev/video0` for V4L2. Grant camera access to the launching terminal where required. Live frames retain their source JPEG for recording. Inference uses aspect-preserving GRAY8 images within the sidecar’s 256 × 256 limit.

**IMU input.** Go listens on `udp://HOST:PORT` or connects to `ws://HOST:PORT/path` or `wss://HOST/path`. Send one JSON object per datagram or WebSocket message, with accelerations in m/s² and angular velocities in rad/s.

```json
{"accel_x":0,"accel_y":0,"accel_z":9.81,"gyro_x":0,"gyro_y":0,"gyro_z":1.2}
```

The scheduler timestamps each camera part when it reads the JPEG headers and each IMU reading on receipt, using the Go host’s monotonic clock. For each frame it averages readings received since the previous frame through the current capture. The recorded visual score is the center-weighted mean absolute difference between consecutive 64 × 64 grayscale images, in intensity units from 0 to 255. The first visual score is zero. The scheduler also computes the weighted change from consecutive detector frames, including for older recordings, and admits frames when either visual change or absolute averaged yaw rate reaches the motion threshold. Network and camera buffering affect arrival-time alignment.

**Session contents.** Recording runs before admission, so it includes frames later dropped. Each record contains raw JPEG or synthetic GRAY8 bytes, detector pixels, frame ID, Unix capture time, monotonic offset, IMU window, aligned IMU, and motion score and source. An extensionless destination creates a directory containing `session.rsf`. A filename such as `trial.rsf` creates a single file. Recording requires a fresh destination file. Replay accepts either form, checks record integrity, and preserves the original frames and motion values. Wall-clock FPS, inference latencies, and queue shedding under load depend on the replay host. To verify exact source data, record a replay to a second path and compare the files.

```bash
./run.sh sim --source replay --replay trial.rsf --record copy.rsf
cmp trial.rsf copy.rsf
```

## Architecture

```mermaid
flowchart LR
    subgraph Go["Go process"]
        S["Synthetic / live / replay"] -->|raw sample| R0["Optional session recorder"]
        S -->|frame + motion score| Q["Bounded priority queue"]
        Q -->|priority or oldest| D["Batch dispatcher"]
        D -->|batch to idle worker| W["Fixed worker pool"]
        W --> C["Shared gRPC channel"]
    end
    subgraph Python["Python process"]
        R["Detector.Infer"] --> M["YOLOv8n CPU or bright-pixel detector"]
    end
    C -->|Protobuf batch| R
    M -->|frame IDs and boxes| C
    C --> V["Validate results, annotate dashboard and report"]
```

The simulator emits a 64 × 48 grayscale image and one synchronized six-axis IMU reading per frame. A moving 8 × 8 square disappears every tenth frame. The camera follows its own monotonic schedule and catches up after OS scheduling delays. A worker must be available before the dispatcher removes a batch from the queue.

## Protocol / data model

Each unary `perception.v1.Detector/Infer` call carries 1–32 frames. Each frame has a positive ID unique within its batch, a positive Unix capture timestamp in nanoseconds, dimensions up to 256 × 256, tightly packed row-major GRAY8 bytes, and six finite IMU values. Acceleration is measured in m/s² and angular velocity in rad/s. The Python server caps gRPC messages at 4 MiB. [Protobuf definition](proto/sidecar/perception.proto)

A successful reply contains one result per input ID, including empty detections. Boxes use half-open pixel bounds and scores in [0, 1]. The Go client validates IDs, labels, bounds and scores before crediting the batch. A malformed reply fails the entire batch. The CLI reports one representative box and the total detection count. Priority scheduling and concurrent workers can change completion order.

## Quick start

Use macOS or Linux with Bash, Go 1.24 or newer, and `uv` with access to CPython 3.13. Python dependencies are declared in `pyproject.toml` and pinned in `uv.lock`; `uv sync --frozen` installs exactly the locked versions, and the `yolo` extra adds Ultralytics with CPU-only PyTorch on Linux. The first run downloads Go and Python dependencies. YOLO mode also uses `curl` to fetch the official 6.25 MiB checkpoint and verifies its SHA-256 before use. The launcher caches the Python environment and weights locally. Sim mode needs only the base Python dependencies and skips the model download. [Official YOLOv8n checkpoint](https://github.com/ultralytics/assets/releases/download/v8.3.0/yolov8n.pt)

To run the processes independently, start the sidecar in one terminal and the Go client in another.

```bash
# Terminal 1, from the repository root
uv sync --frozen --inexact          # add --extra yolo for the YOLOv8 backend
.venv/bin/python -m sidecar.server --listen 127.0.0.1:50051 --backend simulate --slots 2

# Terminal 2, from the same directory
mkdir -p .tools
go build -o .tools/robot-scheduler ./cmd/robot-scheduler
.tools/robot-scheduler -addr 127.0.0.1:50051 -rate 120 -frames 600
go test -race ./...
```

Use `go run ./cmd/robot-scheduler -h` for all client flags. Generated Go and Python bindings are checked in. After changing the schema, regenerate both languages with `make proto`.

### Make targets

| Target | Does |
| --- | --- |
| `make build` | Compiles `bin/robot-scheduler` with the dashboard embedded |
| `make run` | Starts the sim sidecar and `--serve` dashboard on `127.0.0.1:8080` with metrics on `:9100`. Override with `BACKEND=yolo` or `RUN_ARGS='...'` |
| `make test` | `go test -race ./...`, then pytest over the sidecar unit tests and the cross-language e2e suite |
| `make lint` | `gofmt`, `go vet`, golangci-lint (pinned, installed into `.tools/`), ruff and `node --check` on dashboard scripts |
| `make proto` | Regenerates Go and Python bindings from `proto/` with the locked `grpcio-tools` |
| `make up` / `make down` | Builds and runs both containers with Docker Compose |

### Docker

`docker compose up --build` builds two targets from one multi-stage `Dockerfile`. The `sidecar` image installs the locked `yolo` extra and the YOLOv8n checkpoint, pinned to the same SHA-256 that `run.sh` checks. The `scheduler` image holds the static Go binary and `ffmpeg`, and runs `--serve` against `sidecar:50051`. Open the dashboard at `http://localhost:8080`, or `http://<host-ip>:8080/record` from a phone on the LAN. Uploads persist in the `uploads` volume. The sidecar port stays on the compose network, and metrics publish on host loopback only.

### Metrics

`--metrics ADDR` serves Prometheus text at `GET /metrics` on its own listener (disabled by default). Like `--web`, a non-loopback address requires `--web-lan`. Process-lifetime series survive `--serve` run changes; `robot_scheduler_run_*` gauges describe the current run.

| Question | Series |
| --- | --- |
| Queue depth | `robot_scheduler_queue_depth`, `robot_scheduler_queue_peak_depth`, `robot_scheduler_in_flight_frames` |
| Dispatch rate | `rate(robot_scheduler_frames_dispatched_total[1m])`, `rate(robot_scheduler_batches_dispatched_total[1m])` |
| Latency | `histogram_quantile(0.95, rate(robot_scheduler_frame_latency_seconds_bucket[5m]))`; dashboard percentiles as `robot_scheduler_run_latency_seconds{quantile}` |
| Batch sizes and gate | `robot_scheduler_batch_size_frames_bucket`, `robot_scheduler_motion_threshold` |
| Outcomes | `robot_scheduler_frames_finished_total{result}`, `robot_scheduler_run_frames{outcome}` |

Log lines on stderr use `log/slog` key=value text, and `engine.Stats` logs as one field per counter (for example `stats.dropped_overload=27`).

## Design decisions

| Choice | Consequence |
| --- | --- |
| Rank each frame by its source motion score, FIFO for ties | A rapid turn earns priority. Every eighth dequeue serves the oldest surviving frame. A low-motion frame can still be evicted under sustained overload. |
| Two indexed heaps and an age-ordered list | Finding the strongest, weakest or oldest frame costs O(1). Insertion and removal cost O(log Q) and the queue uses O(Q) space for capacity Q. |
| Bound batch size and coalescing time | A full batch amortizes one RPC across several images. With an idle worker and light traffic, a partial batch leaves when the oldest queued frame reaches `-batch-wait`. A busy worker pool can extend queue time. |
| Separate Python inference from Go scheduling | Both detectors use the same schema and failure handling. The deterministic detector bounds all pixels of intensity 200 or above, giving tests an exact expected box. Cross-process serialization copies image data. |

## Reliability behavior

- **Overload.** The producer never waits for a worker or a free queue slot. At capacity, a stronger frame can evict a weaker unprotected frame. A due starvation-prevention sample can also displace an unprotected frame. At most `Q + workers × maximum active batch size` frames are pending or assigned in Go. This bounds frame ownership; gRPC buffers and model tensors consume additional memory.
- **Sidecar saturation.** Python limits concurrent RPCs with `--slots` and reports `RESOURCE_EXHAUSTED` when full. YOLO serializes prediction on one model. Simulated delays and waits for the model lock respond to cancellation. CPU inference already running can finish after the caller times out.
- **Retry and reconnect.** Workers share one reconnecting gRPC channel. Each application attempt has its own deadline. Only `UNAVAILABLE`, `RESOURCE_EXHAUSTED` and `DEADLINE_EXCEEDED` qualify for retry. Between attempts the client waits a jittered fraction of an exponentially increasing delay, capped at 200 ms. The default budget is three attempts per batch. A reply lost after inference can cause duplicate computation. Inference has no external side effects.
- **Shutdown and accounting.** End-of-stream closes admission and drains partial batches. Cancellation stops new work, drops pending frames and cancels outstanding RPCs. The final report satisfies `submitted = completed + failed + dropped`. CLI exit codes are 0 for a drained run including queue shedding, 1 for terminal inference or output failure, 2 for invalid configuration and 130 for cancellation.
- **Signals.** The first SIGINT or SIGTERM cancels the run, drains HTTP servers for up to 3 s and still prints the report. Another signal more than 0.5 s later, or cleanup longer than 15 s, ends the process at once with status 128 + signal (130 for the timeout). Signals within 0.5 s count as one, because Ctrl-C reaches the whole process group and `run.sh` forwards a SIGTERM right after. The sidecar stops accepting RPCs on the first signal, lets in-flight ones finish for `--grace-s` seconds (default 5), and cancels them on a second signal.
- **Uploads.** One upload runs at a time. Each is capped at 512 MB (rejected up front when `Content-Length` says so), and the body is also capped at the folder's remaining 4 GB quota, so chunked requests cannot overrun it. Stored names are generated server-side. `POST /runs` accepts only a plain video file name that is a regular file in the upload folder, never a path or a symlink.

## Performance

### Two-process backpressure test

The camera offered five seconds of 64 × 48 GRAY8 frames (3,072 image bytes plus IMU per frame) over loopback. One Go worker reused one channel to a single Python slot. The deterministic detector waited 25 ms per batch. Only the offered rate and the corresponding five-second frame count changed. Each row is the trial with the median completed FPS of three runs.

| Offered FPS | Submitted | Completed | Shed | Failed / retries | Completed FPS | Peak queue / cap | p50 / p95 / p99 (ms) | Go heap at end |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 120 | 600 | 600 | 0 | 0 / 0 | 119.4 | 5 / 24 | 42.7 / 57.6 / 60.8 | 1.69 MiB |
| 600 | 3,000 | 1,440 | 1,560 | 0 / 0 | 282.9 | 24 / 24 | 68.7 / 180.5 / 197.8 | 2.16 MiB |

At 600 FPS, the queue hit its cap and shed 52% of the input. All 1,440 frames that reached inference completed. Both runs ended with zero pending and in-flight frames. Completed FPS includes drain time. Latencies cover submission through the final inference attempt for the latest 4,096 frames that reached a worker, including terminal RPC failures. Frames shed before dispatch have no latency sample. Heap size is a single Go heap reading after drain. It excludes Python memory and is not peak RSS.

```bash
export SIDECAR_DELAY_MS=25 SIDECAR_SLOTS=1
for trial in 1 2 3; do
  for rate in 120 600; do
    ./run.sh sim -frames "$((rate * 5))" -rate "$rate" \
      -workers 1 -queue 24 -batch 8 -batch-wait 15ms -timeout 250ms
  done
done
unset SIDECAR_DELAY_MS SIDECAR_SLOTS
```

Measured on an Apple M4 Pro, 14 CPU cores, 24 GiB RAM, macOS 26.6.2 arm64, Go 1.26.1, CPython 3.13.12 and grpcio 1.78.0. CPU scheduling and other host activity affect the results.

### Go scheduler microbenchmark

Two workers drain prebuilt bursts of 32 frames into a no-op inference callback. Each operation includes queue insertion, worker dispatch and completion. The table uses the median time per burst from three runs.

| Max batch | Time per 32-frame burst | Allocations per burst |
| ---: | ---: | ---: |
| 1 | 39.37 µs | 96 |
| 8 | 11.72 µs | 40 |

```bash
go test ./internal/engine -run '^$' -bench BenchmarkBatching -benchmem -count=3
```

Batching cut worker handoffs and allocations for this burst workload. The microbenchmark excludes image generation, network traffic and model execution. The load test above includes the first two and uses the simulated detector.

## Testing

```bash
make lint
make test
# or directly:
go test -race -cover ./...
uv sync --frozen && uv run --frozen pytest
```

CI (`.github/workflows/ci.yml`) runs the same lint and test steps on every push and pull request, syntax-checks the dashboard scripts, and builds both Docker images.

Go tests exercise priority ties, eviction, periodic oldest-frame service, batch flush, concurrent admission and cancellation. Transport tests use a real TCP listener, including a restart at the same address, transient status codes, malformed replies and exhausted deadlines. Python tests check admission limits, image validation, exact boxes, and cancellation while the model lock is busy. The cross-language suite starts both processes and checks normal detection, overload accounting, and recovery after deadline exhaustion.

The suite includes loopback MJPEG, UDP and WebSocket input, motion fallback, starvation prevention, runtime controls, and session corruption checks. A cross-language test records synthetic input, replays it through the Python detector, then compares both recordings byte for byte and checks their frame counts and detections.

## Repository map

| Path                            | Owns                                                                    |
| ------------------------------- | ----------------------------------------------------------------------- |
| `cmd/robot-scheduler/`          | Client configuration, lifecycle and JSON report                         |
| `internal/source/`              | Camera and IMU inputs, visual motion, session recorder and replay       |
| `internal/dashboard/`           | Embedded HTMX dashboard, runtime controls and MJPEG views               |
| `internal/sim/`                 | Reproducible sensor data and paced arrival clock                        |
| `internal/engine/`              | Priority queue, dispatcher, bounded workers, metrics and microbenchmark |
| `internal/metrics/`             | Prometheus registry fed by engine events and `Stats`                    |
| `internal/transport/`           | Reused gRPC channel, retry budget and reply validation                  |
| `proto/`, `gen/`                | Wire schema and generated Go bindings                                   |
| `sidecar/`                      | Python gRPC bindings, service, detector backends and service tests      |
| `tests/`                        | Go-to-Python end-to-end tests                                           |
| `run.sh`, `scripts/generate.sh` | Demo lifecycle and binding regeneration                                 |
| `Makefile`, `Dockerfile`, `docker-compose.yml`, `.github/` | Developer tasks, container images and CI          |
| `pyproject.toml`, `uv.lock`     | Python dependencies and lock file                                       |

## Limitations

The queue is in memory. A crash loses pending work. Plaintext gRPC defaults to loopback and has no authentication. Supply only trusted model checkpoints when invoking the sidecar directly. Motion scores have no information about frame deadlines or collision risk. GRAY8 omits color, and toy images cannot measure COCO accuracy or robot safety.

## License

MIT. See [LICENSE](LICENSE).
