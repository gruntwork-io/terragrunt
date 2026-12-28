package test_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers"
)

const testFixtureCommandsVariable = "fixtures/commands-variable"

func TestCommandsVariableInUnitIncludeAndRead(t *testing.T) {
	t.Parallel()

	root := copyCommandsVariableFixture(t)

	inputs := renderCommandsVariableInputs(t, filepath.Join(root, "live", "app"))

	require.Equal(t, map[string]any{
		"vars":                 commandList(config.TerraformCommandsNeedVars),
		"locking":              commandList(config.TerraformCommandsNeedLocking),
		"input":                commandList(config.TerraformCommandsNeedInput),
		"parallelism":          commandList(config.TerraformCommandsNeedParallelism),
		"indexed":              commandList(config.TerraformCommandsNeedVars),
		"function_vars":        commandList(config.TerraformCommandsNeedVars),
		"function_locking":     commandList(config.TerraformCommandsNeedLocking),
		"function_input":       commandList(config.TerraformCommandsNeedInput),
		"function_parallelism": commandList(config.TerraformCommandsNeedParallelism),
		"env_input":            commandList(config.TerraformCommandsNeedInput),
		"root_locking":         commandList(config.TerraformCommandsNeedLocking),
		"plan_accepts_vars":    true,
		"not_defined":          "not-defined",
	}, inputs)
}

func TestCommandsVariableInRenderAll(t *testing.T) {
	t.Parallel()

	root := copyCommandsVariableFixture(t)
	workingDir := filepath.Join(root, "live")

	helpers.RunTerragrunt(
		t,
		"terragrunt render --all --format json --write --non-interactive --working-dir "+workingDir,
	)

	rendered, err := os.ReadFile(filepath.Join(workingDir, "json", "terragrunt.rendered.json"))
	require.NoError(t, err)

	require.Equal(t, map[string]any{
		"vars":    commandList(config.TerraformCommandsNeedVars),
		"indexed": commandList(config.TerraformCommandsNeedParallelism),
	}, commandsVariableInputs(t, rendered))
}

func TestCommandsVariableInGeneratedStack(t *testing.T) {
	t.Parallel()

	root := copyCommandsVariableFixture(t)
	stackDir := filepath.Join(root, "stack", "live")
	unitDir := filepath.Join(stackDir, config.StackDir, "app")

	helpers.RunTerragrunt(t, "terragrunt stack generate --working-dir "+stackDir)

	require.Equal(t, map[string]any{
		"vars":        commandList(config.TerraformCommandsNeedVars),
		"locking":     commandList(config.TerraformCommandsNeedLocking),
		"input":       commandList(config.TerraformCommandsNeedInput),
		"parallelism": commandList(config.TerraformCommandsNeedParallelism),
	}, renderCommandsVariableInputs(t, unitDir))
}

func TestCommandsVariableInFileReadByGeneratedStack(t *testing.T) {
	t.Parallel()

	root := copyCommandsVariableFixture(t)
	stackDir := filepath.Join(root, "stack-read", "live")
	unitDir := filepath.Join(stackDir, config.StackDir, "app")

	helpers.RunTerragrunt(t, "terragrunt stack generate --working-dir "+stackDir)

	require.Equal(t, map[string]any{
		"read_vars":  commandList(config.TerraformCommandsNeedVars),
		"read_input": commandList(config.TerraformCommandsNeedInput),
	}, renderCommandsVariableInputs(t, unitDir))
}

func TestCommandsVariableInGeneratedStackInclude(t *testing.T) {
	t.Parallel()

	root := copyCommandsVariableFixture(t)
	stackDir := filepath.Join(root, "stack-include", "live")
	rootDir := filepath.Join(stackDir, config.StackDir, "root")
	appDir := filepath.Join(stackDir, config.StackDir, "catalog-"+config.TerraformCommandsNeedParallelism[0])

	helpers.RunTerragrunt(t, "terragrunt stack generate --working-dir "+stackDir)

	require.Equal(
		t,
		map[string]any{"list": commandList(config.TerraformCommandsNeedLocking)},
		renderCommandsVariableInputs(t, rootDir),
	)
	require.Equal(
		t,
		map[string]any{"list": commandList(config.TerraformCommandsNeedInput)},
		renderCommandsVariableInputs(t, appDir),
	)
}

