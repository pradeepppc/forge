# Forge Architecture

**Forge** is a high-throughput, language-agnostic reinforcement learning (RL) environment runtime, hermetic verifier, and multi-repo task discovery engine.

- **License:** MIT
- **Core Runtime:** Go (native Docker/OCI/containerd/Linux netns ecosystem, high-concurrency goroutines, fast static binary)
- **RL SDK:** Zero-dependency Python client (`forge-rl`) communicating with the Go daemon over a `0600` Unix-domain-socket HTTP/JSON API (drop-in for `verl`, `OpenRLHF`, `TRL`, and custom GRPO/PPO loops)

---

## 1. Design Principles

1. **Zero LLM Judge at RL Time:** Every reward signal during training/evaluation comes from deterministic code execution (compilers, unit/integration tests, live sandbox E2E suites, benchmarks, invariants).
2. **LLM Proposes, Sandbox Disposes:** LLMs are used *offline* during task discovery to propose realistic cross-repo faults, feature ablations, and clean `instruction.md` specs — never to grade rollouts. Every proposal must survive the deterministic Go admission gate.
3. **Multi-Repo & Polyglot First:** A "world" is $1 \dots N$ repositories plus $0 \dots M$ supporting services on an isolated private network, agnostic to programming language.
4. **Built for RL Throughput (GRPO / Tree-RL):** Warm pre-built base topologies + Copy-on-Write (CoW) filesystem forks enable branching $G$ parallel rollouts from the same state in milliseconds.
5. **Anti-Hack by Construction:** Agents run unprivileged with zero access to `/tests` or `/solution`. Grading extracts **only** the agent's git diffs and deploys them into a clean, immutable verification sandbox.
6. **Active Learning Frontier:** Built-in online curriculum tracks per-task `pass@k` and reward variance, focusing compute on the $0 < \text{pass@}k < 1$ band and unlocking harder CL-ladder tiers automatically.

---

## 2. High-Level System Architecture

```mermaid
flowchart TD
    subgraph Discovery["1. Offline Task Discovery (forge mine)"]
        Repos["Multi-Repo System (1..N Repos + E2E Suite)"]
        Trace["HEAD Trace-Guided Slicer (OTel / Coverage)"]
        Hist["Historical Cross-Repo Graph (Tickets, Pins, Schemas)"]
        Proposer["LLM Proposer (Faults, Ablations, instruction.md)"]
        Gate["Deterministic Admission Gate (no-op=0, oracle=1, 2x, Mutants)"]

        Repos --> Trace
        Repos --> Hist
        Trace --> Proposer
        Hist --> Proposer
        Proposer --> Gate
    end

    Gate -->|"Verified world.toml"| Registry["World Registry (Local / HF Hub / S3)"]

    subgraph Runtime["2. Go Core Daemon + Python gRPC SDK (RL Training)"]
        Pool["Python EnvPool + Frontier Curriculum (verl / TRL / GRPO)"]
        CoW["CoW Sandbox Manager (OverlayFS / Docker + netns)"]
        AgentBox["Isolated Agent Sandboxes (k parallel forks)"]
        CleanBox["Clean-Room Verifier Sandbox (Immutable /tests)"]
        DAG["Dense Reward DAG (Build -> Unit -> Deploy -> E2E)"]

        Registry --> Pool
        Pool -->|"Unix-socket gRPC: sample_and_fork(k)"| CoW
        CoW --> AgentBox
        AgentBox -->|"git diffs only"| CleanBox
        CleanBox --> DAG
        DAG -->|"scalar reward + breakdown"| Pool
    end
```

---

## 3. Repository Layout

