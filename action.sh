#!/usr/bin/env bash
# Runs zdprobe for action.yml. The inputs come in as ZD_URL, ZD_COMMAND and
# ZD_FLAGS, and only ZD_COMMAND may ever be run as code.
set -eo pipefail
dir=$(mktemp -d "$OUT/run.XXXXXX")
echo "report-json=$dir/report.json" >> "$GITHUB_OUTPUT"
echo "report-md=$dir/report.md" >> "$GITHUB_OUTPUT"
not_run() {
  echo "::error::$1"
  # People look at the summary page first, and there is no report to put there.
  echo "### Zero-downtime check: NOT RUN, wrong inputs. The job's log has the reason." >> "$GITHUB_STEP_SUMMARY"
}
args=()
while IFS= read -r line; do
  # After "--", zdprobe would take the next lines as the deploy command.
  if [ "$line" = -- ]; then
    not_run "The flags input must not contain --. Use the command input."
    exit 2
  fi
  # These would be ignored, because the outputs of this step need fixed paths.
  if [[ $line =~ ^--?report-(md|json)(=|$) ]]; then
    not_run "The Action writes both reports itself. Use its outputs report-md and report-json, not flags."
    exit 2
  fi
  if [ -n "$line" ]; then args+=("$line"); fi
done <<< "$ZD_FLAGS"
args+=("--url=$ZD_URL" "--report-json=$dir/report.json" "--report-md=$dir/report.md")
if [ -n "$ZD_COMMAND" ]; then args+=(-- bash -eo pipefail -c "$ZD_COMMAND"); fi
# A cancelled job signals only this shell. Pass it on, so that zdprobe can stop the
# deploy and write what it has. bash runs a trap only while it waits.
"$OUT/zdprobe" run "${args[@]}" <&0 &
pid=$!
trap 'signalled=1; kill -INT "$pid" || :' INT
trap 'signalled=1; kill -TERM "$pid" || :' TERM
while :; do
  signalled= code=0
  wait "$pid" || code=$?
  if [ -z "$signalled" ]; then break; fi
done
if [ -s "$dir/report.md" ]; then
  cat "$dir/report.md" >> "$GITHUB_STEP_SUMMARY"
elif [ -e "$dir/report.md" ]; then
  # zdprobe creates the file right before it starts.
  echo "::error::zdprobe ran, but left no report. The deploy may have run too, so check it before you try again."
  echo "### Zero-downtime check: NO REPORT. The deploy may have run, so check it before you try again." >> "$GITHUB_STEP_SUMMARY"
  if [ "$code" = 0 ]; then code=1; fi
else
  # Also for -h, which would end with 0 although nothing was deployed.
  if [ "$code" = 0 ]; then code=2; fi
  not_run "zdprobe did not start, see the message above. The flags input takes one flag per line, such as --cooldown=35s."
fi
exit "$code"