func TestCommandsVariableInStackIncludeDiscovery(t *testing.T) {
	t.Parallel()

	root := copyCommandsVariableFixture(t)
	units := "live/" + config.StackDir + "/"

	require.Equal(
		t,
		map[string][]string{
			"consumer": {units + "root", units + "catalog-" + config.TerraformCommandsNeedParallelism[0]},
		},
		findCommandsVariableDependencies(t, filepath.Join(root, "stack-include")),
	)
}

func TestCommandsVariableInGeneratedAutoInclude(t *testing.T) {
	t.Parallel()

	root := copyCommandsVariableFixture(t)
	stackDir := filepath.Join(root, "autoinclude", "live")
	unitDir := filepath.Join(stackDir, config.StackDir, "app")

	helpers.RunTerragrunt(t, "terragrunt stack generate --working-dir "+stackDir)

	require.Equal(t, map[string]any{
		"unit":      "app",
		"auto_vars": commandList(config.TerraformCommandsNeedVars),
	}, renderCommandsVariableInputs(t, unitDir))
}

func TestCommandsVariableInStackDependencyDiscovery(t *testing.T) {
	t.Parallel()

	root := copyCommandsVariableFixture(t)
	workingDir := filepath.Join(root, "discovery")
	unitName := config.TerraformCommandsNeedParallelism[0] + "-" + config.TerraformCommandsNeedInput[0]

	helpers.RunTerragrunt(
		t,
		"terragrunt stack generate --working-dir "+filepath.Join(workingDir, "live"),
	)

	require.Equal(
		t,
		map[string][]string{"consumer": {"live/" + config.StackDir + "/" + unitName}},
		findCommandsVariableDependencies(t, workingDir),
	)
}

func findCommandsVariableDependencies(t *testing.T, workingDir string) map[string][]string {
	t.Helper()

	stdout, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt find --dag --dependencies --json --non-interactive --working-dir "+workingDir,
	)
	require.NoError(t, err)

	var components []struct {
		Path         string   `json:"path"`
		Dependencies []string `json:"dependencies"`
	}

	require.NoError(t, json.Unmarshal([]byte(stdout), &components))

	dependencies := map[string][]string{}

	for _, component := range components {
		for _, dependency := range component.Dependencies {
			path := filepath.ToSlash(component.Path)
			dependencies[path] = append(dependencies[path], filepath.ToSlash(dependency))
		}
	}

	return dependencies
}

func copyCommandsVariableFixture(t *testing.T) string {
	t.Helper()

	tmpEnvPath, err := filepath.EvalSymlinks(helpers.CopyEnvironment(t, testFixtureCommandsVariable))
	require.NoError(t, err)

	return filepath.Join(tmpEnvPath, testFixtureCommandsVariable)
}

func renderCommandsVariableInputs(t *testing.T, unitDir string) map[string]any {
	t.Helper()

	stdout, _, err := helpers.RunTerragruntCommandWithOutput(
		t,
		"terragrunt render --format json --non-interactive --working-dir "+unitDir,
	)
	require.NoError(t, err)

	return commandsVariableInputs(t, []byte(stdout))
}

func commandsVariableInputs(t *testing.T, renderedJSON []byte) map[string]any {
	t.Helper()

	var rendered struct {
		Inputs map[string]any `json:"inputs"`
	}

	require.NoError(t, json.Unmarshal(renderedJSON, &rendered))

	return rendered.Inputs
}

func commandList(items []string) []any {
	list := make([]any, 0, len(items))
	for _, item := range items {
		list = append(list, item)
	}

	return list
}
