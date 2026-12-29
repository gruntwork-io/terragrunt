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

type isolationExecRecorder struct {
	envs    [][]string
	outputs [][]string
	mu      sync.Mutex
}

func (r *isolationExecRecorder) exec() vexec.Exec {
	return vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
		r.mu.Lock()
		r.envs = append(r.envs, slices.Clone(inv.Env))

		if slices.Contains(inv.Args, "output") {
			r.outputs = append(r.outputs, slices.Clone(inv.Env))
		}
		r.mu.Unlock()

		switch {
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

func TestDependencyOutputDoesNotLeakDependentAuthProviderEnv(t *testing.T) {
	t.Parallel()

	consumerPath := venvtest.Root("/repo/consumer/terragrunt.hcl")
	producerPath := venvtest.Root("/repo/producer/terragrunt.hcl")
	consumerDir := filepath.Dir(consumerPath)
	producerDir := filepath.Dir(producerPath)

	var (
		mu               sync.Mutex
		producerAuthEnvs [][]string
		outputEnvs       [][]string
	)

	exec := vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
		switch {
		case inv.Name == isolationAuthCmd:
			if filepath.Clean(inv.Dir) == filepath.Clean(consumerDir) {
				return vexec.Result{Stdout: []byte(`{"envs":{"AWS_ACCESS_KEY_ID":"consumer-key","CONSUMER_ONLY_VAR":"leaked"}}`)}
			}

			mu.Lock()
			producerAuthEnvs = append(producerAuthEnvs, slices.Clone(inv.Env))
			mu.Unlock()

			return vexec.Result{Stdout: []byte(`{"envs":{"PRODUCER_AUTH":"producer-val"}}`)}
		case slices.Contains(inv.Args, "output"):
			mu.Lock()
			outputEnvs = append(outputEnvs, slices.Clone(inv.Env))
			mu.Unlock()

			return vexec.Result{Stdout: terraformOutput("from-native-output")}
		}

		return vexec.Result{}
	})

	v := venv.MemVenv().
		WithEnv(map[string]string{
			"BASE_VAR":          "base",
			"AWS_ACCESS_KEY_ID": "base-key",
		}).
		WithExec(exec)

	require.NoError(t, v.FS.MkdirAll(consumerDir, 0o700))
	require.NoError(t, v.FS.MkdirAll(producerDir, 0o700))

	producerHCL := `remote_state {
  backend = "s3"
  config = {
    bucket               = "state-bucket"
    key                  = "service.tfstate"
    region               = "us-east-1"
    workspace_key_prefix = "/workspaces"
  }
}
`
	consumerHCL := `dependency "producer" {
  config_path = "../producer"
}

inputs = {
  result = dependency.producer.outputs.producer_value
}
`
	require.NoError(t, vfs.WriteFile(v.FS, producerPath, []byte(producerHCL), 0o600))
	require.NoError(t, vfs.WriteFile(v.FS, consumerPath, []byte(consumerHCL), 0o600))

	ctx, pctx := newTestParsingContext(t, consumerPath)
	ctx = externalcmd.ContextWithResponseCache(config.WithCaches(ctx))
	pctx.OriginalTerragruntConfigPath = consumerPath
	pctx.AuthProviderCmd = isolationAuthCmd

	l := logger.CreateLogger()
	_, err := creds.ObtainCredsForParsing(
		ctx,
		l,
		v,
		pctx.AuthProviderCmd,
		shell.NewShellOptions(maps.Clone(v.Env)).WithWorkingDir(consumerDir),
	)
	require.NoError(t, err)
	require.Equal(t, "consumer-key", v.Env["AWS_ACCESS_KEY_ID"])
	require.Equal(t, "leaked", v.Env["CONSUMER_ONLY_VAR"])

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, l, v, pctx, consumerPath)
	require.NoError(t, err)
	assert.Equal(t, "from-native-output", cfg.Inputs["result"])

	// Dependent unit keeps its own auth-provider credentials in v.Env.
	assert.Equal(t, "consumer-key", v.Env["AWS_ACCESS_KEY_ID"])
	assert.Equal(t, "leaked", v.Env["CONSUMER_ONLY_VAR"])

	mu.Lock()
	defer mu.Unlock()

	require.NotEmpty(t, producerAuthEnvs)

	for _, env := range producerAuthEnvs {
		assert.Contains(t, env, "BASE_VAR=base")
		assert.Contains(t, env, "AWS_ACCESS_KEY_ID=base-key")
		assert.NotContains(t, env, "CONSUMER_ONLY_VAR=leaked")
		assert.NotContains(t, env, "AWS_ACCESS_KEY_ID=consumer-key")
	}

	require.NotEmpty(t, outputEnvs)

	for _, env := range outputEnvs {
		assert.Contains(t, env, "BASE_VAR=base")
		assert.Contains(t, env, "AWS_ACCESS_KEY_ID=base-key")
		assert.Contains(t, env, "PRODUCER_AUTH=producer-val")
		assert.NotContains(t, env, "CONSUMER_ONLY_VAR=leaked")
		assert.NotContains(t, env, "AWS_ACCESS_KEY_ID=consumer-key")
	}
}

