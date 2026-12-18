package config_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	inthclparse "github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/iacargs"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

const stackOfVPC = `
unit "vpc" {
  source = "../units/vpc"
  path   = "vpc"
}
`

const stackOfVPCAndDB = stackOfVPC + `
unit "db" {
  source = "../units/db"
  path   = "db"
}
`

const stackDependentConfig = `
dependency "stack" {
  config_path = "../stack"
  %s
}

inputs = {
  vpc_id     = try(dependency.stack.outputs.vpc.vpc_id, "absent")
  subnet_ids = try(dependency.stack.outputs.vpc.subnet_ids, ["absent"])
}
`

func TestDependencyOnStackReadsDeclaredOutputsOfUnits(t *testing.T) {
	t.Parallel()

	const vpcStateWithBothOutputs = `{
  "vpc_id": {"sensitive": false, "type": "string", "value": "vpc-real"},
  "subnet_ids": {"sensitive": false, "type": ["tuple", ["string"]], "value": ["subnet-real"]},
  "undocumented": {"sensitive": false, "type": "string", "value": "real"}
}`

	const vpcStateWithoutSubnets = `{
  "vpc_id": {"sensitive": false, "type": "string", "value": "vpc-real"},
  "undocumented": {"sensitive": false, "type": "string", "value": "real"}
}`

	withoutMerge := strings.ReplaceAll(outputsBlockConfig, `merge_with_state = "shallow"`, "")
	mockSubnets := []any{"subnet-mock-1", "subnet-mock-2"}

	expectAbsent := func(t *testing.T, cfg *config.TerragruntConfig, err error) {
		t.Helper()

		require.NoError(t, err)
		assert.Equal(t, "absent", cfg.Inputs["vpc_id"])
		assert.Equal(t, []any{"absent"}, cfg.Inputs["subnet_ids"])
	}

	testCases := []struct {
		check          func(t *testing.T, cfg *config.TerragruntConfig, err error)
		name           string
		unitConfig     string
		dependencyBody string
		command        string
		unitState      string
	}{
		{
			name:       "a unit without state gives its declared mocks",
			unitConfig: outputsBlockConfig,
			command:    "plan",
			check: func(t *testing.T, cfg *config.TerragruntConfig, err error) {
				t.Helper()

				require.NoError(t, err)
				assert.Equal(t, "vpc-mock", cfg.Inputs["vpc_id"])
				assert.Equal(t, mockSubnets, cfg.Inputs["subnet_ids"])
			},
		},
		{
			name:           "the dependent's mock for the unit wins key by key",
			unitConfig:     outputsBlockConfig,
			dependencyBody: `mock_outputs = { vpc = { vpc_id = "app-mock" } }`,
			command:        "plan",
			check: func(t *testing.T, cfg *config.TerragruntConfig, err error) {
				t.Helper()

				require.NoError(t, err)
				assert.Equal(t, "app-mock", cfg.Inputs["vpc_id"])
				assert.Equal(t, mockSubnets, cfg.Inputs["subnet_ids"])
			},
		},
		{
			name:       "a command outside allowed_commands reads no mocks",
			unitConfig: outputsBlockConfig,
			command:    "apply",
			check:      expectAbsent,
		},
		{
			name:       "state outputs win over declared mocks",
			unitConfig: outputsBlockConfig,
			command:    "plan",
			unitState:  vpcStateWithBothOutputs,
			check: func(t *testing.T, cfg *config.TerragruntConfig, err error) {
				t.Helper()

				require.NoError(t, err)
				assert.Equal(t, "vpc-real", cfg.Inputs["vpc_id"])
				assert.Equal(t, []any{"subnet-real"}, cfg.Inputs["subnet_ids"])
			},
		},
		{
			name:       "a declared output missing from the state of the unit is an error",
			unitConfig: withoutMerge,
			command:    "plan",
			unitState:  vpcStateWithoutSubnets,
			check: func(t *testing.T, _ *config.TerragruntConfig, err error) {
				t.Helper()

				var missingErr config.DeclaredOutputMissingError

				require.ErrorAs(t, err, &missingErr)
				assert.Equal(t, "subnet_ids", missingErr.Output)

				var blockErr config.DependencyBlockError

				require.ErrorAs(t, err, &blockErr)
				assert.Equal(t, "stack", blockErr.Name)
			},
		},
		{
			name:       "the strategy of the unit fills its state from the declared mocks",
			unitConfig: outputsBlockConfig,
			command:    "plan",
			unitState:  vpcStateWithoutSubnets,
			check: func(t *testing.T, cfg *config.TerragruntConfig, err error) {
				t.Helper()

				require.NoError(t, err)
				assert.Equal(t, "vpc-real", cfg.Inputs["vpc_id"])
				assert.Equal(t, mockSubnets, cfg.Inputs["subnet_ids"])
			},
		},
		{
			name:           "the dependent's mock for a unit follows the allowed commands of the unit",
			unitConfig:     outputsBlockConfig,
			dependencyBody: `mock_outputs = { vpc = { vpc_id = "app-mock" } }`,
			command:        "apply",
			check:          expectAbsent,
		},
		{
			name:           "skip_outputs reads the declared mocks and not the state",
			unitConfig:     outputsBlockConfig,
			dependencyBody: `skip_outputs = true`,
			command:        "plan",
			unitState:      vpcStateWithBothOutputs,
			check: func(t *testing.T, cfg *config.TerragruntConfig, err error) {
				t.Helper()

				require.NoError(t, err)
				assert.Equal(t, "vpc-mock", cfg.Inputs["vpc_id"])
				assert.Equal(t, mockSubnets, cfg.Inputs["subnet_ids"])
			},
		},
		{
			name:           "a sensitive mock of the dependent does not stop a state read",
			unitConfig:     outputsBlockConfig,
			dependencyBody: `mock_outputs = sensitive({ vpc = { vpc_id = "app-mock" } })`,
			command:        "plan",
			unitState:      vpcStateWithBothOutputs,
			check: func(t *testing.T, cfg *config.TerragruntConfig, err error) {
				t.Helper()

				require.NoError(t, err)
				assert.Equal(t, "vpc-real", cfg.Inputs["vpc_id"])
			},
		},
		{
			name:           "a unit without an outputs block keeps the mock of the dependent",
			unitConfig:     ``,
			dependencyBody: `mock_outputs = { vpc = { vpc_id = "app-mock" } }`,
			command:        "plan",
			check: func(t *testing.T, cfg *config.TerragruntConfig, err error) {
				t.Helper()

				require.NoError(t, err)
				assert.Equal(t, "app-mock", cfg.Inputs["vpc_id"])
				assert.Equal(t, []any{"absent"}, cfg.Inputs["subnet_ids"])
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := venvtest.Root("/fixture")
			fsys := vfs.NewMemMapFS()
			unitDir := filepath.Join(root, "stack", ".terragrunt-stack", "vpc")
			appConfigPath := filepath.Join(root, "app", config.DefaultTerragruntConfigPath)
			appConfig := strings.Replace(stackDependentConfig, "%s", tc.dependencyBody, 1)

			files := map[string]string{
				filepath.Join(root, "stack", config.DefaultStackFile):      stackOfVPC,
				filepath.Join(unitDir, config.DefaultTerragruntConfigPath): tc.unitConfig,
				filepath.Join(unitDir, "main.tf"):                          vpcModule,
				appConfigPath:                                              appConfig,
			}

			for path, content := range files {
				require.NoError(t, vfs.WriteFile(fsys, path, []byte(content), 0o644))
			}

			state := map[string]string{}
			if tc.unitState != "" {
				state[unitDir] = tc.unitState
			}

			l := createLogger()
			v := venv.MemVenv().WithFS(fsys).WithExec(vexec.NewMemExec(tofuOutputStub(state)))
			ctx, pctx := newDependentParsingContext(t, appConfigPath, tc.command)

			cfg, err := new(config.Store).ResolveRunConfig(ctx, l, v, pctx, appConfigPath)
			tc.check(t, cfg, err)
		})
	}
}

