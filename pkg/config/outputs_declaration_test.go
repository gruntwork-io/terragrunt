package config_test

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/ctyhelper"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

const outputStrategyConfig = `
outputs {
  mock_strategy {
    allowed_commands = ["validate", "plan"]
  }

  output "vpc_id" {
    mock_value = "vpc-mock"
  }

  output "subnet_ids" {
    mock_value = ["subnet-mock-1", "subnet-mock-2"]
  }

  output "port" {
    mock_value = "8080"

    mock_strategy {
      allowed_commands = ["validate"]
      merge_with_state = "shallow"
    }
  }
}
`

const secretOutputsConfig = `
outputs {
  mock_strategy {
    allowed_commands = [%s]
    %s
  }

  output "vpc_id" {
    mock_value = "vpc-mock"
    %s
  }

  output "secret" {
    mock_value = "secret-mock"
    %s
  }
}
`

const secretInputs = `
inputs = {
  vpc_id = try(dependency.vpc.outputs.vpc_id, "absent")
  secret = try(dependency.vpc.outputs.secret, "absent")
}
`

const vpcStateWithOnlyVPCID = `{
  "vpc_id": {"sensitive": false, "type": "string", "value": "vpc-real"}
}`

const deepMergeOutputsConfig = `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
    merge_with_state = "deep_map_only"
  }

  output "cfg" {
    mock_value = { old = "mock", new = "new-mock" }
  }
}
`

const nestedSensitiveOutputsConfig = `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
  }

  output "a" {
    mock_value = tomap({ token = sensitive("a-secret") })

    mock_strategy {
      merge_with_state = "deep_map_only"
    }
  }

  output "b" {
    mock_value = "b-mock"

    mock_strategy {
      merge_with_state = "shallow"
    }
  }

  output "c" {}
}
`

const stateWithoutNewAttribute = `{
  "cfg": {"sensitive": false, "type": ["object", {"old": "string"}], "value": {"old": "real"}}
}`

func TestParseOutputMockStrategy(t *testing.T) {
	t.Parallel()

	cfg := parseOutputsConfig(t, outputStrategyConfig, true)

	port := cfg.Outputs.Declaration("port")
	require.NotNil(t, port)
	require.NotNil(t, port.MockStrategy)
	require.NotNil(t, port.MockStrategy.AllowedCommands)
	assert.Equal(t, []string{"validate"}, *port.MockStrategy.AllowedCommands)
	require.NotNil(t, port.MockStrategy.MergeWithState)
	assert.Equal(t, config.ShallowMerge, *port.MockStrategy.MergeWithState)

	vpcID := cfg.Outputs.Declaration("vpc_id")
	require.NotNil(t, vpcID)
	assert.Nil(t, vpcID.MockStrategy)
}

func TestParseOutputRejectsMalformedStrategy(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		check  func(t *testing.T, err error)
		name   string
		config string
	}{
		{
			name: "merge strategy of an output that is not a mock merge strategy",
			config: `
outputs {
  output "vpc_id" {
    mock_strategy {
      merge_with_state = "deep"
    }
  }
}
`,
			check: func(t *testing.T, err error) {
				t.Helper()

				var strategyErr config.InvalidOutputsMergeStrategyError

				require.ErrorAs(t, err, &strategyErr)
				assert.Equal(t, "deep", strategyErr.Strategy)
				assert.Equal(t, "vpc_id", strategyErr.Output)
			},
		},
		{
			name: "unknown attribute in the mock_strategy of an output",
			config: `
outputs {
  output "vpc_id" {
    mock_strategy {
      commands = ["plan"]
    }
  }
}
`,
			check: func(t *testing.T, err error) {
				t.Helper()

				requireDiagnostic(t, err, "Unsupported argument")
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			l := createLogger()
			v := venv.MemVenv()
			ctx, pctx := newTestParsingContext(t, config.DefaultTerragruntConfigPath)
			require.NoError(t, pctx.Experiments.EnableExperiment(experiment.OutputsBlock))

			_, err := resolveRunConfigString(
				t,
				ctx,
				l,
				v,
				new(config.Store),
				pctx,
				config.DefaultTerragruntConfigPath,
				tc.config,
			)
			require.Error(t, err)
			tc.check(t, err)
		})
	}
}

func TestOutputStrategyRender(t *testing.T) {
	t.Parallel()

	cfg := parseOutputsConfig(t, outputStrategyConfig, true)

	var rendered bytes.Buffer

	n, err := cfg.WriteTo(&rendered)
	require.NoError(t, err)
	assert.Positive(t, n)

	roundTrip := parseOutputsConfig(t, rendered.String(), true)
	assert.Equal(t, *cfg.Outputs, *roundTrip.Outputs)

	ctyVal, err := config.TerragruntConfigAsCty(cfg)
	require.NoError(t, err)

	asMap, err := ctyhelper.ParseCtyValueToMap(ctyVal)
	require.NoError(t, err)

	outputs, ok := asMap[config.MetadataOutputs].(map[string]any)
	require.True(t, ok)

	declarations, ok := outputs[config.MetadataOutput].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, map[string]any{
		"mock_value": "8080",
		config.MetadataMockStrategy: map[string]any{
			"allowed_commands": []any{"validate"},
			"merge_with_state": "shallow",
		},
	}, declarations["port"])
	assert.Equal(t, map[string]any{
		"mock_value": []any{"subnet-mock-1", "subnet-mock-2"},
	}, declarations["subnet_ids"])
}

