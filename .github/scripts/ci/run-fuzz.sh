#!/usr/bin/env bash

set -euo pipefail

# Run every fuzz test in the module for FUZZ_TIME each. A failing fuzz test, or
# a package whose tests do not build, does not stop the run; the script exits
# non-zero after all of them finish.
#
# Env:
#   FUZZ_TIME         How long to run each fuzz test (default: 30s).
#   FUZZ_FAILED_FILE  File to write the failures to, one per line, when there
#                     are any (optional).

function main {
	local -r fuzz_time="${FUZZ_TIME:-30s}"
	local -r failed_file="${FUZZ_FAILED_FILE:-}"
	local packages package listed fuzz_test
	local failed=()

	packages="$(go list ./...)"

	for package in $packages; do
		if ! listed="$(go test -list '^Fuzz' "$package")"; then
			failed+=("$package (tests do not build)")

			continue
		fi

		for fuzz_test in $(grep '^Fuzz' <<<"$listed" || true); do
			echo "Fuzzing $fuzz_test in $package"

			if ! gotestsum --format testname -- -run '^$' -fuzztime="$fuzz_time" -fuzz "^${fuzz_test}\$" "$package"; then
				failed+=("$package.$fuzz_test")
			fi
		done
	done

	if ((${#failed[@]} == 0)); then
		return 0
	fi

	if [[ -n "$failed_file" ]]; then
		printf '%s\n' "${failed[@]}" >"$failed_file"
	fi

	echo "Fuzz tests failed:" >&2
	printf '  %s\n' "${failed[@]}" >&2

	return 1
}

main "$@"
