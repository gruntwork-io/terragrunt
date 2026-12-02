//go:build tf

package test_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTFNoAutoInit(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureRegressions)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureRegressions)
	rootPath := filepath.Join(tmpEnvPath, testFixtureRegressions, "skip-init")

	stdout := bytes.Buffer{}
	stderr := bytes.Buffer{}
	err := helpers.RunTerragruntCommand(
		t,
		"terragrunt apply --no-auto-init --non-interactive --working-dir "+rootPath,
		&stdout,
		&stderr,
	)
	helpers.LogBufferContentsLineByLine(t, stdout, "no force apply stdout")
	helpers.LogBufferContentsLineByLine(t, stderr, "no force apply stderr")
	require.Error(t, err)
	assert.Contains(t, stderr.String(), "Required plugins are not installed")
}

// Regression test for https://github.com/gruntwork-io/terragrunt/issues/6058
func TestTFAutoInitHonorsMarkerWhenModulesCached(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureAutoInitMarkerCachedModules)
	rootPath := filepath.Join(tmpEnvPath, testFixtureAutoInitMarkerCachedModules)

	stdout := bytes.Buffer{}
	stderr := bytes.Buffer{}
	err := helpers.RunTerragruntCommand(
		t,
		"terragrunt plan --non-interactive --tf-forward-stdout --working-dir "+rootPath,
		&stdout,
		&stderr,
	)
	require.NoError(t, err)
	assert.Equal(
		t,
		1,
		strings.Count(stdout.String(), "has been successfully initialized!"),
		"first plan should run init",
	)

	// Bump mtime so EncodeSourceVersion sees a different hash and writes the marker.
	sourceFile := filepath.Join(rootPath, "src", "main.tf")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sourceFile, future, future))

	stdout = bytes.Buffer{}
	stderr = bytes.Buffer{}
	err = helpers.RunTerragruntCommand(
		t,
		"terragrunt plan --non-interactive --tf-forward-stdout --working-dir "+rootPath,
		&stdout,
		&stderr,
	)
	require.NoError(t, err)
	assert.Equal(
		t,
		1,
		strings.Count(stdout.String(), "has been successfully initialized!"),
		"second plan should re-run init because the source-change marker was written",
	)
	assert.NotContains(t, stderr.String(), "Required plugins are not installed")
}

func TestTFAutoInitSkippedWhenOnlyUncopiedFilesChange(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureAutoInitMarkerCachedModules)
	rootPath := filepath.Join(tmpEnvPath, testFixtureAutoInitMarkerCachedModules)

	stdout := bytes.Buffer{}
	stderr := bytes.Buffer{}
	err := helpers.RunTerragruntCommand(
		t,
		"terragrunt plan --non-interactive --tf-forward-stdout --working-dir "+rootPath,
		&stdout,
		&stderr,
	)
	require.NoError(t, err)
	assert.Equal(
		t,
		1,
		strings.Count(stdout.String(), "has been successfully initialized!"),
		"first plan should run init",
	)

	// Hidden files are never copied into the cache, so appearing or changing
	// ones must not alter the computed source version.
	hiddenFile := filepath.Join(rootPath, "src", ".this_file_does_not_matter")
	require.NoError(t, os.WriteFile(hiddenFile, []byte("ignored"), 0644))

	stdout = bytes.Buffer{}
	stderr = bytes.Buffer{}
	err = helpers.RunTerragruntCommand(
		t,
		"terragrunt plan --non-interactive --tf-forward-stdout --working-dir "+rootPath,
		&stdout,
		&stderr,
	)
	require.NoError(t, err)
	assert.NotContains(
		t,
		stdout.String(),
		"has been successfully initialized!",
		"second plan should not re-run init when only a file the copy skips changed",
	)
}

// Regression test for https://github.com/gruntwork-io/terragrunt/issues/7220
func TestTFAutoInitRunsOnceWhenOnlyASubdirectoryCallsModules(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureAutoInitModuleBlockInSubdir)
	rootPath := filepath.Join(tmpEnvPath, testFixtureAutoInitModuleBlockInSubdir)

	recorder := helpers.NewExecRecorder(vexec.NewOSExec())
	v := helpers.RunVenv(t).WithExec(recorder)

	ranInit := make([]bool, 0, 3)

	for range 3 {
		ranInit = append(
			ranInit,
			planRunsInit(t, v, recorder, "terragrunt plan --non-interactive --working-dir "+rootPath),
		)
	}

	assert.Equal(t, []bool{true, false, false}, ranInit)
}

func TestTFAutoInitRunsOnceWhenTheUnitUsesNoProvider(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureAutoInitNoProviders)
	rootPath := filepath.Join(tmpEnvPath, testFixtureAutoInitNoProviders)

	recorder := helpers.NewExecRecorder(vexec.NewOSExec())
	v := helpers.RunVenv(t).WithExec(recorder)

	ranInit := make([]bool, 0, 3)

	for range 3 {
		ranInit = append(
			ranInit,
			planRunsInit(t, v, recorder, "terragrunt plan --non-interactive --working-dir "+rootPath),
		)
	}

	assert.Equal(t, []bool{true, false, false}, ranInit)
}

func TestTFAutoInitRunsAgainWhenAModuleOutsideTheUnitChangesInPlace(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureAutoInitInPlaceModuleOutsideUnit)
	fixturePath := filepath.Join(tmpEnvPath, testFixtureAutoInitInPlaceModuleOutsideUnit)
	unitPath := filepath.Join(fixturePath, "unit")
	outsideModule := filepath.Join(fixturePath, "modules", "outside", "main.tf")

	recorder := helpers.NewExecRecorder(vexec.NewOSExec())
	v := helpers.RunVenv(t).WithExec(recorder)

	plan := func() bool {
		t.Helper()

		return planRunsInit(
			t,
			v,
			recorder,
			"terragrunt plan --non-interactive --experiment no-dot-terragrunt-cache --working-dir "+unitPath,
		)
	}

	ranInit := make([]bool, 0, 4)
	ranInit = append(ranInit, plan(), plan())

	randomProvider := `
terraform {
  required_providers {
    random = {
      source  = "registry.opentofu.org/hashicorp/random"
      version = "~> 3.6"
    }
  }
}

resource "random_pet" "this" {}
`
	outsideModuleFile, err := os.OpenFile(outsideModule, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)

	_, err = outsideModuleFile.WriteString(randomProvider)
	require.NoError(t, err)
	require.NoError(t, outsideModuleFile.Close())

	ranInit = append(ranInit, plan(), plan())

	assert.Equal(t, []bool{true, false, true, false}, ranInit)
}

