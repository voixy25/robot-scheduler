# Reliability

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

## Testing

```bash
make lint
make test
# or directly:
go test -race -cover ./...
uv sync --frozen && uv run --frozen pytest
```

[CI](../.github/workflows/ci.yml) runs the same lint and test steps on every push and pull request, syntax-checks the dashboard scripts, and builds both Docker images.

Go tests exercise priority ties, eviction, periodic oldest-frame service, batch flush, concurrent admission and cancellation. Transport tests use a real TCP listener, including a restart at the same address, transient status codes, malformed replies and exhausted deadlines. Python tests check admission limits, image validation, exact boxes, and cancellation while the model lock is busy. The cross-language suite starts both processes and checks normal detection, overload accounting, and recovery after deadline exhaustion.

The suite includes loopback MJPEG, UDP and WebSocket input, motion fallback, starvation prevention, runtime controls, and session corruption checks. A cross-language test records synthetic input, replays it through the Python detector, then compares both recordings byte for byte and checks their frame counts and detections.

## Limitations

The queue is in memory. A crash loses pending work. Plaintext gRPC defaults to loopback and has no authentication. Supply only trusted model checkpoints when invoking the sidecar directly. Motion scores have no information about frame deadlines or collision risk. GRAY8 omits color, and toy images cannot measure COCO accuracy or robot safety.
