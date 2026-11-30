#!/usr/bin/env bash

set -euo pipefail

# Post a failed fuzz run to Slack, listing the failures that run-fuzz.sh wrote
# to <failed-file>. When the file does not exist, the run failed before any fuzz
# test reported a result, and the message says so.
#
# Usage: notify-fuzz-failure.sh <failed-file>
#
# Env:
#   COVERAGE_SLACK_WEBHOOK_URL   Webhook to post to, shared with the coverage reports.
#   REPO                         owner/name (default: gruntwork-io/terragrunt).
#   GITHUB_SERVER_URL, GITHUB_RUN_ID, GITHUB_SHA

readonly MAX_LISTED_FAILURES=10

function main {
	local -r webhook_url="${COVERAGE_SLACK_WEBHOOK_URL:?Required environment variable COVERAGE_SLACK_WEBHOOK_URL}"
	local -r failed_file="${1:?Usage: notify-fuzz-failure.sh <failed-file>}"
	local -r repo="${REPO:-gruntwork-io/terragrunt}"
	local -r run_url="${GITHUB_SERVER_URL:-https://github.com}/${repo}/actions/runs/${GITHUB_RUN_ID:-0}"
	local -r sha="${GITHUB_SHA:-unknown}"
	local failed="" payload

	if [[ -f "$failed_file" ]]; then
		failed="$(<"$failed_file")"
	fi

	payload="$(
		jq -cn \
			--arg failed "$failed" \
			--arg run_url "$run_url" \
			--arg sha "${sha:0:12}" \
			--argjson max "$MAX_LISTED_FAILURES" '
			($failed | split("\n") | map(select(. != ""))) as $failures |

			":rotating_light: *Nightly fuzz: terragrunt `\($sha)`*\n\n" +
			(
				if ($failures | length) == 0 then
					"The run failed before any fuzz test reported a result."
				else
					"\($failures | length) failed:\n" +
					($failures[:$max] | map("  `\(.)`") | join("\n")) +
					(if ($failures | length) > $max then "\n  ... and \(($failures | length) - $max) more" else "" end)
				end
			) +
			"\n\n<\($run_url)|View run and failing inputs>" |
			{text: .}'
	)"

	curl -sS --fail-with-body --connect-timeout 10 --max-time 30 \
		-X POST \
		-H "Content-Type: application/json" \
		-d "$payload" \
		"$webhook_url"

	echo "Slack notification sent." >&2
}

main "$@"
