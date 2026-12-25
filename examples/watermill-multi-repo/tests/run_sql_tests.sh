#!/usr/bin/env sh
set -eu
cd /workspace
if [ ! -f go.work ]; then
  go work init ./watermill ./watermill-sql ./watermill-nats
fi
export WATERMILL_TEST_POSTGRES_HOST="postgres"
cd /workspace/watermill-sql
go test -json -run 'Test.*Postgres|TestSchemaAdapter|TestTopic' ./pkg/sql/...
