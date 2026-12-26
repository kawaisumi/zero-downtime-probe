# zero-downtime-probe

**Test that a deployment really causes zero downtime.** `zdprobe` sends light HTTP
traffic to your service while a Kubernetes rolling update (or any deploy command)
runs. It fails the CI job if a request is dropped, refused, slow or answered with
an error, and tells you which second it happened.

```
$ zdprobe run --url https://api.example.com/health --cooldown 35s -- \
    sh -c 'kubectl apply -f k8s/ && kubectl rollout status deploy/web'

FAIL: 34 of 1415 requests failed

When it failed
  4s–7s (20:47:56–20:47:59 UTC)
    25 × TIMEOUT (while connecting, fresh)
     6 × TCP_DIAL_ERR (connection refused, fresh)
     2 × CONN_RESET_OR_EOF (reused connection dropped, then retried by net/http, keepalive)
     1 × TCP_DIAL_ERR (connection refused, keepalive)
  2 of these were hidden: Go's HTTP client retried on another connection,
  and the retry worked.
```

These numbers come from [a real rolling update](test/k8s/abrupt.yaml) of three pods
with a readiness probe, which `kubectl` reported as a success. [The same
service](test/k8s/graceful.yaml) with a `preStop` sleep and connection draining
finished with 0 failures out of 1502. (Output shortened and wrapped.) CI repeats both on every change.

## Install

```
go install github.com/kawaisumi/zero-downtime-probe/cmd/zdprobe@latest
```