func TestOutputsConfigMergeKeepsStrategy(t *testing.T) {
	t.Parallel()

	target := &config.OutputsConfig{Outputs: []*config.OutputDeclaration{{Name: "vpc_id"}}}
	source := &config.OutputsConfig{Outputs: []*config.OutputDeclaration{{
		Name:         "vpc_id",
		MockStrategy: &config.OutputsMockStrategy{AllowedCommands: new([]string{"plan"})},
	}}}

	target.Merge(source)

	merged := target.Declaration("vpc_id")
	require.NotNil(t, merged)
	require.NotNil(t, merged.MockStrategy)
	assert.Equal(t, []string{"plan"}, *merged.MockStrategy.AllowedCommands)
	assert.NotSame(t, source.Outputs[0].MockStrategy, merged.MockStrategy, "the merged strategy is a copy")
}

func TestDependencyReadsOutputMockStrategies(t *testing.T) {
	t.Parallel()

	strict := `mock_strategy {
      allowed_commands = ["validate"]
    }`
	broad := `mock_strategy {
      allowed_commands = ["validate", "plan"]
    }`
	shallow := `mock_strategy {
      merge_with_state = "shallow"
    }`
	noMerge := `mock_strategy {
      merge_with_state = "no_merge"
    }`

	testCases := []struct {
		check func(t *testing.T, cfg *config.TerragruntConfig, err error)
		name  string
		run   dependentRun
	}{
		{
			name: "an output with stricter allowed_commands gives no mock to the other commands",
			run: dependentRun{
				vpcConfig: secretOutputs(`"validate", "plan"`, "", "", strict),
				command:   "plan",
			},
			check: expectSecretInputs("vpc-mock", "absent"),
		},
		{
			name: "an output with stricter allowed_commands gives its mock to its commands",
			run: dependentRun{
				vpcConfig: secretOutputs(`"validate", "plan"`, "", "", strict),
				command:   "validate",
			},
			check: expectSecretInputs("vpc-mock", "secret-mock"),
		},
		{
			name: "an output with broader allowed_commands gives its mock alone",
			run: dependentRun{
				vpcConfig: secretOutputs(`"validate"`, "", broad, ""),
				command:   "plan",
			},
			check: expectSecretInputs("vpc-mock", "absent"),
		},
		{
			name: "no mock stands in when no output allows the command",
			run: dependentRun{
				vpcConfig: secretOutputs(`"validate"`, "", strict, ""),
				command:   "plan",
			},
			check: func(t *testing.T, _ *config.TerragruntConfig, err error) {
				t.Helper()

				var noOutputsErr config.TerragruntOutputTargetNoOutputs

				require.ErrorAs(t, err, &noOutputsErr)
			},
		},
		{
			name: "render reads the mock of an output whose allowed_commands exclude render",
			run: dependentRun{
				vpcConfig: secretOutputs(`"validate", "plan"`, "", "", strict),
				command:   "render",
			},
			check: expectSecretInputs("vpc-mock", "secret-mock"),
		},
		{
			name: "the dependent's allowed commands win over the output's",
			run: dependentRun{
				vpcConfig:      secretOutputs(`"validate", "plan"`, "", "", strict),
				dependencyBody: `mock_outputs_allowed_terraform_commands = ["plan"]`,
				command:        "plan",
			},
			check: expectSecretInputs("vpc-mock", "secret-mock"),
		},
		{
			name: "the dependent's mock for an output follows the strategy of that output",
			run: dependentRun{
				vpcConfig:      secretOutputs(`"validate", "plan"`, "", "", strict),
				dependencyBody: `mock_outputs = { secret = "app-secret" }`,
				command:        "plan",
			},
			check: expectSecretInputs("vpc-mock", "absent"),
		},
		{
			name: "the dependent's mock for an output stands in for a command the output allows",
			run: dependentRun{
				vpcConfig:      secretOutputs(`"validate", "plan"`, "", "", strict),
				dependencyBody: `mock_outputs = { secret = "app-secret" }`,
				command:        "validate",
			},
			check: expectSecretInputs("vpc-mock", "app-secret"),
		},
		{
			name: "an output merges with state by its own strategy",
			run: dependentRun{
				vpcConfig: secretOutputs(`"validate", "plan"`, "", "", shallow),
				command:   "plan",
				vpcState:  vpcStateWithOnlyVPCID,
			},
			check: expectSecretInputs("vpc-real", "secret-mock"),
		},
		{
			name: "an output that opts out of the merge is missing from state",
			run: dependentRun{
				vpcConfig: secretOutputs(`"validate", "plan"`, `merge_with_state = "shallow"`, "", noMerge),
				command:   "plan",
				vpcState:  vpcStateWithOnlyVPCID,
			},
			check: func(t *testing.T, _ *config.TerragruntConfig, err error) {
				t.Helper()

				var missingErr config.DeclaredOutputMissingError

				require.ErrorAs(t, err, &missingErr)
				assert.Equal(t, "secret", missingErr.Output)
			},
		},
		{
			name: "the dependent's merge strategy wins over the output's",
			run: dependentRun{
				vpcConfig:      secretOutputs(`"validate", "plan"`, "", "", noMerge),
				dependencyBody: `mock_outputs_merge_strategy_with_state = "shallow"`,
				command:        "plan",
				vpcState:       vpcStateWithOnlyVPCID,
			},
			check: expectSecretInputs("vpc-real", "secret-mock"),
		},
		{
			name: "a merge of an output does not run for a command the output excludes",
			run: dependentRun{
				vpcConfig: secretOutputs(`"validate", "plan"`, `merge_with_state = "shallow"`, "", strict),
				command:   "plan",
				vpcState:  vpcStateWithOnlyVPCID,
			},
			check: func(t *testing.T, _ *config.TerragruntConfig, err error) {
				t.Helper()

				var missingErr config.DeclaredOutputMissingError

				require.ErrorAs(t, err, &missingErr)
				assert.Equal(t, "secret", missingErr.Output)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tc.run.inputs = secretInputs

			cfg, err := resolveDependent(t, &tc.run)
			tc.check(t, cfg, err)
		})
	}
}