func TestTFAutoInitRunsOnlyWhenGeneratedContentInitReadsChanges(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureAutoInitGeneratedContent)
	rootPath := filepath.Join(tmpEnvPath, testFixtureAutoInitGeneratedContent)

	recorder := helpers.NewExecRecorder(vexec.NewOSExec())
	v := helpers.RunVenv(t).WithExec(recorder)
	command := "terragrunt plan --non-interactive --working-dir " + rootPath

	ranInit := make([]bool, 0, 4)
	ranInit = append(ranInit, planRunsInit(t, v, recorder, command), planRunsInit(t, v, recorder, command))

	env := maps.Clone(v.Env)
	env["TG_TEST_AUTO_INIT_MODULE"] = "b"
	v = v.WithEnv(env)

	ranInit = append(ranInit, planRunsInit(t, v, recorder, command), planRunsInit(t, v, recorder, command))

	assert.Equal(t, []bool{true, false, true, false}, ranInit)
}

func TestTFAutoInitRunsWhenAVariableAModuleSourceReadsChanges(t *testing.T) {
	t.Parallel()

	if helpers.IsTerraform(t.Context()) {
		t.Skip("Terraform evaluates only const variables in module sources")
		return
	}

	testCases := []struct {
		name string
		unit string
	}{
		{name: "variable set through inputs", unit: "inputs"},
		{name: "variable default read from a .tf.json file", unit: "json"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmpEnvPath := helpers.CopyEnvironment(t, testFixtureAutoInitStaticVariables)
			unitPath := filepath.Join(tmpEnvPath, testFixtureAutoInitStaticVariables, tc.unit)

			recorder := helpers.NewExecRecorder(vexec.NewOSExec())

			plan := func(module, other string) bool {
				t.Helper()

				v := helpers.RunVenv(t).WithExec(recorder)
				env := maps.Clone(v.Env)
				env["TG_TEST_AUTO_INIT_MODULE"] = module
				env["TG_TEST_AUTO_INIT_OTHER"] = other

				return planRunsInit(
					t,
					v.WithEnv(env),
					recorder,
					"terragrunt plan --non-interactive --working-dir "+unitPath,
				)
			}

			ranInit := []bool{plan("a", "1"), plan("a", "2"), plan("b", "2"), plan("b", "3")}

			assert.Equal(t, []bool{true, false, true, false}, ranInit)
		})
	}
}

// planRunsInit runs command against v and reports whether the run executed `init`.
//
// With the provider cache server enabled, one auto-init executes `init` twice.
func planRunsInit(t *testing.T, v *venv.Venv, recorder *helpers.ExecRecorder, command string) bool {
	t.Helper()

	recordedBefore := len(recorder.Commands())

	_, _, err := helpers.RunTerragruntCommandWithOutputWithVenv(t, v, command)
	require.NoError(t, err)

	return slices.ContainsFunc(recorder.Commands()[recordedBefore:], func(c helpers.RecordedCommand) bool {
		name := filepath.Base(c.Name)

		return (name == helpers.TofuBinary || name == helpers.TerraformBinary) &&
			len(c.Args) > 0 && c.Args[0] == tf.CommandNameInit
	})
}

// Test case for yamldecode bug: https://github.com/gruntwork-io/terragrunt/issues/834
func TestTFYamlDecodeRegressions(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureRegressions)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureRegressions)
	rootPath := filepath.Join(tmpEnvPath, testFixtureRegressions, "yamldecode")

	helpers.RunTerragrunt(
		t,
		"terragrunt apply -auto-approve --non-interactive --working-dir "+rootPath,
	)

	// Check the output of yamldecode and make sure it doesn't parse the string incorrectly
	stdout := bytes.Buffer{}
	stderr := bytes.Buffer{}

	require.NoError(
		t,
		helpers.RunTerragruntCommand(
			t,
			"terragrunt output -no-color -json --non-interactive --working-dir "+rootPath,
			&stdout,
			&stderr,
		),
	)

	outputs := map[string]helpers.TerraformOutput{}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &outputs))
	assert.Equal(t, "003", outputs["test1"].Value)
	assert.Equal(t, "1.00", outputs["test2"].Value)
	assert.Equal(t, "0ba", outputs["test3"].Value)
}

func TestTFMockOutputsMergeWithState(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureRegressions)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureRegressions)
	rootPath := filepath.Join(tmpEnvPath, testFixtureRegressions, "mocks-merge-with-state")

	modulePath := filepath.Join(rootPath, "module")
	stdout := bytes.Buffer{}
	stderr := bytes.Buffer{}
	err := helpers.RunTerragruntCommand(
		t,
		"terragrunt apply --non-interactive -auto-approve --working-dir "+modulePath,
		&stdout,
		&stderr,
	)
	helpers.LogBufferContentsLineByLine(t, stdout, "module-executed")
	require.NoError(t, err)

	deepMapPath := filepath.Join(rootPath, "deep-map")
	stdout = bytes.Buffer{}
	stderr = bytes.Buffer{}
	err = helpers.RunTerragruntCommand(
		t,
		"terragrunt apply --non-interactive -auto-approve --working-dir "+deepMapPath,
		&stdout,
		&stderr,
	)
	helpers.LogBufferContentsLineByLine(t, stdout, "deep-map-executed")
	require.NoError(t, err)

	shallowPath := filepath.Join(rootPath, "shallow")
	stdout = bytes.Buffer{}
	stderr = bytes.Buffer{}
	err = helpers.RunTerragruntCommand(
		t,
		"terragrunt apply --non-interactive -auto-approve --working-dir "+shallowPath,
		&stdout,
		&stderr,
	)
	helpers.LogBufferContentsLineByLine(t, stdout, "shallow-map-executed")
	require.NoError(t, err)
}

