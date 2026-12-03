# syntax=docker/dockerfile:1.7
# Three runnable targets share this file:
#   scheduler  Go client + embedded dashboard (needs ffmpeg for file:/webcam: sources)
#   evaluator  Offline replay evaluator comparing FIFO vs adaptive scheduler
#   sidecar    Python gRPC perception server with CPU YOLOv8n
# docker compose builds them; see docker-compose.yml.

ARG GO_VERSION=1.24
ARG PYTHON_VERSION=3.13
ARG UV_VERSION=0.13.6

# ---------- Go build ----------
FROM golang:${GO_VERSION}-bookworm AS go-build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY gen ./gen
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/robot-scheduler ./cmd/robot-scheduler \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/robot-eval ./cmd/robot-eval

# ---------- Scheduler runtime ----------
FROM debian:bookworm-slim AS scheduler
RUN apt-get update \
    && apt-get install -y --no-install-recommends ffmpeg ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --create-home app \
    && mkdir -p /data/uploads && chown -R app:app /data
COPY --from=go-build /out/robot-scheduler /usr/local/bin/robot-scheduler
WORKDIR /data
USER app
# 8080 dashboard and phone recorder, 9100 Prometheus /metrics
EXPOSE 8080 9100
ENTRYPOINT ["robot-scheduler"]
# CPU YOLO needs the same pacing run.sh uses: one worker and a multi-second deadline.
CMD ["--serve", "--web", "0.0.0.0:8080", "--web-lan", "--metrics", "0.0.0.0:9100", \
     "--uploads", "/data/uploads", "--addr", "sidecar:50051", \
     "--workers", "1", "--batch-wait", "100ms", "--timeout", "8s"]

# ---------- Evaluator runtime ----------
FROM debian:bookworm-slim AS evaluator
COPY --from=go-build /out/robot-eval /usr/local/bin/robot-eval
WORKDIR /data
# 9100 Prometheus /metrics
EXPOSE 9100
CMD ["/usr/local/bin/robot-eval", "--help"]

# ---------- uv binary ----------
FROM ghcr.io/astral-sh/uv:${UV_VERSION} AS uv

# ---------- Sidecar runtime ----------
FROM python:${PYTHON_VERSION}-slim-bookworm AS sidecar
# opencv (pulled in by ultralytics) needs libGL and glib at import time.
RUN apt-get update \
    && apt-get install -y --no-install-recommends libgl1 libglib2.0-0 \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --create-home app \
    && install -d -o app -g app /home/app/.config/ultralytics \
    && install -d -m 755 /opt/weights
COPY --from=uv /uv /usr/local/bin/uv
ENV UV_COMPILE_BYTECODE=1 \
    UV_LINK_MODE=copy \
    UV_PYTHON_DOWNLOADS=never \
    UV_PROJECT_ENVIRONMENT=/opt/venv
WORKDIR /app
COPY pyproject.toml uv.lock README.md LICENSE ./
RUN --mount=type=cache,target=/root/.cache/uv \
    uv sync --frozen --no-default-groups --extra yolo
# Official YOLOv8n checkpoint, pinned to the same SHA-256 that run.sh verifies.
# --chmod: ADD from a URL otherwise creates a root-only 0600 file the app user cannot read.
# /opt/weights exists already, because ADD would apply the same mode to a directory it creates.
ADD --chmod=644 --checksum=sha256:f59b3d833e2ff32e194b5bb8e08d211dc7c5bdf144b90d2c8412c47ccfc83b36 \
    https://github.com/ultralytics/assets/releases/download/v8.3.0/yolov8n.pt /opt/weights/yolov8n.pt
# Whole package, so new modules ship automatically; .dockerignore drops the tests.
COPY sidecar ./sidecar
ENV PATH=/opt/venv/bin:$PATH \
    PYTHONUNBUFFERED=1 \
    YOLO_CONFIG_DIR=/home/app/.config/ultralytics
USER app
EXPOSE 50051
# exec form: python receives SIGTERM directly (or via tini when compose sets init: true),
# which starts the graceful drain.
ENTRYPOINT ["python", "-m", "sidecar.server"]
CMD ["--listen", "0.0.0.0:50051", "--backend", "yolov8", "--weights", "/opt/weights/yolov8n.pt", \
     "--slots", "1", "--grace-s", "10"]
