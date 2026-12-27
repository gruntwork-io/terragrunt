package runner

import (
	"errors"
	"fmt"

	"github.com/gruntwork-io/terragrunt/internal/queue"
)

// ErrRunnerNotSet is returned when a [Controller] is run without a [UnitRunnerFunc].
var ErrRunnerNotSet = errors.New("runner pool controller: runner is not set, cannot run")

// RunInterruptedError reports a run that was canceled before every unit succeeded.
type RunInterruptedError struct {
	Err error // The errors of the units that failed or never ran
}

func (e RunInterruptedError) Error() string {
	return fmt.Sprintf("The run was interrupted before all units succeeded:\n%v", e.Err)
}

func (e RunInterruptedError) Unwrap() error {
	return e.Err
}

// NewRunInterruptedError creates a new RunInterruptedError.
func NewRunInterruptedError(err error) error {
	return RunInterruptedError{Err: err}
}

// UnitNotStartedError reports a unit that never ran because the run was interrupted.
type UnitNotStartedError struct {
	UnitPath string
}

func (e UnitNotStartedError) Error() string {
	return fmt.Sprintf("Unit '%s' did not run because the run was interrupted", e.UnitPath)
}

// NewUnitNotStartedError creates a new UnitNotStartedError.
func NewUnitNotStartedError(unitPath string) error {
	return UnitNotStartedError{UnitPath: unitPath}
}

// UnitEarlyExitError reports a unit that never ran because a dependency failed.
type UnitEarlyExitError struct {
	UnitPath         string
	FailedDependency string // The dependency that caused the early exit (optional)
}

func (e UnitEarlyExitError) Error() string {
	if e.FailedDependency != "" {
		return fmt.Sprintf("Unit '%s' did not run due to a failure in '%s'",
			e.UnitPath, e.FailedDependency)
	}

	return fmt.Sprintf("Unit '%s' did not run due to an earlier failure", e.UnitPath)
}

// NewUnitEarlyExitError creates a new UnitEarlyExitError.
func NewUnitEarlyExitError(unitPath, failedDep string) error {
	return UnitEarlyExitError{
		UnitPath:         unitPath,
		FailedDependency: failedDep,
	}
}

// UnitNotDiscoveredError reports a queue entry with no matching discovered unit.
type UnitNotDiscoveredError struct {
	UnitPath string
}

func (e UnitNotDiscoveredError) Error() string {
	return fmt.Sprintf("unit for path %s not found in discovered units", e.UnitPath)
}

// NewUnitNotDiscoveredError creates a new UnitNotDiscoveredError.
func NewUnitNotDiscoveredError(unitPath string) error {
	return UnitNotDiscoveredError{UnitPath: unitPath}
}

// UnitNotParsedError reports a unit that reached the runner without the configuration discovery parses for every
// unit. This indicates a bug in Terragrunt.
type UnitNotParsedError struct {
	UnitPath string
}

func (e UnitNotParsedError) Error() string {
	return fmt.Sprintf(
		"Unit at path '%s' reached the runner without a parsed configuration. "+
			"This is a bug in Terragrunt. "+
			"Please open a bug report at https://github.com/gruntwork-io/terragrunt/issues "+
			"with details about how you encountered this error.",
		e.UnitPath,
	)
}

// NewUnitNotParsedError creates a new UnitNotParsedError.
func NewUnitNotParsedError(unitPath string) error {
	return UnitNotParsedError{UnitPath: unitPath}
}

// UnitFailedError reports a unit that failed during execution.
type UnitFailedError struct {
	UnitPath string
}

func (e UnitFailedError) Error() string {
	return fmt.Sprintf("Unit '%s' encountered an error during its run", e.UnitPath)
}

// NewUnitFailedError creates a new UnitFailedError.
func NewUnitFailedError(unitPath string) error {
	return UnitFailedError{UnitPath: unitPath}
}

// findFailedDependency finds the first failed dependency for a given entry.
func findFailedDependency(entry *queue.Entry) string {
	for _, dep := range entry.Dependencies() {
		if dep.Status == queue.StatusFailed {
			return dep.Component.Path()
		}
	}

	return ""
}