func TestDependencyReadsOutputMockStrategiesThroughInclude(t *testing.T) {
	t.Parallel()

	const include = `
include "%s" {
  path           = find_in_parent_folders("%s.hcl")
  merge_strategy = "%s"
}
`

	const dependencyInclude = `
dependency "vpc" {
  config_path = "${get_terragrunt_dir()}/../vpc"

  mock_outputs_allowed_terraform_commands = ["plan"]
}
`

	const dependencyMocksInclude = `
dependency "vpc" {
  config_path = "${get_terragrunt_dir()}/../vpc"

  mock_outputs = {
    vpc_id = "vpc-mock"
    secret = "secret-mock"
  }
  mock_outputs_allowed_terraform_commands = ["plan"]
}
`

	strict := `mock_strategy {
      allowed_commands = ["validate"]
    }`
	broad := `mock_strategy {
      allowed_commands = ["validate", "plan"]
    }`
	includeOf := func(name, strategy string) string {
		return fmt.Sprintf(include, name, name, strategy)
	}
	bothCommands := `"validate", "plan"`

	testCases := []struct {
		name   string
		vpcID  string
		secret string
		run    dependentRun
	}{
		{
			name:   "a shallow include gives the unit the strategy of each output it declares",
			run:    dependentRun{vpcConfig: includeOf("root", "shallow")},
			vpcID:  "vpc-mock",
			secret: "absent",
		},
		{
			name: "the outputs block of the unit replaces the output strategies of a shallow include",
			run: dependentRun{
				vpcConfig: includeOf("root", "shallow") + secretOutputs(bothCommands, "", "", ""),
			},
			vpcID:  "vpc-mock",
			secret: "secret-mock",
		},
		{
			name: "a deep include keeps the strategy of an output the unit does not declare",
			run: dependentRun{
				vpcConfig: includeOf("root", "deep") + `
outputs {
  output "vpc_id" {
    mock_value = "unit-vpc"
  }
}
`,
			},
			vpcID:  "unit-vpc",
			secret: "absent",
		},
		{
			name: "a deep include drops the strategy of an output the unit declares again",
			run: dependentRun{
				vpcConfig: includeOf("root", "deep") + `
outputs {
  output "secret" {
    mock_value = "unit-secret"
  }
}
`,
			},
			vpcID:  "vpc-mock",
			secret: "unit-secret",
		},
		{
			name: "a deep include keeps the strategy of an output of the unit",
			run: dependentRun{
				files: map[string]string{"root.hcl": secretOutputs(bothCommands, "", "", "")},
				vpcConfig: includeOf("root", "deep") +
					strings.Replace(secretOutputs(bothCommands, "", "", strict), "secret-mock", "unit-secret", 1),
			},
			vpcID:  "vpc-mock",
			secret: "absent",
		},
		{
			name: "the mock_strategy of the unit merges into a deep included one and leaves the output strategies",
			run: dependentRun{
				files: map[string]string{"root.hcl": secretOutputs(`"validate"`, "", "", broad)},
				vpcConfig: includeOf("root", "deep") + `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
  }
}
`,
			},
			vpcID:  "vpc-mock",
			secret: "secret-mock",
		},
		{
			name: "a no_merge include gives the unit none of its outputs",
			run: dependentRun{
				files:          map[string]string{"root.hcl": secretOutputs(bothCommands, "", "", "")},
				vpcConfig:      includeOf("root", "no_merge"),
				dependencyBody: `mock_outputs = { vpc_id = "app-vpc" }`,
			},
			vpcID:  "app-vpc",
			secret: "absent",
		},
		{
			name: "a later deep include wins by output name",
			run: dependentRun{
				files: map[string]string{"env.hcl": `
outputs {
  output "secret" {
    mock_value = "env-secret"
  }
}
`},
				vpcConfig: includeOf("root", "deep") + includeOf("env", "deep"),
			},
			vpcID:  "vpc-mock",
			secret: "env-secret",
		},
		{
			name: "an autoinclude replaces the output strategies of the unit",
			run: dependentRun{
				files: map[string]string{
					"vpc/" + config.DefaultAutoIncludeFile: secretOutputs(bothCommands, "", "", ""),
				},
				vpcConfig: secretOutputs(bothCommands, "", "", strict),
			},
			vpcID:  "vpc-mock",
			secret: "secret-mock",
		},
		{
			name: "the commands of a dependency block of a deep include of the dependent win",
			run: dependentRun{
				files:      map[string]string{"root.hcl": dependencyInclude},
				vpcConfig:  secretOutputs(bothCommands, "", "", strict),
				appInclude: includeOf("root", "deep"),
			},
			vpcID:  "vpc-mock",
			secret: "secret-mock",
		},
		{
			name: "the dependency block of the dependent replaces the one of a shallow include",
			run: dependentRun{
				files:      map[string]string{"root.hcl": dependencyInclude},
				vpcConfig:  secretOutputs(bothCommands, "", "", strict),
				appInclude: includeOf("root", "shallow"),
			},
			vpcID:  "vpc-mock",
			secret: "absent",
		},
		{
			name: "the merge strategy of the dependent applies to the mocks of a dependency block of a deep include",
			run: dependentRun{
				files:          map[string]string{"root.hcl": dependencyMocksInclude},
				appInclude:     includeOf("root", "deep"),
				dependencyBody: `mock_outputs_merge_strategy_with_state = "shallow"`,
				vpcState:       vpcStateWithOnlyVPCID,
			},
			vpcID:  "vpc-real",
			secret: "secret-mock",
		},
		{
			name: "the deprecated merge bool of the dependent applies to the mocks of a dependency block of a deep include",
			run: dependentRun{
				files:          map[string]string{"root.hcl": dependencyMocksInclude},
				appInclude:     includeOf("root", "deep"),
				dependencyBody: `mock_outputs_merge_with_state = true`,
				vpcState:       vpcStateWithOnlyVPCID,
			},
			vpcID:  "vpc-real",
			secret: "secret-mock",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			files := map[string]string{"root.hcl": secretOutputs(bothCommands, "", "", strict)}
			maps.Copy(files, tc.run.files)

			tc.run.files = files
			tc.run.inputs = secretInputs
			tc.run.command = "plan"

			cfg, err := resolveDependent(t, &tc.run)
			expectSecretInputs(tc.vpcID, tc.secret)(t, cfg, err)
		})
	}
}