func TestDependencyOnPartlyAppliedStackFollowsUnitStrategies(t *testing.T) {
	t.Parallel()

	const dbState = `{
  "db_id": {"sensitive": false, "type": "string", "value": "db-real"}
}`

	testCases := []struct {
		name     string
		command  string
		expected string
	}{
		{name: "a command the unit allows reads the dependent's mock", command: "plan", expected: "app-mock"},
		{name: "a command the unit excludes does not read the dependent's mock", command: "apply", expected: "absent"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := venvtest.Root("/fixture")
			fsys := vfs.NewMemMapFS()
			stackDir := filepath.Join(root, "stack", ".terragrunt-stack")
			appConfigPath := filepath.Join(root, "app", config.DefaultTerragruntConfigPath)
			dependencyBody := `mock_outputs = { vpc = { vpc_id = "app-mock" } }
  mock_outputs_merge_strategy_with_state = "shallow"`
			appConfig := strings.Replace(stackDependentConfig, "%s", dependencyBody, 1)

			files := map[string]string{
				filepath.Join(root, "stack", config.DefaultStackFile):              stackOfVPCAndDB,
				filepath.Join(stackDir, "vpc", config.DefaultTerragruntConfigPath): outputsBlockConfig,
				filepath.Join(stackDir, "vpc", "main.tf"):                          vpcModule,
				filepath.Join(stackDir, "db", config.DefaultTerragruntConfigPath):  ``,
				filepath.Join(stackDir, "db", "main.tf"):                           `output "db_id" { value = "db-real" }`,
				appConfigPath:                                                      appConfig,
			}

			for path, content := range files {
				require.NoError(t, vfs.WriteFile(fsys, path, []byte(content), 0o644))
			}

			state := map[string]string{filepath.Join(stackDir, "db"): dbState}

			v := venv.MemVenv().WithFS(fsys).WithExec(vexec.NewMemExec(tofuOutputStub(state)))
			ctx, pctx := newDependentParsingContext(t, appConfigPath, tc.command)

			cfg, err := new(config.Store).ResolveRunConfig(ctx, createLogger(), v, pctx, appConfigPath)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, cfg.Inputs["vpc_id"])
		})
	}
}

func TestDependencyOnStackReadsDeclaredMocksOfUnitWithoutState(t *testing.T) {
	t.Parallel()

	const unitConfig = `
remote_state {
  backend = "gcs"
  config = {
    access_token = "test-token"
    bucket       = "state-bucket"
    prefix       = "environment/vpc"
  }
}
` + outputsBlockConfig

	failsOnTheMissingState := func(t *testing.T, _ *config.TerragruntConfig, err error) {
		t.Helper()

		var fetchErr config.StackUnitOutputFetchError

		require.ErrorAs(t, err, &fetchErr)
		assert.Equal(t, "vpc", fetchErr.UnitName)
	}

	testCases := []struct {
		check          func(t *testing.T, cfg *config.TerragruntConfig, err error)
		name           string
		command        string
		dependencyBody string
	}{
		{
			name:    "a command in allowed_commands reads the declared mocks",
			command: "plan",
			check: func(t *testing.T, cfg *config.TerragruntConfig, err error) {
				t.Helper()

				require.NoError(t, err)
				assert.Equal(t, "vpc-mock", cfg.Inputs["vpc_id"])
			},
		},
		{
			name:    "a command outside allowed_commands fails on the missing state",
			command: "apply",
			check:   failsOnTheMissingState,
		},
		{
			name:           "a command outside allowed_commands fails on the missing state with a mock of another unit",
			command:        "apply",
			dependencyBody: `mock_outputs = { db = { db_id = "db-mock" } }`,
			check:          failsOnTheMissingState,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := venvtest.Root("/fixture")
			unitDir := filepath.Join(root, "stack", ".terragrunt-stack", "vpc")
			appConfigPath := filepath.Join(root, "app", config.DefaultTerragruntConfigPath)
			missing := []byte(`{"error":{"code":404,"message":"missing"}}`)
			recorder := newDependencyStateRecorder(t, http.StatusNotFound, missing)
			v := venv.MemVenv().
				WithEnv(map[string]string{}).
				WithExec(recorder.exec()).
				WithHTTP(recorder.httpClient())

			files := map[string]string{
				filepath.Join(root, "stack", config.DefaultStackFile):      stackOfVPC,
				filepath.Join(unitDir, config.DefaultTerragruntConfigPath): unitConfig,
				appConfigPath: strings.Replace(stackDependentConfig, "%s", tc.dependencyBody, 1),
			}

			for path, content := range files {
				require.NoError(t, vfs.WriteFile(v.FS, path, []byte(content), 0o644))
			}

			ctx, pctx := newDependentParsingContext(t, appConfigPath, tc.command)
			ctx = config.WithCaches(ctx)
			pctx.OriginalTerragruntConfigPath = appConfigPath

			cfg, err := new(config.Store).ResolveRunConfig(ctx, createLogger(), v, pctx, appConfigPath)
			tc.check(t, cfg, err)
			assert.Empty(t, recorder.outputInvocations(), "a missing state reads no output from OpenTofu")
		})
	}
}

// TestDependencyOnMixedStackLeavesOutUnitWithoutDeclaredOutputsWithoutState pins that a unit of a
// mixed stack that declares no outputs contributes none when its backend has no state object yet
// and the dependent sets no mock_outputs for it, instead of failing the dependent on the missing
// state object. A mock entry for the unit that the current command may not read still fails, so a
// unit whose outputs are expected is never dropped silently, and so does a unit whose config fails
// to parse, whose declared outputs are unknown rather than none.
func TestDependencyOnMixedStackLeavesOutUnitWithoutDeclaredOutputsWithoutState(t *testing.T) {
	t.Parallel()

	const remoteState = `
remote_state {
  backend = "gcs"
  config = {
    access_token = "test-token"
    bucket       = "state-bucket"
    prefix       = "environment/%s"
  }
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"
  %s
}

inputs = {
  vpc_id = dependency.stack.outputs.vpc.vpc_id
  db_id  = try(dependency.stack.outputs.db.db_id, "absent")
}
`

	leavesOutDB := func(t *testing.T, cfg *config.TerragruntConfig, err error) {
		t.Helper()

		require.NoError(t, err)
		assert.Equal(t, "vpc-mock", cfg.Inputs["vpc_id"])
		assert.Equal(t, "absent", cfg.Inputs["db_id"])
	}

	testCases := []struct {
		check          func(t *testing.T, cfg *config.TerragruntConfig, err error)
		name           string
		dbConfig       string
		dependencyBody string
		stack          string
	}{
		{
			name:  "a unit without an outputs block and no mock_outputs",
			check: leavesOutDB,
		},
		{
			name: "a unit with an outputs block that declares no output and no mock_outputs",
			dbConfig: `
outputs {
  mock_strategy {
    allowed_commands = ["validate", "plan"]
  }
}
`,
			check: leavesOutDB,
		},
		{
			// A unit whose config fails to parse (here get_env with DB_ID unset) has unknown
			// outputs, not none, so a missing state object still fails as it does on main.
			name: "a unit whose config fails to parse fails",
			dbConfig: `
outputs {
  output "db_id" {
    mock_value = get_env("DB_ID")
  }
}
`,
			check: func(t *testing.T, _ *config.TerragruntConfig, err error) {
				t.Helper()

				var fetchErr config.StackUnitOutputFetchError

				require.ErrorAs(t, err, &fetchErr)
				assert.Equal(t, "db", fetchErr.UnitName)
			},
		},
		{
			// The dependent's allowed commands also gate the declared mocks of vpc, so db comes
			// first in the stack for its fetch to be the one that fails.
			name: "a unit without an outputs block whose mock the command may not read fails",
			stack: `
unit "db" {
  source = "../units/db"
  path   = "db"
}
` + stackOfVPC,
			dependencyBody: `mock_outputs = { db = { db_id = "db-mock" } }
  mock_outputs_allowed_terraform_commands = ["validate"]`,
			check: func(t *testing.T, _ *config.TerragruntConfig, err error) {
				t.Helper()

				var fetchErr config.StackUnitOutputFetchError

				require.ErrorAs(t, err, &fetchErr)
				assert.Equal(t, "db", fetchErr.UnitName)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := venvtest.Root("/fixture")
			stackDir := filepath.Join(root, "stack", ".terragrunt-stack")
			appConfigPath := filepath.Join(root, "app", config.DefaultTerragruntConfigPath)
			missing := []byte(`{"error":{"code":404,"message":"missing"}}`)
			recorder := newDependencyStateRecorder(t, http.StatusNotFound, missing)
			v := venv.MemVenv().
				WithEnv(map[string]string{}).
				WithExec(recorder.exec()).
				WithHTTP(recorder.httpClient())

			stack := tc.stack
			if stack == "" {
				stack = stackOfVPCAndDB
			}

			files := map[string]string{
				filepath.Join(root, "stack", config.DefaultStackFile): stack,
				filepath.Join(stackDir, "vpc", config.DefaultTerragruntConfigPath): fmt.Sprintf(
					remoteState, "vpc",
				) + outputsBlockConfig,
				filepath.Join(stackDir, "db", config.DefaultTerragruntConfigPath): fmt.Sprintf(
					remoteState, "db",
				) + tc.dbConfig,
				appConfigPath: strings.Replace(appConfig, "%s", tc.dependencyBody, 1),
			}

			for path, content := range files {
				require.NoError(t, vfs.WriteFile(v.FS, path, []byte(content), 0o644))
			}

			ctx, pctx := newDependentParsingContext(t, appConfigPath, "plan")
			ctx = config.WithCaches(ctx)
			pctx.OriginalTerragruntConfigPath = appConfigPath

			cfg, err := new(config.Store).ResolveRunConfig(ctx, createLogger(), v, pctx, appConfigPath)
			tc.check(t, cfg, err)
			assert.Empty(t, recorder.outputInvocations(), "a missing state reads no output from OpenTofu")
		})
	}
}

