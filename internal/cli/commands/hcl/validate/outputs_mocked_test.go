package validate_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cli/commands/hcl/validate"
	"github.com/gruntwork-io/terragrunt/internal/clihelper"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
)

const summaryUnmockedDependencyOutput = "Unmocked dependency output"

type unmockedReference struct {
	file      string
	reference string
}

func TestRunValidateOutputsMocked(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		fixture  string
		expected []unmockedReference
	}{
		{
			name:    "a key in mock_outputs mocks the reference",
			fixture: "dependency-mock-outputs",
		},
		{
			name:    "a mock_value in the outputs block of the dependency mocks the reference",
			fixture: "declared-mock-value",
		},
		{
			name:    "a dependency without mocks is reported",
			fixture: "no-mock",
			expected: []unmockedReference{
				{file: "app/terragrunt.hcl", reference: "dependency.vpc.outputs.vpc_id"},
			},
		},
		{
			name:    "a declared output without mock_value is reported",
			fixture: "declared-without-mock-value",
			expected: []unmockedReference{
				{file: "app/terragrunt.hcl", reference: "dependency.vpc.outputs.vpc_id"},
			},
		},
		{
			name:    "only the output that mock_outputs leaves out is reported",
			fixture: "partial-mock-outputs",
			expected: []unmockedReference{
				{file: "app/terragrunt.hcl", reference: "dependency.vpc.outputs.subnet_ids"},
			},
		},
		{
			name:    "a reference inside try is not reported",
			fixture: "guarded-reference",
		},
		{
			name:    "a reference in an included file is reported at the include",
			fixture: "included-reference",
			expected: []unmockedReference{
				{file: "root.hcl", reference: "dependency.vpc.outputs.vpc_id"},
			},
		},
		{
			name:    "mock_outputs of an included dependency block mock a reference in the unit",
			fixture: "included-mock-outputs",
		},
		{
			name:    "a reference in the autoinclude file is reported at the autoinclude file",
			fixture: "autoinclude-no-mock",
			expected: []unmockedReference{
				{file: "app/" + config.DefaultAutoIncludeFile, reference: "dependency.vpc.outputs.vpc_id"},
			},
		},
		{
			name:    "mock_outputs in the autoinclude file mock its reference",
			fixture: "autoinclude-mock-outputs",
		},
		{
			name:    "each instance of an expanded dependency is checked",
			fixture: "expanded-dependency",
			expected: []unmockedReference{
				{file: "app/terragrunt.hcl", reference: `dependency.svc["b"].outputs.name`},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := runValidate(t, &validateRun{
				files:         fixtureFiles(t, tc.fixture),
				experiments:   []string{experiment.OutputsBlock},
				outputsMocked: true,
			})

			if len(tc.expected) == 0 {
				require.NoError(t, result.err)
				assert.Empty(t, result.diags)

				return
			}

			require.Error(t, result.err)
			require.Len(t, result.diags, len(tc.expected))

			for i, expected := range tc.expected {
				diag := result.diags[i]

				assert.Equal(t, summaryUnmockedDependencyOutput, diag.Summary)
				require.NotNil(t, diag.Range)
				assert.Equal(t, filepath.Join(result.root, filepath.FromSlash(expected.file)), diag.Range.Filename)
				require.NotNil(t, diag.Snippet)
				assert.Equal(
					t,
					expected.reference,
					diag.Snippet.Code[diag.Snippet.HighlightStartOffset:diag.Snippet.HighlightEndOffset],
				)
			}
		})
	}
}

func TestRunValidateOutputsMockedOnlyWithTheFlag(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		outputs bool
	}{
		{name: "without an outputs flag"},
		{name: "with the outputs flag alone", outputs: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := runValidate(t, &validateRun{
				files:       fixtureFiles(t, "no-mock"),
				experiments: []string{experiment.OutputsBlock},
				outputs:     tc.outputs,
			})

			require.NoError(t, result.err)
			assert.Empty(t, result.diags)
		})
	}
}

func TestRunValidateOutputsMockedWithOutputs(t *testing.T) {
	t.Parallel()

	result := runValidate(t, &validateRun{
		files:         fixtureFiles(t, "declared-without-mock-value"),
		experiments:   []string{experiment.OutputsBlock},
		outputs:       true,
		outputsMocked: true,
	})

	require.Error(t, result.err)

	summaries := make([]string, 0, len(result.diags))
	for _, diag := range result.diags {
		summaries = append(summaries, diag.Summary)
	}

	assert.Contains(t, summaries, summaryUnmockedDependencyOutput)
}

func TestRunOutputsMockedFlagRequiresExperiment(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		inputs bool
	}{
		{name: "the command fails before it reads a unit", inputs: true},
		{name: "the check of a unit fails when it is reached directly"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := runValidate(t, &validateRun{
				files:         map[string]string{"app/terragrunt.hcl": "\n"},
				inputs:        tc.inputs,
				outputsMocked: true,
			})

			require.ErrorIs(t, result.err, validate.ErrOutputsMockedExperimentRequired)
		})
	}
}

func TestNewFlagsMapsOutputsMockedEnvVar(t *testing.T) {
	t.Parallel()

	opts := options.NewTerragruntOptions()
	flagSet := validate.NewFlags(logger.CreateLogger(), opts, venv.MemVenv())

	require.NoError(t, flagSet.Parse(clihelper.Args{}, map[string]string{"TG_OUTPUTS_MOCKED": "true"}))

	assert.True(t, opts.HCLValidateOutputsMocked)
	assert.False(t, opts.HCLValidateOutputs)
}

// fixtureFiles returns the files of the fixture under testdata/outputs-mocked by slash path.
func fixtureFiles(t *testing.T, fixture string) map[string]string {
	t.Helper()

	fsys := os.DirFS(filepath.Join("testdata", "outputs-mocked", fixture))
	files := map[string]string{}

	require.NoError(t, fs.WalkDir(fsys, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		content, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}

		files[path] = string(content)

		return nil
	}))
	require.NotEmpty(t, files)

	return files
}