// TestTFDependencyOutputInGenerateBlock tests that dependency outputs can be used in generate blocks.
// This is a regression test for issue #4962 where using dependency outputs in generate blocks
// started failing with "Unsuitable value: value must be known" error in v0.89.0+.
//
// The bug occurred because during `run --all`, the discovery phase was calling ParseConfigFile
// instead of PartialParseConfigFile, which caused generate blocks to be evaluated before
// dependency outputs were resolved. The fix ensures generate blocks are only evaluated when
// each unit runs individually with full dependency resolution.
//
// See: https://github.com/gruntwork-io/terragrunt/issues/4962
func TestTFDependencyOutputInGenerateBlock(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyGenerate)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDependencyGenerate)
	otherPath := filepath.Join(rootPath, "other")

	helpers.CleanupTerraformFolder(t, rootPath)

	helpers.RunTerragrunt(
		t,
		"terragrunt apply --non-interactive --working-dir "+otherPath+" -- -auto-approve",
	)

	_, runAllStderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all plan --non-interactive --working-dir "+rootPath,
	)
	require.NoError(t, err)

	assert.NotContains(
		t,
		runAllStderr,
		"Unsuitable value: value must be known",
		"Should not fail with 'Unsuitable value' error when using dependency outputs in generate blocks",
	)
	assert.NotContains(t, runAllStderr, "Unsuitable value type",
		"Should not fail with 'Unsuitable value type' error")
}

// TestTFDependencyOutputInGenerateBlockOfExposedInclude tests that a generate block in an exposed include can reference a
// dependency block declared in the unit including it, while the unit also reads the include in its terraform source.
//
// This is a regression test for issue #6831, where discovery failed on the generate block because it has no outputs
// available to it, which left the include unavailable to the unit.
//
// See: https://github.com/gruntwork-io/terragrunt/issues/6831
func TestTFDependencyOutputInGenerateBlockOfExposedInclude(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyGenerateExposedInclude)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDependencyGenerateExposedInclude)

	helpers.CleanupTerraformFolder(t, rootPath)

	stdout, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all --non-interactive --working-dir "+rootPath+" -- plan",
	)
	require.NoError(t, err)
	assert.NotContains(t, stderr, "Unsuitable value")

	// The hook comes from the same include, so it has to survive discovery and run with the real output.
	assert.Contains(t, stdout+stderr, "hook saw hello")

	generated, err := filepath.Glob(
		filepath.Join(rootPath, "app", helpers.TerragruntCache, "*", "*", "generated.tf"),
	)
	require.NoError(t, err)
	require.Len(t, generated, 1)

	contents, err := os.ReadFile(generated[0])
	require.NoError(t, err)
	assert.Contains(t, string(contents), `from_dep = "hello"`)
}

// TestTFDependencyOutputInGenerateBlockDirectRun tests that dependency outputs work when running directly
// This test verifies that even in the broken version, running directly (without --all) works
func TestTFDependencyOutputInGenerateBlockDirectRun(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyGenerate)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDependencyGenerate)
	otherPath := filepath.Join(rootPath, "other")
	testingPath := filepath.Join(rootPath, "testing")

	helpers.CleanupTerraformFolder(t, rootPath)

	helpers.RunTerragrunt(
		t,
		"terragrunt apply --auto-approve --non-interactive --working-dir "+otherPath,
	)

	_, planStderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt plan --non-interactive --working-dir "+testingPath,
	)
	require.NoError(t, err)

	assert.NotContains(t, planStderr, "Unsuitable value",
		"Direct run should never fail with 'Unsuitable value' error")
}

// TestTFDependencyOutputInInputsStillWorks verifies that dependency outputs can be used in inputs
func TestTFDependencyOutputInInputsStillWorks(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyGenerate)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDependencyGenerate)
	otherPath := filepath.Join(rootPath, "other")

	// Apply the "other" module
	helpers.CleanupTerraformFolder(t, rootPath)

	helpers.RunTerragrunt(t,
		"terragrunt apply --auto-approve --non-interactive --working-dir "+otherPath,
	)

	runAllStdout, runAllStderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all apply --non-interactive --working-dir "+rootPath+" -- --auto-approve",
	)
	require.NoError(t, err)

	assert.True(t, strings.Contains(runAllStdout, "test-token-12345") ||
		strings.Contains(runAllStderr, "test-token-12345"),
		"Token should be passed via inputs")
}

func TestTFDependencyEmptyConfigPath_ReportsError(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureDependencyEmptyConfigPath)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyEmptyConfigPath)
	gitPath := filepath.Join(tmpEnvPath, testFixtureDependencyEmptyConfigPath)

	runner, err := git.NewGitRunner(venv.OSVenv())
	require.NoError(t, err)

	runner = runner.WithWorkDir(gitPath)

	err = runner.Init(t.Context())
	require.NoError(t, err)

	// Run directly against the consumer unit to force evaluation of dependency outputs
	consumerPath := filepath.Join(gitPath, "_source", "units", "consumer")
	_, stderr, runErr := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt plan --non-interactive --working-dir "+consumerPath,
	)
	require.Error(t, runErr)
	// Accept match in either stderr or the returned error string
	require.True(
		t,
		strings.Contains(stderr, "has invalid config_path") ||
			strings.Contains(runErr.Error(), "has invalid config_path"),
		"unexpected error; want invalid config_path message, got: %v\nstderr: %s",
		runErr,
		stderr,
	)
}

// TestTFSensitiveValues tests that sensitive values can be properly handled
// when reading from YAML files and using the sensitive() function in locals.
// This validates that:
// 1. YAML files can be decoded and accessed in a map lookup based on environment
// 2. The sensitive() wrapper properly marks values as sensitive
// 3. Sensitive values can be passed as inputs to Terraform
// 4. The password length can be validated in outputs
func TestTFSensitiveValues(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureSensitiveValues)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureSensitiveValues)
	rootPath := filepath.Join(tmpEnvPath, testFixtureSensitiveValues)

	// Run terragrunt apply
	helpers.RunTerragrunt(
		t,
		"terragrunt apply -auto-approve --non-interactive --working-dir "+rootPath,
	)

	// Get the output to verify password length
	stdout, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt output -no-color -json --non-interactive --working-dir "+rootPath,
	)
	require.NoError(t, err)

	outputs := map[string]helpers.TerraformOutput{}
	require.NoError(t, json.Unmarshal([]byte(stdout), &outputs))

	// Verify the password length output exists and is a number
	require.Contains(t, outputs, "password_length", "Should have password_length output")
	assert.Equal(
		t,
		"number",
		outputs["password_length"].Type,
		"password_length should be of type number",
	)

	// Verify the password length matches the dev password length (25 characters)
	passwordLengthStr := fmt.Sprintf("%v", outputs["password_length"].Value)
	assert.Equal(t, "25", passwordLengthStr,
		"Password length should match dev password")
}

