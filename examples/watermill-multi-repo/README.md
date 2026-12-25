# Real-World Multi-Repo Example: Watermill (Eventing + PostgreSQL + NATS)

This example runs Forge on **3 real public GitHub repositories** from [ThreeDotsLabs](https://github.com/ThreeDotsLabs):

1. [`ThreeDotsLabs/watermill`](https://github.com/ThreeDotsLabs/watermill) — core eventing / CQRS / middleware router
2. [`ThreeDotsLabs/watermill-sql`](https://github.com/ThreeDotsLabs/watermill-sql) — **PostgreSQL** SQL-backed pub/sub & transactional outbox
3. [`ThreeDotsLabs/watermill-nats`](https://github.com/ThreeDotsLabs/watermill-nats) — **NATS** event broker integration

Supporting live containers configured in `world.toml`:
- `[services.postgres]` (`postgres:15.3`)
- `[services.nats]` (`nats:2.10`)

## Quickstart

```bash
# 1. Clone the 3 real repositories locally
mkdir -p /tmp/watermill-bench
git clone --depth 1 https://github.com/ThreeDotsLabs/watermill      /tmp/watermill-bench/watermill
git clone --depth 1 https://github.com/ThreeDotsLabs/watermill-sql  /tmp/watermill-bench/watermill-sql
git clone --depth 1 https://github.com/ThreeDotsLabs/watermill-nats /tmp/watermill-bench/watermill-nats

# 2. Pre-warm a Go image with Watermill modules cached (required because Forge sandboxes run offline with --internal)
#    (e.g. build a small Dockerfile FROM golang:1.25 running `go mod download` for all 3 repos, tagged `watermill-go:1.25`)

# 3. Mine verified RL worlds at HEAD (requires Docker + FORGE_LLM_API_KEY)
export FORGE_LLM_API_KEY="sk-..."
go run ./cmd/forge mine \
  --trace    ./examples/watermill-multi-repo/trace.otlp.json \
  --template ./examples/watermill-multi-repo/world.toml \
  --tests    ./examples/watermill-multi-repo/tests \
  --image    watermill-go:1.25 \
  --service-repo watermill-core=watermill \
  --service-repo watermill-postgres=watermill-sql \
  --service-repo watermill-nats=watermill-nats \
  --repo watermill=/tmp/watermill-bench/watermill \
  --repo watermill-sql=/tmp/watermill-bench/watermill-sql \
  --repo watermill-nats=/tmp/watermill-bench/watermill-nats \
  --out ./worlds/watermill

# 4. Serve the admitted worlds to your Python GRPO/PPO trainer
go run ./cmd/forge daemon \
  --worlds ./worlds/watermill \
  --image  watermill-go:1.25 \
  --repo watermill=/tmp/watermill-bench/watermill \
  --repo watermill-sql=/tmp/watermill-bench/watermill-sql \
  --repo watermill-nats=/tmp/watermill-bench/watermill-nats
```
