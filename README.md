# Forge

**Deterministic, multi-repo, live-sandbox RL environments for coding & systems agents.**

Forge is an open-source Go + Python framework built specifically for **RL training** (GRPO, PPO, tree-search RL) — not just static benchmarks:

- **Zero LLM-as-a-judge at RL time:** Dense, multi-stage rewards from real compilers, unit/integration suites, and live deployed sandbox E2E tests.
- **Multi-repo & polyglot:** Supports single small repos and multi-service distributed systems across Go, Rust, Python, TypeScript, C/C++, and Java via a declarative `world.toml`.
- **Anti-hack verification:** Agents never see `/tests` or `/solution`. Grading extracts only git diffs into a clean-room sandbox, and an automated **mutation-test admission gate** rejects weak or reward-hackable tasks before training.
- **Trace-guided + LLM-proposed discovery:** `forge mine` traces live E2E tests at `HEAD` (or mines cross-repo git/pin history), uses an offline LLM proposer to synthesize realistic faults/ablations, and filters everything through the deterministic gate.
- **Built for RL throughput:** Go core daemon with fast sandbox branching, online `0 < pass@k < 1` frontier curriculum, and a Python SDK (`forge-rl`) over Unix-socket gRPC.

See [ARCHITECTURE.md](./ARCHITECTURE.md) for the full design and v0.1 roadmap.

## License

MIT License — see [LICENSE](./LICENSE).
