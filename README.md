# zero-downtime-probe

**Test that a deployment really causes zero downtime.** `zdprobe` sends light HTTP
traffic to your service while a Kubernetes rolling update (or any deploy command)
runs. It fails the CI job if a request is dropped, refused, slow or answered with
an error, and tells you which second it happened.

```
$ zdprobe run --url https://api.example.com/health -- \
    sh -c 'kubectl apply -f k8s/ && kubectl rollout status deploy/web'

FAIL: 34 of 1415 requests failed

When it failed
  4s–7s (20:47:56–20:47:59 UTC)
    25 × TIMEOUT (while connecting, fresh)
     6 × TCP_DIAL_ERR (connection refused, fresh)
     2 × CONN_RESET_OR_EOF (reused connection dropped, then retried by net/http, keepalive)
     1 × TCP_DIAL_ERR (connection refused, keepalive)
  2 of these were hidden: Go's HTTP client retried them on another connection,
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
zdprobe run --url https://api.example.com/health --max-p99 300ms -- ./deploy.sh
```

**Or probe for a fixed time**, for example during a DNS or load balancer switch.

```
zdprobe run --url https://api.example.com/health --duration 90s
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
      --max-p99=300ms
```

There are full examples for [GitHub Actions](examples/github-actions.yml) and
[GitLab CI](examples/gitlab-ci.yml).

## Why not a load testing tool?

Tools such as k6, vegeta and hey measure how much traffic a service can take. A
deploy check asks something else: did anyone notice?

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
| `--method` | GET | HTTP method |
| `--header` | | Request header, such as `"Authorization: Bearer x"`. Repeat for more |
| `--expect-status` | 2xx | Status codes that count as success, such as `2xx,304`. Redirects are not followed |
| `--rps` | 20 | Requests per second in total, from 0.01 to 1000 |
| `--timeout` | 2s | Time limit for one request |
| `--connection-mode` | mixed | `keepalive`, `fresh`, or `mixed` for half each |
| `--connections` | 5 | Reused connections to spread requests over. More of them watch more pods |
| `--insecure` | off | Do not verify TLS certificates |
| `--duration` | 30s | How long to probe when there is no command |
| `--warmup` | 5s | How long to probe before the command. 0 skips the health check |
| `--cooldown` | 10s | How long to keep probing after the command succeeds |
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
| 1 | A limit was exceeded |
| 2 | Wrong flags, or a report could not be written |
| 3 | The deploy command failed. Its own exit code is in the report |
| 4 | The service was failing before the deploy, so the command was not run |
| 129, 130, 143 | Interrupted by SIGHUP, Ctrl-C or SIGTERM. Reports hold the partial results |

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
  `--max-second-p99` to catch it. The report points out slow requests either way.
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
