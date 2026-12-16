package experiment_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/log/format"
	"github.com/gruntwork-io/terragrunt/pkg/log/format/placeholders"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testOngoingA   = "test-ongoing-a"
	testOngoingB   = "test-ongoing-b"
	testCompletedA = "test-completed-a"
)

func newTestLogger() (log.Logger, *bytes.Buffer) {
	formatter := format.NewFormatter(placeholders.Placeholders{placeholders.Message()})
	output := new(bytes.Buffer)
	logger := log.New(
		log.WithOutput(output),
		log.WithLevel(log.InfoLevel),
		log.WithFormatter(formatter),
	)

	return logger, output
}

func TestOptOutAuthIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.OptOutAuth)
	require.NotNil(t, got, "opt-out-auth experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "opt-out-auth must be completed")
	assert.True(t, got.Evaluate(), "opt-out-auth must be enabled by default")
}

func TestAuthProviderCacheIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.AuthProviderCache)
	require.NotNil(t, got, "auth-provider-cache experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "auth-provider-cache must be completed")
	assert.True(t, got.Evaluate(), "auth-provider-cache must be enabled by default")
}

func TestOCIIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.OCI)
	require.NotNil(t, got, "oci experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "oci must be completed")
	assert.True(t, got.Evaluate(), "oci must be enabled by default")
}

func TestDependencyFetchOutputFromStateIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.DependencyFetchOutputFromState)
	require.NotNil(t, got, "dependency-fetch-output-from-state must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "dependency-fetch-output-from-state must be completed")
	assert.True(t, got.Evaluate(), "dependency-fetch-output-from-state must be enabled by default")
}

func TestSlowTaskReportingIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.SlowTaskReporting)
	require.NotNil(t, got, "slow-task-reporting must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "slow-task-reporting must be completed")
	assert.True(t, got.Evaluate(), "slow-task-reporting must be enabled by default")
}

func TestAzureBackendIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.AzureBackend)
	require.NotNil(t, got, "azure-backend experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "azure-backend must be completed")
	assert.True(t, got.Evaluate(), "azure-backend must be enabled by default")
}

func TestHookContextEnvIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.HookContextEnv)
	require.NotNil(t, got, "hook-context-env experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "hook-context-env must be completed")
	assert.True(t, got.Evaluate(), "hook-context-env must be enabled by default")
}

func TestOptionalHooksIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.OptionalHooks)
	require.NotNil(t, got, "optional-hooks experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "optional-hooks must be completed")
	assert.True(t, got.Evaluate(), "optional-hooks must be enabled by default")
}

func TestMCPCommandIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.MCPCommand)
	require.NotNil(t, got, "mcp-command experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "mcp-command must be completed")
	assert.True(t, got.Evaluate(), "mcp-command must be enabled by default")
}

func TestProfilingIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.Profiling)
	require.NotNil(t, got, "profiling experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "profiling must be completed")
	assert.True(t, got.Evaluate(), "profiling must be enabled by default")
}

func TestVersionAttributeIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.VersionAttribute)
	require.NotNil(t, got, "version-attribute experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "version-attribute must be completed")
	assert.True(t, got.Evaluate(), "version-attribute must be enabled by default")
}

func TestOtelLogsIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.OtelLogs)
	require.NotNil(t, got, "otel-logs experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "otel-logs must be completed")
	assert.True(t, got.Evaluate(), "otel-logs must be enabled by default")

	require.NoError(t, exps.EnableExperiment(experiment.OtelLogs))

	logger, output := newTestLogger()
	exps.NotifyCompletedExperiments(logger)
	assert.Contains(t, output.String(), "The following experiment(s) are already completed: "+experiment.OtelLogs)
}

func TestMutableGenerateIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.MutableGenerate)
	require.NotNil(t, got, "mutable-generate experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "mutable-generate must be completed")
	assert.True(t, got.Evaluate(), "mutable-generate must be enabled by default")
}

func TestOfflineCASIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.OfflineCAS)
	require.NotNil(t, got, "offline-cas experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "offline-cas must be completed")
	assert.True(t, got.Evaluate(), "offline-cas must be enabled by default")

	require.NoError(t, exps.EnableExperiment(experiment.OfflineCAS))

	logger, output := newTestLogger()
	exps.NotifyCompletedExperiments(logger)
	assert.Contains(t, output.String(), "The following experiment(s) are already completed: "+experiment.OfflineCAS)
}

func TestEmptyDependencyOutputsIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.EmptyDependencyOutputs)
	require.NotNil(t, got, "empty-dependency-outputs experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "empty-dependency-outputs must be completed")
	assert.True(t, got.Evaluate(), "empty-dependency-outputs must be enabled by default")
}

func TestBase64GzipCompatIsOngoing(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.Base64GzipCompat)
	require.NotNil(t, got, "base64gzip-compat experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusOngoing, got.Status, "base64gzip-compat must be ongoing")
	assert.False(t, got.Evaluate(), "base64gzip-compat must be disabled by default")

	require.NoError(t, exps.EnableExperiment(experiment.Base64GzipCompat))
	assert.True(t, got.Evaluate(), "base64gzip-compat must be enabled once explicitly requested")
}

func TestNoDotTerragruntCacheIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.NoDotTerragruntCache)
	require.NotNil(t, got, "no-dot-terragrunt-cache experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "no-dot-terragrunt-cache must be completed")
	assert.True(t, got.Evaluate(), "no-dot-terragrunt-cache must be enabled by default")
}

func TestEvaluate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		experiment  string
		experiments experiment.Experiments
		want        bool
	}{
		{
			name: "ongoing disabled",
			experiments: experiment.Experiments{
				{
					Name: testOngoingA,
				},
			},
			experiment: testOngoingA,
			want:       false,
		},
		{
			name: "ongoing enabled",
			experiments: experiment.Experiments{
				{
					Name:    testOngoingA,
					Enabled: true,
				},
			},
			experiment: testOngoingA,
			want:       true,
		},
		{
			name: "completed evaluates as permanently enabled",
			experiments: experiment.Experiments{
				{
					Name:   testCompletedA,
					Status: experiment.StatusCompleted,
				},
			},
			experiment: testCompletedA,
			want:       true,
		},
		{
			name: "unknown experiment",
			experiments: experiment.Experiments{
				{
					Name: testOngoingA,
				},
			},
			experiment: "unknown",
			want:       false,
		},
		{
			name:        "promoted filter-flag experiment",
			experiments: experiment.NewExperiments(),
			experiment:  experiment.FilterFlag,
			want:        true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, tc.experiments.Evaluate(tc.experiment))
		})
	}
}