// TestTFDisabledDependencyEmptyConfigPath_NoCycleError tests that disabled dependencies with empty
// config_path values do not cause cycle detection errors during discovery.
// This is a regression test for issue #4977 where setting enabled = false on a dependency
// with an empty config_path ("") was still causing terragrunt to throw cycle errors.
//
// The expected behavior is that disabled dependencies should be completely ignored during
// dependency graph construction and cycle detection, regardless of their config_path value.
//
// See: https://github.com/gruntwork-io/terragrunt/issues/4977
func TestTFDisabledDependencyEmptyConfigPath_NoCycleError(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureDisabledDependencyEmptyConfigPath)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDisabledDependencyEmptyConfigPath)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDisabledDependencyEmptyConfigPath)
	helpers.CreateGitRepo(t, rootPath)

	unitBPath := filepath.Join(rootPath, "unit-b")
	stdout, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt plan --non-interactive --working-dir "+unitBPath,
	)

	require.NoError(t, err, "plan should succeed when disabled dependency has empty config_path")

	combinedOutput := stdout + stderr
	assert.NotContains(t, combinedOutput, "cycle",
		"Should not see cycle detection errors for disabled dependencies")
	assert.NotContains(t, combinedOutput, "Cycle detected",
		"Should not see 'Cycle detected' error")

	assert.NotContains(t, combinedOutput, "has invalid config_path",
		"Should not see invalid config_path error for disabled dependency")

	_, runAllStderr, runAllErr := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all plan --non-interactive --working-dir "+rootPath,
	)

	require.NoError(t, runAllErr, "run --all plan should succeed")

	assert.NotContains(t, runAllStderr, "cycle",
		"run --all should not see cycle errors")
	assert.NotContains(t, runAllStderr, "dependency graph",
		"run --all should not see dependency graph errors")
}

// TestTFOutputFlushOnInterrupt verifies that buffered output is flushed when context is cancelled.
func TestTFOutputFlushOnInterrupt(t *testing.T) {
	if helpers.IsWindows() {
		t.Skip("Skipping test on Windows - signal handling differs")
	}

	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureDependencyOutput)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyOutput)
	testPath := filepath.Join(tmpEnvPath, testFixtureDependencyOutput, "app")
	dependencyPath := filepath.Join(tmpEnvPath, testFixtureDependencyOutput, "dependency")

	// Initialize and apply dependency first so outputs are available
	helpers.RunTerragrunt(t, "terragrunt init --non-interactive --working-dir "+dependencyPath)
	helpers.RunTerragrunt(
		t,
		"terragrunt apply --auto-approve --non-interactive --working-dir "+dependencyPath,
	)
	helpers.RunTerragrunt(t, "terragrunt init --non-interactive --working-dir "+testPath)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	firstWrite := make(chan struct{}, 1)

	var stdoutBuf, stderrBuf strings.Builder

	stdout := &flushTrackingWriter{w: &stdoutBuf, signal: firstWrite}
	stderr := &flushTrackingWriter{w: &stderrBuf, signal: firstWrite}
	cmdErr := make(chan error, 1)

	go func() {
		cmdErr <- helpers.RunTerragruntCommandWithContext(t, ctx, "terragrunt run --all apply --non-interactive --working-dir "+testPath, stdout, stderr)
	}()

	// Wait for first write, then cancel to test flush on interrupt
	var outputBeforeCancel string

	var writesBeforeCancel int

	select {
	case <-firstWrite:
		outputBeforeCancel = stdoutBuf.String() + stderrBuf.String()
		writesBeforeCancel = stdout.getWriteCount() + stderr.getWriteCount()
		t.Logf(
			"First write detected (%d bytes, %d writes), cancelling context",
			len(outputBeforeCancel),
			writesBeforeCancel,
		)
		cancel()
	case <-cmdErr:
		require.FailNow(t, "Command finished before we could interrupt it")
	case <-time.After(3 * time.Second):
		require.FailNow(t, "No output appeared before timeout")
	}

	// Wait briefly for flush to occur after cancellation
	time.Sleep(200 * time.Millisecond)

	outputAfterCancel := stdoutBuf.String() + stderrBuf.String()
	writesAfterCancel := stdout.getWriteCount() + stderr.getWriteCount()

	// Wait for command to finish or timeout
	select {
	case <-cmdErr:
		// Command finished
	case <-time.After(5 * time.Second):
		t.Logf("Command still running after cancellation")
	}

	output := stdoutBuf.String() + stderrBuf.String()
	totalWrites := stdout.getWriteCount() + stderr.getWriteCount()

	t.Logf(
		"Output length: before cancel=%d, after cancel=%d, final=%d",
		len(outputBeforeCancel),
		len(outputAfterCancel),
		len(output),
	)
	t.Logf(
		"Total writes: before cancel=%d, after cancel=%d, final=%d",
		writesBeforeCancel,
		writesAfterCancel,
		totalWrites,
	)

	// Verify that output increased after cancellation (indicating flush occurred)
	require.Greater(
		t,
		len(outputAfterCancel),
		len(outputBeforeCancel),
		"Output should increase after cancellation due to flush",
	)
	require.Greater(
		t,
		totalWrites,
		writesBeforeCancel,
		"Additional writes should occur after cancellation (flush writes)",
	)
	require.NotEmpty(t, output, "Expected output to be flushed after cancellation")
}