func TestNestedDependencyOutputDoesNotLeakAuthProviderEnv(t *testing.T) {
	t.Parallel()

	unitAPath := venvtest.Root("/repo/a/terragrunt.hcl")
	unitBPath := venvtest.Root("/repo/b/terragrunt.hcl")
	unitCPath := venvtest.Root("/repo/c/terragrunt.hcl")
	unitADir := filepath.Dir(unitAPath)
	unitBDir := filepath.Dir(unitBPath)
	unitCDir := filepath.Dir(unitCPath)

	var (
		mu          sync.Mutex
		bAuthEnvs   [][]string
		cAuthEnvs   [][]string
		bOutputEnvs [][]string
		cOutputEnvs [][]string
	)

	exec := vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
		dir := filepath.Clean(inv.Dir)

		switch {
		case inv.Name == isolationAuthCmd:
			switch dir {
			case filepath.Clean(unitADir):
				return vexec.Result{Stdout: []byte(`{"envs":{"AWS_ACCESS_KEY_ID":"a-key","A_ONLY":"from-a"}}`)}
			case filepath.Clean(unitBDir):
				mu.Lock()
				bAuthEnvs = append(bAuthEnvs, slices.Clone(inv.Env))
				mu.Unlock()

				return vexec.Result{Stdout: []byte(`{"envs":{"B_ONLY":"from-b"}}`)}
			case filepath.Clean(unitCDir):
				mu.Lock()
				cAuthEnvs = append(cAuthEnvs, slices.Clone(inv.Env))
				mu.Unlock()

				return vexec.Result{Stdout: []byte(`{"envs":{"C_ONLY":"from-c"}}`)}
			}
		case slices.Contains(inv.Args, "output"):
			if strings.HasPrefix(dir, filepath.Clean(unitCDir)) {
				mu.Lock()
				cOutputEnvs = append(cOutputEnvs, slices.Clone(inv.Env))
				mu.Unlock()

				return vexec.Result{Stdout: terraformOutput("from-c-output")}
			}

			mu.Lock()
			bOutputEnvs = append(bOutputEnvs, slices.Clone(inv.Env))
			mu.Unlock()

			return vexec.Result{Stdout: terraformOutput("from-b-output")}
		}

		return vexec.Result{}
	})

	v := venv.MemVenv().
		WithEnv(map[string]string{
			"BASE_VAR":          "base",
			"AWS_ACCESS_KEY_ID": "base-key",
		}).
		WithExec(exec)

	require.NoError(t, v.FS.MkdirAll(unitADir, 0o700))
	require.NoError(t, v.FS.MkdirAll(unitBDir, 0o700))
	require.NoError(t, v.FS.MkdirAll(unitCDir, 0o700))

	unitCHCL := `remote_state {
  backend = "s3"
  config = {
    bucket               = "state-bucket"
    key                  = "c.tfstate"
    region               = "us-east-1"
    workspace_key_prefix = "/workspaces"
  }
}
`
	// B has no remote_state block, so resolveOutputJSON falls back to runTerragruntOutputJSON,
	// which resolves B's dependency on C.
	unitBHCL := `dependency "c" {
  config_path = "../c"
}

inputs = {
  from_c = dependency.c.outputs.producer_value
}
`
	unitAHCL := `dependency "b" {
  config_path = "../b"
}

inputs = {
  result = dependency.b.outputs.producer_value
}
`
	require.NoError(t, vfs.WriteFile(v.FS, unitCPath, []byte(unitCHCL), 0o600))
	require.NoError(t, vfs.WriteFile(v.FS, unitBPath, []byte(unitBHCL), 0o600))
	require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(unitBDir, "main.tf"), []byte("# dummy\n"), 0o600))
	require.NoError(t, vfs.WriteFile(v.FS, unitAPath, []byte(unitAHCL), 0o600))

	ctx, pctx := newTestParsingContext(t, unitAPath)
	ctx = externalcmd.ContextWithResponseCache(config.WithCaches(ctx))
	pctx.OriginalTerragruntConfigPath = unitAPath
	pctx.AuthProviderCmd = isolationAuthCmd

	l := logger.CreateLogger()
	_, err := creds.ObtainCredsForParsing(
		ctx,
		l,
		v,
		pctx.AuthProviderCmd,
		shell.NewShellOptions(maps.Clone(v.Env)).WithWorkingDir(unitADir),
	)
	require.NoError(t, err)

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, l, v, pctx, unitAPath)
	require.NoError(t, err)
	assert.Equal(t, "from-b-output", cfg.Inputs["result"])

	mu.Lock()
	defer mu.Unlock()

	require.NotEmpty(t, bAuthEnvs)

	for _, env := range bAuthEnvs {
		assert.Contains(t, env, "BASE_VAR=base")
		assert.Contains(t, env, "AWS_ACCESS_KEY_ID=base-key")
		assert.NotContains(t, env, "A_ONLY=from-a")
		assert.NotContains(t, env, "AWS_ACCESS_KEY_ID=a-key")
	}

	require.NotEmpty(t, bOutputEnvs)

	for _, env := range bOutputEnvs {
		assert.Contains(t, env, "BASE_VAR=base")
		assert.Contains(t, env, "AWS_ACCESS_KEY_ID=base-key")
		assert.Contains(t, env, "B_ONLY=from-b")
		assert.NotContains(t, env, "A_ONLY=from-a")
		assert.NotContains(t, env, "C_ONLY=from-c")
		assert.NotContains(t, env, "AWS_ACCESS_KEY_ID=a-key")
	}

	require.NotEmpty(t, cAuthEnvs)

	for _, env := range cAuthEnvs {
		assert.Contains(t, env, "BASE_VAR=base")
		assert.Contains(t, env, "AWS_ACCESS_KEY_ID=base-key")
		assert.NotContains(t, env, "A_ONLY=from-a")
		assert.NotContains(t, env, "B_ONLY=from-b")
		assert.NotContains(t, env, "AWS_ACCESS_KEY_ID=a-key")
	}

	require.NotEmpty(t, cOutputEnvs)

	for _, env := range cOutputEnvs {
		assert.Contains(t, env, "BASE_VAR=base")
		assert.Contains(t, env, "AWS_ACCESS_KEY_ID=base-key")
		assert.Contains(t, env, "C_ONLY=from-c")
		assert.NotContains(t, env, "A_ONLY=from-a")
		assert.NotContains(t, env, "B_ONLY=from-b")
		assert.NotContains(t, env, "AWS_ACCESS_KEY_ID=a-key")
	}
}