func TestDependencyOnStackReadsMocksOfExpandedUnitElements(t *testing.T) {
	t.Parallel()

	const stackOfAurora = `
unit "aurora" {
  expansion {
    for_each = toset(["web", "api"])
  }

  source = "../units/aurora"
  path   = "aurora/${each.key}"
}
`

	const auroraOutputs = `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
  }

  output "role" {
    mock_value = "%s"
  }
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"
  %s
}

inputs = {
  web = dependency.stack.outputs.aurora.web.role
  api = dependency.stack.outputs.aurora.api.role
}
`

	testCases := []struct {
		name           string
		dependencyBody string
		web            string
		api            string
	}{
		{name: "a dependency that reads the state of the stack", web: "web-mock", api: "api-mock"},
		{name: "a dependency with skip_outputs", dependencyBody: `skip_outputs = true`, web: "web-mock", api: "api-mock"},
		{
			name:           "a mock of the dependent for one element",
			dependencyBody: `mock_outputs = { aurora = { web = { role = "web-custom" } } }`,
			web:            "web-custom",
			api:            "api-mock",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := resolveStackDependent(t, &stackDependentRun{
				files: map[string]string{
					"stack/" + config.DefaultStackFile:                  stackOfAurora,
					"stack/.terragrunt-stack/aurora/web/terragrunt.hcl": strings.Replace(auroraOutputs, "%s", "web-mock", 1),
					"stack/.terragrunt-stack/aurora/web/main.tf":        `output "role" { value = "web-real" }`,
					"stack/.terragrunt-stack/aurora/api/terragrunt.hcl": strings.Replace(auroraOutputs, "%s", "api-mock", 1),
					"stack/.terragrunt-stack/aurora/api/main.tf":        `output "role" { value = "api-real" }`,
				},
				appConfig: strings.Replace(appConfig, "%s", tc.dependencyBody, 1),
				command:   "plan",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.web, cfg.Inputs["web"])
			assert.Equal(t, tc.api, cfg.Inputs["api"])
		})
	}
}

func TestDependencyOnStackMergeKeepsSensitiveMocks(t *testing.T) {
	t.Parallel()

	const unitConfig = `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
  }

  output "vpc_id" {
    mock_value = sensitive("vpc-secret")
  }
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs_merge_strategy_with_state = "%s"
}

inputs = {
  vpc_id_sensitive = issensitive(dependency.stack.outputs.vpc.vpc_id)
}
`

	testCases := []struct {
		name     string
		strategy string
	}{
		{name: "a shallow merge", strategy: "shallow"},
		{name: "a deep merge of maps", strategy: "deep_map_only"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := resolveStackDependent(t, &stackDependentRun{
				files: map[string]string{
					"stack/" + config.DefaultStackFile:           stackOfVPC,
					"stack/.terragrunt-stack/vpc/terragrunt.hcl": unitConfig,
					"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
				},
				state: map[string]string{
					"stack/.terragrunt-stack/vpc": `{"vpc_name": {"sensitive": false, "type": "string", "value": "vpc-real"}}`,
				},
				appConfig: strings.Replace(appConfig, "%s", tc.strategy, 1),
				command:   "plan",
			})
			require.NoError(t, err)
			assert.Equal(t, true, cfg.Inputs["vpc_id_sensitive"])
		})
	}
}

func TestDependencyOnStackMergeKeepsNestedSensitiveMocks(t *testing.T) {
	t.Parallel()

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs_merge_strategy_with_state = "shallow"
}

inputs = {
  token_sensitive = issensitive(dependency.stack.outputs.vpc.a.token)
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:           stackOfVPC,
			"stack/.terragrunt-stack/vpc/terragrunt.hcl": nestedSensitiveOutputsConfig,
			"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
		},
		state: map[string]string{
			"stack/.terragrunt-stack/vpc": `{"c": {"sensitive": false, "type": "string", "value": "c-real"}}`,
		},
		appConfig: appConfig,
		command:   "plan",
	})
	require.NoError(t, err)
	assert.Equal(t, true, cfg.Inputs["token_sensitive"])
}

func TestCollectStackOutputsMocksExpandedUnitElementsByTheUnitName(t *testing.T) {
	t.Parallel()

	byName := cty.ObjectVal(map[string]cty.Value{
		"aurora": cty.ObjectVal(map[string]cty.Value{"role": cty.StringVal("aurora-mock")}),
	})
	byNameAndKey := cty.ObjectVal(map[string]cty.Value{
		"aurora": cty.ObjectVal(map[string]cty.Value{
			"role": cty.StringVal("aurora-mock"),
			"web":  cty.ObjectVal(map[string]cty.Value{"role": cty.StringVal("web-mock")}),
		}),
	})

	testCases := []struct {
		mocks    cty.Value
		expected map[string]string
		name     string
	}{
		{
			name:     "a mock under the unit name",
			mocks:    byName,
			expected: map[string]string{"web": "aurora-mock", "api": "aurora-mock"},
		},
		{
			name:     "a mock under the unit name with an output named as an element key",
			mocks:    byName,
			expected: map[string]string{"role": "aurora-mock", "api": "aurora-mock"},
		},
		{
			name:     "a mock under an element key with no outputs block",
			mocks:    byNameAndKey,
			expected: map[string]string{"web": "aurora-mock", "api": "aurora-mock"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			units := make([]*config.Unit, 0, len(tc.expected))
			configs := make([]string, 0, len(tc.expected))

			for key := range tc.expected {
				units = append(units, expandedUnit("aurora", key, "aurora/"+key))
				configs = append(configs, generatedUnitConfig("aurora/"+key))
			}

			ctx, v, pctx := newStackOutputsContext(t, withConfigFiles(map[string]string{}, configs...), nil)
			pctx.TerraformCliArgs = iacargs.New("render")

			collected, err := config.CollectStackOutputs(
				ctx,
				logger.CreateLogger(),
				v,
				new(config.Store),
				pctx,
				stackUnitOutputsRoot,
				&config.StackConfig{Units: units},
				&config.Dependency{Name: "stack", MockOutputs: &tc.mocks},
				inthclparse.DefaultMaxStackRecursionDepth,
			)
			require.NoError(t, err)
			require.Contains(t, collected, "aurora")

			for key, role := range tc.expected {
				assert.Equal(t, role, requireAttr(t, requireAttr(t, collected["aurora"], key), "role").AsString(), key)
			}
		})
	}
}

