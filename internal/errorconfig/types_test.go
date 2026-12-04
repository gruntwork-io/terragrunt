package errorconfig_test

import (
	"bytes"
	"errors"
	"regexp"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/errorconfig"
	"github.com/gruntwork-io/terragrunt/internal/retry"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractErrorMessage_ExcludesCommandFlags(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer
	stderr.WriteString("flag provided but not defined: -abc")

	err := &util.ProcessExecutionError{
		Err:        errors.New("exit status 1"),
		Command:    "tofu",
		Args:       []string{"plan", "-lock-timeout=120m", "-input=false"},
		WorkingDir: "/some/path",
		Output:     util.CmdOutput{Stderr: stderr},
	}

	msg := errorconfig.ExtractErrorMessage(err)

	// The extracted message should only contain stderr and the underlying error,
	// not the command string with flags.
	assert.NotContains(t, msg, "-lock-timeout")
	assert.NotContains(t, msg, "tofu plan")
	// Should contain the actual error text from stderr and the exit error
	assert.Contains(t, msg, "flag provided but not defined")
	assert.Contains(t, msg, "exit status 1")
}

func TestExtractErrorMessage_DoesNotFalselyMatchTimeout(t *testing.T) {
	t.Parallel()

	// Simulate the exact scenario from issue #5088:
	// Command has -lock-timeout=120m flag, but the actual error is unrelated to timeout.
	var stderr bytes.Buffer
	stderr.WriteString("flag provided but not defined: -abc")

	err := &util.ProcessExecutionError{
		Err:        errors.New("exit status 1"),
		Command:    "tofu",
		Args:       []string{"plan", "-lock-timeout=120m", "-input=false", "-fes"},
		WorkingDir: "/some/path",
		Output:     util.CmdOutput{Stderr: stderr},
	}

	timeoutPattern := regexp.MustCompile(`(?s).*timeout.*`)
	patterns := []*errorconfig.Pattern{
		{Pattern: timeoutPattern},
	}

	msg := errorconfig.ExtractErrorMessage(err)

	// The timeout pattern should NOT match because the extracted message only
	// contains stderr and exit error, not the command flags.
	matched := errorconfig.MatchesAnyRegexpPattern(msg, patterns)
	assert.False(
		t,
		matched,
		"timeout pattern should NOT match when 'timeout' only appears in command flags; cleaned message: %s",
		msg,
	)
}

func TestExtractErrorMessage_StillMatchesRealTimeout(t *testing.T) {
	t.Parallel()

	// When stderr actually contains "timeout", the pattern should match.
	var stderr bytes.Buffer
	stderr.WriteString("Error: timeout waiting for resource to become available")

	err := &util.ProcessExecutionError{
		Err:        errors.New("exit status 1"),
		Command:    "tofu",
		Args:       []string{"apply", "-auto-approve"},
		WorkingDir: "/some/path",
		Output:     util.CmdOutput{Stderr: stderr},
	}

	timeoutPattern := regexp.MustCompile(`(?s).*timeout.*`)
	patterns := []*errorconfig.Pattern{
		{Pattern: timeoutPattern},
	}

	msg := errorconfig.ExtractErrorMessage(err)
	matched := errorconfig.MatchesAnyRegexpPattern(msg, patterns)
	assert.True(
		t,
		matched,
		"timeout pattern should match when stderr actually contains 'timeout'; cleaned message: %s",
		msg,
	)
}

func TestExtractErrorMessage_StillMatchesTimeoutInStderrWithFlags(t *testing.T) {
	t.Parallel()

	// Even when the command has -lock-timeout flags, if stderr also contains "timeout",
	// the pattern should match.
	var stderr bytes.Buffer
	stderr.WriteString("Error: timeout waiting for state lock")

	err := &util.ProcessExecutionError{
		Err:        errors.New("exit status 1"),
		Command:    "tofu",
		Args:       []string{"plan", "-lock-timeout=120m", "-input=false"},
		WorkingDir: "/some/path",
		Output:     util.CmdOutput{Stderr: stderr},
	}

	timeoutPattern := regexp.MustCompile(`(?s).*timeout.*`)
	patterns := []*errorconfig.Pattern{
		{Pattern: timeoutPattern},
	}

	msg := errorconfig.ExtractErrorMessage(err)
	matched := errorconfig.MatchesAnyRegexpPattern(msg, patterns)
	assert.True(
		t,
		matched,
		"timeout pattern should match when stderr actually contains 'timeout'; cleaned message: %s",
		msg,
	)
}

func TestExtractErrorMessage_NonProcessError(t *testing.T) {
	t.Parallel()

	// For non-ProcessExecutionError errors, the full error string is used.
	err := errors.New("some generic error with timeout in it")

	msg := errorconfig.ExtractErrorMessage(err)
	assert.Contains(t, msg, "timeout")

	timeoutPattern := regexp.MustCompile(`(?s).*timeout.*`)
	patterns := []*errorconfig.Pattern{
		{Pattern: timeoutPattern},
	}

	matched := errorconfig.MatchesAnyRegexpPattern(msg, patterns)
	assert.True(
		t,
		matched,
		"timeout pattern should match for non-ProcessExecutionError; cleaned message: %s",
		msg,
	)
}

func TestExtractErrorMessage_JoinsWrappedDiagnosticAndKeepsPunctuation(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer
	stderr.WriteString("╷\n│ Error: no file exists at ./missing_file.txt,\n│ skipping [module.app]\n╵\n")

	err := &util.ProcessExecutionError{
		Err:    errors.New("exit status 1"),
		Output: util.CmdOutput{Stderr: stderr},
	}

	assert.Equal(
		t,
		"Error: no file exists at ./missing_file.txt, skipping [module.app] exit status 1",
		errorconfig.ExtractErrorMessage(err),
	)
}

func TestErrorCleanPattern_PreservesCharacters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "preserves hyphens in flags",
			input:    "-lock-timeout=120m",
			expected: "-lock-timeout=120m",
		},
		{
			name:     "preserves equals signs",
			input:    "-input=false",
			expected: "-input=false",
		},
		{
			name:     "preserves underscores",
			input:    "ssh_exchange_identification",
			expected: "ssh_exchange_identification",
		},
		{
			name:     "preserves all printable ASCII punctuation",
			input:    "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~",
			expected: "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~",
		},
		{
			name:     "preserves letters and digits in any script",
			input:    "café ファイル ٣",
			expected: "café ファイル ٣",
		},
		{
			name:     "strips control chars",
			input:    "error\x00here",
			expected: "error here",
		},
		{
			name:     "strips box-drawing chars",
			input:    "╷\n│ Error: failed\n╵",
			expected: "  Error: failed ",
		},
		{
			name:     "preserves alphanumeric and standard punctuation",
			input:    `Failed to execute "tofu plan" in /some/path`,
			expected: `Failed to execute "tofu plan" in /some/path`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := errorconfig.ErrorCleanPattern.ReplaceAllString(tt.input, " ")
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestMatchesAnyRegexpPattern(t *testing.T) {
	t.Parallel()

	safe := &errorconfig.Pattern{Pattern: regexp.MustCompile(`(?s).*safe to ignore.*`)}
	critical := &errorconfig.Pattern{Pattern: regexp.MustCompile(`(?s).*critical.*`), Negative: true}

	tests := []struct {
		name     string
		input    string
		patterns []*errorconfig.Pattern
		expected bool
	}{
		{
			name:     "negative pattern listed before the positive one",
			input:    "safe to ignore, but critical",
			patterns: []*errorconfig.Pattern{critical, safe},
			expected: false,
		},
		{
			name:     "negative pattern listed after the positive one",
			input:    "safe to ignore, but critical",
			patterns: []*errorconfig.Pattern{safe, critical},
			expected: false,
		},
		{
			name:     "only the negative pattern matches",
			input:    "critical",
			patterns: []*errorconfig.Pattern{safe, critical},
			expected: false,
		},
		{
			name:     "only the positive pattern matches",
			input:    "safe to ignore",
			patterns: []*errorconfig.Pattern{safe, critical},
			expected: true,
		},
		{
			name:     "no pattern matches",
			input:    "no match here",
			patterns: []*errorconfig.Pattern{safe, critical},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.expected, errorconfig.MatchesAnyRegexpPattern(tt.input, tt.patterns))
		})
	}
}

