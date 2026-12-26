# Changelog

## v0.1.0

First release.

- Probe a service for a fixed time, or while a deploy command runs.
- Reused, new and mixed connections, spread over several long-lived connections.
- Find dropped connections that Go's HTTP client hides by retrying.
- Limits for error rate and P99, over the whole run and for the worst second.
- Limits on open requests, retries and bursts, so that the probe cannot overload a
  struggling service.
- Terminal, Markdown and JSON reports that say when each failure happened.
- The deploy command keeps its stdin, its terminal and its signals.
- GitHub Action and GitLab CI example.
