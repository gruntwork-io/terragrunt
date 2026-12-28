package config_test

import (
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/strict/controls"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/gocty"
)

func TestDecodeDependencyBlockMultiple(t *testing.T) {
	t.Parallel()

	cfg := `
dependency "vpc" {
  config_path = "../vpc"
}

dependency "sql" {
  config_path = "../sql"
}
`
	filename := config.DefaultTerragruntConfigPath
	file, err := hclparse.NewParser().ParseFromString(cfg, filename)
	require.NoError(t, err)

	decoded := config.TerragruntDependency{}
	require.NoError(t, file.Decode(&decoded, &hcl.EvalContext{}))

	assert.Len(t, decoded.Dependencies, 2)
	assert.Equal(t, "vpc", decoded.Dependencies[0].Name)
	assert.Equal(t, cty.StringVal("../vpc"), decoded.Dependencies[0].ConfigPath)
	assert.Equal(t, "sql", decoded.Dependencies[1].Name)
	assert.Equal(t, cty.StringVal("../sql"), decoded.Dependencies[1].ConfigPath)
}

func TestDecodeNoDependencyBlock(t *testing.T) {
	t.Parallel()

	cfg := `
locals {
  path = "../vpc"
}
`
	filename := config.DefaultTerragruntConfigPath
	file, err := hclparse.NewParser().ParseFromString(cfg, filename)
	require.NoError(t, err)

	decoded := config.TerragruntDependency{}
	require.NoError(t, file.Decode(&decoded, &hcl.EvalContext{}))
	assert.Empty(t, decoded.Dependencies)
}

func TestDecodeDependencyNoLabelIsError(t *testing.T) {
	t.Parallel()

	cfg := `
dependency {
  config_path = "../vpc"
}
`
	filename := config.DefaultTerragruntConfigPath
	file, err := hclparse.NewParser().ParseFromString(cfg, filename)
	require.NoError(t, err)

	decoded := config.TerragruntDependency{}
	require.Error(t, file.Decode(&decoded, &hcl.EvalContext{}))
}

func TestDecodeDependencyMockOutputs(t *testing.T) {
	t.Parallel()

	cfg := `
dependency "hitchhiker" {
  config_path = "../answers"
  mock_outputs = {
    the_answer = 42
  }
  mock_outputs_allowed_terraform_commands = ["validate", "apply"]
}
`
	filename := config.DefaultTerragruntConfigPath
	file, err := hclparse.NewParser().ParseFromString(cfg, filename)
	require.NoError(t, err)

	decoded := config.TerragruntDependency{}
	require.NoError(t, file.Decode(&decoded, &hcl.EvalContext{}))

	assert.Len(t, decoded.Dependencies, 1)
	dependency := decoded.Dependencies[0]
	assert.Equal(t, "hitchhiker", dependency.Name)
	assert.Equal(t, cty.StringVal("../answers"), dependency.ConfigPath)

	ctyValueDefault := dependency.MockOutputs
	assert.NotNil(t, ctyValueDefault)

	var actualDefault struct {
		TheAnswer int `cty:"the_answer"`
	}
	require.NoError(t, gocty.FromCtyValue(*ctyValueDefault, &actualDefault))
	assert.Equal(t, 42, actualDefault.TheAnswer)

	defaultAllowedCommands := dependency.MockOutputsAllowedTerraformCommands
	assert.NotNil(t, defaultAllowedCommands)
	assert.Equal(t, []string{"validate", "apply"}, *defaultAllowedCommands)
}
func TestParseDependencyBlockMultiple(t *testing.T) {
	t.Parallel()

	filename, err := filepath.Abs(
		filepath.Join(
			"../..",
			"test",
			"fixtures",
			"regressions",
			"multiple-dependency-load-sync",
			"main",
			"terragrunt.hcl",
		),
	)
	require.NoError(t, err)

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, filename)
	v.Env = venvtest.NewOSWithEmptyEnv().Env
	s := new(config.Store)

	tfConfig, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, filename)
	require.NoError(t, err)
	assert.Len(t, tfConfig.TerragruntDependencies, 2)
	assert.Equal(t, "dependency_1", tfConfig.TerragruntDependencies[0].Name)
	assert.Equal(t, "dependency_2", tfConfig.TerragruntDependencies[1].Name)
}

func TestDisabledDependency(t *testing.T) {
	t.Parallel()

	cfg := `
dependency "ec2" {
  config_path = "../ec2"
  enabled    = false
}
dependency "vpc" {
  config_path = "../vpc"
}
`
	filename := config.DefaultTerragruntConfigPath
	file, err := hclparse.NewParser().ParseFromString(cfg, filename)
	require.NoError(t, err)

	decoded := config.TerragruntDependency{}
	require.NoError(t, file.Decode(&decoded, &hcl.EvalContext{}))
	assert.Len(t, decoded.Dependencies, 2)
}

