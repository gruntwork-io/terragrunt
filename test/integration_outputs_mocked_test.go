//go:build !windows

package test_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/view/diagnostic"
	"github.com/gruntwork-io/terragrunt/test/helpers"
)

const testFixtureOutputsMockedStack = "fixtures/outputs-mocked-stack"

func TestHclValidateOutputsMockedChecksStackAutoInclude(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureOutputsMockedStack)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureOutputsMockedStack)
	rootPath, err := filepath.EvalSymlinks(filepath.Join(tmpEnvPath, testFixtureOutputsMockedStack, "live"))
	require.NoError(t, err)

	helpers.RunTerragrunt(t, "terragrunt stack generate --working-dir "+rootPath)

	stdout, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt hcl validate --outputs-mocked --json --experiment outputs-block --working-dir "+rootPath,
	)
	require.Error(t, err)

	var diags diagnostic.Diagnostics

	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &diags))
	require.Len(t, diags, 1)

	diag := diags[0]

	assert.Equal(t, "Unmocked dependency output", diag.Summary)
	require.NotNil(t, diag.Range)
	assert.Equal(t, filepath.Join(rootPath, ".terragrunt-stack", "app", "terragrunt.autoinclude.hcl"), diag.Range.Filename)
	require.NotNil(t, diag.Snippet)
	assert.Equal(
		t,
		"dependency.vpc.outputs.subnet_ids",
		diag.Snippet.Code[diag.Snippet.HighlightStartOffset:diag.Snippet.HighlightEndOffset],
	)
}
