# Offline scheduler evaluation

Start the existing sidecar with the YOLOv8n backend and checkpoint (see the project README), then run:

```sh
go run ./cmd/robot-eval --input trial.rsf --detector 127.0.0.1:50051 --artificial-delay-ms 150 --output evaluation
```

This produces `evaluation.csv` and `evaluation.svg`. The dashed 85% and 20% lines in the chart are reference values, not claimed results. Model output is a reference baseline, not human-annotated truth. The detector API does not identify its backend, so the operator must ensure that the sidecar uses YOLOv8n for all three passes.

The first pass sends every recorded frame to the sidecar individually and waits for each result. It never uses the scheduler or drops frames. The FIFO and adaptive passes replay the original timestamps in real time, with one worker, the same pending queue capacity, and the specified artificial delay per batch. FIFO processes one frame at a time in arrival order and discards new arrivals when its queue is full. Adaptive uses the real scheduler and its normal motion and batching decisions. The default queue capacity is 32; adjust it with `--queue`. Results vary with detector speed and host scheduling.

At every recorded capture and inference completion, the chart compares the most recent reference frame against the latest completed inference result available at that time. A result becomes available only when its detector call returns; results arriving after the recording end do not contribute. A batch publishes its highest frame ID; completions with IDs no newer than the stored ID are ignored, as in the dashboard. Before the first result, the score is zero. For each frame, boxes with the same label are greedily paired by descending IoU; unmatched boxes score zero, and the sum of paired IoUs is divided by the larger box count. Two empty detection sets score one. The plotted per-frame spatial IoU series is the time-resolved component of this spatiotemporal comparison; the CSV retains the individual measurements. The printed aggregate is the time-weighted mean of those scores, held constant until the next capture or completion. The FIFO and adaptive curves contain measured scores, not preset percentages.