// TestDisabledDependencyWithNullConfigPath verifies that disabled dependencies
// with null config_path don't panic during parsing (they bypass validation).
func TestDisabledDependencyWithNullConfigPath(t *testing.T) {
	t.Parallel()

	// This config has a disabled dependency with config_path that would fail
	// validation if it were enabled (uses a local that resolves to null)
	cfg := `
locals {
  disabled_path = null
}

dependency "disabled" {
  config_path = local.disabled_path
  enabled     = false
}

dependency "enabled" {
  config_path = "../vpc"
}
`
	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, config.DefaultTerragruntConfigPath)
	pctx = pctx.WithDecodeList(config.DependencyBlock)

	// Should not panic - disabled deps bypass config_path validation
	terragruntConfig, err := resolvePartialConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntConfigPath,
		cfg,
	)
	require.NoError(t, err)
	require.Len(t, terragruntConfig.TerragruntDependencies, 2)
	require.NotNil(t, terragruntConfig.TerragruntDependencies[0].Enabled)
	assert.False(t, *terragruntConfig.TerragruntDependencies[0].Enabled)
}

// TestDependencyOriginalTerragruntDir verifies that when parsing a dependency's
// config during cycle detection, get_original_terragrunt_dir() returns the
// dependency's directory, not the caller's directory.
//
// Regression test: when unit-a depends on unit-b, and unit-b's config chain
// calls get_original_terragrunt_dir(), it must resolve to unit-b's directory so
// that paths constructed from it point to files that exist alongside unit-b.
func TestDependencyOriginalTerragruntDir(t *testing.T) {
	t.Parallel()

	filename, err := filepath.Abs(
		filepath.Join(
			"../..",
			"test",
			"fixtures",
			"regressions",
			"dependency-original-terragrunt-dir",
			"unit-a",
			"terragrunt.hcl",
		),
	)
	require.NoError(t, err)

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, filename)
	pctx.OriginalTerragruntConfigPath = filename
	pctx.SkipOutput = true

	s := new(config.Store)

	tfConfig, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, filename)
	require.NoError(t, err)
	require.NotNil(t, tfConfig)

	// Parse unit-b directly and verify that its locals resolved correctly
	// through the get_original_terragrunt_dir() -> common.hcl -> _common.hcl chain.
	unitBFilename, err := filepath.Abs(
		filepath.Join(
			"../..",
			"test",
			"fixtures",
			"regressions",
			"dependency-original-terragrunt-dir",
			"unit-b",
			"terragrunt.hcl",
		),
	)
	require.NoError(t, err)

	vB := venvtest.NewWithOSFS()
	ctxB, pctxB := newTestParsingContext(t, unitBFilename)
	pctxB.OriginalTerragruntConfigPath = unitBFilename

	unitBConfig, err := s.ResolveRunConfig(
		ctxB,
		logger.CreateLogger(),
		vB,
		pctxB,
		unitBFilename,
	)
	require.NoError(t, err)
	require.NotNil(t, unitBConfig)
	assert.Equal(t, "myapp", unitBConfig.Locals["app_name"])
}

// TestDisabledDependencyWithEmptyConfigPath verifies that disabled dependencies
// with empty config_path don't cause errors.
func TestDisabledDependencyWithEmptyConfigPath(t *testing.T) {
	t.Parallel()

	cfg := `
dependency "disabled" {
  config_path = ""
  enabled     = false
}

dependency "enabled" {
  config_path = "../vpc"
}
`
	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, config.DefaultTerragruntConfigPath)
	pctx = pctx.WithDecodeList(config.DependencyBlock)

	// Should not error - disabled deps bypass config_path validation
	terragruntConfig, err := resolvePartialConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntConfigPath,
		cfg,
	)
	require.NoError(t, err)
	require.Len(t, terragruntConfig.TerragruntDependencies, 2)
	require.NotNil(t, terragruntConfig.TerragruntDependencies[0].Enabled)
	assert.False(t, *terragruntConfig.TerragruntDependencies[0].Enabled)
}

