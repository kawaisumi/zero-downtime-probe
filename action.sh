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
  if [ -n "$line" ]; then args+=("$line"); fi
done <<< "$ZD_FLAGS"
args+=("--url=$ZD_URL" "--report-json=$dir/report.json" "--report-md=$dir/report.md")
if [ -n "$ZD_COMMAND" ]; then args+=(-- bash -eo pipefail -c "$ZD_COMMAND"); fi
code=0
"$OUT/zdprobe" run "${args[@]}" || code=$?
if [ -s "$dir/report.md" ]; then
  cat "$dir/report.md" >> "$GITHUB_STEP_SUMMARY"
elif [ "$code" = 2 ]; then
  not_run "zdprobe did not start, see the message above. The flags input takes one flag per line, such as --cooldown=35s."
fi
exit "$code"
