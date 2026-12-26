# Changelog

## Unreleased

- A pass now says what it may have missed: a command that returned at once, or a
  cooldown shorter than the Kubernetes grace period.
- A failure says what to do next, also outside Kubernetes: whether the service was
  still down at the end, that deploying again does not help, or that the URL,
  credentials or path look wrong.
- When the service is down before the deploy, the message mentions `--warmup 0`.
- A run that sent no request from the start of the command on fails.
- Cancelling a run inside another run also stops the innermost command. After a
  second signal, the command gets 2 more seconds instead of none.
- Problems of the probing machine are no longer blamed on the service.
- A stuck reader of stderr no longer keeps a signal from ending the run.
- One line on stderr when probing starts, and one at the first failure.
- Errors about flags show the right form. `--method post` works.
- `--duration 30s` no longer sends one request in second 31.
- README: Kubernetes cooldown, use without Kubernetes, the JSON report, and a
  comparison with other tools.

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
