#!/usr/bin/env sh
set -eu
cd /workspace
if [ ! -f go.work ]; then
  go work init ./watermill ./watermill-sql ./watermill-nats
fi
export WATERMILL_TEST_NATS_URL="nats://nats:4222"
cd /workspace/watermill-nats
go test -json -run 'TestMarshaler|TestDelay|TestSubject' ./pkg/nats/...