// TestDependencyDeepMergeExpansion pins that an expansion block survives the deep
// merge an include performs. DeepMerge copies field by field, so a field it does not
// name is dropped silently rather than caught by the compiler.
func TestDependencyDeepMergeExpansion(t *testing.T) {
	t.Parallel()

	forEach := hclparse.ExpansionBlock{
		ForEach: new(cty.SetVal([]cty.Value{cty.StringVal("web")})),
	}
	count := hclparse.ExpansionBlock{Count: new(cty.NumberIntVal(2))}

	testCases := []struct {
		target   *hclparse.ExpansionBlock
		source   *hclparse.ExpansionBlock
		expected *hclparse.ExpansionBlock
		name     string
	}{
		{
			name:     "source expansion is adopted when the target has none",
			target:   nil,
			source:   &forEach,
			expected: &forEach,
		},
		{
			name:     "target expansion is retained when the source has none",
			target:   &forEach,
			source:   nil,
			expected: &forEach,
		},
		{
			name:     "source expansion replaces the target expansion",
			target:   &count,
			source:   &forEach,
			expected: &forEach,
		},
		{
			name:     "neither side expands",
			target:   nil,
			source:   nil,
			expected: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dep := config.Dependency{
				Name:       "vpc",
				ConfigPath: cty.StringVal("../vpc"),
				Expansion:  tc.target,
			}
			source := config.Dependency{
				Name:       "vpc",
				ConfigPath: cty.StringVal("../vpc"),
				Expansion:  tc.source,
			}

			require.NoError(t, dep.DeepMerge(&source))
			assert.Equal(t, tc.expected, dep.Expansion)
		})
	}
}

// TestDependencyDeepMergeMockOutputsMergeStrategy pins that both attributes that set how
// mock outputs merge with state survive the deep merge an include performs.
func TestDependencyDeepMergeMockOutputsMergeStrategy(t *testing.T) {
	t.Parallel()

	shallow := config.ShallowMerge
	deepMapOnly := config.DeepMergeMapOnly

	testCases := []struct {
		target           config.Dependency
		source           config.Dependency
		expectedStrategy *config.MergeStrategyType
		expectedBool     *bool
		name             string
	}{
		{
			name:             "source strategy is adopted when the target has none",
			source:           config.Dependency{MockOutputsMergeStrategyWithState: &shallow},
			expectedStrategy: &shallow,
		},
		{
			name:             "target strategy is retained when the source has none",
			target:           config.Dependency{MockOutputsMergeStrategyWithState: &shallow},
			expectedStrategy: &shallow,
		},
		{
			name:             "source strategy replaces the target strategy",
			target:           config.Dependency{MockOutputsMergeStrategyWithState: &shallow},
			source:           config.Dependency{MockOutputsMergeStrategyWithState: &deepMapOnly},
			expectedStrategy: &deepMapOnly,
		},
		{
			name:         "source deprecated bool is adopted when the target has none",
			source:       config.Dependency{MockOutputsMergeWithState: new(true)},
			expectedBool: new(true),
		},
		{
			name:         "target deprecated bool is retained when the source has none",
			target:       config.Dependency{MockOutputsMergeWithState: new(true)},
			expectedBool: new(true),
		},
		{
			name:         "source deprecated bool replaces the target deprecated bool",
			target:       config.Dependency{MockOutputsMergeWithState: new(true)},
			source:       config.Dependency{MockOutputsMergeWithState: new(false)},
			expectedBool: new(false),
		},
		{
			name:             "a strategy and a deprecated bool from different sides are both kept",
			target:           config.Dependency{MockOutputsMergeWithState: new(true)},
			source:           config.Dependency{MockOutputsMergeStrategyWithState: &deepMapOnly},
			expectedStrategy: &deepMapOnly,
			expectedBool:     new(true),
		},
		{
			name: "neither side sets either attribute",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dep := tc.target
			dep.Name = "vpc"
			dep.ConfigPath = cty.StringVal("../vpc")

			source := tc.source
			source.Name = "vpc"
			source.ConfigPath = cty.StringVal("../vpc")

			require.NoError(t, dep.DeepMerge(&source))
			assert.Equal(t, tc.expectedStrategy, dep.MockOutputsMergeStrategyWithState)
			assert.Equal(t, tc.expectedBool, dep.MockOutputsMergeWithState)
		})
	}
}

// parseDependencyStringStrict parses cfg with the duplicate-dependency-labels strict
// control enabled.
func parseDependencyStringStrict(tb testing.TB, cfg string) (*config.TerragruntConfig, error) {
	tb.Helper()

	v := venv.MemVenv()
	ctx, pctx := newTestParsingContext(tb, config.DefaultTerragruntConfigPath)

	control := pctx.StrictControls.Find(controls.DuplicateDependencyLabels)
	require.NotNil(tb, control)
	control.Enable()

	return resolvePartialConfigString(
		tb,
		ctx,
		logger.CreateLogger(),
		v,
		new(config.Store),
		pctx.WithDecodeList(config.DependencyBlock),
		config.DefaultTerragruntConfigPath,
		cfg,
	)
}

