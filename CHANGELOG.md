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
- JSON: `warnings` with stable codes for programs, and `failing_seconds`.
- Every pass says when probing stopped. New warning for URLs that answer so fast that
  a process can exit without breaking a request.
- One likely cause instead of a list, also for old processes that are killed late. A
  failed or interrupted command gets a next step.
- `--max-second-errors` without `--max-error-rate` is an error, since it had no effect.
- The Action's summary page says when wrong inputs kept `zdprobe` from running.
- A clean shutdown seen over a slow network no longer fails the run. Requests that met
  an already closed connection are counted as `close_races`, with a warning.
- New warnings `blind_spot` and `close_races`. `down_at_end` also when nothing ever worked.
- A report that the deploy moved or deleted is written again.
- A signal ends the run also while a stuck reader holds up the final report.
- Action: a cancelled job stops the deploy and keeps the partial report. It fails when
  there is no report, and refuses `--report-md` and `--report-json` in `flags`.
- One line on stderr when probing starts, and one at the first failure.
- Errors about flags show the right form. `--method post` works.
- `--duration 30s` no longer sends one request in second 31.
- Shorter README, with the details in `docs/reference.md`.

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
