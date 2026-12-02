#!/usr/bin/env bash
# The Python compiler also drives the Go plugins, keeping the descriptor path identical.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p .tools/bin
export GOBIN="$PWD/.tools/bin"
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.1
uv venv --allow-existing --python 3.13 .tools/protoc-env
uv pip install --python .tools/protoc-env/bin/python grpcio-tools==1.78.0 protobuf==6.33.5
PATH="$GOBIN:$PATH" .tools/protoc-env/bin/python -m grpc_tools.protoc -I proto \
  --go_out=. --go_opt=module=example.com/robot-scheduler \
  --go-grpc_out=. --go-grpc_opt=module=example.com/robot-scheduler \
  --python_out=. --grpc_python_out=. proto/sidecar/perception.proto
