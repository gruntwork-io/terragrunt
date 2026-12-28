package config_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/ctyhelper"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	inthclparse "github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/worker"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

func TestCommandsVariableInUnitIncludeAndRead(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	cfgPath := filepath.Join(root, "live", "app", config.DefaultTerragruntConfigPath)

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.Equal(t, map[string]any{
		"vars":                 anyList(config.TerraformCommandsNeedVars),
		"locking":              anyList(config.TerraformCommandsNeedLocking),
		"input":                anyList(config.TerraformCommandsNeedInput),
		"parallelism":          anyList(config.TerraformCommandsNeedParallelism),
		"indexed":              anyList(config.TerraformCommandsNeedVars),
		"function_vars":        anyList(config.TerraformCommandsNeedVars),
		"function_locking":     anyList(config.TerraformCommandsNeedLocking),
		"function_input":       anyList(config.TerraformCommandsNeedInput),
		"function_parallelism": anyList(config.TerraformCommandsNeedParallelism),
		"env_input":            anyList(config.TerraformCommandsNeedInput),
		"root_locking":         anyList(config.TerraformCommandsNeedLocking),
		"plan_accepts_vars":    true,
		"not_defined":          "not-defined",
	}, cfg.Inputs)
}

func TestCommandsVariableInHookAndExtraArguments(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	cfgPath := filepath.Join(root, "live", "app", config.DefaultTerragruntConfigPath)

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.NotNil(t, cfg.Terraform)
	require.Len(t, cfg.Terraform.ExtraArgs, 1)
	require.Len(t, cfg.Terraform.BeforeHooks, 1)

	require.Equal(t, config.TerraformCommandsNeedLocking, cfg.Terraform.ExtraArgs[0].Commands)
	require.Equal(t, config.TerraformCommandsNeedVars, cfg.Terraform.BeforeHooks[0].Commands)
}

func TestCommandsVariableInJSONConfig(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	cfgPath := filepath.Join(root, "live", "json", config.DefaultTerragruntJSONConfigPath)

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.Equal(t, map[string]any{
		"vars":    anyList(config.TerraformCommandsNeedVars),
		"indexed": anyList(config.TerraformCommandsNeedParallelism),
	}, cfg.Inputs)
}

func TestCommandsVariableInDependencyBlock(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	cfgPath := filepath.Join(root, "dependency", "app", config.DefaultTerragruntConfigPath)

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.Equal(t, map[string]any{"db_input": anyList(config.TerraformCommandsNeedInput)}, cfg.Inputs)
}

func TestCommandsVariableInPartialParse(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	cfgPath := filepath.Join(root, "live", "app", config.DefaultTerragruntConfigPath)

	ctx, pctx := newCommandsParsingContext(t, cfgPath)
	pctx = pctx.WithDecodeList(config.TerraformBlock)

	cfg, err := new(config.Store).ResolvePartialConfig(ctx, logger.CreateLogger(), v, pctx, cfgPath)
	require.NoError(t, err)
	require.NotNil(t, cfg.Terraform)
	require.Len(t, cfg.Terraform.BeforeHooks, 1)

	require.Equal(t, config.TerraformCommandsNeedVars, cfg.Terraform.BeforeHooks[0].Commands)
}

func TestCommandsVariableInValuesFile(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	cfgPath := filepath.Join(root, "values", "app", config.DefaultTerragruntConfigPath)

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.Equal(t, map[string]any{"from_values": anyList(config.TerraformCommandsNeedParallelism)}, cfg.Inputs)
}

func TestCommandsVariableAsWholeObject(t *testing.T) {
	t.Parallel()

	const unit = `
locals {
  names = keys(commands)
}

inputs = {
  names = local.names
  all   = commands
}
`

	root := venvtest.Root("/fixture")
	cfgPath := filepath.Join(root, config.DefaultTerragruntConfigPath)
	v := venv.MemVenv().WithFS(memFS(root, map[string]string{config.DefaultTerragruntConfigPath: unit})(t))

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.Equal(t, map[string]any{
		"names": []any{"accept_input", "accept_locking", "accept_parallelism", "accept_vars"},
		"all": map[string]any{
			"accept_vars":        anyList(config.TerraformCommandsNeedVars),
			"accept_locking":     anyList(config.TerraformCommandsNeedLocking),
			"accept_input":       anyList(config.TerraformCommandsNeedInput),
			"accept_parallelism": anyList(config.TerraformCommandsNeedParallelism),
		},
	}, cfg.Inputs)
}

func TestCommandsVariableInStackFile(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	stackPath := filepath.Join(root, "stack", "live", config.DefaultStackFile)

	ctx, pctx := newCommandsParsingContext(t, stackPath)

	stack, err := config.ReadStackConfigFile(ctx, logger.CreateLogger(), v, new(config.Store), pctx, stackPath)
	require.NoError(t, err)
	require.Len(t, stack.Units, 1)
	require.NotNil(t, stack.Units[0].Values)

	values, err := ctyhelper.ParseCtyValueToMap(*stack.Units[0].Values)
	require.NoError(t, err)

	require.Equal(t, map[string]any{
		"vars":    anyList(config.TerraformCommandsNeedVars),
		"locking": anyList(config.TerraformCommandsNeedLocking),
		"input":   anyList(config.TerraformCommandsNeedInput),
	}, values)
}

