// Package errorconfig defines types for structured error handling configuration.
package errorconfig

import (
	"fmt"
	"maps"
	"regexp"
	"strings"

	"errors"

	"github.com/gruntwork-io/terragrunt/internal/errfmt"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// ErrorCleanPattern matches the runs of characters that [ExtractErrorMessage] replaces with a space: anything other
// than printable ASCII characters, letters, and digits in any script. It removes control characters and the box-drawing
// characters OpenTofu draws beside each line of a diagnostic, so a pattern can match a message that OpenTofu wrapped
// across lines.
var ErrorCleanPattern = regexp.MustCompile(`[^\x20-\x7E\p{L}\p{N}]+`)

// Config is the extracted errors handling configuration.
type Config struct {
	Retry  []*RetryConfig
	Ignore []*IgnoreConfig
}

// RetryConfig represents the configuration for retrying specific errors.
type RetryConfig struct {
	Name             string
	RetryableErrors  []*Pattern
	MaxAttempts      int
	SleepIntervalSec int
}

// IgnoreConfig represents the configuration for ignoring specific errors.
type IgnoreConfig struct {
	Signals         map[string]any
	Name            string
	Message         string
	IgnorableErrors []*Pattern
}

// Pattern represents a regex pattern for matching errors, with optional negation.
type Pattern struct {
	Pattern  *regexp.Regexp `clone:"shadowcopy"`
	Negative bool
}

// Action represents the action to take when an error occurs.
type Action struct {
	IgnoreSignals   map[string]any
	IgnoreBlockName string
	RetryBlockName  string
	IgnoreMessage   string
	RetryAttempts   int
	RetrySleepSecs  int
	ShouldIgnore    bool
	ShouldRetry     bool
}

// MaxAttemptsReachedError is returned when the maximum number of retry attempts is reached.
type MaxAttemptsReachedError struct {
	Err        error
	MaxRetries int
}

func (e *MaxAttemptsReachedError) Error() string {
	return fmt.Sprintf("max retry attempts (%d) reached for error: %s", e.MaxRetries, errfmt.Format(e.Err))
}

// AttemptErrorRecovery attempts to recover from an error by checking the ignore blocks, then the retry blocks. The
// first block that matches decides the action.
func (c *Config) AttemptErrorRecovery(
	l log.Logger,
	err error,
	currentAttempt int,
) (*Action, error) {
	if err == nil {
		return nil, nil
	}

	errStr := ExtractErrorMessage(err)
	action := &Action{}

	l.Debugf("Attempting error recovery for error: %s", errStr)

	// First check ignore rules
	for _, ignoreBlock := range c.Ignore {
		isIgnorable := MatchesAnyRegexpPattern(errStr, ignoreBlock.IgnorableErrors)
		if !isIgnorable {
			continue
		}

		action.IgnoreBlockName = ignoreBlock.Name
		action.ShouldIgnore = true
		action.IgnoreMessage = ignoreBlock.Message
		action.IgnoreSignals = make(map[string]any)

		// Convert cty.Value map to regular map
		maps.Copy(action.IgnoreSignals, ignoreBlock.Signals)

		return action, nil
	}

	// Then check retry rules
	for _, retryBlock := range c.Retry {
		isRetryable := MatchesAnyRegexpPattern(errStr, retryBlock.RetryableErrors)
		if !isRetryable {
			continue
		}

		if currentAttempt >= retryBlock.MaxAttempts {
			return nil, &MaxAttemptsReachedError{
				MaxRetries: retryBlock.MaxAttempts,
				Err:        err,
			}
		}

		action.RetryBlockName = retryBlock.Name
		action.ShouldRetry = true
		action.RetryAttempts = retryBlock.MaxAttempts
		action.RetrySleepSecs = retryBlock.SleepIntervalSec

		return action, nil
	}

	// We encountered no error while attempting error recovery, even though the underlying error
	// is still present. Recovery did not error, the original error will be handled externally.
	return nil, nil
}

// ExtractErrorMessage extracts and cleans the error message for pattern matching.
func ExtractErrorMessage(err error) string {
	var errText string

	// For ProcessExecutionError, match only against stderr and the underlying error,
	// not the full command string with flags.
	if processErr, ok := errors.AsType[*util.ProcessExecutionError](err); ok {
		errText = processErr.Output.Stderr.String() + "\n" + processErr.Err.Error()
	} else {
		errText = errfmt.Format(err)
	}

	multilineText := log.RemoveAllASCISeq(errText)
	errorText := ErrorCleanPattern.ReplaceAllString(multilineText, " ")

	return strings.Join(strings.Fields(errorText), " ")
}

// MatchesAnyRegexpPattern reports whether the input matches at least one positive pattern and no
// negative pattern, whatever order the patterns are listed in.
func MatchesAnyRegexpPattern(input string, patterns []*Pattern) bool {
	matched := false

	for _, pattern := range patterns {
		if !pattern.Pattern.MatchString(input) {
			continue
		}

		if pattern.Negative {
			return false
		}

		matched = true
	}

	return matched
}