```text
forge/
├── LICENSE                     # MIT License
├── README.md
├── ARCHITECTURE.md
├── go.mod                      # Go module root
├── proto/
│   └── forge/v1/forge.proto    # gRPC contract between Go daemon & Python SDK
├── cmd/
│   └── forge/                  # CLI entrypoint (`forge mine`, `verify`, `daemon`, `bench`)
├── internal/
│   ├── world/                  # world.toml schema, validation, Reward DAG types
│   ├── sandbox/                # SandboxBackend interface + Docker/Compose & Linux OverlayFS/netns
│   ├── verifier/               # Clean-room diff applier, test parsers (JUnit/Go/Cargo/Pytest), mutation gate
│   ├── miner/                  # HEAD trace-guided slicer, historical CL graph, LLM proposer
│   ├── curriculum/             # Rolling pass@k tracker, frontier sampler, CL-ladder scheduler
│   └── server/                 # Unix-socket HTTP/JSON server (`forge daemon`)
├── python/
│   ├── pyproject.toml          # `forge-rl` Python package
│   └── forge_rl/               # Typed async `EnvPool`, `FrontierCurriculum`, verl/TRL adapters
└── examples/
    ├── single-repo-go/         # Minimal Go world
    ├── single-repo-python/     # Minimal Python world
    ├── multi-repo-sandbox/     # 2-service (Go gateway + Python/Rust backend + Postgres) live E2E world
    └── grpo_loop.py            # Minimal GRPO rollout loop using EnvPool
```

---

## 4. The `world.toml` Specification

Every task (single-repo or multi-repo distributed system) compiles to one declarative `world.toml` directory:

```text
worlds/<world-id>/
├── world.toml          # Topology, repos, services, reward DAG, curriculum tier (Host-only)
├── instruction.md      # Engineering ticket / spec (Visible to agent)
├── solution/           # Per-repo gold patches + ordered CLs for CL-ladder (Hidden)
│   ├── api-gateway.patch
│   └── billing-svc.patch
└── tests/              # Immutable verifier scripts & E2E suites (Hidden)
    └── e2e/
```

### Example `world.toml`

```toml
[world]
id = "billing-idempotency-refund"
version = 1
tier = 2                         # Optional CL-ladder difficulty tier
verification_tier = "gold"       # "gold" (real upstream/E2E) | "silver" (static/IaC/mutation-gated synth)
timeout_sec = 900

[[repos]]
name = "api-gateway"
mount = "/workspace/api-gateway"
url = "https://github.com/org/api-gateway"
base_commit = "a1b2c3d"
build_cmd = "go build ./..."
cache_paths = ["/root/go/pkg/mod", "/root/.cache/go-build"]

[[repos]]
name = "billing-svc"
mount = "/workspace/billing-svc"
url = "https://github.com/org/billing-svc"
base_commit = "e4f5a6b"
build_cmd = "cargo build --release"
cache_paths = ["/workspace/billing-svc/target"]

# Live supporting services on an isolated per-rollout network namespace
[services.postgres]
image = "postgres:16-alpine"
seed_sql = "fixtures/seed.sql"
healthcheck = "pg_isready -U postgres"

# Optional deterministic replay stub for untouched downstream services
[stubs.payments-provider]
image = "wiremock/wiremock:3.5"
mappings = "fixtures/wiremock/"

# How the agent and verifier deploy modified services inside the sandbox
[deploy]
cmd = "/sandbox/deploy.sh"
healthcheck_urls = [
  "http://api-gateway:8080/healthz",
  "http://billing-svc:9090/healthz",
]

# Multi-stage deterministic Reward DAG (weights sum to 1.0)
[[verifier.stages]]
name = "compile_and_contracts"
cmd = "/tests/check_build_and_proto.sh"
weight = 0.15
fail_fast = true

[[verifier.stages]]
name = "unit_tests"
cmd = "/tests/run_units.sh"
parser = "junit-xml"             # Partial credit (passed / total)
weight = 0.20

[[verifier.stages]]
name = "sandbox_deploy"
cmd = "/tests/verify_deploy.sh"
weight = 0.15
fail_fast = true

[[verifier.stages]]
name = "live_e2e"
cmd = "/tests/run_e2e.sh"
parser = "junit-xml"
weight = 0.50
```

---

## 5. Core Subsystems

### 5.1 Sandbox & CoW Snapshot Engine (`internal/sandbox`)

