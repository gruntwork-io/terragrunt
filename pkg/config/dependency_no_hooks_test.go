package config_test

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	noHooksBeforeCmd = "before-hook"
	noHooksAfterCmd  = "after-hook"
	noHooksErrorCmd  = "error-hook"
)

const noHooksProducerConfig = `terraform {
  before_hook "before" {
    commands = ["output"]
    execute  = ["before-hook"]
  }

  after_hook "after" {
    commands     = ["output"]
    execute      = ["after-hook"]
    run_on_error = true
  }

  error_hook "error" {
    commands  = ["output"]
    execute   = ["error-hook"]
    on_errors = [".*"]
  }
}
`

const noHooksConsumerConfig = `dependency "producer" {
  config_path = "../producer"
}

inputs = {
  result = dependency.producer.outputs.producer_value
}
`

func TestDependencyOutputRunHonorsNoHooks(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		wantHooks []string
		noHooks   bool
		wantErr   bool
	}{
		{
			name:      "hooks enabled",
			wantHooks: []string{noHooksBeforeCmd, noHooksAfterCmd, noHooksErrorCmd},
			wantErr:   true,
		},
		{
			name:    "no hooks",
			noHooks: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			recorder := &hookExecRecorder{}
			v := venv.MemVenv().WithExec(recorder.exec())

			producerPath := venvtest.Root("/repo/producer/terragrunt.hcl")
			producerModulePath := venvtest.Root("/repo/producer/main.tf")
			consumerPath := venvtest.Root("/repo/consumer/terragrunt.hcl")

			for path, body := range map[string]string{
				producerPath:       noHooksProducerConfig,
				producerModulePath: "",
				consumerPath:       noHooksConsumerConfig,
			} {
				require.NoError(t, v.FS.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, vfs.WriteFile(v.FS, path, []byte(body), 0o600))
			}

			ctx, pctx := newTestParsingContext(t, consumerPath)
			pctx.OriginalTerragruntConfigPath = consumerPath
			pctx.NoHooks = tc.noHooks

			s := new(config.Store)

			cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, consumerPath)

			assert.Equal(t, tc.wantHooks, recorder.hooksRun())

			if tc.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, "from-output", cfg.Inputs["result"])
		})
	}
}

// hookExecRecorder answers tofu output calls and records which hook commands ran.
// The before hook exits non-zero, so a run that executes it fails.
type hookExecRecorder struct {
	hooks []string
	mu    sync.Mutex
}

func (r *hookExecRecorder) exec() vexec.Exec {
	return vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
		switch inv.Name {
		case noHooksBeforeCmd, noHooksAfterCmd, noHooksErrorCmd:
			r.mu.Lock()
			r.hooks = append(r.hooks, inv.Name)
			r.mu.Unlock()

			if inv.Name == noHooksBeforeCmd {
				return vexec.Result{ExitCode: 1}
			}

			return vexec.Result{}
		}

		if slices.Contains(inv.Args, "output") {
			return vexec.Result{Stdout: terraformOutput("from-output")}
		}

		return vexec.Result{}
	})
}

func (r *hookExecRecorder) hooksRun() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.hooks)
}
