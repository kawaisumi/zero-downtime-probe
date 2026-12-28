# zero-downtime-probe

**Test that a deployment really causes zero downtime.** `zdprobe` sends light HTTP
traffic to your service while a Kubernetes rolling update (or any deploy command)
runs. It fails the CI job if a request is dropped, refused, slow or answered with
an error, and tells you which second it happened.

```
$ zdprobe run --url https://api.example.com/products --cooldown 35s -- \
    sh -c 'kubectl apply -f k8s/ && kubectl rollout status deploy/web'

FAIL: 34 of 1415 requests failed

When it failed
  4s–7s (20:47:56–20:47:59 UTC)
    25 × TIMEOUT (while connecting, fresh)
     7 × TCP_DIAL_ERR (connection refused, fresh and keepalive)
     2 × CONN_RESET_OR_EOF (reused connection dropped, then retried by net/http, keepalive)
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

Probe a normal page or a read-only API call. A URL that answers at once, such as
`/health`, [hides many failures](docs/reference.md#limitations).

**On Kubernetes**, wait for the rollout, and raise `--cooldown` above
`terminationGracePeriodSeconds`, which is 30 by default. Old pods can live that long
after `kubectl` has reported success, and only then drop their connections.

```
zdprobe run --url https://api.example.com/products --cooldown 35s -- \
  sh -c 'kubectl apply -f k8s/ && kubectl rollout status deploy/web --timeout=5m'
```

**With any other deploy command**, such as `docker compose up -d --wait` or a script.
It must not return before the deploy is done.

```
zdprobe run --url https://example.com/products --max-second-p99 1s -- ./deploy.sh
```

**In GitHub Actions**, the report appears on the job's summary page:

```yaml
- uses: kawaisumi/zero-downtime-probe@v0.1.0
  with:
    url: https://api.example.com/products
    command: |
      kubectl apply -f k8s/
      kubectl rollout status deploy/web --timeout=5m
    # One flag per line.
    flags: |
      --cooldown=35s
      --max-second-p99=1s
```

The action needs Go. GitHub's Linux and Windows runners come with it. On macOS and on
your own runners, add `actions/setup-go` before this step.

There are full examples for [GitHub Actions](examples/github-actions.yml) and
[GitLab CI](examples/gitlab-ci.yml).

`zdprobe` checks that the service is healthy, runs the command, and keeps probing for
a while after it succeeds. The command can read stdin and ask for input on the
terminal.

### Special cases

- **No command**, for example during a DNS switch: `--duration 90s` instead of `--`.
- **The service is down**, or this is its first deploy: add `--warmup 0`, or the
  command will not run. Failures from before the repair still count, so expect exit
  code 1.
- **A short interruption is fine**, as when a single container restarts: every limit
  must hold, so set both `--max-error-rate 20%` and `--max-second-errors 25`. The
  rate depends on how long the run is. The report says in how many seconds requests
  failed.
- **Two URLs**: put one run inside the other, as in `zdprobe run --url A -- zdprobe
  run --url B -- ./deploy.sh`. When only B has failures, the outer run ends with code
  3 although the deploy worked. Read both reports before you deploy again.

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

Every limit that is set must hold, and `--max-error-rate` is always set. So
`--max-second-errors` alone allows nothing.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Every limit was met |
| 1 | A limit was exceeded. If there was a deploy command, it succeeded and the new version is live. Do not deploy again because of this code: it repairs nothing, and can drop requests again. Also when no request was sent from the start of the command on |
| 2 | Wrong flags, or a report could not be written |
| 3 | The deploy command failed, whether or not requests failed too. Its own exit code is in the report |
| 4 | The service was failing before the deploy, so the command was not run. `--warmup 0` runs it anyway. Also when `zdprobe` could not send its requests, as the report then says |
| 129, 130, 143 | Interrupted by SIGHUP, Ctrl-C or SIGTERM. Reports hold the partial results |

`zdprobe` never rolls anything back. A pass can come with warnings, and
[the JSON report](docs/reference.md#json-report) has stable codes for them.

## More

[docs/reference.md](docs/reference.md) has the JSON report, the failure classes, the
load on your service and all limitations. The most important ones:

- A pass covers one URL at a low rate, until the last request. It does not prove that
  no other request failed, or that anything was deployed.
- A short stall passes unless you set `--max-second-p99`. The report points it out.
- Only the status code is checked, and only over HTTP/1.1.
- `kubectl port-forward` does not work for this, because it is tied to one pod.

## Security

Reports leave out URL queries, credentials, header values and command arguments, so
that they are safe to paste into a pull request. They do include the host and path.
Text that the
server sends never appears in them. The output of the deploy command itself is passed
through unchanged. Probe only
services that you are allowed to test.

To report a vulnerability, use [a private advisory](https://github.com/kawaisumi/zero-downtime-probe/security/advisories/new).

## How it is tested

The prober itself must do no harm and must not be fooled, so [tests](test/chaos) on
every push check that:

- **It does not overload your service.** Open requests, retries, new connections and
  traffic stay limited, also when the service is slow or down. At most about 1 MB of
  each answer is read.
- **A broken or hostile server cannot take down the machine it runs on.** Endless
  answers, malformed replies and servers that go silent must not hang it or fill the
  memory.
- **The result stays right when connections drop or hang.** Test servers cut
  connections on purpose, and the report must count every request they dropped.

They run on Linux and macOS, most of them on Windows too, and there are real rollouts on
[a Kubernetes cluster](test/k8s). This project is written with the help of AI, and these
tests check every change.

## License

[MIT](LICENSE)
