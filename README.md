# Robot Scheduler

A Go perception scheduler batches camera and IMU frames for a Python YOLOv8n service. When inference falls behind, the scheduler sheds low-motion frames and keeps the camera running.

## Why this exists

A turning robot can change its field of view faster than a detector can process images. Waiting for every old frame ties camera capture to inference speed. This project makes the scheduling decision observable. You can slow the detector, watch which work fits in a fixed queue, and account for every frame when the stream ends. The camera, IMU and scene are synthetic. The default model is pretrained YOLOv8n running on CPU.

## Demo

From the repository root, run either detector. Both commands start a private Python sidecar, run the Go camera and print one JSON report. Setup and server diagnostics go to stderr.

```bash
./run.sh                          # Real YOLOv8n, 24 frames at 12 Hz
./run.sh sim -frames 10 -rate 100 -workers 1 -batch 4 -batch-wait 40ms
```

An excerpt from the second command shows the first detection returned by the worker. Frame 4 had an 8 × 8 target whose top-left pixel was (12, 8). One of the ten exposures was blank.

```json
{
  "submitted": 10, "completed": 10, "dropped": 0, "failed": 0, "detections": 9, "batches": 3,
  "example": {"frame_id": 4, "detections": [{"label": "bright-object", "score": 1, "x_min": 12, "y_min": 8, "x_max": 20, "y_max": 16}]}
}
```

The default YOLO run completed all 24 frames. It labeled one square `tv` at confidence 0.286. This false positive illustrates why the synthetic scene is useful for testing transport but unsuitable for evaluating model accuracy. As a separate model check, the same endpoint processed a 192 × 256 grayscale copy of Ultralytics’ packaged bus photograph and a blank image in one batch. It returned a bus at confidence 0.858 and three people in the photograph, and zero detections in the blank image.

## Architecture

```mermaid
flowchart LR
    subgraph Go["Go process"]
        S["Paced camera + IMU"] -->|one immutable frame| Q["Bounded priority queue"]
        Q -->|priority or oldest| D["Batch dispatcher"]
        D -->|batch to idle worker| W["Fixed worker pool"]
        W --> C["Shared gRPC channel"]
    end
    subgraph Python["Python process"]
        R["Detector.Infer"] --> M["YOLOv8n CPU or bright-pixel detector"]
    end
    C -->|Protobuf batch| R
    M -->|frame IDs and boxes| C
    C --> V["Validate results and report"]
```

The simulator emits a 64 × 48 grayscale image and six synchronized IMU readings per frame. A moving 8 × 8 square disappears every tenth frame. The camera follows its own monotonic schedule and catches up after OS scheduling delays. A worker must be available before the dispatcher removes a batch from the queue.

## Protocol / data model

Each unary `perception.v1.Detector/Infer` call carries 1–32 frames. Each frame has a positive ID unique within its batch, a positive Unix capture timestamp in nanoseconds, dimensions up to 256 × 256, tightly packed row-major GRAY8 bytes, and six finite IMU values. Acceleration is measured in m/s² and angular velocity in rad/s. The Python server caps gRPC messages at 4 MiB. [Protobuf definition](proto/sidecar/perception.proto)

A successful reply contains one result per input ID, including empty detections. Boxes use half-open pixel bounds and scores in [0, 1]. The Go client validates IDs, labels, bounds and scores before crediting the batch. A malformed reply fails the entire batch. The CLI reports one representative box and the total detection count. Priority scheduling and concurrent workers can change completion order.

## Quick start