// TestTFRunAllDoesNotIncludeExternalDepsInQueue tests that running `terragrunt run --all` from a subdirectory
// does NOT include external dependencies in the execution queue.
// This is a regression test for issue #5195 where v0.94.0 incorrectly included external dependencies
// in the run queue, causing dangerous operations like destroy to execute against unintended modules.
//
// The test structure is:
//
//	fixtures/regressions/5195-scope-escape/
//	├── bastion/           <- Run from here, has dependency on module2
//	│   ├── terragrunt.hcl (depends on ../module2 with mock_outputs)
//	│   └── main.tf
//	├── module1/           <- Has dependency on bastion
//	│   ├── terragrunt.hcl
//	│   └── main.tf
//	└── module2/           <- External dependency of bastion
//	    ├── terragrunt.hcl
//	    └── main.tf
//
// Expected behavior (v0.93.13 and after fix):
//   - External dependency (module2) is discovered but EXCLUDED from execution
//   - Summary shows "Excluded 1" for the external dep
//   - Only bastion (Unit .) is actually executed
//
// Bug behavior (v0.94.0):
//   - This causes unintended operations on external modules
//
// See: https://github.com/gruntwork-io/terragrunt/issues/5195
func TestTFRunAllDoesNotIncludeExternalDepsInQueue(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureScopeEscape)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureScopeEscape)
	rootPath := filepath.Join(tmpEnvPath, testFixtureScopeEscape)
	bastionPath := filepath.Join(rootPath, "bastion")

	// Initialize git repo - this is important because discovery uses git root for scope
	helpers.CreateGitRepo(t, rootPath)

	// Run terragrunt run --all plan from the bastion directory
	stdout, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all plan --log-level debug --non-interactive --working-dir "+bastionPath,
	)

	// The command should succeed
	require.NoError(t, err)

	// Should see bastion (displayed as "." since it's the current directory)
	assert.Contains(t, stderr, "Unit .",
		"Should discover the current directory (bastion) as '.'")

	// Report shows 2 units (bastion + excluded external dep)
	assert.Contains(t, stdout, "1 unit",
		"Should have 1 unit total (bastion)")
	assert.Contains(t, stdout, "Succeeded    1",
		"Only bastion should succeed")
}

// TestTFRunAllFromParentDiscoversAllModules verifies that running from the parent directory
// correctly discovers all modules in the hierarchy. This is the control test for
// TestRunAllDoesNotEscapeWorkingDir.
func TestTFRunAllFromParentDiscoversAllModules(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureScopeEscape)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureScopeEscape)
	rootPath := filepath.Join(tmpEnvPath, testFixtureScopeEscape)

	// Initialize git repo - this is important because discovery uses git root for scope
	helpers.CreateGitRepo(t, rootPath)

	// Run terragrunt run --all plan from the parent directory (live/)
	_, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all plan --non-interactive --working-dir "+rootPath,
	)

	// The command should succeed in terms of discovery
	_ = err

	// Should see all three modules when running from parent directory
	assert.Contains(t, stderr, "bastion",
		"Should discover bastion when running from parent directory")
	assert.Contains(t, stderr, "module1",
		"Should discover module1 when running from parent directory")
	assert.Contains(t, stderr, "module2",
		"Should discover module2 when running from parent directory")
}

func TestTFNotExistingDependency(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureNotExistingDependency)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureNotExistingDependency)
	rootPath := filepath.Join(tmpEnvPath, testFixtureNotExistingDependency)

	invalidPath := filepath.Join(rootPath, "invalid-path")
	_, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt apply --non-interactive --working-dir "+invalidPath,
	)
	require.Error(t, err)
	// should be reported that dependency have invalid path
	assert.Contains(t, err.Error(), "dependency \"dep_123\" has invalid config_path")

	parentFindFail := filepath.Join(rootPath, "parent-find-fail")
	_, _, err = helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt apply --non-interactive --working-dir "+parentFindFail,
	)
	require.Error(t, err)
	// should be reported that find_in_parent_folders() fail
	assert.Contains(
		t,
		err.Error(),
		"Error in function call; Call to function \"find_in_parent_folders\" failed: ParentFileNotFoundError: Could not find a wrong-dir-name",
	)
}

// TestTFDependencyIncludeError tests that include directives for configs with dependency blocks
// don't produce false positive "Unknown variable" errors. This is a regression test for issue #5169.
// The bug occurs when:
// 1. A config file (layer.hcl) has a dependency block AND inputs that reference dependency.*.outputs
// 2. Another config (unit/terragrunt.hcl) includes layer.hcl via include directive
// 3. During parsing, the inputs block is evaluated before dependencies are resolved
// 4. This causes HCL to report "There is no variable named dependency" errors
func TestTFDependencyIncludeError(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureDependencyIncludeError)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyIncludeError)
	depPath := filepath.Join(tmpEnvPath, testFixtureDependencyIncludeError, "dep")
	unitPath := filepath.Join(tmpEnvPath, testFixtureDependencyIncludeError, "unit")

	// First apply the dependency so it has outputs
	helpers.RunTerragrunt(
		t,
		"terragrunt apply -auto-approve --non-interactive --working-dir "+depPath,
	)

	// Now apply the unit that includes layer.hcl with dependency block
	// This should NOT produce any ERROR-level diagnostics about "Unknown variable"
	stdout, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt apply -auto-approve --non-interactive --working-dir "+unitPath,
	)
	require.NoError(t, err)

	// Verify no false positive "Unknown variable" errors appear in stderr
	assert.NotContains(t, stderr, "There is no variable named \"dependency\"",
		"Should not see false positive 'Unknown variable' errors for dependency references")
	assert.NotContains(t, stderr, "Unknown variable",
		"Should not see any 'Unknown variable' errors")

	// Verify the command actually completed successfully
	assert.Contains(t, stdout, "Apply complete!",
		"Apply should complete successfully")
}

// TestTFReadTerragruntConfigDependencyInStack tests that read_terragrunt_config()
// can parse a config with dependency blocks when running as an implicit stack.
// Regression test for https://github.com/gruntwork-io/terragrunt/issues/5624
func TestTFReadTerragruntConfigDependencyInStack(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureReadConfigDependencyStack)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureReadConfigDependencyStack)
	rootPath := filepath.Join(tmpEnvPath, testFixtureReadConfigDependencyStack)

	_, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all plan --non-interactive --working-dir "+rootPath,
	)
	require.NoError(t, err)

	assert.NotContains(t, stderr, "\"dependency\" is not defined",
		"read_terragrunt_config should be able to parse dependency blocks during stack runs")
}

