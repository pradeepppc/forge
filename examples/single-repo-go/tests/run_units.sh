#!/usr/bin/env bash
set -euo pipefail
cd /workspace/demo-service
go test -json ./...