const duplicateDependencyLabels = `
dependency "foo" {
  config_path = "../a"
}

dependency "foo" {
  config_path = "../b"
}
`

// TestDuplicateDependencyLabelsWarnByDefault pins that a config whose blocks shadow each
// other still parses, since such configs have always run.
func TestDuplicateDependencyLabelsWarnByDefault(t *testing.T) {
	t.Parallel()

	cfg, err := parseDependencyString(t, duplicateDependencyLabels)

	require.NoError(t, err)
	assert.Len(t, cfg.TerragruntDependencies, 2)
}

// TestDuplicateDependencyLabelsRejectedWhenStrict pins that the strict control turns the
// shadowing into a parse failure naming the address two blocks claim.
func TestDuplicateDependencyLabelsRejectedWhenStrict(t *testing.T) {
	t.Parallel()

	_, err := parseDependencyStringStrict(t, duplicateDependencyLabels)

	var typed config.DuplicateDependencyError
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, "foo", typed.Address)
}

// TestExpandedDependencyLabelsAccepted pins that the elements of one expanded block, which
// all carry the label the block was written with, are not read as duplicates even under
// the strict control.
func TestExpandedDependencyLabelsAccepted(t *testing.T) {
	t.Parallel()

	cfg, err := parseDependencyStringStrict(t, `
dependency "foo" {
  expansion {
    for_each = toset(["a", "b"])
  }

  config_path = "../${each.key}"
}
`)

	require.NoError(t, err)
	assert.Len(t, cfg.TerragruntDependencies, 2)
}

// TestExpandedDependencyLabelCollisionRejectedWhenStrict pins that two expanded blocks
// sharing a label collide on the elements whose keys they both produce.
func TestExpandedDependencyLabelCollisionRejectedWhenStrict(t *testing.T) {
	t.Parallel()

	_, err := parseDependencyStringStrict(t, `
dependency "foo" {
  expansion {
    for_each = toset(["a"])
  }

  config_path = "../first-${each.key}"
}

dependency "foo" {
  expansion {
    for_each = toset(["a"])
  }

  config_path = "../second-${each.key}"
}
`)

	var typed config.DuplicateDependencyError
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, "foo[a]", typed.Address)
}

const duplicateDependencyConfigPaths = `
dependency "vpc" {
  config_path = "../vpc"
}

dependency "network" {
  config_path = "../vpc"
}
`

// TestDuplicateDependencyConfigPathsWarnByDefault pins that two blocks pointing at one
// config_path still parse, since such configs have always run.
func TestDuplicateDependencyConfigPathsWarnByDefault(t *testing.T) {
	t.Parallel()

	cfg, err := parseDependencyString(t, duplicateDependencyConfigPaths)

	require.NoError(t, err)
	assert.Len(t, cfg.TerragruntDependencies, 2)
}

// TestDuplicateDependencyConfigPathsRejectedWhenStrict pins that the strict control turns a
// shared config_path into a parse failure naming both addresses and the path.
func TestDuplicateDependencyConfigPathsRejectedWhenStrict(t *testing.T) {
	t.Parallel()

	_, err := parseDependencyStringStrict(t, duplicateDependencyConfigPaths)

	var typed config.DuplicateDependencyConfigPathError
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, "vpc", typed.FirstAddress)
	assert.Equal(t, "network", typed.SecondAddress)
	assert.Equal(t, "../vpc", typed.DependencyPath)
	assert.Equal(t, config.DefaultTerragruntConfigPath, typed.ConfigPath)
}

// TestDuplicateDependencyConfigPathsCompareResolvedPaths pins that two spellings of one
// directory are read as the same config_path.
func TestDuplicateDependencyConfigPathsCompareResolvedPaths(t *testing.T) {
	t.Parallel()

	_, err := parseDependencyStringStrict(t, `
dependency "vpc" {
  config_path = "../vpc"
}

dependency "network" {
  config_path = "./../vpc/"
}
`)

	var typed config.DuplicateDependencyConfigPathError
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, "./../vpc/", typed.DependencyPath)
}

// TestDuplicateDependencyConfigPathsIgnoreDisabled pins that a disabled block does not
// collide, since it reads nothing.
func TestDuplicateDependencyConfigPathsIgnoreDisabled(t *testing.T) {
	t.Parallel()

	cfg, err := parseDependencyStringStrict(t, `
dependency "vpc" {
  config_path = "../vpc"
}

dependency "network" {
  config_path = "../vpc"
  enabled     = false
}
`)

	require.NoError(t, err)
	assert.Len(t, cfg.TerragruntDependencies, 2)
}

