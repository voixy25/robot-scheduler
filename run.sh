#!/usr/bin/env bash
# Start one private sidecar, run the Go camera client, then release both processes.
set -euo pipefail
cd "$(dirname "$0")"
backend=yolo
case "${1:-}" in
  sim|yolo) backend=$1; shift ;;
  -h|--help)
    echo 'Usage: ./run.sh [yolo|sim] [Go client flags]'
    echo 'Examples: ./run.sh sim --source live --camera http://localhost:9000/video --record session'
    echo '          ./run.sh sim --source replay --replay session --web 127.0.0.1:8080'
    echo 'Set SIDECAR_DELAY_MS to add latency, or SIDECAR_SLOTS to cap parallel RPCs.'
    exit 0 ;;
esac
mkdir -p .tools
work=$(mktemp -d)
server_pid=
client_pid=
download=
cleanup() {
  local pid
  for pid in "$client_pid" "$server_pid"; do
    if [[ -n "$pid" ]]; then kill -TERM "$pid" 2>/dev/null || true; fi
  done
  for ((i=0; i<30; i++)); do
    if ! { [[ -n "$server_pid" ]] && kill -0 "$server_pid" 2>/dev/null; } &&
       ! { [[ -n "$client_pid" ]] && kill -0 "$client_pid" 2>/dev/null; }; then break; fi
    sleep 0.1
  done
  for pid in "$client_pid" "$server_pid"; do
    if [[ -n "$pid" ]]; then
      kill -KILL "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
    fi
  done
  if [[ -n "$download" ]]; then rm -f "$download"; fi
  rm -rf "$work"
}
# The client distinguishes canceling a capture from closing a finished viewer.
# Preserve that exit status for callers that chain recording and replay with &&.
stop_client() {
  local fallback=$1 status=0
  trap 'exit 130' INT
  trap 'exit 143' TERM
  if [[ -z "$client_pid" ]]; then exit "$fallback"; fi
  kill -TERM "$client_pid" 2>/dev/null || true
  wait "$client_pid" || status=$?
  client_pid=
  exit "$status"
}
trap cleanup EXIT
trap 'stop_client 130' INT
trap 'stop_client 143' TERM
if [[ "$backend" == yolo ]]; then
  # --inexact keeps the other mode's packages, so switching sim/yolo never reinstalls torch.
  uv sync --frozen --inexact --no-default-groups --extra yolo
  weights=.tools/yolov8n.pt
  verify_weights() {
    .venv/bin/python -c 'import hashlib, pathlib, sys
with pathlib.Path(sys.argv[1]).open("rb") as f:
    sys.exit(hashlib.file_digest(f, "sha256").hexdigest() != "f59b3d833e2ff32e194b5bb8e08d211dc7c5bdf144b90d2c8412c47ccfc83b36")' "$1"
  }
  if [[ ! -f "$weights" ]] || ! verify_weights "$weights"; then
    download=$(mktemp .tools/yolov8n.pt.XXXXXX)
    curl --fail --location --retry 2 --max-time 120 --output "$download" \
      https://github.com/ultralytics/assets/releases/download/v8.3.0/yolov8n.pt
    if ! verify_weights "$download"; then echo 'YOLOv8n checkpoint failed SHA-256 verification' >&2; exit 1; fi
    mv -f "$download" "$weights"
    download=
  fi
  detector=(--backend yolov8 --weights "$weights")
  export YOLO_CONFIG_DIR="$PWD/.tools/ultralytics"
  mkdir -p "$YOLO_CONFIG_DIR"
  # Keep the original synthetic demo length. Explicit sources select their own limit.
  implicit_source=true
  for arg in "$@"; do
    case "$arg" in -source|--source|-source=*|--source=*) implicit_source=false ;; esac
  done
  if [[ "$implicit_source" == true ]]; then set -- -frames 24 "$@"; fi
  set -- -workers 1 -rate 12 -batch-wait 100ms -timeout 8s "$@"
  slots=${SIDECAR_SLOTS:-1}
else
  uv sync --frozen --inexact --no-default-groups
  detector=(--backend simulate)
  slots=${SIDECAR_SLOTS:-2}
fi
go build -o "$work/robot-scheduler" ./cmd/robot-scheduler
.venv/bin/python -m sidecar.server "${detector[@]}" --listen 127.0.0.1:0 \
  --slots "$slots" --delay-ms "${SIDECAR_DELAY_MS:-0}" --ready-file "$work/port" >&2 &
server_pid=$!
for ((i=0; i<600; i++)); do
  if [[ -s "$work/port" ]]; then break; fi
  if ! kill -0 "$server_pid" 2>/dev/null; then
    wait "$server_pid" || exit $?
    echo 'Sidecar exited before publishing its port' >&2; exit 1
  fi
  sleep 0.1
done
if [[ ! -s "$work/port" ]]; then echo 'Sidecar readiness timed out after 60s' >&2; exit 1; fi
"$work/robot-scheduler" -addr "127.0.0.1:$(cat "$work/port")" "$@" &
client_pid=$!
status=0
wait "$client_pid" || status=$?
client_pid=
exit "$status"