Defines a `Backend` interface so Forge runs natively on Linux RL clusters *and* locally on macOS laptops:

- **Docker / Compose Backend (v0.1 — macOS & Linux):**
  - Pre-builds warm base images + dependency caches per world.
  - Spins up isolated per-rollout Docker networks for multi-service worlds, with APFS/Overlay2 copy-on-write workspaces.
- **Linux Native Backend (v0.2 — High-Throughput Cluster RL):**
  - Uses containerd / OverlayFS read-only lowerdirs + per-rollout thin `upperdir` mounts and isolated Linux network namespaces (`netns` + `veth`) for millisecond `fork(k)` and mid-trajectory branching.
- **Agent Dev Tooling Inside Sandbox:**
  - Exposes a safe `sandbox` helper (`sandbox build <repo>`, `sandbox deploy`, `sandbox logs <svc>`) so the agent can iterate on live multi-service deployments inside its own isolated network without ever seeing `/tests` or host resources.

### 5.2 Hermetic Verifier & Admission Gate (`internal/verifier`)

1. **Clean-Room Verification:**
   - Never trusts the agent's live sandbox state.
   - Extracts **only** `git diff` from each repo in `/workspace/*`.
   - Applies diffs to a fresh, immutable verification sandbox + fresh seeded DB, runs `[deploy]`, and executes the Reward DAG.
2. **Dense Reward DAG & Parsers:**
   - Native Go parsers for `junit-xml`, `go-test-json`, `cargo-json`, and `pytest-json`.
   - Returns both a scalar reward $r \in [0.0, 1.0]$ and a structured per-stage breakdown for RL logging.
3. **Admission Gate (`forge verify`):**
   - **Control 1 (No-op):** Base state must score `0.0` on target tests.
   - **Control 2 (Oracle):** Applying `solution/*.patch` must score `1.0`.
   - **Control 3 (Determinism):** Oracle must pass 2 consecutive runs with identical stage results (eliminates flaky E2E tests).
   - **Control 4 (Mutation Gate):** Applies broken mutants (empty bodies, constant returns, stripped assertions) to `solution/*.patch` and verifies the test suite kills them.

### 5.3 Multi-Repo Task Discovery (`internal/miner`)

#### Mode A: HEAD Trace-Guided Slicing + LLM Proposer (Primary)
1. Deploy the multi-repo system **once at `HEAD`** with OpenTelemetry tracing (or language coverage) enabled.
2. Run each existing E2E test and capture the exact cross-repo execution slice (`Repo A:fn1 -> Repo B:fn2 -> Repo C:fn3`).
3. Pass the traced slice to an **LLM Proposer** (pluggable OpenAI / Anthropic / Gemini / local vLLM) to propose:
   - Realistic cross-repo faults (broken contracts, missing idempotency, race conditions, broken error propagation), OR
   - Coherent feature ablations (cleanly removing a feature while preserving compilation), AND
   - A leak-free `instruction.md` written as a realistic engineering ticket.
4. Feed every proposal into the **Deterministic Admission Gate**. Only proposals that break the real E2E test (`0.0`), recover cleanly on `HEAD` (`1.0`), and survive mutation testing are emitted.

#### Mode B: Historical Cross-Repo Graph Mining
1. Build a cross-repo CL graph using deterministic edges: shared ticket IDs, lockfile/pin bumps, Protobuf/OpenAPI producer-consumer diffs, and deploy-manifest anchors (with optional LLM fuzzy grouping for unticketed repos).
2. Extract ordered CLs `[CL1, CL2, ..., CLk]` to generate a **CL-ladder curriculum** (Tier 1 = final CL only; Tier 2 = partial feature; Tier 3 = full multi-repo feature).
3. Discover verifiers via linked test PRs or reverse fail-to-pass replay, then filter through the Admission Gate.

### 5.4 Non-Deployable / Untestable Repos & Verification Tiers

In real organizations, many repos cannot be deployed in a local sandbox (external SaaS/cloud APIs, libraries, IaC, schemas) or lack existing E2E suites. Forge handles these explicitly **without** falling back to an LLM judge at RL time:

