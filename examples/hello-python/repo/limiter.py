from collections import defaultdict, deque


class SlidingWindowLimiter:
    """Per-key sliding-window rate limiter."""

    def __init__(self, max_requests: int, window_sec: float) -> None:
        if max_requests <= 0 or window_sec <= 0:
            raise ValueError("max_requests and window_sec must be positive")
        self.max_requests = max_requests
        self.window_sec = window_sec
        self._events = defaultdict(deque)

    def allow(self, key: str, now: float) -> bool:
        # TODO: implement sliding-window eviction and quota check
        return True

    def remaining(self, key: str, now: float) -> int:
        # TODO: return remaining quota for key at timestamp now
        return self.max_requests

    def reset(self, key: str) -> None:
        self._events.pop(key, None)