func TestAttemptErrorRecoveryHonorsNegativePatterns(t *testing.T) {
	t.Parallel()

	safe := &errorconfig.Pattern{Pattern: regexp.MustCompile(`(?s).*safe to ignore.*`)}
	transient := &errorconfig.Pattern{Pattern: regexp.MustCompile(`(?s).*transient.*`)}
	critical := &errorconfig.Pattern{Pattern: regexp.MustCompile(`(?s).*critical.*`), Negative: true}
	retryCritical := &errorconfig.Pattern{Pattern: regexp.MustCompile(`(?s).*critical.*`)}

	tests := []struct {
		err          error
		config       *errorconfig.Config
		name         string
		expectIgnore bool
		expectRetry  bool
	}{
		{
			name: "negative pattern blocks the ignore rule",
			err:  errors.New("safe to ignore, but critical"),
			config: &errorconfig.Config{
				Ignore: []*errorconfig.IgnoreConfig{
					{
						Name:            "known_safe_errors",
						IgnorableErrors: []*errorconfig.Pattern{safe, critical},
					},
				},
			},
		},
		{
			name: "ignore rule applies when no negative pattern matches",
			err:  errors.New("safe to ignore"),
			config: &errorconfig.Config{
				Ignore: []*errorconfig.IgnoreConfig{
					{
						Name:            "known_safe_errors",
						IgnorableErrors: []*errorconfig.Pattern{safe, critical},
					},
				},
			},
			expectIgnore: true,
		},
		{
			name: "negative pattern blocks the retry rule",
			err:  errors.New("transient, but critical"),
			config: &errorconfig.Config{
				Retry: []*errorconfig.RetryConfig{
					{
						Name:            "transient_errors",
						RetryableErrors: []*errorconfig.Pattern{transient, critical},
						MaxAttempts:     3,
					},
				},
			},
		},
		{
			name: "retry rule applies when no negative pattern matches",
			err:  errors.New("transient"),
			config: &errorconfig.Config{
				Retry: []*errorconfig.RetryConfig{
					{
						Name:            "transient_errors",
						RetryableErrors: []*errorconfig.Pattern{transient, critical},
						MaxAttempts:     3,
					},
				},
			},
			expectRetry: true,
		},
		{
			name: "negative pattern applies only to the block it is written in",
			err:  errors.New("safe to ignore, but critical"),
			config: &errorconfig.Config{
				Ignore: []*errorconfig.IgnoreConfig{
					{
						Name:            "known_safe_errors",
						IgnorableErrors: []*errorconfig.Pattern{safe, critical},
					},
				},
				Retry: []*errorconfig.RetryConfig{
					{
						Name:            "critical_errors",
						RetryableErrors: []*errorconfig.Pattern{retryCritical},
						MaxAttempts:     3,
					},
				},
			},
			expectRetry: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			action, err := tt.config.AttemptErrorRecovery(logger.CreateLogger(), tt.err, 1)
			require.NoError(t, err)

			if !tt.expectIgnore && !tt.expectRetry {
				assert.Nil(t, action)

				return
			}

			require.NotNil(t, action)
			assert.Equal(t, tt.expectIgnore, action.ShouldIgnore)
			assert.Equal(t, tt.expectRetry, action.ShouldRetry)
		})
	}
}