func TestDependencyOnStackReadsTheNearestMockOfAnElement(t *testing.T) {
	t.Parallel()

	const stackConfig = stackOfVPC + `
stack "env" {
  expansion {
    for_each = toset(["prod"])
  }

  source = "../stacks/env"
  path   = "env/${each.key}"
}
`

	const envStack = `
unit "aurora" {
  expansion {
    for_each = toset([%s])
  }

  source = "../units/aurora"
  path   = "aurora/${each.key}"
}
`

	const appConfig = `
dependency "stack" {
  config_path  = "../stack"
  mock_outputs = %s
}

inputs = {
  %s
}
`

	webAndAPI := []string{"web", "api"}

	testCases := []struct {
		expected map[string]string
		name     string
		mocks    string
		keys     []string
	}{
		{
			name:     "a mock at the address of each element",
			keys:     webAndAPI,
			mocks:    `{ env = { prod = { aurora = { web = { role = "web-mock" }, api = { role = "api-mock" } } } } }`,
			expected: map[string]string{"web": "web-mock", "api": "api-mock"},
		},
		{
			name:     "a mock of the unit in the element of its stack",
			keys:     webAndAPI,
			mocks:    `{ env = { prod = { aurora = { role = "app-role" } } } }`,
			expected: map[string]string{"web": "app-role", "api": "app-role"},
		},
		{
			name:     "a mock of the unit under the name of its stack",
			keys:     webAndAPI,
			mocks:    `{ env = { aurora = { role = "app-role" } } }`,
			expected: map[string]string{"web": "app-role", "api": "app-role"},
		},
		{
			name:     "a mock at the address of an element wins over a mock of the unit",
			keys:     webAndAPI,
			mocks:    `{ env = { prod = { aurora = { role = "app-role", web = { role = "web-mock" } } } } }`,
			expected: map[string]string{"web": "web-mock", "api": "app-role"},
		},
		{
			name:     "a mock at the address that keeps only the inner key",
			keys:     webAndAPI,
			mocks:    `{ env = { aurora = { role = "unit-role", web = { role = "web-mock" } } } }`,
			expected: map[string]string{"web": "web-mock", "api": "unit-role"},
		},
		{
			name:     "a map mock of an element",
			keys:     webAndAPI,
			mocks:    `{ env = { prod = { aurora = { role = "unit-role", web = tomap({ role = "web-mock" }) } } } }`,
			expected: map[string]string{"web": "web-mock", "api": "unit-role"},
		},
		{
			name:     "an element key that is also an output name",
			keys:     []string{"role", "api"},
			mocks:    `{ env = { prod = { aurora = { role = "app-role" } } } }`,
			expected: map[string]string{"role": "app-role", "api": "app-role"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			quoted := make([]string, 0, len(tc.keys))
			inputs := make([]string, 0, len(tc.keys))
			files := map[string]string{
				"stack/" + config.DefaultStackFile:           stackConfig,
				"stack/.terragrunt-stack/vpc/terragrunt.hcl": outputsBlockConfig,
				"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
			}

			for _, key := range tc.keys {
				quoted = append(quoted, `"`+key+`"`)
				inputs = append(inputs, key+` = try(dependency.stack.outputs.env.prod.aurora["`+key+`"].role, "absent")`)
				element := "stack/.terragrunt-stack/env/prod/.terragrunt-stack/aurora/" + key + "/"
				files[element+"terragrunt.hcl"] = ``
				files[element+"main.tf"] = `output "role" { value = "real" }`
			}

			envFile := "stack/.terragrunt-stack/env/prod/" + config.DefaultStackFile
			files[envFile] = fmt.Sprintf(envStack, strings.Join(quoted, ", "))

			appConfig := fmt.Sprintf(appConfig, tc.mocks, strings.Join(inputs, "\n  "))

			cfg, err := resolveStackDependent(t, &stackDependentRun{files: files, appConfig: appConfig, command: "plan"})
			require.NoError(t, err)

			for key, role := range tc.expected {
				assert.Equal(t, role, cfg.Inputs[key], key)
			}
		})
	}
}

func TestDependencyOnStackElementWithoutOutputsBlockReadsNoMockOfOtherElements(t *testing.T) {
	t.Parallel()

	const stackOfSvc = `
unit "svc" {
  expansion {
    for_each = { web = "web", api = "api" }
  }

  source = "../units/${each.value}"
  path   = "svc/${each.key}"
}
`

	const apiOutputs = `
outputs {
  output "role" {
    mock_value = "api-mock"
  }
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"
}

inputs = {
  api_role = dependency.stack.outputs.svc.api.role
  web_keys = try(keys(dependency.stack.outputs.svc.web), ["absent"])
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:               stackOfSvc,
			"stack/.terragrunt-stack/svc/web/terragrunt.hcl": ``,
			"stack/.terragrunt-stack/svc/web/main.tf":        `output "role" { value = "web-real" }`,
			"stack/.terragrunt-stack/svc/api/terragrunt.hcl": apiOutputs,
			"stack/.terragrunt-stack/svc/api/main.tf":        `output "role" { value = "api-real" }`,
		},
		appConfig: appConfig,
		command:   "plan",
	})
	require.NoError(t, err)
	assert.Equal(t, "api-mock", cfg.Inputs["api_role"])
	assert.Equal(t, []any{"absent"}, cfg.Inputs["web_keys"])
}

func TestDependencyOnStackMockOverridesADeclaredUnitOfAnExpandedNestedStack(t *testing.T) {
	t.Parallel()

	const stackConfig = `
stack "subnets" {
  expansion {
    for_each = toset(["a", "b"])
  }

  source = "../stacks/subnets"
  path   = "subnets/${each.key}"
}
`

	const subnetsStack = `
unit "public" {
  source = "../units/subnet"
  path   = "public"
}
`

	const publicOutputs = `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
  }

  output "id" {
    mock_value = "declared-mock"
  }
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = {
    subnets = { a = { public = { id = "a-custom" } } }
  }
}

inputs = {
  a = dependency.stack.outputs.subnets.a.public.id
  b = dependency.stack.outputs.subnets.b.public.id
}
`

	files := map[string]string{"stack/" + config.DefaultStackFile: stackConfig}

	for _, key := range []string{"a", "b"} {
		nested := "stack/.terragrunt-stack/subnets/" + key + "/"
		files[nested+config.DefaultStackFile] = subnetsStack
		files[nested+".terragrunt-stack/public/terragrunt.hcl"] = publicOutputs
		files[nested+".terragrunt-stack/public/main.tf"] = `output "id" { value = "real" }`
	}

	cfg, err := resolveStackDependent(t, &stackDependentRun{files: files, appConfig: appConfig, command: "plan"})
	require.NoError(t, err)
	assert.Equal(t, "a-custom", cfg.Inputs["a"])
	assert.Equal(t, "declared-mock", cfg.Inputs["b"])
}

func TestDependencyOnStackGivesADeclaredUnitOnlyItsOwnMockEntry(t *testing.T) {
	t.Parallel()

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = { db = { db_id = "db-mock" } }
}

inputs = {
  vpc_keys = keys(dependency.stack.outputs.vpc)
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:           stackOfVPCAndDB,
			"stack/.terragrunt-stack/vpc/terragrunt.hcl": outputsBlockConfig,
			"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
			"stack/.terragrunt-stack/db/terragrunt.hcl":  ``,
			"stack/.terragrunt-stack/db/main.tf":         `output "db_id" { value = "db-real" }`,
		},
		appConfig: appConfig,
		command:   "plan",
	})
	require.NoError(t, err)
	assert.Equal(t, []any{"subnet_ids", "vpc_id"}, cfg.Inputs["vpc_keys"])
}

func TestDependencyOnStackWithoutOutputsBlocksReadsMockOutputsAsWritten(t *testing.T) {
	t.Parallel()

	const stackConfig = `
stack "net" {
  source = "../stacks/net"
  path   = "net"
}
`

	const netStack = `
unit "vpc" {
  source = "../units/vpc"
  path   = "vpc"
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = {
    net = "placeholder"
  }
}