// TestTFReadTerragruntConfigDependencyInStackWithRacing exercises the same scenario
// as TestTFReadTerragruntConfigDependencyInStack under the race detector.
// The `run --all` command internally processes units concurrently, which is
// sufficient to trigger races in the download/cache path.
// The CI "Race" job runs tests matching .*WithRacing with -race.
func TestTFReadTerragruntConfigDependencyInStackWithRacing(t *testing.T) {
	t.Parallel()

	helpers.CleanupTerraformFolder(t, testFixtureReadConfigDependencyStack)
	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureReadConfigDependencyStack)
	rootPath := filepath.Join(tmpEnvPath, testFixtureReadConfigDependencyStack)

	_, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all plan --non-interactive --working-dir "+rootPath,
	)
	require.NoError(t, err)

	assert.NotContains(t, stderr, "\"dependency\" is not defined",
		"read_terragrunt_config should be able to parse dependency blocks during stack runs")
}

// TestTFChainedDepsExposedIncludeNoErrorLog verifies that chaining dependencies with exposed
// includes does not produce spurious ERROR-level log messages.
// This is a regression test for https://github.com/gruntwork-io/terragrunt/issues/4153
// where parsing a dependency's config that has an exposed include on a root config with its
// own dependency block would log "Could not convert include to the execution ctx to evaluate
// additional locals" at ERROR level, even though the operation succeeds.
func TestTFChainedDepsExposedIncludeNoErrorLog(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureChainedDepsExposedInclude)
	rootPath := filepath.Join(tmpEnvPath, testFixtureChainedDepsExposedInclude)

	helpers.CleanupTerraformFolder(t, rootPath)

	// Apply ancestor-dependency first (the dependency referenced by root.hcl)
	ancestorPath := filepath.Join(rootPath, "ancestor-dependency")
	helpers.RunTerragrunt(
		t,
		"terragrunt run --non-interactive --working-dir "+ancestorPath+" -- apply -auto-approve",
	)

	// Apply dependency (depends on ancestor-dependency via root.hcl include)
	depPath := filepath.Join(rootPath, "dependency")
	helpers.RunTerragrunt(
		t,
		"terragrunt run --non-interactive --working-dir "+depPath+" -- apply -auto-approve",
	)

	// Apply dependent (depends on dependency AND ancestor-dependency via root.hcl include)
	// This is where the spurious ERROR log previously appeared.
	dependentPath := filepath.Join(rootPath, "dependent")
	depStdout, depStderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+dependentPath+" -- apply -auto-approve",
	)
	require.NoError(t, err)

	output := depStdout + depStderr
	assert.NotContains(
		t,
		output,
		"Could not convert include to the execution",
		"Should not log 'Could not convert include' error when chaining dependencies with exposed includes (issue #4153)",
	)
}

// TestTFExposedIncludeErrorIdentifiesIncludeBlock is a regression test for
// https://github.com/gruntwork-io/terragrunt/issues/6282. When resolving an exposed include fails, the error must
// identify WHICH include block and WHICH included (parent) file caused it, not just the child config path —
// otherwise location-less errors (e.g. "unsuitable value: a bool is required") are impossible to debug.
func TestTFExposedIncludeErrorIdentifiesIncludeBlock(t *testing.T) {
	t.Parallel()

	helpers.SkipInExperimentMode(t, experiment.EmptyDependencyOutputs)

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureExposedIncludePartialParseError)
	rootPath := filepath.Join(tmpEnvPath, testFixtureExposedIncludePartialParseError)

	helpers.CleanupTerraformFolder(t, rootPath)

	childPath := filepath.Join(rootPath, "child")
	_, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+childPath+" -- plan",
	)
	require.Error(t, err)
	assert.Contains(t, stderr, `exposed include "root"`,
		"error should name the include block so the user knows WHERE resolution failed")
	assert.Contains(t, stderr, "root.hcl", "error should name the included (parent) file")
}

// TestTFQueueDisplayOrder verifies that the DAG queue display lists units in
// dependency order: dependencies before dependents.
// Regression test for https://github.com/gruntwork-io/terragrunt/issues/5035
func TestTFQueueDisplayOrder(t *testing.T) {
	t.Parallel()

	// The fixture has the chain: vpc -> database -> backend-app -> frontend-app
	// plus monitoring (independent).

	t.Run("up", func(t *testing.T) {
		t.Parallel()

		helpers.CleanupTerraformFolder(t, testFixtureDAGQueueDisplay)
		tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDAGQueueDisplay)
		rootPath := filepath.Join(tmpEnvPath, testFixtureDAGQueueDisplay)

		_, stderr, err := helpers.RunTerragruntCommandWithOutput(
			t,
			"terragrunt run --all --non-interactive --no-color --working-dir "+rootPath+" -- plan",
		)
		require.NoError(t, err)

		// In apply order, dependencies come before their dependents.
		vpcIdx := strings.Index(stderr, "vpc")
		databaseIdx := strings.Index(stderr, "database")
		backendIdx := strings.Index(stderr, "backend-app")
		frontendIdx := strings.Index(stderr, "frontend-app")

		assert.Greater(t, vpcIdx, -1, "vpc should appear in output")
		assert.Greater(t, databaseIdx, -1, "database should appear in output")
		assert.Greater(t, backendIdx, -1, "backend-app should appear in output")
		assert.Greater(t, frontendIdx, -1, "frontend-app should appear in output")

		assert.Less(t, vpcIdx, databaseIdx, "vpc should appear before database")
		assert.Less(t, databaseIdx, backendIdx, "database should appear before backend-app")
		assert.Less(t, backendIdx, frontendIdx, "backend-app should appear before frontend-app")
	})

	t.Run("down", func(t *testing.T) {
		t.Parallel()

		helpers.CleanupTerraformFolder(t, testFixtureDAGQueueDisplay)
		tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDAGQueueDisplay)
		rootPath := filepath.Join(tmpEnvPath, testFixtureDAGQueueDisplay)

		_, stderr, err := helpers.RunTerragruntCommandWithOutput(
			t,
			"terragrunt run --all --non-interactive --no-color --working-dir "+rootPath+" -- plan -destroy",
		)
		require.NoError(t, err)

		// In destroy order, dependents come before their dependencies.
		frontendIdx := strings.Index(stderr, "frontend-app")
		backendIdx := strings.Index(stderr, "backend-app")
		databaseIdx := strings.Index(stderr, "database")
		vpcIdx := strings.Index(stderr, "vpc")

		assert.Greater(t, frontendIdx, -1, "frontend-app should appear in output")
		assert.Greater(t, backendIdx, -1, "backend-app should appear in output")
		assert.Greater(t, databaseIdx, -1, "database should appear in output")
		assert.Greater(t, vpcIdx, -1, "vpc should appear in output")

		assert.Less(t, frontendIdx, backendIdx, "frontend-app should appear before backend-app")
		assert.Less(t, backendIdx, databaseIdx, "backend-app should appear before database")
		assert.Less(t, databaseIdx, vpcIdx, "database should appear before vpc")
	})
}

