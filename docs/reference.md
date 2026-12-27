# Reference

The details behind the [README](../README.md).

## JSON report

`--report-json FILE` writes a report for programs and AI agents. With `-` it goes to
stdout, and everything else goes to stderr. This is a shortened real one, with a
warning added as an example:

```json
{
  "schema_version": 1,
  "tool": "zdprobe",
  "version": "0.1.0",
  "verdict": "fail",
  "exit_code": 1,
  "summary": "FAIL: 14 of 1402 requests failed",
  "target": {"method": "GET", "url": "http://192.0.2.2:30081/", "rps": 100,
             "connection_mode": "mixed", "connections": 5, "timeout_ms": 2000},
  "started_at": "2026-12-26T22:28:15.224Z",
  "duration_s": 14.03,
  "command": {"name": "sh", "started": true, "start_s": 3.02, "end_s": 6.01, "exit_code": 0},
  "requests": 1402,
  "errors": 14,
  "failing_seconds": 3,
  "error_rate": 0.00998,
  "hidden_retries": 1,
  "close_races": 0,
  "latency_ms": {"p50": 21.3, "p95": 22.1, "p99": 22.5, "max": 2001.1},
  "limits": [{"name": "error rate", "limit": "≤ 0%", "actual": "1%", "pass": false}],
  "causes": [{"class": "TIMEOUT", "detail": "while connecting", "connection_mode": "fresh", "count": 6}],
  "error_windows": [{"start_s": 4, "end_s": 7, "from": "2026-12-26T22:28:19.224Z",
                     "to": "2026-12-26T22:28:22.224Z", "errors": 14,
                     "causes": [{"class": "TIMEOUT", "detail": "while connecting", "connection_mode": "fresh", "count": 6}]}],
  "seconds": [{"s": 0, "requests": 100, "errors": 0, "p99_ms": 22.3}],
  "warnings": [{"code": "failing_at_end", "message": "Some requests still failed in the last 1s, ..."}],
  "hints": ["The command itself succeeded, so the new version is probably live. ..."]
}
```

| `verdict` | Exit code | Meaning |
|---|---|---|
| `pass` | 0 | Every limit was met. Read `warnings` for what the run may have missed |
| `fail` | 1 | A limit was exceeded |
| `command_failed` | 3 | The deploy command failed, or could not be started |
| `warmup_failed` | 4 | The service was failing already or could not be checked, so the command was not run |
| `interrupted` | 129, 130, 143 | The run was cut short. Everything else is partial |

- Times ending in `_s` are seconds since `started_at`. `end_s` of a window is exclusive.
- `command` is null without a deploy command, and `latency_ms` is null when no
  request was measured. `command.exit_code` is null when the command never ran.
