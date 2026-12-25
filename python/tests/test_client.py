from __future__ import annotations

import unittest

from forge_rl import EnvPool, ForgeError


class TestEnvPoolClient(unittest.TestCase):
    def test_sample_step_verify_lifecycle(self) -> None:
        calls: list[tuple[str, str, dict | None]] = []

        def fake_transport(method: str, path: str, payload: dict | None):
            calls.append((method, path, payload))
            if path == "/v1/health":
                return 200, {"status": "ok", "worlds": 2, "active_envs": 0}
            if path == "/v1/curriculum/stats":
                return 200, {"unlocked_tier": 1, "worlds": []}
            if path == "/v1/envs/sample_and_fork":
                return 200, {
                    "world_id": "demo-world",
                    "instruction": "Fix bug.",
                    "envs": [
                        {"env_id": "env-1", "rollout_id": "r-1"},
                        {"env_id": "env-2", "rollout_id": "r-2"},
                    ],
                }
            if path == "/v1/envs/step_batch":
                return 200, {
                    "results": [
                        {"env_id": "env-1", "exit_code": 0, "stdout": "ok\n", "stderr": ""},
                        {"env_id": "env-2", "exit_code": 1, "stdout": "", "stderr": "fail\n"},
                    ]
                }
            if path == "/v1/envs/verify_batch":
                return 200, {
                    "results": [
                        {"env_id": "env-1", "world_id": "demo-world", "score": 1.0, "all_passed": True, "deploy_ok": True},
                        {"env_id": "env-2", "world_id": "demo-world", "score": 0.25, "all_passed": False, "deploy_ok": True},
                    ]
                }
            if path == "/v1/envs/destroy":
                return 200, {"destroyed": 2, "errors": []}
            return 404, {"error": "not found"}

        pool = EnvPool(_transport=fake_transport)
        self.assertEqual(pool.health()["status"], "ok")
        self.assertEqual(pool.curriculum_stats()["unlocked_tier"], 1)

        group = pool.sample_and_fork(group_size=2)
        self.assertEqual(group.world_id, "demo-world")
        self.assertEqual(len(group.envs), 2)

        steps = pool.step_batch(group.envs, ["echo hi", "false"])
        self.assertEqual(steps[0].exit_code, 0)
        self.assertEqual(steps[1].exit_code, 1)

        outcomes = pool.verify_batch(group.envs)
        self.assertEqual([o.score for o in outcomes], [1.0, 0.25])
        self.assertTrue(outcomes[0].all_passed)
        self.assertFalse(outcomes[1].all_passed)

        self.assertEqual(pool.destroy(group.envs)["destroyed"], 2)

    def test_empty_batches_short_circuit(self) -> None:
        called = False

        def fail_transport(m, p, b):
            nonlocal called
            called = True
            return 500, {}

        pool = EnvPool(_transport=fail_transport)
        self.assertEqual(pool.step_batch([], []), [])
        self.assertEqual(pool.verify_batch([]), [])
        self.assertEqual(pool.destroy([]), {"destroyed": 0, "errors": []})
        self.assertFalse(called)

    def test_error_status_and_non_dict_json_raise_forge_error(self) -> None:
        pool = EnvPool(_transport=lambda m, p, b: (429, {"error": "active env limit exceeded"}))
        with self.assertRaises(ForgeError) as ctx:
            pool.sample_and_fork(group_size=4)
        self.assertEqual(ctx.exception.status_code, 429)

        pool_list = EnvPool(_transport=lambda m, p, b: (200, ["not", "a", "dict"]))  # type: ignore[arg-type]
        with self.assertRaises(ForgeError):
            pool_list.health()

    def test_missing_socket_raises_forge_error(self) -> None:
        pool = EnvPool(socket_path="/tmp/forge-nonexistent-test.sock", timeout=1.0)
        with self.assertRaises(ForgeError):
            pool.health()

    def test_validation_errors(self) -> None:
        pool = EnvPool(_transport=lambda m, p, b: (200, {}))
        with self.assertRaises(ValueError):
            pool.sample_and_fork(group_size=0)
        with self.assertRaises(ValueError):
            pool.step_batch(["env-1", "env-2"], ["echo only-one"])


if __name__ == "__main__":
    unittest.main()
