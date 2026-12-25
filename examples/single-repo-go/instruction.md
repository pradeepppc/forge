# Fix Retry Backoff Calculation

The HTTP client retry helper in `demo-service` does not cap exponential backoff at `MaxBackoff`, causing callers to wait indefinitely on repeated 503 responses.

## Requirements
- Cap computed backoff duration at `MaxBackoff` while preserving jitter bounds.
- Ensure all existing unit tests continue to pass.
