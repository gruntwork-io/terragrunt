#!/usr/bin/env bash

set -euo pipefail

# Runs the offline cache suite: the tests behind the `offlinecache` build tag.
#
# The test binary runs outside the sandbox, because it serves the loopback
# repositories and archives the store is filled from. Each test starts
# Terragrunt in a child process under `sandbox-exec.sh --no-network`, so the
# suite needs that sandbox on this host. Run `sandbox-exec.sh --check` first
# to confirm it.
#
# Run from the repository root.
#
# Usage: offline-cache-test.sh

readonly TEST_TIMEOUT="${TEST_TIMEOUT:-15m}"

function main {
	gotestsum --format pkgname --format-hide-empty-pkg --hide-summary skipped -- \
		-tags offlinecache \
		-run '^TestOfflineCache' \
		-count 1 \
		-timeout "$TEST_TIMEOUT" \
		./test/
}

main "$@"