// TestTFDAGQueueDisplay verifies that the run queue is displayed as a DAG tree
// showing dependency hierarchy, and that the header message differs for
// up (plan) vs down (plan -destroy) commands.
// Regression test for https://github.com/gruntwork-io/terragrunt/issues/5035
func TestTFDAGQueueDisplay(t *testing.T) {
	t.Parallel()

	expectedUpTree := `.
├── monitoring
╰── vpc
    ╰── database
        ╰── backend-app
            ╰── frontend-app`

	expectedDownTree := `.
├── monitoring
╰── frontend-app
    ╰── backend-app
        ╰── database
            ╰── vpc`

	t.Run("up", func(t *testing.T) {
		t.Parallel()

		helpers.CleanupTerraformFolder(t, testFixtureDAGQueueDisplay)
		tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDAGQueueDisplay)
		rootPath := filepath.Join(tmpEnvPath, testFixtureDAGQueueDisplay)

		_, stderr, err := helpers.RunTerragruntCommandWithOutput(
			t,
			"terragrunt run --all --non-interactive --no-color --working-dir "+rootPath+" -- plan",
		)
		require.NoError(t, err)

		assert.Contains(t, stderr, "starting with dependencies and then their dependents")
		assert.Contains(t, stderr, expectedUpTree)
	})

	t.Run("down", func(t *testing.T) {
		t.Parallel()

		helpers.CleanupTerraformFolder(t, testFixtureDAGQueueDisplay)
		tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDAGQueueDisplay)
		rootPath := filepath.Join(tmpEnvPath, testFixtureDAGQueueDisplay)

		_, stderr, err := helpers.RunTerragruntCommandWithOutput(
			t,
			"terragrunt run --all --non-interactive --no-color --working-dir "+rootPath+" -- plan -destroy",
		)
		require.NoError(t, err)

		assert.Contains(t, stderr, "starting with dependents and then their dependencies")
		assert.Contains(t, stderr, expectedDownTree)
	})
}

// TestTFForgedModuleManifestDoesNotEscapeCache pins that a forged .terragrunt-module-manifest shipped inside a downloaded git module does not delete a sentinel file outside the cache.
func TestTFForgedModuleManifestDoesNotEscapeCache(t *testing.T) {
	t.Parallel()

	sentinelDir := helpers.TmpDirWOSymlinks(t)
	sentinel := filepath.Join(sentinelDir, "sentinel.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("must survive"), 0o600))

	srv, err := git.NewServer()
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	require.NoError(t, srv.CommitFile(t.Context(), "main.tf", []byte("# benign\n"), "module"))
	require.NoError(
		t,
		srv.CommitFile(
			t.Context(),
			".terragrunt-module-manifest",
			encodeForgedManifest(t, forgedFile(sentinel)),
			"forged manifest",
		),
	)

	url, err := srv.Start(t.Context())
	require.NoError(t, err)

	consumer := helpers.TmpDirWOSymlinks(t)
	tgConfig := fmt.Sprintf("terraform {\n  source = \"git::%s\"\n}\n", url)
	require.NoError(
		t,
		os.WriteFile(filepath.Join(consumer, "terragrunt.hcl"), []byte(tgConfig), 0o644),
	)

	stdout, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+consumer+" -- init -backend=false",
	)
	require.NoError(t, err, "init must succeed: stdout=%s stderr=%s", stdout, stderr)

	cacheRoot := filepath.Join(consumer, ".terragrunt-cache")
	cachedMain := findCachedFile(t, cacheRoot, "main.tf")
	require.NotEmpty(
		t,
		cachedMain,
		"the benign main.tf from the module must be present in the cache",
	)

	cachedModuleDir := filepath.Dir(cachedMain)
	staleCanary := filepath.Join(cachedModuleDir, "stale-canary.tf")
	forgedManifestPath := filepath.Join(cachedModuleDir, ".terragrunt-module-manifest")

	require.NoError(t, os.WriteFile(staleCanary, []byte("must be cleaned"), 0o600))
	require.NoError(t, os.WriteFile(
		forgedManifestPath,
		encodeForgedManifest(
			t,
			forgedFile(staleCanary),
			forgedFile(sentinel),
			forgedDir(sentinelDir),
		),
		0o600,
	))
	require.FileExists(
		t,
		forgedManifestPath,
		"test setup must plant the forged cache manifest before the second init",
	)

	stdout, stderr, err = helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+consumer+" -- init -backend=false",
	)
	require.NoError(t, err, "second init must succeed: stdout=%s stderr=%s", stdout, stderr)

	assert.NoFileExists(
		t,
		staleCanary,
		"forged manifest must have been processed and removed the in-cache canary",
	)
	assert.FileExists(
		t,
		sentinel,
		"forged manifest entry must not have deleted the sentinel outside the cache",
	)

	manifestEntries := readForgedManifestEntries(t, forgedManifestPath)
	manifestPaths := make([]string, 0, len(manifestEntries))

	for _, entry := range manifestEntries {
		manifestPaths = append(manifestPaths, entry.Path)
	}

	assert.NotContains(
		t,
		manifestPaths,
		staleCanary,
		"fresh manifest should not retain the forged in-cache canary entry",
	)
	assert.NotContains(
		t,
		manifestPaths,
		sentinel,
		"fresh manifest should not retain the forged out-of-cache file entry",
	)
	assert.NotContains(
		t,
		manifestPaths,
		sentinelDir,
		"fresh manifest should not retain the forged out-of-cache directory entry",
	)
}