func TestAttemptErrorRecoveryNilError(t *testing.T) {
	t.Parallel()

	cfg := &errorconfig.Config{
		Retry: []*errorconfig.RetryConfig{
			{
				Name:            "all",
				RetryableErrors: []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`.*`)}},
				MaxAttempts:     3,
			},
		},
	}

	action, err := cfg.AttemptErrorRecovery(logger.CreateLogger(), nil, 1)
	require.NoError(t, err)
	assert.Nil(t, action)
}

func TestAttemptErrorRecoveryPopulatesAction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		config *errorconfig.Config
		want   *errorconfig.Action
		name   string
	}{
		{
			name: "ignore block",
			config: &errorconfig.Config{
				Ignore: []*errorconfig.IgnoreConfig{
					{
						Name:            "safe",
						Message:         "known flake",
						Signals:         map[string]any{"alert": false},
						IgnorableErrors: []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`.*transient.*`)}},
					},
				},
			},
			want: &errorconfig.Action{
				IgnoreBlockName: "safe",
				IgnoreMessage:   "known flake",
				IgnoreSignals:   map[string]any{"alert": false},
				ShouldIgnore:    true,
			},
		},
		{
			name: "retry block",
			config: &errorconfig.Config{
				Retry: []*errorconfig.RetryConfig{
					{
						Name:             "transient",
						RetryableErrors:  []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`.*transient.*`)}},
						MaxAttempts:      5,
						SleepIntervalSec: 7,
					},
				},
			},
			want: &errorconfig.Action{
				RetryBlockName: "transient",
				RetryAttempts:  5,
				RetrySleepSecs: 7,
				ShouldRetry:    true,
			},
		},
		{
			name: "ignore block when a retry block also matches",
			config: &errorconfig.Config{
				Ignore: []*errorconfig.IgnoreConfig{
					{
						Name:            "safe",
						Message:         "known flake",
						IgnorableErrors: []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`transient`)}},
					},
				},
				Retry: []*errorconfig.RetryConfig{
					{
						Name:            "transient",
						RetryableErrors: []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`transient`)}},
						MaxAttempts:     5,
					},
				},
			},
			want: &errorconfig.Action{
				IgnoreBlockName: "safe",
				IgnoreMessage:   "known flake",
				IgnoreSignals:   map[string]any{},
				ShouldIgnore:    true,
			},
		},
		{
			name: "first of two matching ignore blocks",
			config: &errorconfig.Config{
				Ignore: []*errorconfig.IgnoreConfig{
					{
						Name:            "specific",
						Message:         "known flake",
						Signals:         map[string]any{"alert": false},
						IgnorableErrors: []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`transient`)}},
					},
					{
						Name:            "catch_all",
						Message:         "unknown failure",
						Signals:         map[string]any{"alert": true},
						IgnorableErrors: []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`.*`)}},
					},
				},
			},
			want: &errorconfig.Action{
				IgnoreBlockName: "specific",
				IgnoreMessage:   "known flake",
				IgnoreSignals:   map[string]any{"alert": false},
				ShouldIgnore:    true,
			},
		},
		{
			name: "first of two matching retry blocks",
			config: &errorconfig.Config{
				Retry: []*errorconfig.RetryConfig{
					{
						Name:             "specific",
						RetryableErrors:  []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`transient`)}},
						MaxAttempts:      5,
						SleepIntervalSec: 7,
					},
					{
						Name:             "catch_all",
						RetryableErrors:  []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`.*`)}},
						MaxAttempts:      2,
						SleepIntervalSec: 30,
					},
				},
			},
			want: &errorconfig.Action{
				RetryBlockName: "specific",
				RetryAttempts:  5,
				RetrySleepSecs: 7,
				ShouldRetry:    true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			action, err := tt.config.AttemptErrorRecovery(logger.CreateLogger(), errors.New("transient"), 1)
			require.NoError(t, err)
			assert.Equal(t, tt.want, action)
		})
	}
}