Or download a binary from the [releases page](https://github.com/kawaisumi/zero-downtime-probe/releases).
It is one file with no dependencies.

## Use it

**Wrap the deploy command.** `zdprobe` checks that the service is healthy, runs the
command, and keeps probing for a while after it succeeds. The command can read stdin
and ask for input on the terminal.

```
zdprobe run --url https://example.com/health --max-second-p99 1s -- ./deploy.sh
```

This works for anything that you can start from a command line, such as
`-- docker compose up -d --wait` or `-- ssh web1 sudo systemctl restart app`. The
command must not return before the deploy is done. `zdprobe` cannot know what was
deployed: a command that changes nothing also passes.

**On Kubernetes**, wait for the rollout, and raise `--cooldown` above
`terminationGracePeriodSeconds`, which is 30 by default:

```
zdprobe run --url https://api.example.com/health --cooldown 35s -- \
  sh -c 'kubectl apply -f k8s/ && kubectl rollout status deploy/web --timeout=5m'
```

`kubectl rollout status` reports success as soon as the new pods are ready. An old
pod that ignores SIGTERM lives on until the grace period is over, and only then
drops its connections. With a shorter cooldown, `zdprobe` has stopped looking by
then. [CI shows this](test/k8s/stubborn.yaml) on every change. The report warns about
a short cooldown only when it sees `kubectl` or `helm` in the command itself, not
when a script calls them. No warning does not mean that the cooldown is long enough.

**Or probe for a fixed time**, for example during a DNS or load balancer switch.

```
zdprobe run --url https://api.example.com/health --duration 90s
```

**To repair a service that is down**, or to deploy it for the first time, add
`--warmup 0`. Otherwise `zdprobe` finds the service failing and does not run the
command. Failures from before the repair still count, so expect exit code 1.

**To watch two URLs**, put one run inside the other. The inner one reports a failure
as exit code 1, which the outer one passes on as 3, although the deploy itself
worked. So do not deploy again on a 3 here before you have read both reports.

```
zdprobe run --url https://example.com/ -- \
  zdprobe run --url https://example.com/api/health -- ./deploy.sh
```

**In GitHub Actions**, the report appears on the job's summary page:

```yaml
- uses: kawaisumi/zero-downtime-probe@v0.1.0
  with:
    url: https://api.example.com/health
    command: |
      kubectl apply -f k8s/
      kubectl rollout status deploy/web --timeout=5m
    flags: |
      --cooldown=35s
      --max-second-p99=1s
```

There are full examples for [GitHub Actions](examples/github-actions.yml) and
[GitLab CI](examples/gitlab-ci.yml).

## Why not a load testing tool?

Tools such as k6, vegeta and hey measure how much traffic a service can take. A
deploy check asks something else: did anyone notice? Four tools watched the same two
rolling updates of three pods, on a one-node Kubernetes cluster:

| Tool | Failed in update 1 | Failed in update 2 | Verdict |
|---|---|---|---|
| `zdprobe`, defaults | 12 of 380 | 12 of 380 | Fail |
| k6, 20 requests/s | 8 of 440 | 8 of 441 | Fail |
| `curl` in a loop, one at a time | 2 of 236 | 2 of 238 | Fail |
| vegeta, 20 requests/s | 0 of 440 | 0 of 440 | 100% success |

vegeta reuses its connections by default and so never met the broken ones. k6 and
even `curl` do notice this kind of outage. What `zdprobe` adds:

- **It finds failures that Go hides.** When a reused connection breaks, Go's
  `net/http` quietly resends GET requests on another one and returns a normal
  response. During a rolling update the retry reaches a healthy pod, so a simple Go
  prober reports no errors. `zdprobe` detects the first attempt and counts it.
- **It watches both kinds of connection.** Reused connections show pods that exit
  without draining. New connections show traffic sent to pods that are not listening.
- **It follows the deploy.** Probing starts before the command and ends after it, so
  the report covers the whole switch.
- **It keeps its pace.** A hung request does not delay the next one, and latency
  counts from when a request was due. Otherwise a stall would hide itself.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--url` | required | URL to probe |
| `--method` | GET | HTTP method, in upper or lower case |
| `--header` | | Request header, such as `"Authorization: Bearer x"`. Repeat for more |
| `--expect-status` | 2xx | Status codes that count as success, such as `2xx,304`. Redirects are not followed |
| `--rps` | 20 | Requests per second in total, from 0.01 to 1000 |
| `--timeout` | 2s | Time limit for one request |
| `--connection-mode` | mixed | `keepalive`, `fresh`, or `mixed` for half each |
| `--connections` | 5 | Reused connections to spread requests over. More of them watch more pods |
| `--insecure` | off | Do not verify TLS certificates |
| `--duration` | 30s | How long to probe when there is no command |
| `--warmup` | 5s | How long to probe before the command. 0 skips the health check |
| `--cooldown` | 10s | How long to keep probing after the command succeeds. On Kubernetes, use more than `terminationGracePeriodSeconds`, such as `35s` |
| `--max-error-rate` | 0 | Highest share of failed requests, such as `0.1%` |
| `--max-p99` | none | Highest P99 latency over the whole run |
| `--max-second-errors` | none | Highest number of failed requests in any one second |
| `--max-second-p99` | none | Highest P99 latency in any one second. Catches short spikes that a long run dilutes |
| `--report-md` | none | Write a Markdown report to this file, or `-` for stdout |
| `--report-json` | none | Write a JSON report to this file, or `-` for stdout |

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Every limit was met |
| 1 | A limit was exceeded. If there was a deploy command, it succeeded and the new version is live. Do not deploy again because of this code: it repairs nothing, and can drop requests again. Also when no request was sent from the start of the command on |
| 2 | Wrong flags, or a report could not be written |
| 3 | The deploy command failed, whether or not requests failed too. Its own exit code is in the report |
| 4 | The service was failing before the deploy, so the command was not run. `--warmup 0` runs it anyway. Also when `zdprobe` could not send its requests, as the report then says |
| 129, 130, 143 | Interrupted by SIGHUP, Ctrl-C or SIGTERM. Reports hold the partial results |

`zdprobe` never rolls anything back.

## JSON report

`--report-json FILE` writes a report for programs and AI agents. With `-` it goes to
stdout, and everything else goes to stderr. This is a shortened real one:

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
  "error_rate": 0.00998,
  "hidden_retries": 1,
  "latency_ms": {"p50": 21.3, "p95": 22.1, "p99": 22.5, "max": 2001.1},
  "limits": [{"name": "error rate", "limit": "≤ 0%", "actual": "1%", "pass": false}],
  "causes": [{"class": "TIMEOUT", "detail": "while connecting", "connection_mode": "fresh", "count": 6}],
  "error_windows": [{"start_s": 4, "end_s": 7, "from": "2026-12-26T22:28:19.224Z",
                     "to": "2026-12-26T22:28:22.224Z", "errors": 14,
                     "causes": [{"class": "TIMEOUT", "detail": "while connecting", "connection_mode": "fresh", "count": 6}]}],
  "seconds": [{"s": 0, "requests": 100, "errors": 0, "p99_ms": 22.3}],
  "hints": ["The command itself succeeded, so the new version is probably live. ..."]
}
```

| `verdict` | Exit code | Meaning |
|---|---|---|
| `pass` | 0 | Every limit was met. Read `hints` for what the run may have missed |
| `fail` | 1 | A limit was exceeded |
| `command_failed` | 3 | The deploy command failed, or could not be started |
| `warmup_failed` | 4 | The service was failing already or could not be checked, so the command was not run |
| `interrupted` | 129, 130, 143 | The run was cut short. Everything else is partial |

- Times ending in `_s` are seconds since `started_at`. `end_s` of a window is exclusive.
- `command` is null without a deploy command, and `latency_ms` is null when no
  request was measured. `command.exit_code` is null when the command never ran.
- `causes` lists the most frequent first, and `class` is one from the table below.
- `hints` is advice in plain English. Its wording may change, so do not match on it.
- New fields may appear. `schema_version` goes up when an existing one changes.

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

## Load on your service

`zdprobe` never sends more than `--rps` requests per second, plus at most one retry
each, which Go makes when a reused connection breaks. When the service slows down or
hangs, at most `--rps` × `--timeout` requests stay open, with some headroom and never
more than 2000. The same goes for connections, including ones that never get an
answer. It does not catch up in a burst after a pause, and it closes every
connection when it ends. With the defaults, that is 20 requests per second and about
40 open requests against a service that hangs.

## Limitations

- **A short stall passes unless you set a latency limit.** A request that takes 1.7
  seconds is slow, not failed, while `--timeout` is 2 seconds. Add
  `--max-second-p99` to catch it. `--max-p99` covers the whole run, so a stall that
  hits few requests stays below it. The report points out such a stall.
- **What happens after the last request stays unseen.** See `--cooldown` above.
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
- **Reused connections can break in a harmless race.** A server may close an idle
  connection just as a request is sent. If yours does, allow a small
  `--max-error-rate`, such as `0.1%`.

## Security

Reports leave out URL queries, credentials, header values and command arguments, so
that they are safe to paste into a pull request. They do include the host and path.
Text that the
server sends never appears in them. The output of the deploy command itself is passed
through unchanged. Probe only
services that you are allowed to test.

To report a vulnerability, use [a private advisory](https://github.com/kawaisumi/zero-downtime-probe/security/advisories/new).

## License

[MIT](LICENSE)
