# Implement Sliding-Window Rate Limiter (`ratelimit`)

## Overview
`limiter.py` currently has a stub `SlidingWindowLimiter` that always allows every request.
Implement a deterministic per-key sliding-window rate limiter with burst capacity, remaining-quota reporting, and key reset.

## Requirements
1. `SlidingWindowLimiter(max_requests: int, window_sec: float)`:
   - Validate `max_requests > 0` and `window_sec > 0` (raise `ValueError` otherwise).
2. `allow(key: str, now: float) -> bool`:
   - Evict timestamps strictly older than or equal to `now - window_sec` (`ts <= now - window_sec`).
   - If the active count for `key` is `< max_requests`, record `now` and return `True`.
   - Otherwise return `False` without recording `now`.
3. `remaining(key: str, now: float) -> int`:
   - Evict expired timestamps (`ts <= now - window_sec`) and return `max(0, max_requests - len(active))`.
4. `reset(key: str) -> None`:
   - Clear all recorded timestamps for `key`.
