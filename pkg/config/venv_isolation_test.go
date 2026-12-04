package config_test

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/runner/run/creds"
	"github.com/gruntwork-io/terragrunt/internal/runner/run/creds/providers/externalcmd"
	"github.com/gruntwork-io/terragrunt/internal/shell"
	"github.com/gruntwork-io/terragrunt/internal/telemetry"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

const (
	isolationAuthCmd = "auth-cmd"
	isolationEchoCmd = "echoer"
)

func TestRunCommandTraceParentLeavesCallerEnvWithRacing(t *testing.T) {
	t.Parallel()

	recorder := &isolationExecRecorder{}
	v := venv.MemVenv().
		WithEnv(map[string]string{"CALLER": "value"}).
		WithExec(recorder.exec())
	want := maps.Clone(v.Env)

	ctx, pctx := newTestParsingContext(t, venvtest.Root("/repo/unit/terragrunt.hcl"))
	ctx = contextWithTraceParent(config.WithCaches(ctx))
	l := logger.CreateLogger()

	const calls = 8

	group, groupCtx := errgroup.WithContext(ctx)

	for i := range calls {
		group.Go(func() error {
			_, err := config.RunCommand(
				groupCtx,
				l,
				v,
				pctx.Clone(),
				[]string{"--terragrunt-no-cache", isolationEchoCmd, strconv.Itoa(i)},
			)

			return err
		})
	}

	require.NoError(t, group.Wait())

	assert.Equal(t, want, v.Env)
	assert.Equal(t, calls, recorder.countWithEnv(telemetry.TraceParentEnv))
}

func TestDependencyOutputAuthAndExtraArgsEnvLeaveCallerEnv(t *testing.T) {
	t.Parallel()

	recorder := &isolationExecRecorder{}
	ctx, pctx, v, configPath := prepareIsolationFixture(t, recorder, 1)
	want := maps.Clone(v.Env)

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)
	require.NoError(t, err)
	assert.Equal(t, "from-native-output", cfg.Inputs["result0"])

	assert.Equal(t, want, v.Env)

	outputs := recorder.outputEnvs()
	require.NotEmpty(t, outputs)

	for _, env := range outputs {
		assert.Contains(t, env, "AUTH_TOKEN=from-auth")
		assert.Contains(t, env, "OUTPUT_ONLY=1")
	}
}

func TestDependencyOutputsWithRunCmdLeaveCallerEnvWithRacing(t *testing.T) {
	t.Parallel()

	const producers = 4

	recorder := &isolationExecRecorder{}
	ctx, pctx, v, configPath := prepareIsolationFixture(t, recorder, producers)
	ctx = contextWithTraceParent(ctx)
	want := maps.Clone(v.Env)

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)
	require.NoError(t, err)

	for i := range producers {
		assert.Equal(t, "from-native-output", cfg.Inputs["result"+strconv.Itoa(i)])
	}

	assert.Equal(t, want, v.Env)
	assert.Positive(t, recorder.countWithEnv(telemetry.TraceParentEnv))
}

// TestDependencyOutputDropsCallerAuthProviderEnv pins that a dependency's output read, and the auth
// provider command run for it, see only the dependency's own auth provider values, not the caller's.
func TestDependencyOutputDropsCallerAuthProviderEnv(t *testing.T) {
	t.Parallel()

	recorder := &isolationExecRecorder{perUnitAuth: true}
	ctx, pctx, v, configPath := prepareIsolationFixture(t, recorder, 1)
	v.Env["SHARED"] = "from-caller-env"
	l := logger.CreateLogger()

	_, err := creds.ObtainCredsForParsing(
		ctx,
		l,
		v,
		pctx.AuthProviderCmd,
		shell.NewShellOptions(v.Env).WithWorkingDir(pctx.WorkingDir),
	)
	require.NoError(t, err)
	require.Equal(t, "only-for-consumer", v.Env["SECRET_CONSUMER"])
	require.Equal(t, "auth-consumer", v.Env["SHARED"])

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, l, v, pctx, configPath)
	require.NoError(t, err)
	assert.Equal(t, "from-native-output", cfg.Inputs["result0"])

	auths := recorder.authEnvs("producer0")
	require.NotEmpty(t, auths)

	for _, env := range auths {
		assert.NotContains(t, env, "SECRET_CONSUMER=only-for-consumer")
		assert.Contains(t, env, "SHARED=from-caller-env")
	}

	outputs := recorder.outputEnvs()
	require.NotEmpty(t, outputs)

	for _, env := range outputs {
		assert.Contains(t, env, "SECRET_PRODUCER0=only-for-producer0")
		assert.Contains(t, env, "SHARED=auth-producer0")
		assert.NotContains(t, env, "SECRET_CONSUMER=only-for-consumer")
	}
}