1. **External SaaS / Cloud / Un-deployable Downstreams:** Replaced via `[stubs.*]` (WireMock/gRPC recorded replay cassettes, LocalStack, MinIO) so RL rollouts stay 100% offline and deterministic.
2. **Non-Deployable Repos (Libraries, SDKs, Schemas, IaC, Migrations):** `[deploy]` is optional. The Reward DAG uses deterministic static, contract, and downstream-consumer verifiers (e.g., building a consumer repo against the modified library, `buf breaking`, `terraform validate`, `helm template` + `kubeconform`/OPA, or ephemeral DB migration invariants).
3. **Repos Without Existing Tests:** Either use offline LLM test synthesis *strictly gated* by `no-op = 0`, `HEAD = 1`, 2× determinism, and automated mutation killing, or compiler/sanitizer/static-analysis oracles (`go test -race`, ASan/TSan, borrow checker, Semgrep/CodeQL).
4. **Truly Unbuildable / Unverifiable Repos:** Fail fast and emit a structured skip report (`skipped: missing_private_dep`, `requires_external_network`, `flaky_verifier`, `weak_verifier`) so noisy/hackable tasks never enter RL training.

Every admitted world carries a `verification_tier` in `world.toml`:

| Tier | Verifier Source | Best Use in RL |
|---|---|---|
| **`gold`** | Real upstream unit/integration + live sandbox E2E / invariants | Primary RL training & benchmark evaluation |
| **`silver`** | Real compiler/IaC/contract checks or mutation-gated synthesized tests | High-volume RL training |
| **`skipped`** | Unbuildable, flaky, or fails mutation gate | Rejected (excluded from RL) |

### 5.5 Python RL SDK & Online Frontier Curriculum (`python/forge_rl`)

```python
import forge_rl as forge

pool = forge.EnvPool(
    worlds="./worlds/",
    concurrency=64,
    curriculum="frontier",  # prioritizes 0.1 <= pass_rate <= 0.85 + CL-ladder promotion
)

# Fork k identical rollouts of a frontier world (GRPO group)
envs = pool.sample_and_fork(group_size=8)

for step in range(max_turns):
    actions = policy.generate_batch([e.observation for e in envs])
    pool.step_batch(envs, actions)

# Clean-room deploy + deterministic dense reward DAG
results = pool.verify_batch(envs)
rewards = [r.score for r in results]  # e.g. [0.15, 0.35, 1.0, 0.0, ...]
pool.record_outcomes(envs, rewards)   # updates online frontier curriculum
```

---

## 6. v0.1 Implementation Roadmap

| Step | Scope | Deliverable |
|---|---|---|
| **1. Core Spec & Reward DAG** | `go.mod`, `internal/world` (`world.toml` parser, Reward DAG, JUnit/Go/Cargo/Pytest parsers) | `go test ./...` green on schema & dense reward math |
| **2. Sandbox Backend** | `internal/sandbox` (`Backend` interface + Docker/Compose multi-service backend + clean-room diff extractor) | Boots, execs, forks, and tears down multi-repo worlds |
| **3. Verifier & Admission Gate** | `internal/verifier` + `forge verify` (`no-op=0`, `oracle=1`, 2x determinism, mutation gate) | CLI validates a world end-to-end with dense reward output |
| **4. Trace-Guided Miner** | `internal/miner` + `forge mine` (HEAD trace/coverage slice + pluggable LLM proposer -> admission gate) | Generates verified worlds from a multi-repo example |
| **5. Daemon + Python SDK** | `proto/forge/v1/forge.proto`, Unix-socket gRPC daemon, `python/forge_rl` (`EnvPool`, `FrontierCurriculum`), 2-service example + `grpo_loop.py` | End-to-end Python GRPO rollout demo |
| **6. v0.2 Follow-up** | Native Linux OverlayFS + `netns` CoW backend + mid-trajectory `fork()` + `verl`/`TRL` adapters | Benchmark proving rollout/sec advantage over cold Docker |