inputs = {
  net = try(dependency.stack.outputs.net.vpc.vpc_id, dependency.stack.outputs.net)
}
`

	files := map[string]string{
		"stack/" + config.DefaultStackFile:                                 stackConfig,
		"stack/.terragrunt-stack/net/" + config.DefaultStackFile:           netStack,
		"stack/.terragrunt-stack/net/.terragrunt-stack/vpc/terragrunt.hcl": ``,
		"stack/.terragrunt-stack/net/.terragrunt-stack/vpc/main.tf":        `output "vpc_id" { value = "vpc-real" }`,
	}

	applied := map[string]string{
		"stack/.terragrunt-stack/net/.terragrunt-stack/vpc": `{"vpc_id": {"sensitive": false, "type": "string", "value": "vpc-real"}}`,
	}

	testCases := []struct {
		state      map[string]string
		name       string
		command    string
		expected   string
		skipOutput bool
	}{
		{name: "an applied stack", state: applied, command: "plan", expected: "vpc-real"},
		{name: "a validate", command: "validate", expected: "placeholder", skipOutput: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := resolveStackDependent(t, &stackDependentRun{
				files:      files,
				state:      tc.state,
				appConfig:  appConfig,
				command:    tc.command,
				skipOutput: tc.skipOutput,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.expected, cfg.Inputs["net"])
		})
	}
}

func TestDependencyOnStackWithAnOutputsBlockRejectsAMockThatIsNotAnObject(t *testing.T) {
	t.Parallel()

	const stackConfig = stackOfVPC + `
stack "net" {
  source = "../stacks/net"
  path   = "net"
}
`

	const netStack = `
unit "subnet" {
  source = "../units/subnet"
  path   = "subnet"
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = {
    net = "placeholder"
  }
}

inputs = {
  vpc_id = dependency.stack.outputs.vpc.vpc_id
}
`

	_, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:                                    stackConfig,
			"stack/.terragrunt-stack/vpc/terragrunt.hcl":                          outputsBlockConfig,
			"stack/.terragrunt-stack/vpc/main.tf":                                 vpcModule,
			"stack/.terragrunt-stack/net/" + config.DefaultStackFile:              netStack,
			"stack/.terragrunt-stack/net/.terragrunt-stack/subnet/terragrunt.hcl": ``,
		},
		appConfig: appConfig,
		command:   "plan",
	})

	var typeErr config.StackMockOutputsTypeError

	require.ErrorAs(t, err, &typeErr)
}

func TestDependencyOnStackWithoutOutputsBlocksReadsElementMocksByTheUnitName(t *testing.T) {
	t.Parallel()

	const stackConfig = `
unit "aurora" {
  expansion {
    for_each = toset(["web", "api"])
  }

  source = "../units/aurora"
  path   = "aurora/${each.key}"
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = {
    aurora = {
      role = "aurora-mock"
      web  = { role = "web-mock" }
    }
  }
}

inputs = {
  web_role = dependency.stack.outputs.aurora.web.role
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:                  stackConfig,
			"stack/.terragrunt-stack/aurora/web/terragrunt.hcl": ``,
			"stack/.terragrunt-stack/aurora/api/terragrunt.hcl": ``,
		},
		appConfig:   appConfig,
		command:     "render",
		failOutputs: true,
	})
	require.NoError(t, err)
	assert.Equal(t, "aurora-mock", cfg.Inputs["web_role"])
}

func TestDependencyOnStackWithoutOutputsBlocksAllowsAUnitAndAStackOfOneName(t *testing.T) {
	t.Parallel()

	const stackConfig = `
unit "network" {
  source = "../units/network"
  path   = "network-unit"
}

stack "network" {
  source = "../stacks/network"
  path   = "network"
}
`

	const appConfig = `
dependency "stack" {
  config_path  = "../stack"
  skip_outputs = true

  mock_outputs = {
    network = {
      subnet = {
        id = "mock"
      }
    }
  }
}

inputs = {
  id = dependency.stack.outputs.network.subnet.id
}
`

	files := map[string]string{
		"stack/" + config.DefaultStackFile:                                        stackConfig,
		"stack/.terragrunt-stack/network-unit/terragrunt.hcl":                     ``,
		"stack/.terragrunt-stack/network/" + config.DefaultStackFile:              "unit \"subnet\" {\n  source = \"../units/subnet\"\n  path   = \"subnet\"\n}\n",
		"stack/.terragrunt-stack/network/.terragrunt-stack/subnet/terragrunt.hcl": ``,
	}

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files:     files,
		appConfig: appConfig,
		command:   "plan",
	})
	require.NoError(t, err)
	assert.Equal(t, "mock", cfg.Inputs["id"])
}