// TestExpandedDependencyConfigPathCollisionRejectedWhenStrict pins that the elements of one
// expanded block collide when their config_path does not vary with the key.
func TestExpandedDependencyConfigPathCollisionRejectedWhenStrict(t *testing.T) {
	t.Parallel()

	_, err := parseDependencyStringStrict(t, `
dependency "vpc" {
  expansion {
    for_each = toset(["a", "b"])
  }

  config_path = "../vpc"
}
`)

	var typed config.DuplicateDependencyConfigPathError
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, "vpc[a]", typed.FirstAddress)
	assert.Equal(t, "vpc[b]", typed.SecondAddress)
}

// parseDependencyConfigPath parses a unit at /repo/app whose dependency "db" has the given
// config_path arguments, over a tree that holds files. It enables the strict controls named.
func parseDependencyConfigPath(
	t *testing.T,
	files map[string]string,
	args string,
	strictControls ...string,
) (*config.TerragruntConfig, error) {
	t.Helper()

	root := venvtest.Root("/repo")
	configPath := filepath.Join(root, "app", config.DefaultTerragruntConfigPath)

	v := venv.MemVenv().WithFS(venvtest.NewFS(t, root, files))
	ctx, pctx := newTestParsingContext(t, configPath)

	for _, name := range strictControls {
		control := pctx.StrictControls.Find(name)
		require.NotNil(t, control)
		control.Enable()
	}

	return resolvePartialConfigString(
		t,
		ctx,
		logger.CreateLogger(),
		v,
		new(config.Store),
		pctx.WithDecodeList(config.DependencyBlock),
		configPath,
		"dependency \"db\" {\n"+args+"\n}\n",
	)
}

// TestDependencyConfigPathFileWarnsByDefault pins that a config_path naming a file still
// parses, since such configs have always run.
//
// This is deprecated functionality: a file config_path is undocumented and deprecated behind the
// dependency-config-path-file strict control. It stays working for backwards compatibility
// through Terragrunt 1.x.
func TestDependencyConfigPathFileWarnsByDefault(t *testing.T) {
	t.Parallel()

	cfg, err := parseDependencyConfigPath(
		t,
		map[string]string{"db/custom.hcl": ""},
		`config_path = "../db/custom.hcl"`,
	)

	require.NoError(t, err)
	assert.Len(t, cfg.TerragruntDependencies, 1)
}

// TestDependencyConfigPathFileStrictControl pins which config_path values the
// dependency-config-path-file strict control rejects.
func TestDependencyConfigPathFileStrictControl(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		files    map[string]string
		name     string
		args     string
		wantFile string
	}{
		{
			name:     "configuration with another name",
			files:    map[string]string{"db/custom.hcl": ""},
			args:     `config_path = "../db/custom.hcl"`,
			wantFile: "../db/custom.hcl",
		},
		{
			name:     "configuration with the default name",
			files:    map[string]string{"db/terragrunt.hcl": ""},
			args:     `config_path = "../db/terragrunt.hcl"`,
			wantFile: "../db/terragrunt.hcl",
		},
		{
			name:     "stack file",
			files:    map[string]string{"db/terragrunt.stack.hcl": ""},
			args:     `config_path = "../db/terragrunt.stack.hcl"`,
			wantFile: "../db/terragrunt.stack.hcl",
		},
		{
			name:  "unit directory",
			files: map[string]string{"db/terragrunt.hcl": ""},
			args:  `config_path = "../db"`,
		},
		{
			name:  "stack directory",
			files: map[string]string{"db/terragrunt.stack.hcl": ""},
			args:  `config_path = "../db"`,
		},
		{
			name: "path that does not exist",
			args: `config_path = "../db/custom.hcl"`,
		},
		{
			name:  "disabled dependency",
			files: map[string]string{"db/custom.hcl": ""},
			args:  "config_path = \"../db/custom.hcl\"\nenabled = false",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := parseDependencyConfigPath(
				t,
				tc.files,
				tc.args,
				controls.DependencyConfigPathFile,
			)
			if tc.wantFile == "" {
				require.NoError(t, err)

				return
			}

			var typed config.DependencyConfigPathFileError
			require.ErrorAs(t, err, &typed)
			assert.Equal(t, "db", typed.Address)
			assert.Equal(t, tc.wantFile, typed.DependencyPath)
		})
	}
}
