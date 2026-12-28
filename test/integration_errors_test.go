package test_test

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testSimpleErrors          = "fixtures/errors/default"
	testIgnoreErrors          = "fixtures/errors/ignore"
	testIgnoreSignalErrors    = "fixtures/errors/ignore-signal"
	testRunAllIgnoreErrors    = "fixtures/errors/run-all-ignore"
	testRetryErrors           = "fixtures/errors/retry"
	testRetryFailErrors       = "fixtures/errors/retry-fail"
	testRunAllErrors          = "fixtures/errors/run-all"
	testNegativePatternErrors = "fixtures/errors/ignore-negative-pattern"
	testMultiLineErrors       = "fixtures/errors/multi-line"
	testGetDefaultErrors      = "fixtures/errors/get-default-errors"
	testNoAutoRetry           = "fixtures/errors/no-auto-retry"
)

// errorsBlockStubSucceedsOnApply is the apply on which app2 first succeeds.
const errorsBlockStubSucceedsOnApply = 3

const errorsBlockUnitConfig = `
include "common" {
  path = find_in_parent_folders("common.hcl")
}
`

// TestRunAllErrorsBlockFollowsFeatureFlag pins that a feature flag turns an errors block's ignore and retry rules on
// and off in a run --all. With the flag on, app1's failure is ignored and app2 is retried until its apply succeeds. With
// --feature turning it off, both units fail the run on their first apply.
func TestRunAllErrorsBlockFollowsFeatureFlag(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		wantApplies map[string]int
		name        string
		flag        string
		wantErr     bool
	}{
		{
			name:        "flag on ignores and retries",
			wantApplies: map[string]int{"app1": 1, "app2": errorsBlockStubSucceedsOnApply},
		},
		{
			name:        "flag off fails the run",
			flag:        " --feature unstable=false",
			wantApplies: map[string]int{"app1": 1, "app2": 1},
			wantErr:     true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := venvtest.Root("/errors-run-all")
			stub := &errorsBlockStub{root: root, applies: map[string]int{}}

			v := venv.MemVenv().
				WithFS(venvtest.NewFS(t, root, map[string]string{
					"common.hcl": `
feature "unstable" {
  default = true
}

errors {
  ignore "example1" {
    ignorable_errors = feature.unstable.value ? [".*example1.*"] : []
  }

  retry "script_errors" {
    retryable_errors   = feature.unstable.value ? [".*Script error.*"] : []
    max_attempts       = 3
    sleep_interval_sec = 0
  }
}
`,
					filepath.Join("app1", "terragrunt.hcl"): errorsBlockUnitConfig,
					filepath.Join("app1", "main.tf"):        "",
					filepath.Join("app2", "terragrunt.hcl"): errorsBlockUnitConfig,
					filepath.Join("app2", "main.tf"):        "",
				})).
				WithExec(vexec.NewMemExec(stub.handler(), vexec.WithLookPath(reportStubLookPath)))

			_, _, err := helpers.RunTerragruntCommandWithOutputWithVenv(
				t,
				v,
				"terragrunt run --all --non-interactive --working-dir "+root+tc.flag+" -- apply -auto-approve",
			)

			switch {
			case tc.wantErr:
				var processErr *util.ProcessExecutionError

				require.ErrorAs(t, err, &processErr)
				assert.Contains(t, processErr.Args, tf.CommandNameApply)
			default:
				require.NoError(t, err)
			}

			assert.Equal(t, tc.wantApplies, stub.applyCounts())
			assert.Empty(t, stub.unexpectedCommands(), "the run must only spawn the commands the stub models")
		})
	}
}

// errorsBlockStub stands in for OpenTofu and git and counts applies by unit. Every apply in app1 fails with an error
// naming example1, and every apply in app2 before [errorsBlockStubSucceedsOnApply] fails with a script error.
type errorsBlockStub struct {
	applies    map[string]int
	root       string
	unexpected []string
	mu         sync.Mutex
}

func (s *errorsBlockStub) handler() vexec.Handler {
	return func(_ context.Context, inv vexec.Invocation) vexec.Result {
		name := filepath.Base(inv.Name)
		isTofu := name == "tofu" || name == "terraform"

		switch {
		case isTofu && slices.ContainsFunc(inv.Args, isReportVersionArg):
			return vexec.Result{Stdout: []byte("OpenTofu v1.10.0\non linux_amd64\n")}
		case isTofu && slices.Contains(inv.Args, tf.CommandNameInit):
			return vexec.Result{}
		case isTofu && slices.Contains(inv.Args, tf.CommandNameApply):
			if unit, ok := s.unitOf(inv.Dir); ok {
				return s.apply(unit)
			}
		case name == "git" && slices.Contains(inv.Args, "--show-toplevel"):
			return vexec.Result{Stdout: []byte(s.root + "\n")}
		}

		command := name + " " + strings.Join(inv.Args, " ")

		s.mu.Lock()
		s.unexpected = append(s.unexpected, command)
		s.mu.Unlock()

		return vexec.Result{ExitCode: 1, Stderr: []byte("unexpected subprocess: " + command + "\n")}
	}
}

// unitOf names the unit an apply ran for. Terragrunt runs OpenTofu in a copy of the unit under the unit's
// .terragrunt-cache, so the unit is the first directory of dir below the root. It reports false for any other dir.
func (s *errorsBlockStub) unitOf(dir string) (string, bool) {
	rel, err := filepath.Rel(s.root, dir)
	if err != nil {
		return "", false
	}

	unit, _, _ := strings.Cut(filepath.ToSlash(rel), "/")

	return unit, unit == "app1" || unit == "app2"
}

func (s *errorsBlockStub) apply(unit string) vexec.Result {
	s.mu.Lock()
	s.applies[unit]++
	attempt := s.applies[unit]
	s.mu.Unlock()

	switch {
	case unit == "app1":
		return vexec.Result{ExitCode: 1, Stderr: []byte("Generating example1 error\n")}
	case unit == "app2" && attempt < errorsBlockStubSucceedsOnApply:
		return vexec.Result{ExitCode: 1, Stderr: []byte("Script error: attempt failed\n")}
	}

	return vexec.Result{}
}

func (s *errorsBlockStub) applyCounts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return maps.Clone(s.applies)
}

func (s *errorsBlockStub) unexpectedCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.unexpected)
}