func TestDependencyOnStackGivesNoEmptyMockToACommandTheUnitExcludes(t *testing.T) {
	t.Parallel()

	const vpcOutputs = `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
  }

  output "vpc_id" {}
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = {
    vpc = {}
  }
}

inputs = {
  vpc_keys = try(keys(dependency.stack.outputs.vpc), ["absent"])
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:           stackOfVPC,
			"stack/.terragrunt-stack/vpc/terragrunt.hcl": vpcOutputs,
			"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
		},
		appConfig: appConfig,
		command:   "apply",
	})
	require.NoError(t, err)
	assert.Equal(t, []any{"absent"}, cfg.Inputs["vpc_keys"])
}

func TestDependencyOnStackStopsOnTheReadErrorOfItsOnlyUnitWithAnOutputsBlock(t *testing.T) {
	t.Parallel()

	const netStack = `
stack "net" {
  source = "../stacks/net"
  path   = "net"
}
`

	const subnetStack = `
unit "subnet" {
  source = "../units/subnet"
  path   = "subnet"
}
`

	const subnetOutputs = `
outputs {
  output "id" {
    mock_value = "subnet-mock"
  }
}
`

	const nonObjectApp = `
dependency "stack" {
  config_path = "../stack"
  %s

  mock_outputs = {
    net = "placeholder"
  }
}

inputs = {
  net = try(dependency.stack.outputs.net, "absent")
}
`

	const unknownMockOutputs = `
dependency "net" {
  config_path = "../net"
}

outputs {
  output "vpc_id" {
    mock_value = dependency.net.outputs.cidr
  }
}
`

	const unknownMockApp = `
dependency "stack" {
  config_path = "../stack"
  %s

  mock_outputs = {
    vpc = { vpc_id = "app-mock" }
  }
}

inputs = {
  vpc_id = dependency.stack.outputs.vpc.vpc_id
}
`

	nonObjectFiles := map[string]string{
		"stack/" + config.DefaultStackFile:                                    netStack,
		"stack/.terragrunt-stack/net/" + config.DefaultStackFile:              subnetStack,
		"stack/.terragrunt-stack/net/.terragrunt-stack/subnet/terragrunt.hcl": subnetOutputs,
		"stack/.terragrunt-stack/net/.terragrunt-stack/subnet/main.tf":        `output "id" { value = "real" }`,
	}

	unknownMockFiles := map[string]string{
		"stack/" + config.DefaultStackFile:           stackOfVPC,
		"stack/.terragrunt-stack/vpc/terragrunt.hcl": unknownMockOutputs,
		"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
	}

	requireTypeErr := func(t *testing.T, err error) {
		t.Helper()

		var typeErr config.StackMockOutputsTypeError

		require.ErrorAs(t, err, &typeErr)
	}

	requireUnknownErr := func(t *testing.T, err error) {
		t.Helper()

		var unknownErr config.UnknownMockValueError

		require.ErrorAs(t, err, &unknownErr)
	}

	modes := []struct {
		name       string
		body       string
		command    string
		skipOutput bool
	}{
		{name: "a plan that reads the state", command: "plan"},
		{name: "a plan with skip_outputs", body: "skip_outputs = true", command: "plan"},
		{name: "a validate with skipped outputs", command: "validate", skipOutput: true},
	}

	cases := []struct {
		files     map[string]string
		check     func(t *testing.T, err error)
		name      string
		appConfig string
	}{
		{
			name:      "a mock_outputs level that is not an object",
			files:     nonObjectFiles,
			appConfig: nonObjectApp,
			check:     requireTypeErr,
		},
		{
			name:      "a mock value that reads a dependency",
			files:     unknownMockFiles,
			appConfig: unknownMockApp,
			check:     requireUnknownErr,
		},
	}

	for _, tc := range cases {
		for _, mode := range modes {
			t.Run(tc.name+" in "+mode.name, func(t *testing.T) {
				t.Parallel()

				_, err := resolveStackDependent(t, &stackDependentRun{
					files:      tc.files,
					appConfig:  strings.Replace(tc.appConfig, "%s", mode.body, 1),
					command:    mode.command,
					skipOutput: mode.skipOutput,
				})
				tc.check(t, err)
			})
		}
	}
}

func TestDependencyOnStackWithAnOutputsBlockStopsOnAMockBuildErrorWithSkippedOutputs(t *testing.T) {
	t.Parallel()

	const collisionStack = stackOfVPC + `
unit "network" {
  source = "../units/network"
  path   = "network-unit"
}

stack "network" {
  source = "../stacks/network"
  path   = "network"
}
`

	const netStack = stackOfVPC + `
stack "net" {
  source = "../stacks/net"
  path   = "net"
}
`

	const appConfig = `
dependency "stack" {
  config_path  = "../stack"
  skip_outputs = true

  mock_outputs = {
    network = { subnet = { id = "mock" } }
  }
}

inputs = {
  vpc_id = dependency.stack.outputs.vpc.vpc_id
}
`

	testCases := []struct {
		files map[string]string
		check func(t *testing.T, err error)
		name  string
	}{
		{
			name: "a unit and a stack of one name",
			files: map[string]string{
				"stack/" + config.DefaultStackFile:                                        collisionStack,
				"stack/.terragrunt-stack/network-unit/terragrunt.hcl":                     ``,
				"stack/.terragrunt-stack/network/" + config.DefaultStackFile:              "unit \"subnet\" {\n  source = \"../units/subnet\"\n  path   = \"subnet\"\n}\n",
				"stack/.terragrunt-stack/network/.terragrunt-stack/subnet/terragrunt.hcl": ``,
			},
			check: func(t *testing.T, err error) {
				t.Helper()

				var collisionErr config.StackOutputAddressCollisionError

				require.ErrorAs(t, err, &collisionErr)
			},
		},
		{
			name: "an expanded unit and a stack of one name",
			files: map[string]string{
				"stack/" + config.DefaultStackFile: stackOfVPC + `
unit "network" {
  expansion {
    for_each = toset(["a"])
  }

  source = "../units/network"
  path   = "network-unit/${each.key}"
}

stack "network" {
  source = "../stacks/network"
  path   = "network"
}
`,
				"stack/.terragrunt-stack/network-unit/a/terragrunt.hcl":                   ``,
				"stack/.terragrunt-stack/network/" + config.DefaultStackFile:              "unit \"subnet\" {\n  source = \"../units/subnet\"\n  path   = \"subnet\"\n}\n",
				"stack/.terragrunt-stack/network/.terragrunt-stack/subnet/terragrunt.hcl": ``,
			},
			check: func(t *testing.T, err error) {
				t.Helper()

				var collisionErr config.StackOutputAddressCollisionError

				require.ErrorAs(t, err, &collisionErr)
			},
		},
		{
			name: "a nested stack file that does not parse",
			files: map[string]string{
				"stack/" + config.DefaultStackFile:                       netStack,
				"stack/.terragrunt-stack/net/" + config.DefaultStackFile: "unit \"subnet\" {\n",
			},
			check: func(t *testing.T, err error) {
				t.Helper()

				var blockErr config.DependencyBlockError

				require.ErrorAs(t, err, &blockErr)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			files := map[string]string{
				"stack/.terragrunt-stack/vpc/terragrunt.hcl": outputsBlockConfig,
				"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
			}
			maps.Copy(files, tc.files)

			_, err := resolveStackDependent(t, &stackDependentRun{files: files, appConfig: appConfig, command: "plan"})
			tc.check(t, err)
		})
	}
}

func TestDependencyOnStackReadsThePlainMockOfANestedElementWithoutOutputsBlocks(t *testing.T) {
	t.Parallel()

	const stackConfig = `
stack "env" {
  expansion {
    for_each = toset(["prod"])
  }

  source = "../stacks/env"
  path   = "env/${each.key}"
}
`

	const envStack = `
unit "vpc" {
  source = "../units/vpc"
  path   = "vpc"
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = {
    env = {
      vpc  = { id = "plain-mock" }
      prod = { vpc = { id = "keyed-mock" } }
    }
  }
}

inputs = {
  id = dependency.stack.outputs.env.prod.vpc.id
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:                                      stackConfig,
			"stack/.terragrunt-stack/env/prod/" + config.DefaultStackFile:           envStack,
			"stack/.terragrunt-stack/env/prod/.terragrunt-stack/vpc/terragrunt.hcl": ``,
		},
		appConfig:   appConfig,
		command:     "render",
		failOutputs: true,
	})
	require.NoError(t, err)
	assert.Equal(t, "plain-mock", cfg.Inputs["id"])
}

func TestDependencyOnStackLeavesOutANestedStackWithoutMocks(t *testing.T) {
	t.Parallel()

	const stackConfig = stackOfVPC + `
stack "net" {
  source = "../stacks/net"
  path   = "net"
}
`

	const appConfig = `
dependency "stack" {
  config_path  = "../stack"
  skip_outputs = true
}

inputs = {
  vpc_id = dependency.stack.outputs.vpc.vpc_id
  net    = try(dependency.stack.outputs.net, "absent")
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:                                    stackConfig,
			"stack/.terragrunt-stack/vpc/terragrunt.hcl":                          outputsBlockConfig,
			"stack/.terragrunt-stack/vpc/main.tf":                                 vpcModule,
			"stack/.terragrunt-stack/net/" + config.DefaultStackFile:              "unit \"subnet\" {\n  source = \"../units/subnet\"\n  path   = \"subnet\"\n}\n",
			"stack/.terragrunt-stack/net/.terragrunt-stack/subnet/terragrunt.hcl": ``,
		},
		appConfig: appConfig,
		command:   "plan",
	})
	require.NoError(t, err)
	assert.Equal(t, "vpc-mock", cfg.Inputs["vpc_id"])
	assert.Equal(t, "absent", cfg.Inputs["net"])
}

func TestDependencyOnStackWithABrokenStackFileReadsMockOutputsAsWritten(t *testing.T) {
	t.Parallel()

	const appConfig = `
dependency "stack" {
  config_path  = "../stack"
  skip_outputs = true

  mock_outputs = {
    vpc = { vpc_id = "app-mock" }
  }
}

inputs = {
  vpc_id = dependency.stack.outputs.vpc.vpc_id
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:           "unit \"vpc\" {\n",
			"stack/.terragrunt-stack/vpc/terragrunt.hcl": ``,
		},
		appConfig: appConfig,
		command:   "plan",
	})
	require.NoError(t, err)
	assert.Equal(t, "app-mock", cfg.Inputs["vpc_id"])
}

func TestDependencyOnStackWithAnOutputsBlockDropsAMockOfNoComponent(t *testing.T) {
	t.Parallel()

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = {
    vpc    = { vpc_id = "app-mock" }
    legacy = { id = "legacy-mock" }
  }
}

inputs = {
  vpc_id = try(dependency.stack.outputs.vpc.vpc_id, "absent")
  legacy = try(dependency.stack.outputs.legacy.id, "absent")
}
`

	testCases := []struct {
		name      string
		vpcConfig string
		legacy    string
	}{
		{name: "no outputs block", legacy: "legacy-mock"},
		{name: "an outputs block", vpcConfig: outputsBlockConfig, legacy: "absent"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := resolveStackDependent(t, &stackDependentRun{
				files: map[string]string{
					"stack/" + config.DefaultStackFile:           stackOfVPC,
					"stack/.terragrunt-stack/vpc/terragrunt.hcl": tc.vpcConfig,
					"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
				},
				appConfig: appConfig,
				command:   "plan",
			})
			require.NoError(t, err)
			assert.Equal(t, "app-mock", cfg.Inputs["vpc_id"])
			assert.Equal(t, tc.legacy, cfg.Inputs["legacy"])
		})
	}
}

func TestDependencyOnStackLooksUpTheMockOfADeeplyNestedElement(t *testing.T) {
	t.Parallel()

	const depth = 40

	const nestedStack = `