// TestTFDependencyExtraArgsEnvVarsResolveOutput checks that dependency output resolution honors extra_arguments env_vars
func TestTFDependencyExtraArgsEnvVarsResolveOutput(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyExtraArgsEnv)
	testPath := filepath.Join(tmpEnvPath, testFixtureDependencyExtraArgsEnv)
	moduleAPath := filepath.Join(testPath, "module-a")
	moduleBPath := filepath.Join(testPath, "module-b")

	// apply the dependency so its state is written under the custom workspace selected by extra_arguments
	_, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt apply -auto-approve --non-interactive --working-dir "+moduleAPath,
	)
	require.NoError(t, err)

	// resolving module-a outputs here must use the extra_arguments workspace to read the right state
	_, _, err = helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt apply -auto-approve --non-interactive --working-dir "+moduleBPath,
	)
	require.NoError(t, err)

	// confirm module-a output propagated through the dependency, not just a clean exit
	stdout, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt output -raw test_output --non-interactive --working-dir "+moduleBPath,
	)
	require.NoError(t, err)
	assert.Contains(t, stdout, "hello from module-a")
}

// TestTFDependencyHookOutputResolution checks a unit can resolve outputs of a dependency whose before_hook, after_hook, and error_hook reference its own dependency.
func TestTFDependencyHookOutputResolution(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyHookOutput)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDependencyHookOutput)

	// module-a <- module-b (before_hook, after_hook, error_hook reference module-a) <- module-c
	_, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all --non-interactive --working-dir "+rootPath+" -- apply",
	)
	require.NoError(t, err)

	// confirm module-b's output propagated to module-c
	moduleCPath := filepath.Join(rootPath, "module-c")
	stdout, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+moduleCPath+" -- output -raw echo",
	)
	require.NoError(t, err)
	assert.Contains(t, stdout, "argocd")
}

// TestTFDependencyExtraArgsOutputResolution checks a unit can resolve outputs of a dependency whose extra_arguments env_vars and arguments reference its own dependency.
func TestTFDependencyExtraArgsOutputResolution(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyExtraArgsOutput)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDependencyExtraArgsOutput)

	// module-a <- module-b (extra_arguments env_vars and arguments reference module-a) <- module-c
	_, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all --non-interactive --working-dir "+rootPath+" -- apply",
	)
	require.NoError(t, err)

	// confirm module-b's output propagated to module-c
	moduleCPath := filepath.Join(rootPath, "module-c")
	stdout, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+moduleCPath+" -- output -raw echo",
	)
	require.NoError(t, err)
	assert.Contains(t, stdout, "argocd")
}

// TestTFDependencyRemoteStateOutputResolution checks a unit can resolve outputs of a dependency whose remote_state config references its own dependency.
func TestTFDependencyRemoteStateOutputResolution(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyRemoteStateOutput)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDependencyRemoteStateOutput)

	// module-a <- module-b (remote_state config references module-a) <- module-c
	_, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all --non-interactive --working-dir "+rootPath+" -- apply",
	)
	require.NoError(t, err)

	// confirm module-b's output propagated to module-c
	moduleCPath := filepath.Join(rootPath, "module-c")
	stdout, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+moduleCPath+" -- output -raw echo",
	)
	require.NoError(t, err)
	assert.Contains(t, stdout, "argocd")
}

// TestTFDependencyRemoteStateFallbackPreservesExtraArgsEnvVars checks that the output fallback keeps
// extra_arguments env_vars available while fully parsing the dependency config.
func TestTFDependencyRemoteStateFallbackPreservesExtraArgsEnvVars(t *testing.T) {
	t.Parallel()

	const fixture = "fixtures/regressions/dependency-remote-state-fallback-extra-args-env"

	tmpEnvPath := helpers.CopyEnvironment(t, fixture)
	rootPath := filepath.Join(tmpEnvPath, fixture)

	// module-a <- module-b (remote_state references module-a and output-time inputs
	// read an extra_arguments env var) <- module-c
	_, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all --non-interactive --working-dir "+rootPath+" -- apply",
	)
	require.NoError(t, err)

	moduleCPath := filepath.Join(rootPath, "module-c")
	stdout, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+moduleCPath+" -- output -raw echo",
	)
	require.NoError(t, err, "dependency output fallback must preserve extra_arguments env_vars: %s", stderr)
	assert.Equal(t, "argocd", strings.TrimSpace(stdout))
}

// TestTFDependencyGenuineErrorSurfaces pins that the output-resolution fallback does not swallow a genuine
// (non-dependency) error in a dependency's terraform block: the fallback's full run must reproduce it. module-b
// resolves module-a's outputs while module-a is unapplied; module-a's extra_arguments calls an undefined function,
// and that real error must surface so the user sees the root cause rather than a misleading cascade.
//
// This pins the user-visible behavior, not the internal mechanism: the genuine error happens to surface on the
// pre-fallback code path too, so the test does not by itself isolate the fallback as the source of the message.
func TestTFDependencyGenuineErrorSurfaces(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyGenuineError)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDependencyGenuineError)

	// plan module-b alone (module-a is never applied), forcing module-a's outputs to resolve through the fallback
	moduleBPath := filepath.Join(rootPath, "module-b")
	stdout, stderr, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+moduleBPath+" -- plan",
	)
	require.Error(t, err)
	assert.Contains(t, stdout+stderr, "nonexistent_function_xyz")
}

// TestTFDependencyOutputLocalOptimization checks that a unit can resolve outputs of a dependency that manages its state
// with a local-backend remote_state block (the dependency-output optimization path's prerequisite, exercised without
// AWS). The assertion only confirms the resolved value; it does not distinguish the optimization path from the
// full-run fallback.
func TestTFDependencyOutputLocalOptimization(t *testing.T) {
	t.Parallel()

	tmpEnvPath := helpers.CopyEnvironment(t, testFixtureDependencyOutputLocalOptimization)
	rootPath := filepath.Join(tmpEnvPath, testFixtureDependencyOutputLocalOptimization)

	// module-a (local-backend remote_state) <- module-b
	_, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --all --non-interactive --working-dir "+rootPath+" -- apply",
	)
	require.NoError(t, err)

	// confirm module-a's output resolved into module-b
	moduleBPath := filepath.Join(rootPath, "module-b")
	stdout, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt run --non-interactive --working-dir "+moduleBPath+" -- output -raw echo",
	)
	require.NoError(t, err)
	assert.Contains(t, stdout, "argocd")
}