func TestUnitsThatShareADeepIncludeKeepTheirOwnOutputStrategies(t *testing.T) {
	t.Parallel()

	const unitWithOwnStrategy = `
include "root" {
  path           = find_in_parent_folders("root.hcl")
  merge_strategy = "deep"
}

outputs {
  output "secret" {
    mock_value = "vpc-secret"

    mock_strategy {
      allowed_commands = ["validate", "plan"]
    }
  }
}
`

	const unitWithIncludedStrategy = `
include "root" {
  path           = find_in_parent_folders("root.hcl")
  merge_strategy = "deep"
}
`

	const rootStrategy = `mock_strategy { allowed_commands = ["validate"] }`

	const appConfig = `
dependency "%s" {
  config_path = "../%s"
}

dependency "%s" {
  config_path = "../%s"
}

inputs = {
  vpc_secret = try(dependency.vpc.outputs.secret, "absent")
  db_secret  = try(dependency.db.outputs.secret, "absent")
}
`

	testCases := []struct {
		name  string
		first string
		last  string
	}{
		{name: "the unit with its own strategy read first", first: "vpc", last: "db"},
		{name: "the unit with its own strategy read last", first: "db", last: "vpc"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := resolveStackDependent(t, &stackDependentRun{
				files: map[string]string{
					"root.hcl":           secretOutputs(`"validate", "plan"`, "", "", rootStrategy),
					"vpc/terragrunt.hcl": unitWithOwnStrategy,
					"vpc/main.tf":        vpcModule,
					"db/terragrunt.hcl":  unitWithIncludedStrategy,
					"db/main.tf":         vpcModule,
				},
				appConfig: fmt.Sprintf(appConfig, tc.first, tc.first, tc.last, tc.last),
				command:   "plan",
			})
			require.NoError(t, err)
			assert.Equal(t, "vpc-secret", cfg.Inputs["vpc_secret"])
			assert.Equal(t, "absent", cfg.Inputs["db_secret"])
		})
	}
}

func TestDependencyMergeGroupsKeepSensitiveMocks(t *testing.T) {
	t.Parallel()

	const vpcConfig = `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
  }

  output "a" {
    mock_value = sensitive("a-secret")

    mock_strategy {
      merge_with_state = "deep_map_only"
    }
  }

  output "b" {
    mock_value = "b-mock"

    mock_strategy {
      merge_with_state = "shallow"
    }
  }

  output "c" {}
}
`

	const inputs = `
inputs = {
  a_sensitive = issensitive(dependency.vpc.outputs.a)
  b           = dependency.vpc.outputs.b
}
`

	cfg, err := resolveDependent(t, &dependentRun{
		vpcConfig: vpcConfig,
		inputs:    inputs,
		command:   "plan",
		vpcState:  `{"c": {"sensitive": false, "type": "string", "value": "c-real"}}`,
	})
	require.NoError(t, err)
	assert.Equal(t, true, cfg.Inputs["a_sensitive"])
	assert.Equal(t, "b-mock", cfg.Inputs["b"])
}

