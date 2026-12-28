# Working on zero-downtime-probe

The command is `zdprobe`. `README.md` and `docs/reference.md` describe its
behavior.

## Before you call a change done

Run all of these and read the output. Do not report success from an earlier run
if a file has changed since.

```
gofmt -l .                 # must print nothing
go vet ./... && GOOS=windows go vet ./...
go test -race ./...        # about 90 seconds
```

If you touched `internal/probe`, `internal/runner` or `test/k8s`, also run
`test/k8s/load.sh` and `test/k8s/run.sh` against a kind cluster, or wait for the
`kubernetes` job in CI.

## Commits

The author is kawaisumi. Run this once in a new clone, and never use another address:

```
git config user.name kawaisumi
git config user.email 83573578+kawaisumi@users.noreply.github.com
```

When Claude helped, end the message with
`Co-Authored-By: Claude <noreply@anthropic.com>`. Leave out links to chats and
sessions, and the names of people.

## When something breaks more than once

Add a rule to the list below and a test that fails without the fix. A rule with
no test is not enough.

## Attacks and load

Every attack that anyone tries gets a permanent test, also when it fails. CI runs
them on every push and pull request.

- Hostile servers: add to the `hostile` map in `test/chaos/hostile_unix_test.go`.
  Each one must end in time, in under 50 MB, and must not block Ctrl-C.
- Action inputs: `TestActionInputsAreNotRunAsCode`.
- Harm to the probed service: `test/chaos/load_test.go` and
  `TestNoBurstAfterAPause`. Anything that sends more requests or opens more
  connections needs a limit and a test here.
- Leaks: `goleak` runs after all tests, and `TestNothingLeaksDuringARun` and
  `TestLongRunsFitInMemory` watch memory. Do not store anything per request.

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
- A limit on requests is not a limit on connections. net/http goes on dialing after
  a request has ended. Count connections from outside, with servers that accept and
  say nothing, and with addresses that do not answer. `TestConnectionsDoNotPileUp`.
- A limit on requests is not a limit on traffic either. Count bytes at the server, for
  every part of an answer that can go on without end. `TestTrafficIsLimited`.
- A test proves something only after you have seen it fail. Break the protection and
  run it. Round two of the review found five protections that no test covered.
- When interrupted, pass the signal on before printing or doing anything else.
- When a run ends, account for every request that was due. Silence is not a pass.
- Do not assume a minimum size for a request or a connection's traffic.
- Peak memory from rusage includes the parent process before exec. Read `VmHWM`.
- To test a stuck reader, use `fullPipe`. A pipe that is not quite full proves nothing.
- A test with a tight deadline must not be parallel with heavy ones.
- Try the command with stdin, with a terminal and without one. They differ.
- URL queries, credentials, header values and command arguments must not reach
  any output. `TestSecretsStayOutOfReports` guards this.
- Tests that send signals must not be parallel, since a signal reaches every run
  in the test process.
- A pass is a promise. When a run cannot have seen everything, the report must say
  so, and a hint that is always there is not read. Add each new case to
  `test/chaos/guidance_test.go`, with one where the hint must stay away.
- What a program should act on needs a code in `WarningCodes` and in
  `docs/reference.md`, not only a sentence. Codes are public. Text may change.
- Give one likely cause and one next step. Each new hint must say what it replaces.
- `DROPPED` says nothing about the service. Leave it out before judging the service
  or advising anything, above all a rollback. `TestEnding` and
  `TestBrokenProberDoesNotBlameTheService`.
- Killing the command also kills a zdprobe inside it, which can then not stop its own
  command. Outer deadlines must be longer than inner ones, and nothing is killed
  without a signal and some time first. `TestCancelledNestedRunStopsTheDeploy`.
- Do not blame a deploy that did not run, or Kubernetes when it may not be there.
- Never wait for output without a limit: use `Logf` in `runner.go`, and `announce` in
  request goroutines. This went wrong twice, once for requests and once for signals.
  `TestStuckOutputDoesNotHoldUpTheRun`, `TestSignalEndsTheRunWithAStuckReader`.
- A cluster test must not hang on luck. Work out how many requests are in progress
  when a pod gets killed, and raise the rate until it cannot be zero.
- A retry can fail too, and some requests get no retry, so failures and drops on the
  server are not always equal. Compare them with `requireDrops`, which stays exact on a
  slow machine. Its count went wrong twice, so `TestDropsAreWorkedOut` has the cases.
- On a busy machine, any run can have a slow request, and the report then rightly says
  so. Compare warnings with `codes`, which leaves that one out, and never by the number
  of hints alone. `TestCodesLeaveOutSlowRequests`.
- Test with a real network delay, not only on localhost. On localhost a clean shutdown
  looks clean, and over 100 ms it failed most runs. What counts as a close race must
  never excuse a request that the server got: `TestCloseRace`.
- Clocks on Windows tick up to 15 ms apart. A measured time of 0 is a value, not
  "nothing yet". `TestRoundTripKeepsZero`.
- Say "not run" only when that is certain. Whoever reads it will deploy again.
  `TestActionWithoutAReport`.
- In a cluster, a new Service port refuses connections for a moment after the
  rollout is ready. Wait before the first probe.

## Compatibility

Exit codes, flag names, failure class names, warning codes and the JSON schema are
public.
Raise `schema_version` for any breaking change to the JSON.

The program has no dependencies outside the standard library, and should keep it
that way. `goleak` is for tests only.