Use macOS or Linux with Bash, Go 1.24 or newer, and `uv` with access to CPython 3.13. The first run downloads Go and Python dependencies. YOLO mode also uses `curl` to fetch the official 6.25 MiB checkpoint and verifies its SHA-256 before use. The launcher caches the Python environment and weights locally. Sim mode needs only the base Python dependencies and skips the model download. [Official YOLOv8n checkpoint](https://github.com/ultralytics/assets/releases/download/v8.3.0/yolov8n.pt)

To run the processes independently, start the sidecar in one terminal and the Go client in another.

```bash
# Terminal 1, from the repository root
uv venv --allow-existing --python 3.13 .venv
uv pip install --python .venv/bin/python -r requirements.txt
.venv/bin/python -m sidecar.server --listen 127.0.0.1:50051 --backend simulate --slots 2

# Terminal 2, from the same directory
mkdir -p .tools
go build -o .tools/robot-scheduler ./cmd/robot-scheduler
.tools/robot-scheduler -addr 127.0.0.1:50051 -rate 120 -frames 600
go test -race ./...
```

Use `go run ./cmd/robot-scheduler -h` for all client flags. Generated Go and Python bindings are checked in. After changing the schema, regenerate both languages with `./scripts/generate.sh`.

## Design decisions

| Choice | Consequence |
| --- | --- |
| Rank each frame by absolute IMU yaw rate, FIFO for ties | A rapid turn earns priority. Every eighth dequeue serves the oldest surviving frame. A low-motion frame can still be evicted under sustained overload. |
| Two indexed heaps and an age-ordered list | Finding the strongest, weakest or oldest frame costs O(1). Insertion and removal cost O(log Q) and the queue uses O(Q) space for capacity Q. |
| Bound batch size and coalescing time | A full batch amortizes one RPC across several images. With an idle worker and light traffic, a partial batch leaves when the oldest queued frame reaches `-batch-wait`. A busy worker pool can extend queue time. |
| Separate Python inference from Go scheduling | Both detectors use the same schema and failure handling. The deterministic detector bounds all pixels of intensity 200 or above, giving tests an exact expected box. Cross-process serialization copies image data. |

## Reliability behavior

- **Overload.** The producer never waits for a worker or a free queue slot. At capacity, a strictly stronger frame evicts the weakest pending frame. An equal or weaker arrival is dropped. At most `Q + workers × batch` frames are pending or assigned in Go. This bounds frame ownership; gRPC buffers and model tensors consume additional memory.
- **Sidecar saturation.** Python limits concurrent RPCs with `--slots` and reports `RESOURCE_EXHAUSTED` when full. YOLO serializes prediction on one model. Simulated delays and waits for the model lock respond to cancellation. CPU inference already running can finish after the caller times out.
- **Retry and reconnect.** Workers share one reconnecting gRPC channel. Each application attempt has its own deadline. Only `UNAVAILABLE`, `RESOURCE_EXHAUSTED` and `DEADLINE_EXCEEDED` qualify for retry. Between attempts the client waits a jittered fraction of an exponentially increasing delay, capped at 200 ms. The default budget is three attempts per batch. A reply lost after inference can cause duplicate computation. Inference has no external side effects.
- **Shutdown and accounting.** End-of-stream closes admission and drains partial batches. Cancellation stops new work, drops pending frames and cancels outstanding RPCs. The final report satisfies `submitted = completed + failed + dropped`. CLI exit codes are 0 for a drained run including queue shedding, 1 for terminal inference or output failure, 2 for invalid configuration and 130 for cancellation.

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
go vet ./...
go test -race -cover ./...
uv venv --allow-existing --python 3.13 .venv
uv pip install --python .venv/bin/python -r requirements.txt
.venv/bin/python -m unittest -v sidecar.test_server
.venv/bin/python -m unittest discover -s tests -v
```

Go tests exercise priority ties, eviction, periodic oldest-frame service, batch flush, concurrent admission and cancellation. Transport tests use a real TCP listener, including a restart at the same address, transient status codes, malformed replies and exhausted deadlines. Python tests check admission limits, image validation, exact boxes, and cancellation while the model lock is busy. The cross-language suite starts both processes and checks normal detection, overload accounting, and recovery after deadline exhaustion.

The verified run passed the Go race detector, `go vet`, nine sidecar tests and three cross-language tests. Statement coverage was 91.8% across the authored Go packages and 96% for the Python service. Both figures exclude generated bindings.

## Repository map

| Path | Owns |
| --- | --- |
| `cmd/robot-scheduler/` | Client configuration, lifecycle and JSON report |
| `internal/sim/` | Reproducible sensor data and paced arrival clock |
| `internal/engine/` | Priority queue, dispatcher, bounded workers, metrics and microbenchmark |
| `internal/transport/` | Reused gRPC channel, retry budget and reply validation |
| `proto/`, `gen/` | Wire schema and generated Go bindings |
| `sidecar/` | Python gRPC bindings, service, detector backends and service tests |
| `tests/` | Go-to-Python end-to-end tests |
| `run.sh`, `scripts/generate.sh` | Demo lifecycle and binding regeneration |

## Limitations and next steps

The queue is in memory. A crash loses pending work. Plaintext gRPC defaults to loopback and has no authentication. Supply only trusted model checkpoints when invoking the sidecar directly. The yaw-rate heuristic has no information about scene content, frame deadlines or collision risk. GRAY8 omits color, and toy images cannot measure COCO accuracy or robot safety.

A useful next experiment would replay a timestamped, labeled camera/IMU recording. That would let the same load harness measure how many labeled objects survive frame shedding at a fixed compute budget.