func TestDependencyMergeGroupsKeepNestedSensitiveMocks(t *testing.T) {
	t.Parallel()

	const inputs = `
inputs = {
  token_sensitive = issensitive(dependency.vpc.outputs.a.token)
  b               = dependency.vpc.outputs.b
}
`

	cfg, err := resolveDependent(t, &dependentRun{
		vpcConfig: nestedSensitiveOutputsConfig,
		inputs:    inputs,
		command:   "plan",
		vpcState:  `{"c": {"sensitive": false, "type": "string", "value": "c-real"}}`,
	})
	require.NoError(t, err)
	assert.Equal(t, true, cfg.Inputs["token_sensitive"])
	assert.Equal(t, "b-mock", cfg.Inputs["b"])
}

func TestDependencyDeepMergeFillsAbsentAttributes(t *testing.T) {
	t.Parallel()

	const inputs = `
inputs = {
  old = dependency.vpc.outputs.cfg.old
  new = dependency.vpc.outputs.cfg.new
}
`

	cfg, err := resolveDependent(t, &dependentRun{
		vpcConfig: deepMergeOutputsConfig,
		inputs:    inputs,
		command:   "plan",
		vpcState:  stateWithoutNewAttribute,
	})
	require.NoError(t, err)
	assert.Equal(t, "real", cfg.Inputs["old"])
	assert.Equal(t, "new-mock", cfg.Inputs["new"])
}

func TestDependencyWithSkippedOutputsReadsEachDeclaredOutput(t *testing.T) {
	t.Parallel()

	const planOnly = `mock_strategy {
      allowed_commands = ["plan"]
    }`

	const inputs = `
inputs = {
  vpc_id     = dependency.vpc.outputs.vpc_id
  secret     = dependency.vpc.outputs.secret
  vpc_id_set = dependency.vpc.outputs.vpc_id == "vpc-mock"
}
`

	testCases := []struct {
		vpcIDSet  any
		name      string
		vpcConfig string
	}{
		{
			name:      "the outputs block excludes the command",
			vpcConfig: secretOutputs(`"plan"`, "", "", ""),
		},
		{
			name:      "an output excludes the command",
			vpcConfig: secretOutputs(`"validate", "plan"`, "", "", planOnly),
			vpcIDSet:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := resolveDependent(t, &dependentRun{
				vpcConfig:  tc.vpcConfig,
				inputs:     inputs,
				command:    "validate",
				skipOutput: true,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.vpcIDSet, cfg.Inputs["vpc_id_set"])
		})
	}
}

func TestDependencyWithSkippedOutputsReadsAnyOutputWhenTheOutputsBlockExcludesTheCommand(t *testing.T) {
	t.Parallel()

	cfg, err := resolveDependent(t, &dependentRun{
		vpcConfig:  secretOutputs(`"plan"`, "", "", ""),
		command:    "validate",
		skipOutput: true,
		inputs: `
inputs = {
  legacy = dependency.vpc.outputs.legacy_id
}
`,
	})
	require.NoError(t, err)
	assert.Contains(t, cfg.Inputs, "legacy")
}

func TestDependencyReadsEmptyMockOutputsBesideAnOutputsBlockWithoutMockValues(t *testing.T) {
	t.Parallel()

	cfg, err := resolveDependent(t, &dependentRun{
		vpcConfig:      "outputs {\n  output \"vpc_id\" {}\n}\n",
		dependencyBody: `mock_outputs = {}`,
		command:        "plan",
		inputs: `
inputs = {
  vpc_id = try(dependency.vpc.outputs.vpc_id, "absent")
}
`,
	})
	require.NoError(t, err)
	assert.Equal(t, "absent", cfg.Inputs["vpc_id"])
}

func TestDependencyReadsStateOfAnOutputsBlockWithAMergeStrategyAndNoMockValues(t *testing.T) {
	t.Parallel()

	const vpcConfig = `
outputs {
  mock_strategy {
    merge_with_state = "shallow"
  }

  output "vpc_id" {}
}
`

	cfg, err := resolveDependent(t, &dependentRun{
		vpcConfig: vpcConfig,
		vpcState:  vpcStateWithOnlyVPCID,
		command:   "plan",
		inputs: `
inputs = {
  vpc_id = dependency.vpc.outputs.vpc_id
}
`,
	})
	require.NoError(t, err)
	assert.Equal(t, "vpc-real", cfg.Inputs["vpc_id"])
}

