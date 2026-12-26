package test_test

import (
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testFixtureReadNotTrackedTip = "fixtures/tips/read-not-tracked"

// TestTipReadNotTrackedShownWhenTrackingReads pins that a command tracking reads prints the
// read-not-tracked tip naming each read in a part of a config only a run evaluates, those of an
// included file and of a unit the filter does not select too, and not a read in `locals`.
func TestTipReadNotTrackedShownWhenTrackingReads(t *testing.T) {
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

			helpers.CleanupTerraformFolder(t, testFixtureReadNotTrackedTip)
			tmpEnvPath := helpers.CopyEnvironment(t, testFixtureReadNotTrackedTip)
			rootPath := filepath.Join(tmpEnvPath, testFixtureReadNotTrackedTip)

			_, stderr, err := helpers.RunTerragruntCommandWithOutput(
				t,
				"terragrunt find "+tc.args+" --no-color --working-dir "+rootPath,
			)
			require.NoError(t, err)

			app := filepath.Join("app", "terragrunt.hcl")

			assert.Contains(t, stderr, "TIP (read-not-tracked)")
			assert.Contains(t, stderr, "Untracked file read in `generate`\n  --> "+app+":16:15\n")
			assert.Contains(t, stderr, "Untracked file read in `before_hook`\n  --> "+app+":22:25\n")
			assert.Contains(t, stderr, "27 |   message = yamldecode(file(\"../config.yml\")).message\n"+
				"   |                        ^^^^^^^^^^^^^^^^^^^^^")
			assert.Contains(t, stderr, " --> "+filepath.Join("dep", "terragrunt.hcl")+":2:12\n")
			assert.Contains(t, stderr, " --> root.hcl:2:24\n")
			assert.NotContains(t, stderr, filepath.Join("other", "terragrunt.hcl"))
			assert.NotContains(t, stderr, "\x1b[")
		})
	}
}

// TestTipReadNotTrackedQuiet pins that the read-not-tracked tip stays quiet when no command tracks
// reads and when the tip is disabled, by its name or by the name of the tip it replaced.
func TestTipReadNotTrackedQuiet(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		args string
	}{
		{name: "reads not tracked", args: ""},
		{name: "tip disabled", args: "--reading --no-tip read-not-tracked"},
		{name: "replaced tip disabled", args: "--reading --no-tip inputs-read-not-tracked"},
		{name: "tips disabled", args: "--reading --no-tips"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			helpers.CleanupTerraformFolder(t, testFixtureReadNotTrackedTip)
			tmpEnvPath := helpers.CopyEnvironment(t, testFixtureReadNotTrackedTip)
			rootPath := filepath.Join(tmpEnvPath, testFixtureReadNotTrackedTip)

			_, stderr, err := helpers.RunTerragruntCommandWithOutput(
				t,
				"terragrunt find "+tc.args+" --no-color --working-dir "+rootPath,
			)
			require.NoError(t, err)

			assert.NotContains(t, stderr, "TIP (read-not-tracked)")
		})
	}
}