- `hidden_retries` are errors that Go's HTTP client covered up with a second attempt.
  `close_races` are not errors, see [close races](#close-races).
- `failing_seconds` counts the seconds in which at least one request failed.
- `causes` lists the most frequent first, and `class` is one from the table below.
- `warnings` has the reasons not to take the result at face value. The codes are
  stable, and new ones may appear. They never change the exit code.
- `hints` is all advice, warnings included, in plain English. Its wording may change,
  so do not match on it.
- New fields may appear. `schema_version` goes up when an existing one changes.

| Warning | What it means |
|---|---|
| `nothing_watched` | No request was sent from the start of the command on |
| `command_very_short` | The command took less than a second. Did it deploy, and wait until that was done? |
| `cooldown_may_be_short` | On Kubernetes, old pods may be killed after probing ended. Only when the command itself mentions `kubectl` or `helm` |
| `few_open_requests` | The URL answers so fast that a process can exit without breaking a request |
| `low_rate` | Below one request per second, short interruptions fall between the requests |
| `slow_requests` | A request took over 500 ms, and no limit covers short stalls |
| `blind_spot` | This machine could not send some of the requests (`DROPPED`), so nothing is known about the service at those times |
| `close_races` | Some requests only worked on a second attempt, see [close races](#close-races) |
| `long_answers` | Some answers were over 1 MB and only read in part, so a break later in the answer goes unseen |
| `down_at_end` | Every request failed when probing ended |
| `failing_at_end` | Some requests failed when probing ended |
| `unknown_at_end` | This machine could not send requests when probing ended |

To be strict, let CI fail on warnings that matter to you:

```
jq -e '[.warnings[].code] | any(. == "command_very_short" or . == "cooldown_may_be_short") | not' report.json
```

## Failure classes

| Class | What happened |
|---|---|
| `CONN_RESET_OR_EOF` | The server closed a connection with a request on it. Includes hidden retries |
| `TCP_DIAL_ERR` | The connection was refused or unreachable |
| `TIMEOUT` | No complete response in time. The detail says whether it was still connecting |
| `HTTP_5XX` | A status of 500 or above. The detail has the exact code |
| `ASSERTION_FAIL` | Any other status outside `--expect-status` |
| `DNS_ERR`, `TLS_ERR` | The name lookup or the TLS handshake failed |
| `PROTOCOL_ERR` | The reply was not valid HTTP |
| `DROPPED` | `zdprobe` could not send a request, because its own machine ran out of sockets, ports or time. The run has a blind spot |

Failures are listed under the second in which the request was due.

## Close races

When a server closes an idle connection, even in a clean shutdown, a request may
already be on its way to it. HTTP clients handle this by sending such a request
again, unless it is a POST. The longer the network delay, the more often it happens.

`zdprobe` counts these as `close_races` and not as errors, but only when it can tell
that the server closed the connection before the request can have arrived: the news
of the close came sooner than one round trip after the request was sent, and the
second attempt worked. Everything else counts as `CONN_RESET_OR_EOF`.

It cannot tell when the round trip is under 5 ms, or when a proxy or TCP load balancer
near `zdprobe` ends the connection. Then a clean rolling update can fail with one or
two hidden retries. To avoid close races for all your clients, let the old process
answer with `Connection: close` for some seconds before it stops. A `preStop` sleep
alone does not do that.

## Load on your service

`zdprobe` never sends more than `--rps` requests per second, plus at most one retry
each, which Go makes when a reused connection breaks. When the service slows down or
hangs, at most `--rps` × `--timeout` requests stay open, with some headroom and never
more than 2000. The same goes for connections, including ones that never get an
answer. With the defaults, that is 20 requests per second and about 40 open requests
against a service that hangs. It closes every connection when it ends.

When the machine that runs `zdprobe` was paused, up to one second of overdue requests
goes out at once. Older ones are skipped and reported as `DROPPED`.

It reads at most 1 MB of each answer and then closes the connection. On a fast
link, 1 to 2 MB more can already be on its way. So the traffic is about `--rps` × the size
of your page, and for pages over 1 MB at most about `--rps` × 3 MB: 60 MB per second with
the defaults. Choose a small page, and raise `--rps` only as far as your service can take.

## Limitations

- **A short stall passes unless you set a latency limit.** A request that takes 1.7
  seconds is slow, not failed, while `--timeout` is 2 seconds. Add
  `--max-second-p99` to catch it. `--max-p99` covers the whole run, so a stall that
  hits few requests stays below it. The report points out such a stall.
- **A fast URL hides failures.** A process that exits breaks only the requests that it
  is working on. In five rolling updates of the same abrupt service, a URL that
  answered at once had 17 failures in total, and one that took 400 ms had 80. Probe
  a normal page or a read-only API call, not `/health`, or raise `--rps`.
- **What happens after the last request stays unseen.** Old processes can be killed
  long after the deploy command has finished. See `--cooldown`.
- **An empty deploy passes.** `zdprobe` cannot know whether anything was replaced. It
  warns only when the command took less than a second.
- **Only the status code is checked.** An error page sent with status 200 passes.
- **A bad address can hide behind a good one.** If the host name has several IP
  addresses, Go tries the next when one refuses, as browsers do. Probe each address
  by itself if you need to know.
- **Behind an ingress or L7 load balancer**, reused connections end at the balancer.
  A pod that drops connections then shows up as a 502, 503 or 504, not as a reset.
- **`kubectl port-forward` does not work** for this. It is tied to one pod and breaks
  when that pod goes away.
- **HTTP/1.1 only.** HTTP/2 and gRPC are not probed.
- **Proxy settings are ignored**, because a proxy would hide connection failures.
- **A pass covers one URL at a low rate.** It cannot prove that no other request
  failed. Raise `--rps` and `--connections` for services with many pods.
- **Where you probe from matters.** With a longer network delay, more requests run into
  [close races](#close-races). Behind a TCP load balancer, some count as failures.
- **An overloaded machine can blame the service.** When the machine that runs
  `zdprobe` is very busy, a healthy service can show `TIMEOUT` while connecting.