stack "s" {
  expansion {
    for_each = toset(["s"])
  }

  source = "../stacks/s"
  path   = "s/${each.key}"
}
`

	files := map[string]string{}
	dir := "stack/"
	mock := `"leaf"`

	for range depth {
		files[dir+config.DefaultStackFile] = nestedStack
		dir += ".terragrunt-stack/s/s/"
		mock = "{ s = " + mock + " }"
	}

	files[dir+config.DefaultStackFile] = "unit \"s\" {\n  source = \"../units/s\"\n  path   = \"s\"\n}\n"
	files[dir+".terragrunt-stack/s/terragrunt.hcl"] = ``

	appConfig := "dependency \"stack\" {\n  config_path  = \"../stack\"\n  skip_outputs = true\n  mock_outputs = " +
		mock + "\n}\n\ninputs = {\n  found = true\n}\n"

	cfg, err := resolveStackDependent(t, &stackDependentRun{files: files, appConfig: appConfig, command: "plan"})
	require.NoError(t, err)
	assert.Equal(t, true, cfg.Inputs["found"])
}

func TestDependencyOnStackReadsTheMockOfAnElementWithANulByteInItsKey(t *testing.T) {
	t.Parallel()

	const rootStack = stackOfVPC + `
stack "a" {
  expansion {
    for_each = { "x\u0000y" = "one" }
  }

  source = "../stacks/a"
  path   = "a/${each.value}"
}
`

	const aStack = `
stack "x" {
  expansion {
    for_each = { "y\u0000x" = "two" }
  }

  source = "../stacks/x"
  path   = "x/${each.value}"
}
`

	const xStack = `
unit "leaf" {
  source = "../units/leaf"
  path   = "leaf"
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = {
    a = {
      "x\u0000y" = { x = {} }
      x          = { "y\u0000x" = { leaf = { id = "found" } } }
    }
  }
}

inputs = {
  id = try(dependency.stack.outputs.a["x\u0000y"].x["y\u0000x"].leaf.id, "absent")
}
`

	const xDir = "stack/.terragrunt-stack/a/one/.terragrunt-stack/x/two/"

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:                         rootStack,
			"stack/.terragrunt-stack/vpc/terragrunt.hcl":               outputsBlockConfig,
			"stack/.terragrunt-stack/vpc/main.tf":                      vpcModule,
			"stack/.terragrunt-stack/a/one/" + config.DefaultStackFile: aStack,
			xDir + config.DefaultStackFile:                             xStack,
			xDir + ".terragrunt-stack/leaf/terragrunt.hcl":             ``,
			xDir + ".terragrunt-stack/leaf/main.tf":                    `output "id" { value = "real" }`,
		},
		appConfig: appConfig,
		command:   "plan",
	})
	require.NoError(t, err)
	assert.Equal(t, "found", cfg.Inputs["id"])
}

func TestDependencyOnStackIgnoresDisabledComponents(t *testing.T) {
	t.Parallel()

	const subnetOutputs = `
outputs {
  output "id" {
    mock_value = "subnet-mock"
  }
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"
  %s

  mock_outputs = {
    db     = { db_id = "db-mock" }
    legacy = { id = "legacy-mock" }
  }
}

inputs = {
  legacy = try(dependency.stack.outputs.legacy.id, "absent")
}
`

	db := "unit \"db\" {\n  source = \"../units/db\"\n  path   = \"db\"\n}\n"

	testCases := []struct {
		files          map[string]string
		name           string
		dependencyBody string
		legacy         string
	}{
		{
			name: "a disabled unit with an outputs block",
			files: map[string]string{
				"stack/" + config.DefaultStackFile: db +
					"unit \"vpc\" {\n  source  = \"../units/vpc\"\n  path    = \"vpc\"\n  enabled = false\n}\n",
				"stack/.terragrunt-stack/vpc/terragrunt.hcl": outputsBlockConfig,
				"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
			},
			legacy: "legacy-mock",
		},
		{
			name: "a disabled nested stack with a unit with an outputs block",
			files: map[string]string{
				"stack/" + config.DefaultStackFile: db +
					"stack \"net\" {\n  source  = \"../stacks/net\"\n  path    = \"net\"\n  enabled = false\n}\n",
				"stack/.terragrunt-stack/net/" + config.DefaultStackFile:              "unit \"subnet\" {\n  source = \"../units/subnet\"\n  path   = \"subnet\"\n}\n",
				"stack/.terragrunt-stack/net/.terragrunt-stack/subnet/terragrunt.hcl": subnetOutputs,
				"stack/.terragrunt-stack/net/.terragrunt-stack/subnet/main.tf":        `output "id" { value = "real" }`,
			},
			legacy: "legacy-mock",
		},
		{
			name: "a disabled dependency on a stack with an outputs block",
			files: map[string]string{
				"stack/" + config.DefaultStackFile:           db + stackOfVPC,
				"stack/.terragrunt-stack/vpc/terragrunt.hcl": outputsBlockConfig,
				"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
			},
			dependencyBody: "enabled = false",
			legacy:         "legacy-mock",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			files := map[string]string{
				"stack/.terragrunt-stack/db/terragrunt.hcl": ``,
				"stack/.terragrunt-stack/db/main.tf":        `output "db_id" { value = "db-real" }`,
			}
			maps.Copy(files, tc.files)

			cfg, err := resolveStackDependent(t, &stackDependentRun{
				files:     files,
				appConfig: strings.Replace(appConfig, "%s", tc.dependencyBody, 1),
				command:   "plan",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.legacy, cfg.Inputs["legacy"])
		})
	}
}

func TestDependencyOnStackGivesNoMockToAUnitWithoutOutputsBlockForACommandItsMocksExclude(t *testing.T) {
	t.Parallel()

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs_allowed_terraform_commands = ["plan"]
  mock_outputs = {
    db = { db_id = "db-mock" }
  }
}

inputs = {
  db_id = try(dependency.stack.outputs.db.db_id, "absent")
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:           stackOfVPCAndDB,
			"stack/.terragrunt-stack/vpc/terragrunt.hcl": outputsBlockConfig,
			"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
			"stack/.terragrunt-stack/db/terragrunt.hcl":  ``,
			"stack/.terragrunt-stack/db/main.tf":         `output "db_id" { value = "db-real" }`,
		},
		appConfig: appConfig,
		command:   "apply",
	})
	require.NoError(t, err)
	assert.Equal(t, "absent", cfg.Inputs["db_id"])
}

func TestDependencyOnUnappliedStackReadsMocksOfUnitsWithoutOutputsBlock(t *testing.T) {
	t.Parallel()

	const appliedVPCState = `{
  "vpc_id": {"sensitive": false, "type": "string", "value": "vpc-real"},
  "subnet_ids": {"sensitive": false, "type": ["tuple", ["string"]], "value": ["subnet-real"]},
  "undocumented": {"sensitive": false, "type": "string", "value": "real"}
}`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = { db = { db_id = "db-mock" } }
  %s
}

inputs = {
  vpc_id = dependency.stack.outputs.vpc.vpc_id
  db_id  = try(dependency.stack.outputs.db.db_id, "absent")
}
`

	testCases := []struct {
		state          map[string]string
		name           string
		dependencyBody string
		vpcID          string
		dbID           string
	}{
		{name: "a stack without state", vpcID: "vpc-mock", dbID: "db-mock"},
		{
			name:  "a stack with the unit that declares outputs applied",
			state: map[string]string{"stack/.terragrunt-stack/vpc": appliedVPCState},
			vpcID: "vpc-real",
			dbID:  "absent",
		},
		{
			name:           "a stack with the unit that declares outputs applied and a merge of mocks with state",
			state:          map[string]string{"stack/.terragrunt-stack/vpc": appliedVPCState},
			dependencyBody: `mock_outputs_merge_strategy_with_state = "shallow"`,
			vpcID:          "vpc-real",
			dbID:           "db-mock",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := resolveStackDependent(t, &stackDependentRun{
				files: map[string]string{
					"stack/" + config.DefaultStackFile:           stackOfVPCAndDB,
					"stack/.terragrunt-stack/vpc/terragrunt.hcl": outputsBlockConfig,
					"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
					"stack/.terragrunt-stack/db/terragrunt.hcl":  ``,
					"stack/.terragrunt-stack/db/main.tf":         `output "db_id" { value = "db-real" }`,
				},
				state:     tc.state,
				appConfig: strings.Replace(appConfig, "%s", tc.dependencyBody, 1),
				command:   "plan",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.vpcID, cfg.Inputs["vpc_id"])
			assert.Equal(t, tc.dbID, cfg.Inputs["db_id"])
		})
	}
}

