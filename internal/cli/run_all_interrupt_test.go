package cli_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/os/signal"
	"github.com/gruntwork-io/terragrunt/internal/runner"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var interruptedRunRoot = venvtest.Root("/interrupted")

// TestInterruptedRunAll pins that a signal during `run --all` ends in an error unless every unit still succeeded.
func TestInterruptedRunAll(t *testing.T) {
	t.Parallel()

	const (
		app = "app/terragrunt.hcl"
		dns = "dns/terragrunt.hcl"
	)

	appThenDNS := map[string]string{
		app:           "",
		"app/main.tf": "",
		dns:           "dependencies {\n  paths = [\"../app\"]\n}\n",
		"dns/main.tf": "",
	}

	testCases := []struct {
		files       map[string]string
		applyResult func(ctx context.Context) vexec.Result
		assertErr   func(t *testing.T, err error)
		name        string
	}{
		{
			name:        "unit in flight fails",
			files:       appThenDNS,
			applyResult: func(context.Context) vexec.Result { return vexec.Result{ExitCode: 1} },
			assertErr: func(t *testing.T, err error) {
				t.Helper()

				var earlyExit runner.UnitEarlyExitError

				require.ErrorAs(t, err, &earlyExit)
				assert.Equal(t, filepath.Join(interruptedRunRoot, "dns"), earlyExit.UnitPath)
			},
		},
		{
			name:        "unit in flight is canceled",
			files:       appThenDNS,
			applyResult: func(ctx context.Context) vexec.Result { return vexec.Result{Err: ctx.Err()} },
			assertErr: func(t *testing.T, err error) {
				t.Helper()

				require.ErrorIs(t, err, context.Canceled)
				require.ErrorAs(t, err, new(runner.RunInterruptedError))
			},
		},
		{
			name:        "unit in flight succeeds and another is left",
			files:       appThenDNS,
			applyResult: func(context.Context) vexec.Result { return vexec.Result{} },
			assertErr: func(t *testing.T, err error) {
				t.Helper()

				require.ErrorAs(t, err, new(runner.RunInterruptedError))
			},
		},
		{
			name:        "last unit succeeds",
			files:       map[string]string{app: "", "app/main.tf": ""},
			applyResult: func(context.Context) vexec.Result { return vexec.Result{} },
			assertErr: func(t *testing.T, err error) {
				t.Helper()

				require.NoError(t, err)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				interrupt    signal.NotifyFunc
				registerOnce sync.Once
			)

			v := venv.MemVenv().
				WithFS(venvtest.NewFS(t, interruptedRunRoot, tc.files)).
				WithSignals(func(_ context.Context, notify signal.NotifyFunc, _ ...os.Signal) {
					// The app registers first, every command it starts registers again.
					registerOnce.Do(func() { interrupt = notify })
				}).
				WithHandler(func(ctx context.Context, inv vexec.Invocation) vexec.Result {
					if !slices.Contains(inv.Args, "apply") {
						return vexec.Result{Stdout: []byte("OpenTofu v1.10.0\n")}
					}

					interrupt(os.Interrupt)
					<-ctx.Done()

					return tc.applyResult(ctx)
				})

			_, err := runCLI(t, v,
				"run", "--all", "--non-interactive", "--working-dir", interruptedRunRoot, "--", "apply")

			tc.assertErr(t, err)
		})
	}
}
