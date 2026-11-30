#!/usr/bin/env bats

setup() {
	SCRIPT="${BATS_TEST_DIRNAME}/../notify-fuzz-failure.sh"
	FAILED="${BATS_TEST_TMPDIR}/failed.txt"

	export COVERAGE_SLACK_WEBHOOK_URL="https://hooks.example.com/fake-webhook"
	export REPO="example/repo"
	export GITHUB_RUN_ID="42"
	export GITHUB_SHA="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	export CURL_ARGS="${BATS_TEST_TMPDIR}/curl-args"

	# A curl that records its arguments, one per line, and sends nothing.
	mkdir -p "${BATS_TEST_TMPDIR}/bin"
	cat >"${BATS_TEST_TMPDIR}/bin/curl" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$@" >"$CURL_ARGS"
EOF

	chmod +x "${BATS_TEST_TMPDIR}/bin/curl"

	export PATH="${BATS_TEST_TMPDIR}/bin:${PATH}"
}

# Print the text of the message the script posted.
posted_text() {
	grep -F '"text"' "$CURL_ARGS" | jq -r '.text'
}

@test "posts each failure with links to the commit and the run" {
	printf '%s\n' "example/a (tests do not build)" "example/b.FuzzThree" >"$FAILED"

	run "$SCRIPT" "$FAILED"
	[ "$status" -eq 0 ]

	grep -qxF "$COVERAGE_SLACK_WEBHOOK_URL" "$CURL_ARGS"

	text="$(posted_text)"
	[[ "$text" == *'*Nightly fuzz: terragrunt `aaaaaaaaaaaa`*'* ]]
	[[ "$text" == *$'2 failed:\n  `example/a (tests do not build)`\n  `example/b.FuzzThree`'* ]]
	[[ "$text" == *"<https://github.com/example/repo/actions/runs/42|View run and failing inputs>"* ]]
}

@test "lists ten failures and counts the rest" {
	seq -f "example/p.Fuzz%g" 12 >"$FAILED"

	run "$SCRIPT" "$FAILED"
	[ "$status" -eq 0 ]

	text="$(posted_text)"
	[[ "$text" == *'12 failed:'* ]]
	[[ "$text" == *'`example/p.Fuzz10`'* ]]
	[[ "$text" != *'`example/p.Fuzz11`'* ]]
	[[ "$text" == *'... and 2 more'* ]]
}

@test "says the run failed before any result when there is no failures file" {
	run "$SCRIPT" "$FAILED"
	[ "$status" -eq 0 ]

	[[ "$(posted_text)" == *"The run failed before any fuzz test reported a result."* ]]
}

@test "requires the webhook" {
	unset COVERAGE_SLACK_WEBHOOK_URL

	run "$SCRIPT" "$FAILED"
	[ "$status" -ne 0 ]
	[ ! -e "$CURL_ARGS" ]
}
