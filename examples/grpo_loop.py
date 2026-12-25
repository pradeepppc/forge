"""Minimal GRPO rollout loop using the Forge Unix-socket EnvPool.

Initialize the example repo & start the daemon first:
    sh examples/hello-python/init_repo.sh /tmp/forge-hello-repo
    ./bin/forge daemon --worlds ./examples/hello-python --repo ratelimit=/tmp/forge-hello-repo --socket /tmp/forge.sock

Then run:
    PYTHONPATH=./python python3 examples/grpo_loop.py
"""

from __future__ import annotations

import statistics
from forge_rl import EnvPool


def compute_grpo_advantages(rewards: list[float], eps: float = 1e-8) -> list[float]:
    if not rewards:
        return []
    mean = statistics.fmean(rewards)
    std = statistics.pstdev(rewards)
    if std < eps:
        return [0.0 for _ in rewards]
    return [(r - mean) / (std + eps) for r in rewards]


def main() -> None:
    pool = EnvPool(socket_path="/tmp/forge.sock")
    print("Daemon health:", pool.health())

    # 1. Sample a world from the online 0 < pass@k < 1 frontier and fork G=4 rollouts.
    group = pool.sample_and_fork(group_size=4)
    print(f"Sampled world: {group.world_id} ({len(group.envs)} parallel sandboxes)")

    try:
        # 2. Multi-turn policy rollout (replace stub commands with your LLM policy).
        for turn in range(2):
            commands = [f"echo 'rollout {i} turn {turn}'" for i in range(len(group.envs))]
            steps = pool.step_batch(group.envs, commands, timeout_sec=30)
            for s in steps:
                print(f"  [{s.env_id}] exit={s.exit_code} out={s.stdout.strip()!r}")

        # 3. Clean-room verification: extracts diffs, grades against immutable /tests,
        #    updates online frontier curriculum, and tears down sandboxes.
        outcomes = pool.verify_batch(group.envs, record_curriculum=True, destroy=True)
        rewards = [o.score for o in outcomes]
        advantages = compute_grpo_advantages(rewards)
        print("Dense rewards:", rewards)
        print("GRPO advantages:", [round(a, 4) for a in advantages])
        print("Curriculum stats:", pool.curriculum_stats())
    except Exception:
        try:
            pool.destroy(group.envs)
        except Exception:
            pass
        raise


if __name__ == "__main__":
    main()