type isolationExecRecorder struct {
	auths   map[string][][]string
	envs    [][]string
	outputs [][]string
	mu      sync.Mutex

	// perUnitAuth makes the auth command return a variable named after the unit directory it runs in.
	perUnitAuth bool
}

func (r *isolationExecRecorder) exec() vexec.Exec {
	return vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
		r.mu.Lock()
		r.envs = append(r.envs, slices.Clone(inv.Env))

		if slices.Contains(inv.Args, "output") {
			r.outputs = append(r.outputs, slices.Clone(inv.Env))
		}

		unit := filepath.Base(inv.Dir)

		if inv.Name == isolationAuthCmd {
			if r.auths == nil {
				r.auths = map[string][][]string{}
			}

			r.auths[unit] = append(r.auths[unit], slices.Clone(inv.Env))
		}
		r.mu.Unlock()

		switch {
		case inv.Name == isolationAuthCmd && r.perUnitAuth:
			return vexec.Result{Stdout: fmt.Appendf(nil,
				`{"envs":{"SECRET_%s":"only-for-%s","SHARED":"auth-%s"}}`, strings.ToUpper(unit), unit, unit)}
		case inv.Name == isolationAuthCmd:
			return vexec.Result{Stdout: []byte(`{"envs":{"AUTH_TOKEN":"from-auth"}}`)}
		case inv.Name == isolationEchoCmd:
			return vexec.Result{Stdout: []byte(strings.Join(inv.Args, " ") + "\n")}
		case slices.Contains(inv.Args, "output"):
			return vexec.Result{Stdout: terraformOutput("from-native-output")}
		}

		return vexec.Result{}
	})
}

func (r *isolationExecRecorder) countWithEnv(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	count := 0

	for _, env := range r.envs {
		if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, key+"=") }) {
			count++
		}
	}

	return count
}

func (r *isolationExecRecorder) authEnvs(unit string) [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.auths[unit])
}

func (r *isolationExecRecorder) outputEnvs() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.outputs)
}

// prepareIsolationFixture writes a consumer with one dependency per producer.
// Each producer calls run_cmd, sets output env vars through extra_arguments,
// and uses an S3 backend the direct state reader rejects, so outputs come from
// a native output call after credentials are obtained.
func prepareIsolationFixture(
	t *testing.T,
	recorder *isolationExecRecorder,
	producers int,
) (context.Context, *config.ParsingContext, *venv.Venv, string) {
	t.Helper()

	consumerPath := venvtest.Root("/repo/consumer/terragrunt.hcl")

	v := venv.MemVenv().
		WithEnv(map[string]string{"CALLER": "value"}).
		WithExec(recorder.exec())

	require.NoError(t, v.FS.MkdirAll(filepath.Dir(consumerPath), 0o700))

	var (
		dependencies strings.Builder
		inputs       strings.Builder
	)

	for i := range producers {
		name := "producer" + strconv.Itoa(i)
		producerPath := venvtest.Root("/repo/" + name + "/terragrunt.hcl")

		require.NoError(t, v.FS.MkdirAll(filepath.Dir(producerPath), 0o700))

		producer := fmt.Sprintf(`locals {
  tag = run_cmd(%q, %q)
}

remote_state {
  backend = "s3"
  config = {
    bucket               = "state-bucket"
    key                  = "service.tfstate"
    region               = "us-east-1"
    workspace_key_prefix = "/workspaces"
  }
}

terraform {
  extra_arguments "output_env" {
    commands = ["output"]
    env_vars = {
      OUTPUT_ONLY = "1"
    }
  }
}
`, isolationEchoCmd, name)
		require.NoError(t, vfs.WriteFile(v.FS, producerPath, []byte(producer), 0o600))

		fmt.Fprintf(&dependencies, "dependency %q {\n  config_path = \"../%s\"\n}\n\n", name, name)
		fmt.Fprintf(&inputs, "  result%d = dependency.%s.outputs.producer_value\n", i, name)
	}

	consumer := fmt.Sprintf(`locals {
  tag = run_cmd(%q, "consumer")
}

%sinputs = {
%s}
`, isolationEchoCmd, dependencies.String(), inputs.String())
	require.NoError(t, vfs.WriteFile(v.FS, consumerPath, []byte(consumer), 0o600))

	ctx, pctx := newTestParsingContext(t, consumerPath)
	ctx = externalcmd.ContextWithResponseCache(config.WithCaches(ctx))
	pctx.OriginalTerragruntConfigPath = consumerPath
	pctx.AuthProviderCmd = isolationAuthCmd

	return ctx, pctx, v, consumerPath
}

func contextWithTraceParent(ctx context.Context) context.Context {
	return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{1},
		TraceFlags: trace.FlagsSampled,
	}))
}