func TestDependencyMergeStrategyMatrix(t *testing.T) {
	t.Parallel()

	const outputsBlock = `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
    %s
  }

  output "vpc_id" {
    mock_value = "vpc-mock"
  }

  output "cfg" {
    mock_value = { old = "mock-old", new = "mock-new" }
    %s
  }
}
`

	const state = `{"cfg": {"sensitive": false, "type": ["object", {"old": "string"}], "value": {"old": "real"}}}`

	const inputs = `
inputs = {
  vpc_id  = dependency.%[1]s.vpc_id
  cfg_old = dependency.%[1]s.cfg.old
  cfg_new = try(dependency.%[1]s.cfg.new, "absent")
}
`

	strategies := []string{"", "no_merge", "shallow", "deep_map_only"}
	targets := []string{"unit", "shallow include", "deep include", "stack unit"}

	for _, target := range targets {
		for _, dependent := range strategies {
			for _, level := range strategies {
				for _, output := range strategies {
					name := fmt.Sprintf("%s/dependent=%s/outputs=%s/output=%s", target, dependent, level, output)

					t.Run(name, func(t *testing.T) {
						t.Parallel()

						block := fmt.Sprintf(outputsBlock, mergeAttribute(level), outputMergeStrategy(output))
						cfg, err := resolveMergeStrategyTarget(t, target, block, state, mergeAttributeOf(
							"mock_outputs_merge_strategy_with_state",
							dependent,
						), inputs)

						idStrategy := cmp.Or(dependent, level, "no_merge")
						if idStrategy == "no_merge" {
							var missingErr config.DeclaredOutputMissingError

							require.ErrorAs(t, err, &missingErr)
							assert.Equal(t, "vpc_id", missingErr.Output)

							return
						}

						expectedNew := "absent"
						if cmp.Or(dependent, output, level, "no_merge") == "deep_map_only" {
							expectedNew = "mock-new"
						}

						require.NoError(t, err)
						assert.Equal(t, "vpc-mock", cfg.Inputs["vpc_id"])
						assert.Equal(t, "real", cfg.Inputs["cfg_old"])
						assert.Equal(t, expectedNew, cfg.Inputs["cfg_new"])
					})
				}
			}
		}
	}
}

func TestDependencyReadsOutputStrategiesLayeredThroughIncludes(t *testing.T) {
	t.Parallel()

	validateOnly := &matrixStrategy{allowed: []string{"validate"}}
	planOnly := &matrixStrategy{allowed: []string{"plan"}}
	deepMerge := &matrixStrategy{merge: "deep_map_only"}

	rootOutputs := []*matrixStrategy{
		nil,
		validateOnly,
		deepMerge,
		{allowed: []string{"validate", "plan"}, merge: "deep_map_only"},
	}
	rootLevels := []*matrixStrategy{
		nil,
		validateOnly,
		{allowed: []string{"validate", "plan"}},
		{merge: "shallow"},
	}
	unitBlocks := map[string]*matrixBlock{
		"no outputs block":                    nil,
		"an empty outputs block":              {},
		"an outputs-level strategy":           {level: deepMerge},
		"cfg again without a strategy":        {outputs: []matrixOutput{unitCfg(nil)}},
		"cfg again with allowed_commands":     {outputs: []matrixOutput{unitCfg(planOnly)}},
		"cfg again with merge_with_state":     {outputs: []matrixOutput{unitCfg(&matrixStrategy{merge: "no_merge"})}},
		"vpc_id again with the outputs level": {level: deepMerge, outputs: []matrixOutput{{name: "vpc_id", old: "unit-vpc"}}},
	}
	modes := []string{"shallow", "deep", "no_merge", "autoinclude"}

	for _, mode := range modes {
		for unitName, unit := range unitBlocks {
			for l, rootLevel := range rootLevels {
				for o, rootOutput := range rootOutputs {
					root := &matrixBlock{
						level: rootLevel,
						outputs: []matrixOutput{
							{name: "vpc_id", old: "vpc-mock"},
							{name: "cfg", old: "root-old", new: "root-new", strategy: rootOutput},
						},
					}
					effective := mergeMatrixBlocks(mode, root, unit)

					for _, applied := range []bool{false, true} {
						name := fmt.Sprintf("%s/unit with %s/root level %d/root cfg %d/applied=%t", mode, unitName, l, o, applied)

						t.Run(name, func(t *testing.T) {
							t.Parallel()

							run := dependentRun{
								files:   map[string]string{},
								command: "plan",
								inputs: `
inputs = {
  vpc_id  = try(dependency.vpc.outputs.vpc_id, "absent")
  cfg_old = try(dependency.vpc.outputs.cfg.old, "absent")
  cfg_new = try(dependency.vpc.outputs.cfg.new, "absent")
}
`,
							}

							if applied {
								run.vpcState = `{"cfg": {"sensitive": false, "type": ["object", {"old": "string"}], "value": {"old": "real"}}}`
							}

							switch mode {
							case "autoinclude":
								run.vpcConfig = unit.hcl()
								run.files["vpc/"+config.DefaultAutoIncludeFile] = root.hcl()
							default:
								run.files["root.hcl"] = root.hcl()
								run.vpcConfig = fmt.Sprintf(
									"include \"root\" {\n  path           = find_in_parent_folders(\"root.hcl\")\n  merge_strategy = %q\n}\n",
									mode,
								) + unit.hcl()
							}

							cfg, err := resolveDependent(t, &run)
							effective.expect(t, applied, cfg, err)
						})
					}
				}
			}
		}
	}
}

// dependentRun is a unit app that reads the unit vpc through a dependency block.
type dependentRun struct {
	files          map[string]string
	vpcConfig      string
	appInclude     string
	dependencyBody string
	inputs         string
	command        string
	vpcState       string
	skipOutput     bool
}

