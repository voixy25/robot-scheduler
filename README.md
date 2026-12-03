# Robot Scheduler

![CI](https://github.com/voixy25/robot-scheduler/actions/workflows/ci.yml/badge.svg?branch=main)
![Go](https://img.shields.io/badge/Go-1.24-blue)
![Python](https://img.shields.io/badge/Python-3.13-blue)

[Technical documentation](docs/)

![Robot Scheduler dashboard](docs/dashboard.gif)

*Dashboard recording pending.*

A Go perception scheduler batches camera and IMU frames for a Python YOLOv8n service. When inference falls behind, the scheduler sheds low-motion frames and keeps the camera running.

## Key Features

- Stream a webcam or MJPEG feed, pair frames with IMU readings, and replay recorded sessions.
- Use yaw rate and visual motion to adjust admission and batching as the scene changes.
- Inspect detection boxes, queue depth, latency, and dropped frames in the HTMX dashboard. Export metrics to Prometheus.

## Demo

Run the deterministic detector locally with Go 1.24+, Bash, and `uv`. The final JSON report accounts for every frame.

```bash
./run.sh sim
```

For the YOLOv8n sidecar and persistent dashboard, run Docker Compose and open `http://localhost:8080`.

```bash
docker compose up --build
```

[Setup, sample output, and camera options](docs/CONFIGURATION.md)

## Architecture

Go owns capture, queueing, and dispatch. An idle worker takes a batch and calls the Python detector over gRPC. The reply carries frame IDs so the dashboard can match boxes to images even when workers finish out of order.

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

[gRPC protocol and frame format](docs/PROTOCOL.md) · [Architecture SVG placeholder](docs/architecture.svg)

## Benchmarks

### Two-process backpressure test

One Go worker sent 64 × 48 frames to a simulated Python detector over loopback. Each batch incurred a 25 ms delay. Each row represents the median completed FPS across three five-second trials.

| Offered FPS | Submitted | Completed | Shed | Failed / retries | Completed FPS | Peak queue / cap | p50 / p95 / p99 (ms) | Go heap at end |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 120 | 600 | 600 | 0 | 0 / 0 | 119.4 | 5 / 24 | 42.7 / 57.6 / 60.8 | 1.69 MiB |
| 600 | 3,000 | 1,440 | 1,560 | 0 / 0 | 282.9 | 24 / 24 | 68.7 / 180.5 / 197.8 | 2.16 MiB |

At 600 offered FPS, the scheduler shed 52% of input and drained the queue. Latencies cover dispatched frames. The heap column measures Go memory after drain.

### Go scheduler microbenchmark

Two workers processed prebuilt 32-frame bursts with a no-op inference callback. Times are medians of three runs.

| Max batch | Time per 32-frame burst | Allocations per burst |
| ---: | ---: | ---: |
| 1 | 39.37 µs | 96 |
| 8 | 11.72 µs | 40 |

[Benchmark commands, hardware, and measurement limits](docs/BENCHMARKS.md)

## Design Highlights

- **O(1) priority lookups.** Two indexed heaps and an age-ordered list expose the strongest, weakest, and oldest frames. Insertions and removals cost O(log Q) for queue capacity Q.
- **Bounded backpressure.** At capacity, a stronger frame can displace weaker work. Capture continues while a fixed worker pool handles inference.
- **Graceful shutdown.** End-of-stream drains partial batches. Cancellation drops queued work, cancels outstanding RPCs, and reports `submitted = completed + failed + dropped`.

[Design decisions, retry policy, and shutdown behavior](docs/RELIABILITY.md) · [MIT license](LICENSE)

## Portfolio / Resume

| Area | Technologies and concepts |
| --- | --- |
| Languages | Go, Python, Protobuf, Bash |
| Tools | gRPC, Docker, Prometheus, YOLOv8, HTMX |
| Core concepts | Backpressure, Priority Queues, Concurrency, Load Shedding, Edge Computing |

- Sustained 119.4 completed FPS at 120 offered FPS with zero drops in the simulated two-process test.
- Batching up to eight frames cut a 32-frame burst from 39.37 to 11.72 µs and allocations from 96 to 40.
- Combined motion priority with oldest-frame service every eighth dequeue to give waiting frames a turn under load.
- Verified overload accounting and deadline recovery across Go and Python. Tested cancellation in both services.
- Documented deployment limits. A crash loses queued work, gRPC is unauthenticated, and synthetic trials cannot establish detector accuracy or robot safety.

Run the demo with `./run.sh sim` or `docker compose up --build`.
