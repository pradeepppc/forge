from __future__ import annotations

import http.client
import json
import socket
from dataclasses import dataclass, field
from typing import Any, Callable, Optional, Sequence, Union


class ForgeError(RuntimeError):
    """Raised when the Forge daemon returns an error or invalid response."""

    def __init__(self, message: str, status_code: Optional[int] = None) -> None:
        super().__init__(message)
        self.status_code = status_code


@dataclass(frozen=True)
class EnvHandle:
    env_id: str
    rollout_id: str
    world_id: str


@dataclass(frozen=True)
class ForkGroup:
    world_id: str
    instruction: str
    envs: list[EnvHandle]


@dataclass(frozen=True)
class StepResult:
    env_id: str
    exit_code: int
    stdout: str
    stderr: str
    stdout_truncated: bool = False
    stderr_truncated: bool = False
    timed_out: bool = False
    duration_ms: int = 0
    error: str = ""


@dataclass(frozen=True)
class VerifyOutcome:
    env_id: str
    world_id: str
    score: float
    all_passed: bool
    deploy_ok: bool
    deploy_error: str = ""
    patch_error: str = ""
    stages: list[dict[str, Any]] = field(default_factory=list)
    error: str = ""


class _UnixHTTPConnection(http.client.HTTPConnection):
    """HTTPConnection over a local Unix domain socket."""

    def __init__(self, socket_path: str, timeout: float = 300.0) -> None:
        super().__init__("localhost", timeout=timeout)
        self._socket_path = socket_path

    def connect(self) -> None:
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            sock.settimeout(self.timeout)
            sock.connect(self._socket_path)
        except BaseException:
            sock.close()
            raise
        self.sock = sock


TransportFn = Callable[[str, str, Optional[dict[str, Any]]], tuple[int, dict[str, Any]]]
EnvRef = Union[EnvHandle, str]


class EnvPool:
    """High-throughput RL EnvPool client talking to `forge daemon` over a Unix socket."""

    def __init__(
        self,
        socket_path: str = "/tmp/forge.sock",
        timeout: float = 300.0,
        _transport: Optional[TransportFn] = None,
    ) -> None:
        self.socket_path = socket_path
        self.timeout = timeout
        self._transport = _transport

    def _request(
        self, method: str, path: str, payload: Optional[dict[str, Any]] = None
    ) -> dict[str, Any]:
        if self._transport is not None:
            status, body = self._transport(method, path, payload)
        else:
            conn = _UnixHTTPConnection(self.socket_path, timeout=self.timeout)
            try:
                headers = {"Accept": "application/json"}
                raw_body: Optional[bytes] = None
                if payload is not None:
                    raw_body = json.dumps(payload).encode("utf-8")
                    headers["Content-Type"] = "application/json"
                conn.request(method, path, body=raw_body, headers=headers)
                resp = conn.getresponse()
                status = resp.status
                raw = resp.read()
                try:
                    body = json.loads(raw.decode("utf-8")) if raw else {}
                except (json.JSONDecodeError, UnicodeDecodeError) as exc:
                    raise ForgeError(
                        f"invalid JSON from daemon (HTTP {status}): {exc}", status
                    ) from exc
            except (OSError, http.client.HTTPException) as exc:
                raise ForgeError(f"daemon transport error: {exc}") from exc
            finally:
                conn.close()

        if status < 200 or status >= 300:
            msg = body.get("error") if isinstance(body, dict) else str(body)
            raise ForgeError(msg or f"HTTP {status}", status_code=status)
        if not isinstance(body, dict):
            raise ForgeError(
                f"expected JSON object from daemon, got {type(body).__name__}",
                status_code=status,
            )
        return body

    def health(self) -> dict[str, Any]:
        return self._request("GET", "/v1/health")

    def curriculum_stats(self) -> dict[str, Any]:
        return self._request("GET", "/v1/curriculum/stats")

    def sample_and_fork(
        self, group_size: int = 8, world_id: Optional[str] = None
    ) -> ForkGroup:
        if group_size <= 0:
            raise ValueError(f"group_size must be > 0 (got {group_size})")
        payload: dict[str, Any] = {"group_size": group_size}
        if world_id:
            payload["world_id"] = world_id
        data = self._request("POST", "/v1/envs/sample_and_fork", payload)
        wid = str(data["world_id"])
        envs = [
            EnvHandle(
                env_id=str(item["env_id"]),
                rollout_id=str(item["rollout_id"]),
                world_id=wid,
            )
            for item in data["envs"]
        ]
        return ForkGroup(
            world_id=wid,
            instruction=str(data.get("instruction", "")),
            envs=envs,
        )

    def step_batch(
        self,
        envs: Sequence[EnvRef],
        commands: Sequence[str],
        *,
        work_dir: str = "",
        timeout_sec: int = 60,
        env: Optional[dict[str, str]] = None,
    ) -> list[StepResult]:
        if len(envs) != len(commands):
            raise ValueError(
                f"envs ({len(envs)}) and commands ({len(commands)}) must have equal length"
            )
        if not envs:
            return []
        steps = []
        for handle, cmd in zip(envs, commands):
            env_id = handle.env_id if isinstance(handle, EnvHandle) else str(handle)
            item: dict[str, Any] = {
                "env_id": env_id,
                "command": cmd,
                "timeout_sec": timeout_sec,
            }
            if work_dir:
                item["work_dir"] = work_dir
            if env:
                item["env"] = env
            steps.append(item)

        data = self._request("POST", "/v1/envs/step_batch", {"steps": steps})
        return [
            StepResult(
                env_id=str(r["env_id"]),
                exit_code=int(r.get("exit_code", 0)),
                stdout=str(r.get("stdout", "")),
                stderr=str(r.get("stderr", "")),
                stdout_truncated=bool(r.get("stdout_truncated", False)),
                stderr_truncated=bool(r.get("stderr_truncated", False)),
                timed_out=bool(r.get("timed_out", False)),
                duration_ms=int(r.get("duration_ms", 0)),
                error=str(r.get("error", "")),
            )
            for r in data["results"]
        ]

    def verify_batch(
        self,
        envs: Sequence[EnvRef],
        *,
        record_curriculum: bool = True,
        destroy: bool = True,
    ) -> list[VerifyOutcome]:
        if not envs:
            return []
        env_ids = [
            h.env_id if isinstance(h, EnvHandle) else str(h) for h in envs
        ]
        data = self._request(
            "POST",
            "/v1/envs/verify_batch",
            {
                "env_ids": env_ids,
                "record_curriculum": record_curriculum,
                "destroy": destroy,
            },
        )
        return [
            VerifyOutcome(
                env_id=str(r["env_id"]),
                world_id=str(r.get("world_id", "")),
                score=float(r.get("score", 0.0)),
                all_passed=bool(r.get("all_passed", False)),
                deploy_ok=bool(r.get("deploy_ok", False)),
                deploy_error=str(r.get("deploy_error", "")),
                patch_error=str(r.get("patch_error", "")),
                stages=list(r.get("stages") or []),
                error=str(r.get("error", "")),
            )
            for r in data["results"]
        ]

    def destroy(self, envs: Sequence[EnvRef]) -> dict[str, Any]:
        if not envs:
            return {"destroyed": 0, "errors": []}
        env_ids = [
            h.env_id if isinstance(h, EnvHandle) else str(h) for h in envs
        ]
        return self._request("POST", "/v1/envs/destroy", {"env_ids": env_ids})
