# Forge

[![CI](https://github.com/pradeepppc/forge/actions/workflows/ci.yml/badge.svg)](https://github.com/pradeepppc/forge/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

**Deterministic, multi-repo, live-sandbox RL environments for coding & systems agents.**

Forge is an open-source Go + Python framework built specifically for **RL training** (GRPO, PPO, tree-search RL) — not just static benchmarks:

- **Zero LLM-as-a-judge at RL time:** Dense, multi-stage rewards (`compile → unit → deploy → live E2E`) parsed natively from `junit-xml`, `go-test-json`, `cargo-json`, `pytest-json`, and `binary` exit codes.
- **Multi-repo & polyglot:** Supports single small repos and multi-service distributed systems (DBs, queues, replay stubs) across Go, Rust, Python, TypeScript, C/C++, and Java via a declarative `world.toml`.
- **Anti-hack verification & 4-stage Admission Gate:** Agents never see `/tests` or `/solution`. Grading extracts only git diffs into a clean-room sandbox, and `forge verify` enforces `no-op`, `oracle`, `>= 2×` determinism, and an automated **mutation-test killer**.
- **Works with OR without an LLM API key:** `forge mine` supports OTLP trace-guided mining via `--proposer deterministic` (zero LLM, \$0), `--proposer file` (static JSON), or `--proposer llm` (any OpenAI-compatible endpoint / local Ollama), materializing guaranteed-valid `base_patches/` + `solution/` oracle patches via real `git diff`.
- **Built for RL throughput + Harbor interop:** Go core daemon (`forge daemon`) with online $0 < \text{pass@}k < 1$ frontier curriculum, zero-dependency Python SDK (`forge-rl`) over Unix sockets, and one-command **Harbor export** (`forge export --format harbor`).

See [ARCHITECTURE.md](./ARCHITECTURE.md) for the full design.

---

## Quickstart

```bash
# Build the CLI
go build -o ./bin/forge ./cmd/forge

# 1. Validate a world directory
./bin/forge validate ./examples/single-repo-go

# 2. Mine worlds from OTLP traces (zero API key required with --proposer deterministic)
./bin/forge mine \
  --proposer deterministic \
  --trace ./examples/watermill-multi-repo/trace.otlp.json \
  --template ./examples/watermill-multi-repo/world.toml \
  --tests ./examples/watermill-multi-repo/tests \
  --repo watermill=/path/to/watermill \
  --repo watermill-sql=/path/to/watermill-sql \
  --repo watermill-nats=/path/to/watermill-nats \
  --out ./worlds/watermill

# 3. Run the 4-stage Admission Gate (no-op, oracle, 2x determinism, mutants)
./bin/forge verify --repo watermill=/path/to/watermill ./worlds/watermill/<task-id>

# 4. Export any verified world to Harbor task format
./bin/forge export --format harbor --out ./harbor-tasks/<task-id> ./worlds/watermill/<task-id>

# 5. Start the Unix-socket RL EnvPool daemon for Python GRPO/PPO trainers
./bin/forge daemon --worlds ./worlds/watermill --socket /tmp/forge.sock
```

See [examples/watermill-multi-repo/README.md](./examples/watermill-multi-repo/README.md) for a real 3-repo eventing + PostgreSQL + NATS walkthrough and [examples/grpo_loop.py](./examples/grpo_loop.py) for a minimal Python GRPO loop.

## License

MIT License — see [LICENSE](./LICENSE).
