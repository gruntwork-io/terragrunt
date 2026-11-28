package test_test

import (
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testFixtureGenerateReadTip = "fixtures/tips/generate-read"

// TestTipGenerateReadShownWhenTrackingReads pins that a command tracking reads prints the
// generate-read-not-tracked tip naming each mark_as_read call in `generate`, and not a plain file
// read in `generate` or a mark_as_read call in `locals`.
func TestTipGenerateReadShownWhenTrackingReads(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		args string
	}{
		{name: "reading output", args: "--reading"},
		{name: "reading filter", args: "--filter reading=provider.tf"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			helpers.CleanupTerraformFolder(t, testFixtureGenerateReadTip)
			tmpEnvPath := helpers.CopyEnvironment(t, testFixtureGenerateReadTip)
			rootPath := filepath.Join(tmpEnvPath, testFixtureGenerateReadTip)

			_, stderr, err := helpers.RunTerragruntCommandWithOutput(
				t,
				"terragrunt find "+tc.args+" --no-color --working-dir "+rootPath,
			)
			require.NoError(t, err)

			assert.Contains(t, stderr, "TIP (generate-read-not-tracked)")
			assert.Contains(t, stderr, " --> "+filepath.Join("app", "terragrunt.hcl")+":8:20\n")
			assert.Contains(t, stderr, "8 |   contents  = file(mark_as_read(\"../provider.tf\"))\n"+
				"  |                    ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^")
			assert.NotContains(t, stderr, "root.hcl")
			assert.NotContains(t, stderr, filepath.Join("other", "terragrunt.hcl"))
			assert.NotContains(t, stderr, "\x1b[")
		})
	}
}

// TestTipGenerateReadQuiet pins that the generate-read-not-tracked tip stays quiet when no command
// tracks reads and when the tip is disabled.
func TestTipGenerateReadQuiet(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		args string
	}{
		{name: "reads not tracked", args: ""},
		{name: "tip disabled", args: "--reading --no-tip generate-read-not-tracked"},
		{name: "tips disabled", args: "--reading --no-tips"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			helpers.CleanupTerraformFolder(t, testFixtureGenerateReadTip)
			tmpEnvPath := helpers.CopyEnvironment(t, testFixtureGenerateReadTip)
			rootPath := filepath.Join(tmpEnvPath, testFixtureGenerateReadTip)

			_, stderr, err := helpers.RunTerragruntCommandWithOutput(
				t,
				"terragrunt find "+tc.args+" --no-color --working-dir "+rootPath,
			)
			require.NoError(t, err)

			assert.NotContains(t, stderr, "TIP (generate-read-not-tracked)")
		})
	}
}
