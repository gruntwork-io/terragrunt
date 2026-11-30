#!/usr/bin/env bats

setup() {
	SCRIPT="${BATS_TEST_DIRNAME}/../run-fuzz.sh"

	export FUZZ_FAILED_FILE="${BATS_TEST_TMPDIR}/failed.txt"
	export FUZZED="${BATS_TEST_TMPDIR}/fuzzed"

	# Packages whose tests do not build, and fuzz tests that fail, one per line.
	export BROKEN_PACKAGES=""
	export FAILING_FUZZ_TESTS=""

	mkdir -p "${BATS_TEST_TMPDIR}/bin"

	# A go that lists two packages with fuzz tests and fails to list a broken one.
	cat >"${BATS_TEST_TMPDIR}/bin/go" <<'EOF'
#!/usr/bin/env bash
case "$*" in
"list ./...")
	printf '%s\n' example/a example/b
	;;
"test -list ^Fuzz "*)
	package="${*: -1}"
	if grep -qxF "$package" <<<"$BROKEN_PACKAGES"; then
		exit 1
	fi
	case "$package" in
	example/a) printf '%s\n' FuzzOne FuzzTwo "ok $package 0.1s" ;;
	example/b) printf '%s\n' FuzzThree "ok $package 0.1s" ;;
	esac
	;;
*)
	exit 2
	;;
esac
EOF

	# A gotestsum that records each fuzz test it runs, with its fuzz time, and fails the listed ones.
	cat >"${BATS_TEST_TMPDIR}/bin/gotestsum" <<'EOF'
#!/usr/bin/env bash
for arg in "$@"; do
	case "$arg" in
	-fuzztime=*) fuzz_time="${arg#-fuzztime=}" ;;
	'^Fuzz'*) fuzz_test="${arg#^}" fuzz_test="${fuzz_test%$}" ;;
	esac
done
echo "${*: -1}.${fuzz_test} ${fuzz_time}" >>"$FUZZED"
! grep -qxF "$fuzz_test" <<<"$FAILING_FUZZ_TESTS"
EOF

	chmod +x "${BATS_TEST_TMPDIR}/bin/go" "${BATS_TEST_TMPDIR}/bin/gotestsum"

	export PATH="${BATS_TEST_TMPDIR}/bin:${PATH}"
}

@test "fuzzes every fuzz test and writes no failures when all pass" {
	run "$SCRIPT"
	[ "$status" -eq 0 ]

	[ "$(cat "$FUZZED")" = $'example/a.FuzzOne 30s\nexample/a.FuzzTwo 30s\nexample/b.FuzzThree 30s' ]
	[ ! -e "$FUZZ_FAILED_FILE" ]
}

@test "runs each fuzz test for FUZZ_TIME" {
	FUZZ_TIME=5s run "$SCRIPT"
	[ "$status" -eq 0 ]

	[ "$(cut -d' ' -f2 "$FUZZED" | sort -u)" = "5s" ]
}

@test "keeps fuzzing after a failing fuzz test" {
	FAILING_FUZZ_TESTS="FuzzOne" run "$SCRIPT"
	[ "$status" -eq 1 ]

	[ "$(wc -l <"$FUZZED")" -eq 3 ]
	[ "$(cat "$FUZZ_FAILED_FILE")" = "example/a.FuzzOne" ]
}

@test "keeps fuzzing after a package whose tests do not build" {
	BROKEN_PACKAGES="example/a" FAILING_FUZZ_TESTS="FuzzThree" run "$SCRIPT"
	[ "$status" -eq 1 ]

	[ "$(cat "$FUZZED")" = "example/b.FuzzThree 30s" ]
	[ "$(cat "$FUZZ_FAILED_FILE")" = $'example/a (tests do not build)\nexample/b.FuzzThree' ]
}