func TestAttemptErrorRecoveryMaxAttemptsReached(t *testing.T) {
	t.Parallel()

	origErr := errors.New("transient")
	cfg := &errorconfig.Config{
		Retry: []*errorconfig.RetryConfig{
			{
				Name:            "transient",
				RetryableErrors: []*errorconfig.Pattern{{Pattern: regexp.MustCompile(`.*transient.*`)}},
				MaxAttempts:     3,
			},
		},
	}

	action, err := cfg.AttemptErrorRecovery(logger.CreateLogger(), origErr, 3)
	assert.Nil(t, action)

	maxErr, ok := errors.AsType[*errorconfig.MaxAttemptsReachedError](err)
	require.True(t, ok, "expected MaxAttemptsReachedError, got %v", err)
	assert.Equal(t, 3, maxErr.MaxRetries)
	require.ErrorIs(t, maxErr.Err, origErr)
	assert.Equal(t, "max retry attempts (3) reached for error: transient", err.Error())
}

func TestAttemptErrorRecoveryRetriesDefaultSSHExchangeIdentificationError(t *testing.T) {
	t.Parallel()

	patterns := make([]*errorconfig.Pattern, 0, len(retry.DefaultRetryableRegexps))
	for _, re := range retry.DefaultRetryableRegexps {
		patterns = append(patterns, &errorconfig.Pattern{Pattern: re})
	}

	cfg := &errorconfig.Config{
		Retry: []*errorconfig.RetryConfig{
			{
				Name:            "default",
				RetryableErrors: patterns,
				MaxAttempts:     retry.DefaultMaxAttempts,
			},
		},
	}

	var stderr bytes.Buffer
	stderr.WriteString("Error: ssh_exchange_identification: Connection closed by remote host")

	err := &util.ProcessExecutionError{
		Err:    errors.New("exit status 1"),
		Output: util.CmdOutput{Stderr: stderr},
	}

	action, recoveryErr := cfg.AttemptErrorRecovery(logger.CreateLogger(), err, 1)
	require.NoError(t, recoveryErr)
	require.NotNil(t, action)
	assert.True(t, action.ShouldRetry)
	assert.Equal(t, "default", action.RetryBlockName)
}
