# Forge

[![CI](https://github.com/pradeepppc/forge/actions/workflows/ci.yml/badge.svg)](https://github.com/pradeepppc/forge/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

**Deterministic, multi-repo, live-sandbox RL environments for coding & systems agents.**

Forge is an open-source Go + Python framework built specifically for **RL training** (GRPO, PPO, tree-search RL) — not just static benchmarks:

- **Zero LLM-as-a-judge at RL time:** Dense, multi-stage rewards (`compile → unit → deploy → integration/E2E`) parsed natively from `junit-xml`, `go-test-json`, `cargo-json`, `pytest-json`, and `binary` exit codes.
- **Multi-repo & polyglot:** Supports single repos and multi-service distributed systems (DBs, queues, replay stubs) across Go, Rust, Python, TypeScript, C/C++, and Java via a declarative `world.toml`.
- **Anti-hack verification & 4-stage Admission Gate:** Agents never see `/tests`, `/solution`, or `test_patches/`. Grading extracts diffs on the host into a clean-room sandbox, strips agent edits to test files by default, and `forge verify` enforces `no-op`, `oracle`, `>= 2×` determinism, and a code-only **mutation-test killer**.
- **Two task-mining engines (with or without an LLM API key):**
  - `forge mine-git --admit`: mines real multi-CL historical feature clusters & CL-ladder tiers directly from git history across $1\dots N$ repos, separating code patches (`solution/`) from hidden tests (`test_patches/`).
  - `forge mine`: OTLP trace-guided feature-ablation mining via `--proposer llm` (OpenAI-compatible / Ollama), `--proposer file` (JSON proposals), or `--proposer deterministic` (\$0 smoke tests), with `--min-lines`/`--min-files`/`--min-repos` complexity gates.
- **Built for RL throughput + Harbor interop:** Go core daemon (`forge daemon`) over Unix sockets with online $0 < \text{pass@}k < 1$ frontier curriculum, zero-dependency Python SDK (`forge-rl`), and one-command **Harbor export** (`forge export --format harbor`).

See [ARCHITECTURE.md](./ARCHITECTURE.md) for the full design.

---

## Prerequisites

- **Go 1.24+** (to build the `forge` CLI)
- **Docker** (running locally; sandboxes run offline on `--internal` networks)
- **Python 3.9+** (optional, for the `forge-rl` SDK)

---

## 2-Minute Quickstart (Self-Contained Runnable Example)

```bash
# 1. Build the CLI & install the zero-dependency Python SDK
go build -o ./bin/forge ./cmd/forge
pip install ./python

# 2. Initialize the self-contained example git repo
sh ./examples/hello-python/init_repo.sh /tmp/forge-hello-repo

# 3. Validate the world definition
./bin/forge validate ./examples/hello-python

# 4. Run the 4-stage Admission Gate live in Docker
#    (no-op=0.40 partial credit, oracle=1.00 x2 determinism, 3/3 mutants killed)
./bin/forge verify \
  --repo ratelimit=/tmp/forge-hello-repo \
  ./examples/hello-python

# 5. Export to Harbor task format
./bin/forge export --format harbor \
  --out /tmp/harbor-hello \
  ./examples/hello-python

# 6. Start the RL EnvPool daemon & run a Python GRPO rollout loop
./bin/forge daemon \
  --worlds ./examples/hello-python \
  --repo ratelimit=/tmp/forge-hello-repo \
  --socket /tmp/forge.sock &
python3 ./examples/grpo_loop.py
```

---

## Mining Tasks from Real Repositories

### Option A: Historical Multi-CL Feature Miner (`forge mine-git`, no LLM required)

```bash
./bin/forge mine-git \
  --template ./path/to/world.toml \
  --tests ./path/to/tests \
  --repo repo-a=/path/to/repo-a \
  --repo repo-b=/path/to/repo-b \
  --out ./worlds/mined-git \
  --min-commits 2 --min-lines 30 --min-files 2 \
  --require-tests --admit
```

### Option B: OTLP Trace-Guided Feature-Ablation Miner (`forge mine`)

```bash
./bin/forge mine \
  --proposer llm --mode feature-ablation \
  --min-lines 30 --min-files 2 \
  --trace ./examples/watermill-multi-repo/trace.otlp.json \
  --template ./examples/watermill-multi-repo/world.toml \
  --tests ./examples/watermill-multi-repo/tests \
  --service-repo watermill-core=watermill \
  --service-repo watermill-postgres=watermill-sql \
  --service-repo watermill-nats=watermill-nats \
  --repo watermill=/path/to/watermill \
  --repo watermill-sql=/path/to/watermill-sql \
  --repo watermill-nats=/path/to/watermill-nats \
  --image watermill-go:1.25 \
  --out ./worlds/watermill
```

See [examples/watermill-multi-repo/README.md](./examples/watermill-multi-repo/README.md) (including its pre-warmed `Dockerfile`) for the 3-repo eventing + PostgreSQL + NATS walkthrough and [examples/grpo_loop.py](./examples/grpo_loop.py) for the Python GRPO loop.

## License

MIT License — see [LICENSE](./LICENSE).