// resolveDependent resolves the run config of the app unit of run, with the state of vpc answered from run.vpcState.
func resolveDependent(t *testing.T, run *dependentRun) (*config.TerragruntConfig, error) {
	t.Helper()

	root := venvtest.Root("/fixture")
	fsys := vfs.NewMemMapFS()
	vpcDir := filepath.Join(root, "vpc")
	appConfigPath := filepath.Join(root, "app", config.DefaultTerragruntConfigPath)
	appConfig := run.appInclude + strings.Replace(dependentConfigWithoutInputs, "%s", run.dependencyBody, 1) + run.inputs

	files := map[string]string{
		filepath.Join(vpcDir, config.DefaultTerragruntConfigPath): run.vpcConfig,
		filepath.Join(vpcDir, "main.tf"):                          vpcModule,
		appConfigPath:                                             appConfig,
	}

	for path, content := range run.files {
		files[filepath.Join(root, filepath.FromSlash(path))] = content
	}

	for path, content := range files {
		require.NoError(t, vfs.WriteFile(fsys, path, []byte(content), 0o644))
	}

	state := map[string]string{}
	if run.vpcState != "" {
		state[vpcDir] = run.vpcState
	}

	l := createLogger()
	v := venv.MemVenv().WithFS(fsys).WithExec(vexec.NewMemExec(tofuOutputStub(state)))
	ctx, pctx := newDependentParsingContext(t, appConfigPath, run.command)
	pctx.SkipOutput = run.skipOutput
	require.NoError(t, pctx.Experiments.EnableExperiment(experiment.OutputsBlock))

	return new(config.Store).ResolveRunConfig(ctx, l, v, pctx, appConfigPath)
}

// secretOutputs returns an outputs block of vpc_id and secret with the given commands, merge, and output strategies.
func secretOutputs(commands, merge, vpcStrategy, secretStrategy string) string {
	block := strings.Replace(secretOutputsConfig, "%s", commands, 1)
	block = strings.Replace(block, "%s", merge, 1)
	block = strings.Replace(block, "%s", vpcStrategy, 1)

	return strings.Replace(block, "%s", secretStrategy, 1)
}

// expectSecretInputs returns a check that the dependent resolved vpc_id and secret to the given values.
func expectSecretInputs(vpcID, secret string) func(t *testing.T, cfg *config.TerragruntConfig, err error) {
	return func(t *testing.T, cfg *config.TerragruntConfig, err error) {
		t.Helper()

		require.NoError(t, err)
		assert.Equal(t, vpcID, cfg.Inputs["vpc_id"])
		assert.Equal(t, secret, cfg.Inputs["secret"])
	}
}

// mergeAttribute returns the merge_with_state attribute for strategy, empty when strategy is empty.
func mergeAttribute(strategy string) string {
	return mergeAttributeOf("merge_with_state", strategy)
}

// mergeAttributeOf returns the attribute named name set to strategy, empty when strategy is empty.
func mergeAttributeOf(name, strategy string) string {
	if strategy == "" {
		return ""
	}

	return fmt.Sprintf("%s = %q", name, strategy)
}

// outputMergeStrategy returns a mock_strategy block with merge_with_state set to strategy, empty when it is empty.
func outputMergeStrategy(strategy string) string {
	if strategy == "" {
		return ""
	}

	return "mock_strategy {\n      " + mergeAttribute(strategy) + "\n    }"
}

// resolveMergeStrategyTarget resolves a dependent of the outputs block in block, placed as target says, with state.
func resolveMergeStrategyTarget(
	t *testing.T,
	target, block, state, dependencyBody, inputs string,
) (*config.TerragruntConfig, error) {
	t.Helper()

	const rootInclude = `
include "root" {
  path           = find_in_parent_folders("root.hcl")
  merge_strategy = "%s"
}
`

	switch target {
	case "stack unit":
		return resolveStackDependent(t, &stackDependentRun{
			files: map[string]string{
				"stack/" + config.DefaultStackFile:           stackOfVPC,
				"stack/.terragrunt-stack/vpc/terragrunt.hcl": block,
				"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
			},
			state: map[string]string{"stack/.terragrunt-stack/vpc": state},
			appConfig: "dependency \"stack\" {\n  config_path = \"../stack\"\n  " + dependencyBody + "\n}\n" +
				fmt.Sprintf(inputs, "stack.outputs.vpc"),
			command: "plan",
		})
	case "shallow include":
		return resolveDependent(t, &dependentRun{
			files:          map[string]string{"root.hcl": block},
			vpcConfig:      fmt.Sprintf(rootInclude, "shallow"),
			vpcState:       state,
			dependencyBody: dependencyBody,
			inputs:         fmt.Sprintf(inputs, "vpc.outputs"),
			command:        "plan",
		})
	case "deep include":
		return resolveDependent(t, &dependentRun{
			files:          map[string]string{"root.hcl": block},
			vpcConfig:      fmt.Sprintf(rootInclude, "deep") + "\noutputs {}\n",
			vpcState:       state,
			dependencyBody: dependencyBody,
			inputs:         fmt.Sprintf(inputs, "vpc.outputs"),
			command:        "plan",
		})
	default:
		return resolveDependent(t, &dependentRun{
			vpcConfig:      block,
			vpcState:       state,
			dependencyBody: dependencyBody,
			inputs:         fmt.Sprintf(inputs, "vpc.outputs"),
			command:        "plan",
		})
	}
}

// matrixStrategy is a mock_strategy block of the layering matrix, with nil commands and an empty merge for unset.
type matrixStrategy struct {
	merge   string
	allowed []string
}

// matrixOutput is an output block of the layering matrix.
type matrixOutput struct {
	strategy *matrixStrategy
	name     string
	old      string
	new      string
}

