# Working on zero-downtime-probe

The command is `zdprobe`. `README.md` describes its behavior.

## Before you call a change done

Run all of these and read the output. Do not report success from an earlier run
if a file has changed since.

```
gofmt -l .                 # must print nothing
go vet ./... && GOOS=windows go vet ./...
go test -race ./...        # about 30 seconds
```

If you touched `internal/probe`, `internal/runner` or `test/k8s`, also run
`test/k8s/load.sh` and `test/k8s/run.sh` against a kind cluster, or wait for the
`kubernetes` job in CI.

## When something breaks more than once

Add a rule to the list below and a test that fails without the fix. A rule with
no test is not enough.

## Rules learned from mistakes

- Never trust a nil error from net/http. It resends idempotent requests when a
  reused connection breaks. `TestHiddenRetryIsCaught` guards this.
- A chaos server that breaks every request proves little, because the retry
  fails too. Break one attempt and let the next succeed.
- Classify errors by type or errno, never by words in the message. This went wrong
  twice: malformed replies looked like resets, and a server could write request
  secrets into public reports. Details must be fixed texts from `classify.go`.
  `TestOtherClasses` and `TestServerTextNeverReachesReports` guard this. Add every
  new kind of bad reply to the second one.
- Do not echo flag values or arguments in errors. A typo can put a token there.
  Add new flags to `TestUsageErrorsDoNotEchoValues`.
- Every wait must end on a signal, and every read of a response must end on the
  timeout. After a 101 the context has no effect.
- Do not assume a minimum size for a request or a connection's traffic.
- Try the command with stdin, with a terminal and without one. They differ.
- URL queries, credentials, header values and command arguments must not reach
  any output. `TestSecretsStayOutOfReports` guards this.
- Tests that send signals must not be parallel, since a signal reaches every run
  in the test process.
- In a cluster, a new Service port refuses connections for a moment after the
  rollout is ready. Wait before the first probe.

## Compatibility

Exit codes, flag names, failure class names and the JSON schema are public.
Raise `schema_version` for any breaking change to the JSON.

The program has no dependencies outside the standard library, and should keep it
that way. `goleak` is for tests only.