func TestCommandsVariableInGeneratedStack(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	stackDir := filepath.Join(root, "stack", "live")
	cfgPath := filepath.Join(stackDir, config.StackDir, "app", config.DefaultTerragruntConfigPath)

	generateCommandsStack(t, v, stackDir)

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.Equal(t, map[string]any{
		"vars":        anyList(config.TerraformCommandsNeedVars),
		"locking":     anyList(config.TerraformCommandsNeedLocking),
		"input":       anyList(config.TerraformCommandsNeedInput),
		"parallelism": anyList(config.TerraformCommandsNeedParallelism),
	}, cfg.Inputs)
}

func TestCommandsVariableInAutoIncludeBlock(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	stackDir := filepath.Join(root, "autoinclude", "live")
	cfgPath := filepath.Join(stackDir, config.StackDir, "app", config.DefaultTerragruntConfigPath)

	generateCommandsStack(t, v, stackDir)

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.Equal(t, map[string]any{
		"unit":      "app",
		"auto_vars": anyList(config.TerraformCommandsNeedVars),
	}, cfg.Inputs)
}

func TestCommandsVariableInAutoIncludeDependencyExpansion(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	stackDir := filepath.Join(root, "autoinclude-expansion", "live")
	cfgPath := filepath.Join(stackDir, config.StackDir, "app", config.DefaultTerragruntConfigPath)

	generateCommandsStack(t, v, stackDir, experiment.StackDependencies)

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.ElementsMatch(t, anyList(config.TerraformCommandsNeedParallelism), cfg.Inputs["db_commands"])
}

func TestCommandsVariableInAutoIncludeDependencyConfigPath(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	stackDir := filepath.Join(root, "autoinclude-dependency", "live")

	generateCommandsStack(t, v, stackDir, experiment.StackDependencies)

	paths, err := inthclparse.AutoIncludeDependencyPaths(v.FS, filepath.Join(stackDir, config.StackDir, "app"))
	require.NoError(t, err)

	want := filepath.Join(stackDir, config.StackDir, config.TerraformCommandsNeedParallelism[0])

	require.Equal(t, []string{want}, paths)
}

func TestCommandsVariableInStackLocals(t *testing.T) {
	t.Parallel()

	v, root := commandsFixture(t)
	stackPath := filepath.Join(root, "stack-locals", config.DefaultStackFile)

	ctx, pctx := newTestParsingContext(t, stackPath)

	stack, err := config.ReadStackConfigFile(ctx, logger.CreateLogger(), v, new(config.Store), pctx, stackPath)
	require.NoError(t, err)
	require.Len(t, stack.Units, 1)
	require.NotNil(t, stack.Units[0].Values)

	values, err := ctyhelper.ParseCtyValueToMap(*stack.Units[0].Values)
	require.NoError(t, err)

	require.Equal(t, map[string]any{"vars": anyList(config.TerraformCommandsNeedVars)}, values)
}

func TestCommandsVariableBesideLocalAndIteratorNamedCommands(t *testing.T) {
	t.Parallel()

	const unit = `
locals {
  commands = ["plan"]
  upper    = [for commands in ["plan"] : upper(commands)]
}

inputs = {
  local_commands = local.commands
  upper          = local.upper
  vars           = commands.accept_vars
}
`

	root := venvtest.Root("/fixture")
	cfgPath := filepath.Join(root, config.DefaultTerragruntConfigPath)
	v := venv.MemVenv().WithFS(memFS(root, map[string]string{config.DefaultTerragruntConfigPath: unit})(t))

	cfg := parseCommandsUnit(t, v, cfgPath)

	require.Equal(t, map[string]any{
		"local_commands": []any{"plan"},
		"upper":          []any{"PLAN"},
		"vars":           anyList(config.TerraformCommandsNeedVars),
	}, cfg.Inputs)
}

func commandsFixture(t *testing.T) (*venv.Venv, string) {
	t.Helper()

	fsys, root := venvtest.LoadFS(t, filepath.Join("..", "..", "test", "fixtures", "commands-variable"))

	return venv.MemVenv().WithFS(fsys), root
}

func newCommandsParsingContext(t *testing.T, cfgPath string) (context.Context, *config.ParsingContext) {
	t.Helper()

	ctx, pctx := newTestParsingContext(t, cfgPath)
	pctx.OriginalTerragruntConfigPath = cfgPath

	return ctx, pctx
}

func parseCommandsUnit(t *testing.T, v *venv.Venv, cfgPath string) *config.TerragruntConfig {
	t.Helper()

	ctx, pctx := newCommandsParsingContext(t, cfgPath)

	cfg, err := new(config.Store).ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, cfgPath)
	require.NoError(t, err)

	return cfg
}

func generateCommandsStack(t *testing.T, v *venv.Venv, stackDir string, experiments ...string) {
	t.Helper()

	stackPath := filepath.Join(stackDir, config.DefaultStackFile)
	ctx, pctx := newTestParsingContext(t, stackPath)
	pctx.TerragruntStackConfigPath = stackPath
	pctx.NoCAS = true

	for _, name := range experiments {
		require.NoError(t, pctx.Experiments.EnableExperiment(name))
	}

	pool := worker.NewWorkerPool(options.DefaultParallelism)
	pool.Start()

	defer pool.Stop()

	require.NoError(t, config.GenerateStackFile(
		ctx,
		logger.CreateLogger(),
		v,
		new(config.Store),
		pctx,
		pool,
		stackPath,
		func(config.TryDefault) {},
	))
	require.NoError(t, pool.Wait())
}

func anyList(items []string) []any {
	list := make([]any, 0, len(items))
	for _, item := range items {
		list = append(list, item)
	}

	return list
}