func TestDependencyOnUnappliedStackReadsMocksOfExpandedComponents(t *testing.T) {
	t.Parallel()

	const stackConfig = `
unit "vpc" {
  source = "../units/vpc"
  path   = "vpc"
}

unit "aurora" {
  expansion {
    for_each = toset(["web", "api"])
  }

  source = "../units/aurora"
  path   = "aurora/${each.key}"
}

stack "subnets" {
  expansion {
    for_each = toset(["a", "b"])
  }

  source = "../stacks/subnets"
  path   = "subnets/${each.key}"
}
`

	const subnetsStack = `
unit "public" {
  source = "../units/subnet"
  path   = "public"
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = {
    aurora  = { web = { role = "web-custom" }, api = { role = "api-custom" } }
    subnets = { a = { public = { id = "a-mock" } }, b = { public = { id = "b-mock" } } }
  }
}

inputs = {
  vpc_id = dependency.stack.outputs.vpc.vpc_id
  web    = dependency.stack.outputs.aurora.web.role
  api    = dependency.stack.outputs.aurora.api.role
  a      = dependency.stack.outputs.subnets.a.public.id
  b      = dependency.stack.outputs.subnets.b.public.id
}
`

	files := map[string]string{
		"stack/" + config.DefaultStackFile:           stackConfig,
		"stack/.terragrunt-stack/vpc/terragrunt.hcl": outputsBlockConfig,
		"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
	}

	for _, key := range []string{"web", "api"} {
		files["stack/.terragrunt-stack/aurora/"+key+"/terragrunt.hcl"] = ``
		files["stack/.terragrunt-stack/aurora/"+key+"/main.tf"] = `output "role" { value = "real" }`
	}

	for _, key := range []string{"a", "b"} {
		nested := "stack/.terragrunt-stack/subnets/" + key + "/"
		files[nested+config.DefaultStackFile] = subnetsStack
		files[nested+".terragrunt-stack/public/terragrunt.hcl"] = ``
		files[nested+".terragrunt-stack/public/main.tf"] = `output "id" { value = "real" }`
	}

	cfg, err := resolveStackDependent(t, &stackDependentRun{files: files, appConfig: appConfig, command: "plan"})
	require.NoError(t, err)
	assert.Equal(t, "vpc-mock", cfg.Inputs["vpc_id"])
	assert.Equal(t, "web-custom", cfg.Inputs["web"])
	assert.Equal(t, "api-custom", cfg.Inputs["api"])
	assert.Equal(t, "a-mock", cfg.Inputs["a"])
	assert.Equal(t, "b-mock", cfg.Inputs["b"])
}

func TestDependencyOnStackWithStateEqualToItsMockKeepsNoMerge(t *testing.T) {
	t.Parallel()

	const vpcConfig = `
outputs {
  mock_strategy {
    allowed_commands = ["plan"]
  }

  output "ready" {
    mock_value = "yes"
  }
}
`

	const appConfig = `
dependency "stack" {
  config_path = "../stack"

  mock_outputs = { db = { db_id = "db-mock" } }
}

inputs = {
  ready = dependency.stack.outputs.vpc.ready
  db_id = try(dependency.stack.outputs.db.db_id, "absent")
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:           stackOfVPCAndDB,
			"stack/.terragrunt-stack/vpc/terragrunt.hcl": vpcConfig,
			"stack/.terragrunt-stack/vpc/main.tf":        `output "ready" { value = "yes" }`,
			"stack/.terragrunt-stack/db/terragrunt.hcl":  ``,
			"stack/.terragrunt-stack/db/main.tf":         `output "db_id" { value = "db-real" }`,
		},
		state: map[string]string{
			"stack/.terragrunt-stack/vpc": `{"ready": {"sensitive": false, "type": "string", "value": "yes"}}`,
		},
		appConfig: appConfig,
		command:   "plan",
	})
	require.NoError(t, err)
	assert.Equal(t, "yes", cfg.Inputs["ready"])
	assert.Equal(t, "absent", cfg.Inputs["db_id"])
}

func TestDependencyOnStackDeepMergeFillsAbsentAttributes(t *testing.T) {
	t.Parallel()

	const appConfig = `
dependency "stack" {
  config_path = "../stack"
}

inputs = {
  old = dependency.stack.outputs.vpc.cfg.old
  new = dependency.stack.outputs.vpc.cfg.new
}
`

	cfg, err := resolveStackDependent(t, &stackDependentRun{
		files: map[string]string{
			"stack/" + config.DefaultStackFile:           stackOfVPC,
			"stack/.terragrunt-stack/vpc/terragrunt.hcl": deepMergeOutputsConfig,
			"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
		},
		state:     map[string]string{"stack/.terragrunt-stack/vpc": stateWithoutNewAttribute},
		appConfig: appConfig,
		command:   "plan",
	})
	require.NoError(t, err)
	assert.Equal(t, "real", cfg.Inputs["old"])
	assert.Equal(t, "new-mock", cfg.Inputs["new"])
}

func TestDependencyOnStackWithSkippedOutputsReadsEachUnit(t *testing.T) {
	t.Parallel()

	const appConfig = `
dependency "stack" {
  config_path = "../stack"
}

inputs = {
  vpc_id     = dependency.stack.outputs.vpc.vpc_id
  db_id      = dependency.stack.outputs.db.db_id
  vpc_id_set = dependency.stack.outputs.vpc.vpc_id == "vpc-mock"
}
`

	testCases := []struct {
		vpcIDSet  any
		name      string
		vpcConfig string
	}{
		{name: "a stack whose units declare no outputs"},
		{name: "a stack with a unit that declares outputs", vpcConfig: outputsBlockConfig, vpcIDSet: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := resolveStackDependent(t, &stackDependentRun{
				files: map[string]string{
					"stack/" + config.DefaultStackFile:           stackOfVPCAndDB,
					"stack/.terragrunt-stack/vpc/terragrunt.hcl": tc.vpcConfig,
					"stack/.terragrunt-stack/vpc/main.tf":        vpcModule,
					"stack/.terragrunt-stack/db/terragrunt.hcl":  ``,
					"stack/.terragrunt-stack/db/main.tf":         `output "db_id" { value = "db-real" }`,
				},
				appConfig:  appConfig,
				command:    "validate",
				skipOutput: true,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.vpcIDSet, cfg.Inputs["vpc_id_set"])
		})
	}
}

// stackDependentRun is a unit app that reads a stack, with files and state by path from the root of the run.
type stackDependentRun struct {
	files       map[string]string
	state       map[string]string
	appConfig   string
	command     string
	skipOutput  bool
	failOutputs bool
}

// resolveStackDependent resolves the run config of the app unit of run.
func resolveStackDependent(t *testing.T, run *stackDependentRun) (*config.TerragruntConfig, error) {
	t.Helper()

	root := venvtest.Root("/fixture")
	fsys := vfs.NewMemMapFS()
	appConfigPath := filepath.Join(root, "app", config.DefaultTerragruntConfigPath)
	files := map[string]string{appConfigPath: run.appConfig}

	for path, content := range run.files {
		files[filepath.Join(root, filepath.FromSlash(path))] = content
	}

	for path, content := range files {
		require.NoError(t, vfs.WriteFile(fsys, path, []byte(content), 0o644))
	}

	state := make(map[string]string, len(run.state))
	for dir, outputs := range run.state {
		state[filepath.Join(root, filepath.FromSlash(dir))] = outputs
	}

	handler := tofuOutputStub(state)
	if run.failOutputs {
		handler = failingTofuOutputStub()
	}

	v := venv.MemVenv().WithFS(fsys).WithExec(vexec.NewMemExec(handler))
	ctx, pctx := newDependentParsingContext(t, appConfigPath, run.command)
	pctx.SkipOutput = run.skipOutput

	return new(config.Store).ResolveRunConfig(ctx, createLogger(), v, pctx, appConfigPath)
}

// failingTofuOutputStub fails `tofu output` for every unit.
func failingTofuOutputStub() vexec.Handler {
	return func(_ context.Context, inv vexec.Invocation) vexec.Result {
		if len(inv.Args) == 0 || inv.Args[0] != "output" {
			return vexec.Result{}
		}

		return vexec.Result{ExitCode: 1, Stderr: []byte("backend unreachable")}
	}
}
