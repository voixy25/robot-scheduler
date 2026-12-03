# Benchmark methodology

## Two-process backpressure test

The camera offered five seconds of 64 × 48 GRAY8 frames (3,072 image bytes plus IMU per frame) over loopback. One Go worker reused one channel to a single Python slot. The deterministic detector waited 25 ms per batch. Only the offered rate and the corresponding five-second frame count changed. Each row is the trial with the median completed FPS of three runs.

See the [backpressure results](../README.md#two-process-backpressure-test).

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

## Go scheduler microbenchmark

Two workers drain prebuilt bursts of 32 frames into a no-op inference callback. Each operation includes queue insertion, worker dispatch and completion. The table uses the median time per burst from three runs.

See the [microbenchmark results](../README.md#go-scheduler-microbenchmark).

```bash
go test ./internal/engine -run '^$' -bench BenchmarkBatching -benchmem -count=3
```

Batching cut worker handoffs and allocations for this burst workload. The microbenchmark excludes image generation, network traffic and model execution. The load test above includes the first two and uses the simulated detector.