func TestValidateExperiments(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		expectedError   error
		name            string
		expectedWarning string
		experiments     experiment.Experiments
		experimentNames []string
	}{
		{
			name: "no experiments",
			experiments: experiment.Experiments{
				{
					Name:   testOngoingA,
					Status: experiment.StatusCompleted,
				},
				{
					Name: experiment.CLIRedesign,
				},
			},
			experimentNames: []string{},
			expectedWarning: "",
			expectedError:   nil,
		},
		{
			name: "valid experiment",
			experiments: experiment.Experiments{
				{
					Name: testOngoingA,
				},
				{
					Name: testOngoingB,
				},
			},
			experimentNames: []string{testOngoingA},
			expectedWarning: "",
			expectedError:   nil,
		},
		{
			name: "invalid experiment",
			experiments: experiment.Experiments{
				{
					Name:   testCompletedA,
					Status: experiment.StatusCompleted,
				},
				{
					Name: testOngoingA,
				},
			},
			experimentNames: []string{"invalid"},
			expectedWarning: "",
			expectedError:   experiment.NewInvalidExperimentNameError([]string{testOngoingA}),
		},
		{
			name: "completed experiment",
			experiments: experiment.Experiments{
				{
					Name:   testCompletedA,
					Status: experiment.StatusCompleted,
				},
			},
			experimentNames: []string{testCompletedA},
			expectedWarning: "The following experiment(s) are already completed: " + testCompletedA +
				". Please remove any completed experiments, as setting them no longer does anything." +
				" For a list of all ongoing experiments, and the outcomes of previous experiments," +
				" see https://docs.terragrunt.com/reference/experiments",
			expectedError: nil,
		},
		{
			name: "invalid and completed experiment",
			experiments: experiment.Experiments{
				{
					Name:   testCompletedA,
					Status: experiment.StatusCompleted,
				},
				{
					Name: testOngoingA,
				},
			},
			experimentNames: []string{"invalid", testCompletedA},
			expectedWarning: "The following experiment(s) are already completed: " + testCompletedA +
				". Please remove any completed experiments, as setting them no longer does anything." +
				" For a list of all ongoing experiments, and the outcomes of previous experiments," +
				" see https://docs.terragrunt.com/reference/experiments",
			expectedError: experiment.NewInvalidExperimentNameError([]string{testOngoingA}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			for _, name := range tc.experimentNames {
				if err := tc.experiments.EnableExperiment(name); err != nil {
					require.EqualError(t, err, tc.expectedError.Error())
				} else {
					require.NoError(t, err)
				}
			}

			logger, output := newTestLogger()

			tc.experiments.NotifyCompletedExperiments(logger)

			if tc.expectedWarning == "" {
				assert.Empty(t, output.String())

				return
			}

			assert.Contains(t, strings.TrimSpace(output.String()), tc.expectedWarning)
		})
	}
}

func TestVariablesBlockIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.VariablesBlock)
	require.NotNil(t, got, "variables-block experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "variables-block must be completed")
	assert.True(t, got.Evaluate(), "variables-block must be enabled by default")
}

func TestOutputsBlockIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.OutputsBlock)
	require.NotNil(t, got, "outputs-block experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "outputs-block must be completed")
	assert.True(t, got.Evaluate(), "outputs-block must be enabled by default")
}

func TestValuesBlockIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.ValuesBlock)
	require.NotNil(t, got, "values-block experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "values-block must be completed")
	assert.True(t, got.Evaluate(), "values-block must be enabled by default")
}

func TestPathVariableIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.PathVariable)
	require.NotNil(t, got, "path-variable experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusCompleted, got.Status, "path-variable must be completed")
	assert.True(t, got.Evaluate(), "path-variable must be enabled by default")
}

func TestCommandsVariableIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.CommandsVariable)
	require.NotNil(t, got, "commands-variable experiment must be registered in NewExperiments()")
	require.Equal(t, experiment.StatusCompleted, got.Status, "commands-variable must be completed")
	require.True(t, got.Evaluate(), "commands-variable must be enabled by default")
}

func TestSlashFnsIsCompleted(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.SlashFns)
	require.NotNil(t, got, "slash-fns experiment must be registered in NewExperiments()")
	require.Equal(t, experiment.StatusCompleted, got.Status, "slash-fns must be completed")
	require.True(t, got.Evaluate(), "slash-fns must be enabled by default")
}

func TestLogFormatOptionsIsOngoing(t *testing.T) {
	t.Parallel()

	exps := experiment.NewExperiments()
	got := exps.Find(experiment.LogFormatOptions)
	require.NotNil(t, got, "log-format-options experiment must be registered in NewExperiments()")
	assert.Equal(t, experiment.StatusOngoing, got.Status, "log-format-options must be ongoing")
	assert.False(t, got.Evaluate(), "log-format-options must be disabled by default")

	require.NoError(t, exps.EnableExperiment(experiment.LogFormatOptions))
	assert.True(t, got.Evaluate(), "log-format-options must be enabled once explicitly requested")
}
