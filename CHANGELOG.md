# Changelog

## v0.1.0

First release.

- Probe a service for a fixed time, or while a deploy command runs.
- Reused, new and mixed connections, spread over several long-lived connections.
- Find dropped connections that Go's HTTP client hides by retrying, and tell them from
  close races, which also happen in a clean shutdown.
- Limits for error rate, failures and P99, over the whole run and for the worst second.
- Limits on open requests, retries, bursts and the size of answers, to keep the load on
  your service low and predictable.
- Terminal, Markdown and JSON reports that say when each failure happened, the most
  likely cause and what to do next.
- A pass says what it may have missed. In the JSON report, `warnings` has stable codes
  for programs.
- The deploy command keeps its stdin, its terminal and its signals.
- GitHub Action and GitLab CI example.