// matrixBlock is an outputs block of the layering matrix.
type matrixBlock struct {
	level   *matrixStrategy
	outputs []matrixOutput
}

// unitCfg returns the cfg output that a unit declares again, with strategy.
func unitCfg(strategy *matrixStrategy) matrixOutput {
	return matrixOutput{name: "cfg", old: "unit-old", new: "unit-new", strategy: strategy}
}

// hcl returns b as an outputs block, empty for a nil block.
func (b *matrixBlock) hcl() string {
	if b == nil {
		return ""
	}

	var out strings.Builder

	out.WriteString("\noutputs {\n" + b.level.hcl("  "))

	for _, output := range b.outputs {
		mock := fmt.Sprintf("%q", output.old)
		if output.new != "" {
			mock = fmt.Sprintf("{ old = %q, new = %q }", output.old, output.new)
		}

		fmt.Fprintf(&out, "  output %q {\n    mock_value = %s\n%s  }\n", output.name, mock, output.strategy.hcl("    "))
	}

	out.WriteString("}\n")

	return out.String()
}

// hcl returns s as a mock_strategy block indented by indent, empty for a nil strategy.
func (s *matrixStrategy) hcl(indent string) string {
	if s == nil {
		return ""
	}

	var out strings.Builder

	out.WriteString(indent + "mock_strategy {\n")

	if s.allowed != nil {
		quoted := make([]string, 0, len(s.allowed))
		for _, command := range s.allowed {
			quoted = append(quoted, fmt.Sprintf("%q", command))
		}

		out.WriteString(indent + "  allowed_commands = [" + strings.Join(quoted, ", ") + "]\n")
	}

	if s.merge != "" {
		fmt.Fprintf(&out, "%s  merge_with_state = %q\n", indent, s.merge)
	}

	out.WriteString(indent + "}\n")

	return out.String()
}

// mergeMatrixBlocks returns the outputs block the unit gets from root and unit, as the docs give the include rules.
func mergeMatrixBlocks(mode string, root, unit *matrixBlock) *matrixBlock {
	switch mode {
	case "no_merge":
		return unit
	case "autoinclude":
		return root
	case "shallow":
		return cmp.Or(unit, root)
	}

	if unit == nil {
		return root
	}

	merged := &matrixBlock{level: mergeMatrixStrategies(root.level, unit.level), outputs: slices.Clone(root.outputs)}

	for _, output := range unit.outputs {
		i := slices.IndexFunc(merged.outputs, func(declared matrixOutput) bool { return declared.name == output.name })
		if i >= 0 {
			merged.outputs[i] = output

			continue
		}

		merged.outputs = append(merged.outputs, output)
	}

	return merged
}

// mergeMatrixStrategies returns the attributes of over, and of base where over leaves them unset.
func mergeMatrixStrategies(base, over *matrixStrategy) *matrixStrategy {
	if base == nil || over == nil {
		return cmp.Or(over, base)
	}

	allowed := over.allowed
	if allowed == nil {
		allowed = base.allowed
	}

	return &matrixStrategy{allowed: allowed, merge: cmp.Or(over.merge, base.merge)}
}

// expect checks what a plan of a dependent of b reads, with only cfg in state when applied.
func (b *matrixBlock) expect(t *testing.T, applied bool, cfg *config.TerragruntConfig, err error) {
	t.Helper()

	expected := map[string]string{"vpc_id": "absent", "cfg_old": "absent", "cfg_new": "absent"}
	mocked := false

	if applied {
		expected["cfg_old"] = "real"
	}

	for _, output := range b.declared() {
		strategy := mergeMatrixStrategies(b.level, output.strategy)
		allowed := strategy == nil || strategy.allowed == nil || slices.Contains(strategy.allowed, "plan")
		merge := "no_merge"

		if strategy != nil {
			merge = cmp.Or(strategy.merge, "no_merge")
		}

		mocked = mocked || allowed

		switch {
		case !applied && allowed && output.name == "cfg":
			expected["cfg_old"], expected["cfg_new"] = output.old, output.new
		case !applied && allowed:
			expected[output.name] = output.old
		case applied && output.name == "vpc_id" && (!allowed || merge == "no_merge"):
			var missingErr config.DeclaredOutputMissingError

			require.ErrorAs(t, err, &missingErr)

			return
		case applied && output.name == "vpc_id":
			expected["vpc_id"] = output.old
		case applied && allowed && merge == "deep_map_only":
			expected["cfg_new"] = output.new
		}
	}

	if !applied && !mocked {
		var noOutputsErr config.TerragruntOutputTargetNoOutputs

		require.ErrorAs(t, err, &noOutputsErr)

		return
	}

	require.NoError(t, err)

	for input, value := range expected {
		assert.Equal(t, value, cfg.Inputs[input], input)
	}
}

// declared returns the output blocks of b, vpc_id first, none for a nil block.
func (b *matrixBlock) declared() []matrixOutput {
	if b == nil {
		return nil
	}

	outputs := slices.Clone(b.outputs)
	slices.SortStableFunc(outputs, func(a, c matrixOutput) int {
		return cmp.Compare(strings.TrimPrefix(c.name, "vpc_"), strings.TrimPrefix(a.name, "vpc_"))
	})

	return outputs
}
