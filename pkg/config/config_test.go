package config_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/codegen"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend/s3"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/log/format"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestParseTerragruntConfigRemoteStateMinimalConfig(t *testing.T) {
	t.Parallel()

	cfg := `
remote_state {
  backend 	  = "s3"
  config  	  = {}
  encryption  = {}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.Terraform)

	assert.Empty(t, terragruntConfig.IamRole)

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.Empty(t, terragruntConfig.RemoteState.BackendConfig)
		assert.Empty(t, terragruntConfig.RemoteState.Encryption)
	}
}

func TestParseTerragruntConfigRemoteStateAttrMinimalConfig(t *testing.T) {
	t.Parallel()

	cfg := `
remote_state = {
  backend = "s3"
  config  = {}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.Terraform)

	assert.Empty(t, terragruntConfig.IamRole)

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.Empty(t, terragruntConfig.RemoteState.BackendConfig)
	}
}

func TestParseTerragruntConfigRemoteStateAttrStringBoolCoercion(t *testing.T) {
	t.Parallel()

	cfg := `
locals {
  enable_flags = true
}

remote_state = {
  backend = "s3"
  disable_init = local.enable_flags ? "true" : "false"
  disable_dependency_optimization = local.enable_flags ? "false" : "true"
  config = {
    bucket = "my-bucket"
    key = "terraform.tfstate"
    region = "us-east-1"
  }
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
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

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.True(t, terragruntConfig.RemoteState.DisableInit)
		assert.False(t, terragruntConfig.RemoteState.DisableDependencyOptimization)
	}
}

// TestParseTerragruntConfigRemoteStateTernaryUseLockfile reproduces issue #5646:
// when remote_state.config is produced from a local resolved with a ternary operator,
// HCL type unification converts bool values (like use_lockfile) to strings.
// The S3 backend must normalize these back to native bools before codegen.
func TestParseTerragruntConfigRemoteStateTernaryUseLockfile(t *testing.T) {
	t.Parallel()

	cfg := `
locals {
  is_prod = true
  remote_state_config = local.is_prod ? {
    bucket       = "prod-bucket"
    key          = "terraform.tfstate"
    region       = "us-east-1"
    encrypt      = true
    use_lockfile = true
  } : {
    bucket       = "dev-bucket"
    key          = "terraform.tfstate"
    region       = "us-west-2"
    encrypt      = true
    use_lockfile = true
  }
}

remote_state {
  backend = "s3"
  config  = local.remote_state_config
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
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

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.Equal(t, "prod-bucket", terragruntConfig.RemoteState.BackendConfig["bucket"])

		// After parsing, verify S3 backend normalizes string bools in GetTFInitArgs
		s3Backend := s3.NewBackend()
		initArgs := s3Backend.GetTFInitArgs(terragruntConfig.RemoteState.BackendConfig)
		assert.IsType(t, true, initArgs["use_lockfile"])
	}
}

func TestParseTerragruntConfigRemoteStateAttrInvalidStringBool(t *testing.T) {
	t.Parallel()

	cfg := `
remote_state = {
  backend = "s3"
  disable_init = "maybe"
  config = {}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, config.DefaultTerragruntConfigPath, cfg)
	require.Error(t, err)
}

func TestParseTerragruntConfigGenerateAttrStringBoolCoercion(t *testing.T) {
	t.Parallel()

	cfg := `
locals {
  enable_flags = true
}

generate = {
  provider = {
    path = "provider.tf"
    if_exists = "overwrite"
    contents = "provider \"aws\" {}"
    disable_signature = local.enable_flags ? "true" : "false"
    disable = local.enable_flags ? "false" : "true"
  }
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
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

	providerGenerateConfig, ok := terragruntConfig.GenerateConfigs["provider"]
	require.True(t, ok)
	assert.True(t, providerGenerateConfig.DisableSignature)
	assert.False(t, providerGenerateConfig.Disable)
}

func TestParseTerragruntConfigGenerateAttrInvalidStringBool(t *testing.T) {
	t.Parallel()

	cfg := `
generate = {
  provider = {
    path = "provider.tf"
    if_exists = "overwrite"
    contents = "provider \"aws\" {}"
    disable_signature = "maybe"
  }
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, config.DefaultTerragruntConfigPath, cfg)
	require.Error(t, err)
}

func TestParseTerragruntConfigGenerateBlockInvalidIfDisabled(t *testing.T) {
	t.Parallel()

	cfg := `
generate "example" {
  path        = "example.tf"
  if_exists   = "overwrite"
  if_disabled = "invalid"
  contents    = ""
}
`

	l := createLogger()

	v := venvtest.NewOSWithEmptyEnv()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, config.DefaultTerragruntConfigPath, cfg)
	require.Error(t, err)

	var target codegen.UnknownGenerateIfDisabledVal
	require.ErrorAs(t, err, &target)
	assert.Contains(t, err.Error(), `generate block "example"`)
	assert.Contains(t, err.Error(), "invalid is not a valid value for generate if_disabled")
}

func TestParseTerragruntConfigGenerateBlockInvalidIfDisabledWithInclude(t *testing.T) {
	t.Parallel()

	// Regression test for https://github.com/gruntwork-io/terragrunt/issues/6717
	tmpDir := t.TempDir()

	rootCfg := ``
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "root.hcl"), []byte(rootCfg), 0644))

	childCfg := `
include "root" {
  path   = "` + filepath.ToSlash(filepath.Join(tmpDir, "root.hcl")) + `"
  expose = true
}

generate "example" {
  path        = "example.tf"
  if_exists   = "overwrite"
  if_disabled = "invalid"
  contents    = ""
}
`
	childPath := filepath.Join(tmpDir, config.DefaultTerragruntConfigPath)
	require.NoError(t, os.WriteFile(childPath, []byte(childCfg), 0644))

	l := createLogger()

	v := venvtest.NewOSWithEmptyEnv()
	ctx, pctx := newTestParsingContext(t, childPath)
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, childPath, childCfg)
	require.Error(t, err)

	var target codegen.UnknownGenerateIfDisabledVal
	require.ErrorAs(t, err, &target)
	assert.Contains(t, err.Error(), `generate block "example"`)
	assert.Contains(t, err.Error(), "invalid is not a valid value for generate if_disabled")
}

func TestParseTerragruntConfigGenerateAttrInvalidIfDisabled(t *testing.T) {
	t.Parallel()

	cfg := `
generate = {
  example = {
    path        = "example.tf"
    if_exists   = "overwrite"
    if_disabled = "true"
    contents    = ""
  }
}
`

	l := createLogger()

	v := venvtest.NewOSWithEmptyEnv()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, config.DefaultTerragruntConfigPath, cfg)
	require.Error(t, err)

	var target codegen.UnknownGenerateIfDisabledVal
	require.ErrorAs(t, err, &target)
	assert.Contains(t, err.Error(), `generate block "example"`)
	assert.Contains(t, err.Error(), "true is not a valid value for generate if_disabled")
}

func TestParseTerragruntJsonConfigRemoteStateMinimalConfig(t *testing.T) {
	t.Parallel()

	cfg := `
{
	"remote_state": {
		"backend": "s3",
		"config": {}
	}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntJSONConfigPath,
		cfg,
	)
	require.NoError(t, err)

	assert.Nil(t, terragruntConfig.Terraform)
	assert.Empty(t, terragruntConfig.IamRole)

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.Empty(t, terragruntConfig.RemoteState.BackendConfig)
	}
}

func TestParseTerragruntHclConfigRemoteStateMissingBackend(t *testing.T) {
	t.Parallel()

	cfg := `
remote_state {}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, config.DefaultTerragruntConfigPath, cfg)
	require.Error(t, err)
	assert.Contains(
		t,
		err.Error(),
		"Missing required argument; The argument \"backend\" is required",
	)
}

func TestParseTerragruntHclConfigRemoteStateFullConfig(t *testing.T) {
	t.Parallel()

	cfg := `
remote_state {
	backend = "s3"
	config = {
  		encrypt = true
  		bucket = "my-bucket"
  		key = "terraform.tfstate"
  		region = "us-east-1"
	}
	encryption = {
		key_provider = "pbkdf2"
		passphrase = "correct-horse-battery-staple"
	}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.Terraform)
	assert.Empty(t, terragruntConfig.IamRole)

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.NotEmpty(t, terragruntConfig.RemoteState.BackendConfig)
		assert.Equal(t, true, terragruntConfig.RemoteState.BackendConfig["encrypt"])
		assert.Equal(t, "my-bucket", terragruntConfig.RemoteState.BackendConfig["bucket"])
		assert.Equal(t, "terraform.tfstate", terragruntConfig.RemoteState.BackendConfig["key"])
		assert.Equal(t, "us-east-1", terragruntConfig.RemoteState.BackendConfig["region"])
		assert.Equal(t, "pbkdf2", terragruntConfig.RemoteState.Encryption["key_provider"])
		assert.Equal(
			t,
			"correct-horse-battery-staple",
			terragruntConfig.RemoteState.Encryption["passphrase"],
		)
	}
}

func TestParseTerragruntJsonConfigRemoteStateFullConfig(t *testing.T) {
	t.Parallel()

	cfg := `
{
	"remote_state":{
		"backend":"s3",
		"config":{
			"encrypt": true,
			"bucket": "my-bucket",
			"key": "terraform.tfstate",
			"region":"us-east-1"
		},
		"encryption":{
			"key_provider": "pbkdf2",
			"passphrase": "correct-horse-battery-staple"
		}
	}
}
`
	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntJSONConfigPath,
		cfg,
	)
	require.NoError(t, err)

	assert.Nil(t, terragruntConfig.Terraform)
	assert.Empty(t, terragruntConfig.IamRole)

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.NotEmpty(t, terragruntConfig.RemoteState.BackendConfig)
		assert.Equal(t, true, terragruntConfig.RemoteState.BackendConfig["encrypt"])
		assert.Equal(t, "my-bucket", terragruntConfig.RemoteState.BackendConfig["bucket"])
		assert.Equal(t, "terraform.tfstate", terragruntConfig.RemoteState.BackendConfig["key"])
		assert.Equal(t, "us-east-1", terragruntConfig.RemoteState.BackendConfig["region"])
		assert.Equal(t, "pbkdf2", terragruntConfig.RemoteState.Encryption["key_provider"])
		assert.Equal(
			t,
			"correct-horse-battery-staple",
			terragruntConfig.RemoteState.Encryption["passphrase"],
		)
	}
}

func TestParseTerragruntHclConfigRetryConfiguration(t *testing.T) {
	t.Parallel()

	// All three legacy retry attributes should be rejected
	cfg := `
retryable_errors = [".*Error.*"]
`
	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, config.DefaultTerragruntConfigPath, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "retryable_errors")
	assert.Contains(t, err.Error(), "Unsupported argument")
}

func TestParseTerragruntJsonConfigRetryConfiguration(t *testing.T) {
	t.Parallel()

	cfg := `
{
	"retryable_errors": [".*Error.*"]
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, config.DefaultTerragruntJSONConfigPath, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "retryable_errors")
	// JSON config gives a slightly different error message
	assert.True(
		t,
		strings.Contains(err.Error(), "Unsupported argument") ||
			strings.Contains(err.Error(), "No argument or block type"),
	)
}

func TestParseIamRole(t *testing.T) {
	t.Parallel()

	cfg := `iam_role = "terragrunt-iam-role"`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Terraform)
	assert.Nil(t, terragruntConfig.Dependencies)

	assert.Equal(t, "terragrunt-iam-role", terragruntConfig.IamRole)
}

func TestParseIamAssumeRoleDuration(t *testing.T) {
	t.Parallel()

	cfg := `iam_assume_role_duration = 36000`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Terraform)
	assert.Nil(t, terragruntConfig.Dependencies)

	assert.Equal(t, int64(36000), *terragruntConfig.IamAssumeRoleDuration)
}

func TestParseIamAssumeRoleSessionName(t *testing.T) {
	t.Parallel()

	cfg := `iam_assume_role_session_name = "terragrunt-iam-assume-role-session-name"`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Terraform)
	assert.Nil(t, terragruntConfig.Dependencies)

	assert.Equal(
		t,
		"terragrunt-iam-assume-role-session-name",
		terragruntConfig.IamAssumeRoleSessionName,
	)
}

func TestParseIamWebIdentity(t *testing.T) {
	t.Parallel()

	token := "test-token"

	cfg := fmt.Sprintf(`iam_web_identity_token = "%s"`, token)

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Terraform)
	assert.Nil(t, terragruntConfig.Dependencies)
	assert.Empty(t, terragruntConfig.IamRole)
	assert.Equal(t, token, terragruntConfig.IamWebIdentityToken)
}

func TestParseTerragruntConfigDependenciesOnePath(t *testing.T) {
	t.Parallel()

	cfg := `
dependencies {
	paths = ["../../test/fixtures/parent-folders/multiple-terragrunt-in-parents"]
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Terraform)

	assert.Empty(t, terragruntConfig.IamRole)

	if assert.NotNil(t, terragruntConfig.Dependencies) {
		assert.Equal(
			t,
			[]string{"../../test/fixtures/parent-folders/multiple-terragrunt-in-parents"},
			terragruntConfig.Dependencies.Paths,
		)
	}
}

func TestParseTerragruntConfigDependenciesMultiplePaths(t *testing.T) {
	t.Parallel()

	cfg := `
dependencies {
	paths = ["../../test/fixtures/terragrunt", "../../test/fixtures/dirs", "../../test/fixtures/inputs"]
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Terraform)
	assert.Empty(t, terragruntConfig.IamRole)

	if assert.NotNil(t, terragruntConfig.Dependencies) {
		assert.Equal(
			t,
			[]string{
				"../../test/fixtures/terragrunt",
				"../../test/fixtures/dirs",
				"../../test/fixtures/inputs",
			},
			terragruntConfig.Dependencies.Paths,
		)
	}
}

func TestParseTerragruntConfigRemoteStateDynamoDbTerraformConfigAndDependenciesFullConfig(
	t *testing.T,
) {
	t.Parallel()

	cfg := `
terraform {
	source = "foo"
}

remote_state {
	backend = "s3"
	config = {
		encrypt = true
		bucket = "my-bucket"
		key = "terraform.tfstate"
		region = "us-east-1"
	}
}

dependencies {
	paths = ["../../test/fixtures/terragrunt", "../../test/fixtures/dirs", "../../test/fixtures/inputs"]
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.NotNil(t, terragruntConfig.Terraform)
	assert.NotNil(t, terragruntConfig.Terraform.Source)
	assert.Equal(t, "foo", *terragruntConfig.Terraform.Source)
	assert.Empty(t, terragruntConfig.IamRole)

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.NotEmpty(t, terragruntConfig.RemoteState.BackendConfig)
		assert.Equal(t, true, terragruntConfig.RemoteState.BackendConfig["encrypt"])
		assert.Equal(t, "my-bucket", terragruntConfig.RemoteState.BackendConfig["bucket"])
		assert.Equal(t, "terraform.tfstate", terragruntConfig.RemoteState.BackendConfig["key"])
		assert.Equal(t, "us-east-1", terragruntConfig.RemoteState.BackendConfig["region"])
	}

	if assert.NotNil(t, terragruntConfig.Dependencies) {
		assert.Equal(
			t,
			[]string{
				"../../test/fixtures/terragrunt",
				"../../test/fixtures/dirs",
				"../../test/fixtures/inputs",
			},
			terragruntConfig.Dependencies.Paths,
		)
	}
}

func TestParseTerragruntJsonConfigRemoteStateDynamoDbTerraformConfigAndDependenciesFullConfig(
	t *testing.T,
) {
	t.Parallel()

	cfg := `
{
	"terraform": {
		"source": "foo"
	},
	"remote_state": {
		"backend": "s3",
		"config": {
			"encrypt": true,
			"bucket": "my-bucket",
			"key": "terraform.tfstate",
			"region": "us-east-1"
		}
	},
	"dependencies":{
		"paths": ["../../test/fixtures/terragrunt", "../../test/fixtures/dirs", "../../test/fixtures/inputs"]
	}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntJSONConfigPath,
		cfg,
	)
	require.NoError(t, err)

	assert.NotNil(t, terragruntConfig.Terraform)
	assert.NotNil(t, terragruntConfig.Terraform.Source)
	assert.Equal(t, "foo", *terragruntConfig.Terraform.Source)
	assert.Empty(t, terragruntConfig.IamRole)

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.NotEmpty(t, terragruntConfig.RemoteState.BackendConfig)
		assert.Equal(t, true, terragruntConfig.RemoteState.BackendConfig["encrypt"])
		assert.Equal(t, "my-bucket", terragruntConfig.RemoteState.BackendConfig["bucket"])
		assert.Equal(t, "terraform.tfstate", terragruntConfig.RemoteState.BackendConfig["key"])
		assert.Equal(t, "us-east-1", terragruntConfig.RemoteState.BackendConfig["region"])
	}

	if assert.NotNil(t, terragruntConfig.Dependencies) {
		assert.Equal(
			t,
			[]string{
				"../../test/fixtures/terragrunt",
				"../../test/fixtures/dirs",
				"../../test/fixtures/inputs",
			},
			terragruntConfig.Dependencies.Paths,
		)
	}
}

func TestParseTerragruntConfigInclude(t *testing.T) {
	t.Parallel()

	cfg :=
		fmt.Sprintf(`
include {
	path = "../../../%s"
}
`, "root.hcl")

	cfgPath, err := filepath.Abs(
		filepath.Join(
			"../..",
			"test",
			"fixtures",
			"parent-folders",
			"terragrunt-in-root",
			"child",
			"sub-child",
			"sub-sub-child",
			config.DefaultTerragruntConfigPath,
		),
	)
	require.NoError(t, err)

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, cfgPath)

	terragruntConfig, parseErr := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, cfgPath, cfg)
	if assert.NoError(t, parseErr, "Unexpected error: %v", parseErr) {
		assert.Nil(t, terragruntConfig.Terraform)

		if assert.NotNil(t, terragruntConfig.RemoteState) {
			assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
			assert.NotEmpty(t, terragruntConfig.RemoteState.BackendConfig)
			assert.Equal(t, true, terragruntConfig.RemoteState.BackendConfig["encrypt"])
			assert.Equal(t, "my-bucket", terragruntConfig.RemoteState.BackendConfig["bucket"])
			assert.Equal(
				t,
				"child/sub-child/sub-sub-child/terraform.tfstate",
				slashPath(t, terragruntConfig.RemoteState.BackendConfig["key"]),
			)
			assert.Equal(t, "us-east-1", terragruntConfig.RemoteState.BackendConfig["region"])
		}
	}
}

func TestParseTerragruntConfigIncludeNoDotTerragruntCache(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		fixture string
	}{
		{
			// root.hcl sets the attribute; the unit has its own terraform block without it.
			name:    "set in the included root",
			fixture: "local-include-no-dot-terragrunt-cache",
		},
		{
			// root.hcl has a terraform block without the attribute; the unit sets it.
			name:    "set in the unit",
			fixture: "local-include-no-dot-terragrunt-cache-child",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfgPath, err := filepath.Abs(
				filepath.Join("../..", "test", "fixtures", "download", tc.fixture, "unit", config.DefaultTerragruntConfigPath),
			)
			require.NoError(t, err)

			l := createLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, cfgPath)

			s := new(config.Store)

			terragruntConfig, err := s.ResolveRunConfig(ctx, l, v, pctx, cfgPath)
			require.NoError(t, err)
			require.NotNil(t, terragruntConfig.Terraform)

			// Both sides of the include keep their attributes after the merge.
			require.NotNil(t, terragruntConfig.Terraform.NoDotTerragruntCache)
			assert.True(t, *terragruntConfig.Terraform.NoDotTerragruntCache)
			require.NotNil(t, terragruntConfig.Terraform.CopyTerraformLockFile)
			assert.True(t, *terragruntConfig.Terraform.CopyTerraformLockFile)
		})
	}
}

func TestParseTerragruntConfigIncludeWithFindInParentFolders(t *testing.T) {
	t.Parallel()

	cfg := `
include {
	path = find_in_parent_folders("root.hcl")
}
`

	cfgPath, err := filepath.Abs(
		filepath.Join(
			"../..",
			"test",
			"fixtures",
			"parent-folders",
			"terragrunt-in-root",
			"child",
			"sub-child",
			"sub-sub-child",
			config.DefaultTerragruntConfigPath,
		),
	)
	require.NoError(t, err)

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, cfgPath)

	terragruntConfig, parseErr := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, cfgPath, cfg)
	if assert.NoError(t, parseErr, "Unexpected error: %v", parseErr) {
		assert.Nil(t, terragruntConfig.Terraform)

		if assert.NotNil(t, terragruntConfig.RemoteState) {
			assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
			assert.NotEmpty(t, terragruntConfig.RemoteState.BackendConfig)
			assert.Equal(t, true, terragruntConfig.RemoteState.BackendConfig["encrypt"])
			assert.Equal(t, "my-bucket", terragruntConfig.RemoteState.BackendConfig["bucket"])
			assert.Equal(
				t,
				"child/sub-child/sub-sub-child/terraform.tfstate",
				slashPath(t, terragruntConfig.RemoteState.BackendConfig["key"]),
			)
			assert.Equal(t, "us-east-1", terragruntConfig.RemoteState.BackendConfig["region"])
		}
	}
}

func TestParseTerragruntConfigIncludeOverrideRemote(t *testing.T) {
	t.Parallel()

	cfg :=
		fmt.Sprintf(`
include {
	path = "../../../%s"
}

# Configure Terragrunt to automatically store tfstate files in an S3 bucket
remote_state {
	backend = "s3"
	config = {
		encrypt = false
		bucket = "override"
		key = "override"
		region = "override"
	}
}
`, "root.hcl")

	cfgPath, err := filepath.Abs(
		filepath.Join(
			"../..",
			"test",
			"fixtures",
			"parent-folders",
			"terragrunt-in-root",
			"child",
			"sub-child",
			"sub-sub-child",
			config.DefaultTerragruntConfigPath,
		),
	)
	require.NoError(t, err)

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, cfgPath)

	terragruntConfig, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, cfgPath, cfg)
	if assert.NoError(t, err, "Unexpected error: %v", err) {
		assert.Nil(t, terragruntConfig.Terraform)

		if assert.NotNil(t, terragruntConfig.RemoteState) {
			assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
			assert.NotEmpty(t, terragruntConfig.RemoteState.BackendConfig)
			assert.Equal(t, false, terragruntConfig.RemoteState.BackendConfig["encrypt"])
			assert.Equal(t, "override", terragruntConfig.RemoteState.BackendConfig["bucket"])
			assert.Equal(t, "override", terragruntConfig.RemoteState.BackendConfig["key"])
			assert.Equal(t, "override", terragruntConfig.RemoteState.BackendConfig["region"])
		}
	}
}

func TestParseTerragruntConfigIncludeOverrideAll(t *testing.T) {
	t.Parallel()

	cfg :=
		fmt.Sprintf(`
include {
	path = "../../../%s"
}

terraform {
	source = "foo"
}

# Configure Terragrunt to automatically store tfstate files in an S3 bucket
remote_state {
	backend = "s3"
	config = {
		encrypt = false
		bucket = "override"
		key = "override"
		region = "override"
	}
}

dependencies {
	paths = ["override"]
}
`, "root.hcl")

	configPath := "../../test/fixtures/parent-folders/terragrunt-in-root/child/sub-child/sub-sub-child/" + config.DefaultTerragruntConfigPath

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, configPath)
	terragruntConfig, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, configPath, cfg)
	require.NoError(t, err, "Unexpected error: %v", err)

	assert.NotNil(t, terragruntConfig.Terraform)
	assert.NotNil(t, terragruntConfig.Terraform.Source)
	assert.Equal(t, "foo", *terragruntConfig.Terraform.Source)

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.NotEmpty(t, terragruntConfig.RemoteState.BackendConfig)
		assert.Equal(t, false, terragruntConfig.RemoteState.BackendConfig["encrypt"])
		assert.Equal(t, "override", terragruntConfig.RemoteState.BackendConfig["bucket"])
		assert.Equal(t, "override", terragruntConfig.RemoteState.BackendConfig["key"])
		assert.Equal(t, "override", terragruntConfig.RemoteState.BackendConfig["region"])
	}

	assert.Equal(t, []string{"override"}, terragruntConfig.Dependencies.Paths)
}

func TestParseTerragruntJsonConfigIncludeOverrideAll(t *testing.T) {
	t.Parallel()

	cfg :=
		fmt.Sprintf(`
{
	"include":{
		"path": "../../../%s"
	},
	"terraform":{
		"source": "foo"
	},
	"remote_state":{
		"backend": "s3",
		"config":{
			"encrypt": false,
			"bucket": "override",
			"key": "override",
			"region": "override"
		}
	},
	"dependencies":{
		"paths": ["override"]
	}
}
`, "root.hcl")

	cfgPath := "../../test/fixtures/parent-folders/terragrunt-in-root/child/sub-child/sub-sub-child/" + config.DefaultTerragruntJSONConfigPath

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, cfgPath)
	terragruntConfig, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, cfgPath, cfg)
	require.NoError(t, err, "Unexpected error: %v", err)

	assert.NotNil(t, terragruntConfig.Terraform)
	assert.NotNil(t, terragruntConfig.Terraform.Source)
	assert.Equal(t, "foo", *terragruntConfig.Terraform.Source)

	if assert.NotNil(t, terragruntConfig.RemoteState) {
		assert.Equal(t, "s3", terragruntConfig.RemoteState.BackendName)
		assert.NotEmpty(t, terragruntConfig.RemoteState.BackendConfig)
		assert.Equal(t, false, terragruntConfig.RemoteState.BackendConfig["encrypt"])
		assert.Equal(t, "override", terragruntConfig.RemoteState.BackendConfig["bucket"])
		assert.Equal(t, "override", terragruntConfig.RemoteState.BackendConfig["key"])
		assert.Equal(t, "override", terragruntConfig.RemoteState.BackendConfig["region"])
	}

	assert.Equal(t, []string{"override"}, terragruntConfig.Dependencies.Paths)
}

func TestParseTerragruntConfigTwoLevels(t *testing.T) {
	t.Parallel()

	configPathRel := "../../test/fixtures/parent-folders/multiple-terragrunt-in-parents/child/sub-child/" + config.RecommendedParentConfigName
	configPath := absPath(t, configPathRel)

	cfg, err := vfs.ReadFileAsString(venvtest.NewOSOverlayFS(), configPathRel)
	require.NoError(t, err)

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, configPath)

	_, actualErr := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, configPath, cfg)

	errStr := actualErr.Error()

	expectedErrPath := absPath(
		t,
		"../../test/fixtures/parent-folders/multiple-terragrunt-in-parents/child/"+config.RecommendedParentConfigName,
	)
	expectedErrStr := fmt.Sprintf(
		"%s includes %s, which itself includes %s. Only one level of includes is allowed.",
		configPath,
		expectedErrPath,
		expectedErrPath,
	)

	assert.Contains(t, errStr, expectedErrStr)
}

func TestParseTerragruntConfigThreeLevels(t *testing.T) {
	t.Parallel()

	configPathRel := "../../test/fixtures/parent-folders/multiple-terragrunt-in-parents/child/sub-child/sub-sub-child/" + config.DefaultTerragruntConfigPath
	configPath := absPath(t, configPathRel)

	cfg, err := vfs.ReadFileAsString(venvtest.NewOSOverlayFS(), configPathRel)
	require.NoError(t, err)

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, configPath)

	_, actualErr := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, configPath, cfg)

	errStr := actualErr.Error()

	// Build expected error string
	expectedErrPath1 := absPath(
		t,
		"../../test/fixtures/parent-folders/multiple-terragrunt-in-parents/child/sub-child/"+config.RecommendedParentConfigName,
	)
	expectedErrPath2 := absPath(
		t,
		"../../test/fixtures/parent-folders/multiple-terragrunt-in-parents/child/sub-child/"+config.RecommendedParentConfigName,
	)
	expectedErrStr := fmt.Sprintf(
		"%s includes %s, which itself includes %s. Only one level of includes is allowed.",
		configPath,
		expectedErrPath1,
		expectedErrPath2,
	)

	assert.Contains(t, errStr, expectedErrStr)
}

func TestParseTerragruntConfigEmptyConfig(t *testing.T) {
	t.Parallel()

	cfg := ``

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.Terraform)
	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Dependencies)
	assert.Nil(t, terragruntConfig.PreventDestroy)
	assert.Empty(t, terragruntConfig.IamRole)
	assert.Empty(t, terragruntConfig.IamWebIdentityToken)
}

func TestParseTerragruntConfigEmptyConfigOldConfig(t *testing.T) {
	t.Parallel()

	cfgString := ``

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	cfg, err := resolveRunConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntConfigPath,
		cfgString,
	)
	require.NoError(t, err)

	assert.Nil(t, cfg.RemoteState)
}

func TestParseTerragruntConfigTerraformNoSource(t *testing.T) {
	t.Parallel()

	cfg := `
terraform {}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Dependencies)

	assert.NotNil(t, terragruntConfig.Terraform)
	assert.Nil(t, terragruntConfig.Terraform.Source)
}

func TestParseTerragruntConfigTerraformWithSource(t *testing.T) {
	t.Parallel()

	cfg := `
terraform {
	source = "foo"
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Dependencies)

	assert.NotNil(t, terragruntConfig.Terraform)
	assert.NotNil(t, terragruntConfig.Terraform.Source)
	assert.Equal(t, "foo", *terragruntConfig.Terraform.Source)
}

func TestParseTerragruntConfigTerraformWithExtraArguments(t *testing.T) {
	t.Parallel()

	cfg := `
terraform {
	extra_arguments "secrets" {
		arguments = [
			"-var-file=terraform.tfvars",
			"-var-file=terraform-secret.tfvars"
		]
		commands = get_terraform_commands_that_need_vars()
		env_vars = {
			TEST_VAR = "value"
		}
	}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Dependencies)

	if assert.NotNil(t, terragruntConfig.Terraform) {
		assert.Equal(t, "secrets", terragruntConfig.Terraform.ExtraArgs[0].Name)
		assert.Equal(t,
			&[]string{
				"-var-file=terraform.tfvars",
				"-var-file=terraform-secret.tfvars",
			},
			terragruntConfig.Terraform.ExtraArgs[0].Arguments)
		assert.Equal(t,
			config.TerraformCommandsNeedVars,
			terragruntConfig.Terraform.ExtraArgs[0].Commands)

		assert.Equal(t,
			&map[string]string{"TEST_VAR": "value"},
			terragruntConfig.Terraform.ExtraArgs[0].EnvVars)
	}
}

func TestParseTerragruntConfigTerraformWithMultipleExtraArguments(t *testing.T) {
	t.Parallel()

	cfg := `
terraform {
	extra_arguments "json_output" {
		arguments = ["-json"]
		commands = ["output"]
	}

	extra_arguments "fmt_diff" {
		arguments = ["-diff=true"]
		commands = ["fmt"]
	}

	extra_arguments "required_tfvars" {
		required_var_files = [
			"file1.tfvars",
			"file2.tfvars"
		]
		commands = get_terraform_commands_that_need_vars()
	}

	extra_arguments "optional_tfvars" {
		optional_var_files = [
			"opt1.tfvars",
			"opt2.tfvars"
		]
		commands = get_terraform_commands_that_need_vars()
	}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Dependencies)

	if assert.NotNil(t, terragruntConfig.Terraform) {
		assert.Equal(t, "json_output", terragruntConfig.Terraform.ExtraArgs[0].Name)
		assert.Equal(t, &[]string{"-json"}, terragruntConfig.Terraform.ExtraArgs[0].Arguments)
		assert.Equal(t, []string{"output"}, terragruntConfig.Terraform.ExtraArgs[0].Commands)
		assert.Equal(t, "fmt_diff", terragruntConfig.Terraform.ExtraArgs[1].Name)
		assert.Equal(t, &[]string{"-diff=true"}, terragruntConfig.Terraform.ExtraArgs[1].Arguments)
		assert.Equal(t, []string{"fmt"}, terragruntConfig.Terraform.ExtraArgs[1].Commands)
		assert.Equal(t, "required_tfvars", terragruntConfig.Terraform.ExtraArgs[2].Name)
		assert.Equal(
			t,
			&[]string{"file1.tfvars", "file2.tfvars"},
			terragruntConfig.Terraform.ExtraArgs[2].RequiredVarFiles,
		)
		assert.Equal(
			t,
			config.TerraformCommandsNeedVars,
			terragruntConfig.Terraform.ExtraArgs[2].Commands,
		)
		assert.Equal(t, "optional_tfvars", terragruntConfig.Terraform.ExtraArgs[3].Name)
		assert.Equal(
			t,
			&[]string{"opt1.tfvars", "opt2.tfvars"},
			terragruntConfig.Terraform.ExtraArgs[3].OptionalVarFiles,
		)
		assert.Equal(
			t,
			config.TerraformCommandsNeedVars,
			terragruntConfig.Terraform.ExtraArgs[3].Commands,
		)
	}
}

func TestParseTerragruntJsonConfigTerraformWithMultipleExtraArguments(t *testing.T) {
	t.Parallel()

	cfg := `
{
	"terraform":{
		"extra_arguments":{
			"json_output":{
				"arguments": ["-json"],
				"commands": ["output"]
			},
			"fmt_diff":{
				"arguments": ["-diff=true"],
				"commands": ["fmt"]
			},
			"required_tfvars":{
				"required_var_files":[
					"file1.tfvars",
					"file2.tfvars"
				],
				"commands": "${get_terraform_commands_that_need_vars()}"
			},
			"optional_tfvars":{
				"optional_var_files":[
					"opt1.tfvars",
					"opt2.tfvars"
				],
				"commands": "${get_terraform_commands_that_need_vars()}"
			}
		}
	}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntJSONConfigPath,
		cfg,
	)
	require.NoError(t, err)

	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Dependencies)

	if assert.NotNil(t, terragruntConfig.Terraform) {
		assert.Equal(t, "json_output", terragruntConfig.Terraform.ExtraArgs[0].Name)
		assert.Equal(t, &[]string{"-json"}, terragruntConfig.Terraform.ExtraArgs[0].Arguments)
		assert.Equal(t, []string{"output"}, terragruntConfig.Terraform.ExtraArgs[0].Commands)
		assert.Equal(t, "fmt_diff", terragruntConfig.Terraform.ExtraArgs[1].Name)
		assert.Equal(t, &[]string{"-diff=true"}, terragruntConfig.Terraform.ExtraArgs[1].Arguments)
		assert.Equal(t, []string{"fmt"}, terragruntConfig.Terraform.ExtraArgs[1].Commands)
		assert.Equal(t, "required_tfvars", terragruntConfig.Terraform.ExtraArgs[2].Name)
		assert.Equal(
			t,
			&[]string{"file1.tfvars", "file2.tfvars"},
			terragruntConfig.Terraform.ExtraArgs[2].RequiredVarFiles,
		)
		assert.Equal(
			t,
			config.TerraformCommandsNeedVars,
			terragruntConfig.Terraform.ExtraArgs[2].Commands,
		)
		assert.Equal(t, "optional_tfvars", terragruntConfig.Terraform.ExtraArgs[3].Name)
		assert.Equal(
			t,
			&[]string{"opt1.tfvars", "opt2.tfvars"},
			terragruntConfig.Terraform.ExtraArgs[3].OptionalVarFiles,
		)
		assert.Equal(
			t,
			config.TerraformCommandsNeedVars,
			terragruntConfig.Terraform.ExtraArgs[3].Commands,
		)
	}
}

// toSlashAll returns paths in slash form, so a fixture list written with forward
// slashes compares equal to the OS-native paths the finder returns.
func toSlashAll(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		out = append(out, filepath.ToSlash(path))
	}

	return out
}

// slashPath returns a string-typed config value in slash form.
func slashPath(t *testing.T, value any) string {
	t.Helper()

	path, ok := value.(string)
	require.True(t, ok, "expected a string, got %T", value)

	return filepath.ToSlash(path)
}

func testDownloadDir(tb testing.TB, configPath string) string {
	tb.Helper()

	_, downloadDir := util.DefaultWorkingAndDownloadDirs(configPath)

	return downloadDir
}

func TestFindConfigFilesInPathNone(t *testing.T) {
	t.Parallel()

	expected := []string{}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		"../../test/fixtures/config-files/none",
		experiment.NewExperiments(),
		"test",
		map[string]string{},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.Equal(t, expected, actual)
}

func TestFindConfigFilesInPathOneConfig(t *testing.T) {
	t.Parallel()

	expected := []string{"../../test/fixtures/config-files/one-config/subdir/terragrunt.hcl"}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		"../../test/fixtures/config-files/one-config",
		experiment.NewExperiments(),
		"test",
		map[string]string{},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.Equal(t, expected, toSlashAll(actual))
}

func TestFindConfigFilesInPathOneJsonConfig(t *testing.T) {
	t.Parallel()

	expected := []string{
		"../../test/fixtures/config-files/one-json-config/subdir/terragrunt.hcl.json",
	}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		"../../test/fixtures/config-files/one-json-config",
		experiment.NewExperiments(),
		"test",
		map[string]string{},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.Equal(t, expected, toSlashAll(actual))
}

func TestFindConfigFilesInPathMultipleConfigs(t *testing.T) {
	t.Parallel()

	expected := []string{
		"../../test/fixtures/config-files/multiple-configs/terragrunt.hcl",
		"../../test/fixtures/config-files/multiple-configs/subdir-2/subdir/terragrunt.hcl",
		"../../test/fixtures/config-files/multiple-configs/subdir-3/terragrunt.hcl",
	}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		"../../test/fixtures/config-files/multiple-configs",
		experiment.NewExperiments(),
		"test",
		map[string]string{},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.ElementsMatch(t, expected, toSlashAll(actual))
}

func TestFindConfigFilesInPathMultipleJsonConfigs(t *testing.T) {
	t.Parallel()

	expected := []string{
		"../../test/fixtures/config-files/multiple-json-configs/terragrunt.hcl.json",
		"../../test/fixtures/config-files/multiple-json-configs/subdir-2/subdir/terragrunt.hcl.json",
		"../../test/fixtures/config-files/multiple-json-configs/subdir-3/terragrunt.hcl.json",
	}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		"../../test/fixtures/config-files/multiple-json-configs",
		experiment.NewExperiments(),
		"test",
		map[string]string{},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.ElementsMatch(t, expected, toSlashAll(actual))
}

func TestFindConfigFilesInPathMultipleMixedConfigs(t *testing.T) {
	t.Parallel()

	expected := []string{
		"../../test/fixtures/config-files/multiple-mixed-configs/terragrunt.hcl.json",
		"../../test/fixtures/config-files/multiple-mixed-configs/subdir-2/subdir/terragrunt.hcl",
		"../../test/fixtures/config-files/multiple-mixed-configs/subdir-3/terragrunt.hcl.json",
	}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		"../../test/fixtures/config-files/multiple-mixed-configs",
		experiment.NewExperiments(),
		"test",
		map[string]string{},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.ElementsMatch(t, expected, toSlashAll(actual))
}

func TestFindConfigFilesIgnoresTerragruntCache(t *testing.T) {
	t.Parallel()

	expected := []string{
		"../../test/fixtures/config-files/ignore-cached-config/terragrunt.hcl",
	}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		"../../test/fixtures/config-files/ignore-cached-config",
		experiment.NewExperiments(),
		"test",
		map[string]string{},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.Equal(t, expected, toSlashAll(actual))
}

func TestFindConfigFilesIgnoresTerraformDataDir(t *testing.T) {
	t.Parallel()

	workingDir := copyIgnoreTerraformDataDirFixture(t)

	expected := []string{
		filepath.Join(workingDir, ".tf_data", "modules", "mod", "terragrunt.hcl"),
		filepath.Join(workingDir, "subdir", "terragrunt.hcl"),
		filepath.Join(workingDir, "subdir", ".tf_data", "modules", "mod", "terragrunt.hcl"),
	}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		workingDir,
		experiment.NewExperiments(),
		"test",
		map[string]string{},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.ElementsMatch(t, expected, actual)
}

func TestFindConfigFilesIgnoresTerraformDataDirEnv(t *testing.T) {
	t.Parallel()

	workingDir := copyIgnoreTerraformDataDirFixture(t)

	expected := []string{
		filepath.Join(workingDir, "subdir", "terragrunt.hcl"),
		filepath.Join(workingDir, "subdir", ".terraform", "modules", "mod", "terragrunt.hcl"),
	}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		workingDir,
		experiment.NewExperiments(),
		"test",
		map[string]string{"TF_DATA_DIR": ".tf_data"},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.ElementsMatch(t, expected, actual)
}

func TestFindConfigFilesIgnoresTerraformDataDirEnvPath(t *testing.T) {
	t.Parallel()

	workingDir := copyIgnoreTerraformDataDirFixture(t)

	expected := []string{
		filepath.Join(workingDir, ".tf_data", "modules", "mod", "terragrunt.hcl"),
		filepath.Join(workingDir, "subdir", "terragrunt.hcl"),
		filepath.Join(workingDir, "subdir", ".terraform", "modules", "mod", "terragrunt.hcl"),
	}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		workingDir,
		experiment.NewExperiments(),
		"test",
		map[string]string{"TF_DATA_DIR": "subdir/.tf_data"},
		testDownloadDir(t, "test"),
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.ElementsMatch(t, expected, actual)
}

func TestFindConfigFilesIgnoresTerraformDataDirEnvRoot(t *testing.T) {
	t.Parallel()

	workingDir := copyIgnoreTerraformDataDirFixture(t)

	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		workingDir,
		experiment.NewExperiments(),
		workingDir,
		map[string]string{"TF_DATA_DIR": filepath.Join(workingDir, ".tf_data")},
		testDownloadDir(t, workingDir),
	)
	require.NoError(t, err, "Unexpected error: %v", err)

	// Create expected paths using filepath.Join for cross-platform compatibility
	expected := []string{
		filepath.Join(workingDir, "subdir", "terragrunt.hcl"),
		filepath.Join(workingDir, "subdir", ".terraform", "modules", "mod", "terragrunt.hcl"),
		filepath.Join(workingDir, "subdir", ".tf_data", "modules", "mod", "terragrunt.hcl"),
	}

	// Sort both slices to ensure consistent order for comparison
	sort.Strings(actual)
	sort.Strings(expected)

	// Compare the paths using filepath.Clean to normalize them
	normalizedActual := make([]string, len(actual))
	normalizedExpected := make([]string, len(expected))

	for i, path := range actual {
		normalizedActual[i] = filepath.Clean(path)
	}

	for i, path := range expected {
		normalizedExpected[i] = filepath.Clean(path)
	}

	assert.Equal(t, normalizedExpected, normalizedActual)
}

func TestFindConfigFilesIgnoresDownloadDir(t *testing.T) {
	t.Parallel()

	expected := []string{
		"../../test/fixtures/config-files/multiple-configs/terragrunt.hcl",
		"../../test/fixtures/config-files/multiple-configs/subdir-3/terragrunt.hcl",
	}
	actual, err := config.FindConfigFilesInPath(
		venvtest.NewOSOverlayFS(),
		"../../test/fixtures/config-files/multiple-configs",
		experiment.NewExperiments(),
		"test",
		map[string]string{},
		"../../test/fixtures/config-files/multiple-configs/subdir-2",
	)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.ElementsMatch(t, expected, toSlashAll(actual))
}

func TestParseTerragruntConfigPreventDestroyTrue(t *testing.T) {
	t.Parallel()

	cfg := `
prevent_destroy = true
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.Terraform)
	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Dependencies)
	assert.True(t, *terragruntConfig.PreventDestroy)
}

func TestParseTerragruntConfigPreventDestroyFalse(t *testing.T) {
	t.Parallel()

	cfg := `
prevent_destroy = false
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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

	assert.Nil(t, terragruntConfig.Terraform)
	assert.Nil(t, terragruntConfig.RemoteState)
	assert.Nil(t, terragruntConfig.Dependencies)
	assert.False(t, *terragruntConfig.PreventDestroy)
}

func TestParseTerragruntConfigSkipTrue(t *testing.T) {
	t.Parallel()

	cfg := `
skip = true
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, config.DefaultTerragruntConfigPath, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skip")
	assert.Contains(t, err.Error(), "Unsupported argument")
}

func TestParseTerragruntConfigSkipFalse(t *testing.T) {
	t.Parallel()

	cfg := `
skip = false
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, config.DefaultTerragruntConfigPath, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skip")
	assert.Contains(t, err.Error(), "Unsupported argument")
}

func TestIncludeFunctionsWorkInChildConfig(t *testing.T) {
	t.Parallel()

	cfg := `
include {
	path = find_in_parent_folders("root.hcl")
}
terraform {
	source = path_relative_to_include()
}
`
	l := createLogger()

	absConfigPath, err := filepath.Abs(
		filepath.Join(
			"../..",
			"test",
			"fixtures",
			"parent-folders",
			"terragrunt-in-root",
			"child",
			config.DefaultTerragruntConfigPath,
		),
	)
	require.NoError(t, err)

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, absConfigPath)
	pctx.MaxFoldersToCheck = 5

	terragruntConfig, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, pctx.TerragruntConfigPath, cfg)
	require.NoError(t, err)

	assert.Equal(t, "child", *terragruntConfig.Terraform.Source)
}

func TestModuleDependenciesMerge(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		target   []string
		source   []string
		expected []string
	}{
		{
			"MergeNil",
			[]string{"../vpc", "../sql"},
			nil,
			[]string{"../vpc", "../sql"},
		},
		{
			"MergeOne",
			[]string{"../vpc", "../sql"},
			[]string{"../services"},
			[]string{"../vpc", "../sql", "../services"},
		},
		{
			"MergeMany",
			[]string{"../vpc", "../sql"},
			[]string{"../services", "../groups"},
			[]string{"../vpc", "../sql", "../services", "../groups"},
		},
		{
			"MergeEmpty",
			[]string{"../vpc", "../sql"},
			[]string{},
			[]string{"../vpc", "../sql"},
		},
		{
			"MergeOneExisting",
			[]string{"../vpc", "../sql"},
			[]string{"../vpc"},
			[]string{"../vpc", "../sql"},
		},
		{
			"MergeAllExisting",
			[]string{"../vpc", "../sql"},
			[]string{"../vpc", "../sql"},
			[]string{"../vpc", "../sql"},
		},
		{
			"MergeSomeExisting",
			[]string{"../vpc", "../sql"},
			[]string{"../vpc", "../services"},
			[]string{"../vpc", "../sql", "../services"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			target := &config.ModuleDependencies{Paths: tc.target}

			var source *config.ModuleDependencies = nil
			if tc.source != nil {
				source = &config.ModuleDependencies{Paths: tc.source}
			}

			target.Merge(source)
			assert.Equal(t, tc.expected, target.Paths)
		})
	}
}

// Run a benchmark on [config.Store.ReadTerragruntConfig] for all fixtures possible.
// This should reveal regressions on execution time due to new, changed or removed features.
func BenchmarkReadTerragruntConfig(b *testing.B) {
	// Setup
	b.StopTimer()

	testDir := "../test"

	fixtureDirs := []struct {
		description string
		workingDir  string
	}{
		{
			"PartialParseBenchmarkRegression",
			"regressions/benchmark-parsing/production/deployment-group-1/webserver/terragrunt.hcl",
		},
		{
			"PartialParseBenchmarkRegressionIncludes",
			"regressions/benchmark-parsing-includes/production/deployment-group-1/webserver/terragrunt.hcl",
		},
	}

	// Run benchmarks
	for _, fixture := range fixtureDirs {
		b.Run(fixture.description, func(b *testing.B) {
			workingDir, err := filepath.Abs(filepath.Join(testDir, fixture.workingDir))
			require.NoError(b, err)

			require.NoError(b, err)

			l := createLogger()
			v := venvtest.NewWithOSFS()
			_, pctx := newTestParsingContext(b, workingDir)
			s := new(config.Store)

			b.ResetTimer()
			b.StartTimer()

			actual, err := s.ReadTerragruntConfig(b.Context(), l, v, pctx)
			b.StopTimer()
			require.NoError(b, err)
			assert.NotNil(b, actual)
		})
	}
}

// TestBestEffortParseConfigString verifies that best-effort parsing returns a partial config when recoverable errors occur.
func TestBestEffortParseConfigString(t *testing.T) {
	t.Parallel()

	tc := []struct {
		expectedConfig *config.TerragruntConfig
		name           string
		cfg            string
		expectError    bool
	}{
		{
			name: "Simple",
			cfg: `locals {
	simple        = "value"
	requires_auth = run_cmd("bash", "-c", "exit 1") // intentional error
}
`,
			expectError: true,
			expectedConfig: &config.TerragruntConfig{
				Locals: map[string]any{
					"simple": "value",
				},
				GenerateConfigs:   map[string]codegen.GenerateConfig{},
				ProcessedIncludes: config.IncludeConfigsMap{},
				FieldsMetadata: map[string]map[string]any{
					"locals-simple": {
						"found_in_file": "terragrunt.hcl",
					},
				},
			},
		},
		{
			name: "Locals referencing each other",
			cfg: `locals {
	reference = local.simple
	simple    = "value"
}
`,
			expectError: false,
			expectedConfig: &config.TerragruntConfig{
				Locals: map[string]any{
					"reference": "value",
					"simple":    "value",
				},
				GenerateConfigs:   map[string]codegen.GenerateConfig{},
				ProcessedIncludes: config.IncludeConfigsMap{},
				FieldsMetadata: map[string]map[string]any{
					"locals-reference": {
						"found_in_file": "terragrunt.hcl",
					},
					"locals-simple": {
						"found_in_file": "terragrunt.hcl",
					},
				},
			},
		},
	}

	for _, tt := range tc {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := createLogger()

			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, "test-time-mock")

			terragruntConfig, err := resolveRunConfigString(
				t,
				ctx,
				l,
				v,
				new(config.Store),
				pctx,
				config.DefaultTerragruntConfigPath,
				tt.cfg,
			)
			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.expectedConfig, terragruntConfig)
		})
	}
}

// TestParseConfigGenerateBlockOverwriteTerragruntOrSkipRequiresExperiment pins that the
// overwrite_terragrunt_or_skip value for if_exists is rejected unless its experiment is
// enabled. TG_EXPERIMENT_MODE forces every experiment on, which defeats the disabled-state
// assertion, so skip it there.
func TestParseConfigGenerateBlockOverwriteTerragruntOrSkipRequiresExperiment(t *testing.T) {
	t.Parallel()

	if helpers.IsExperimentMode(t) {
		t.Skip(
			"Skipping: TG_EXPERIMENT_MODE forces the overwrite-terragrunt-or-skip experiment on, so its disabled-state error can't be verified",
		)
	}

	cfg := `generate "test" {
  path = "test.tf"
  if_exists = "overwrite_terragrunt_or_skip"
  contents = "test = 1"
}`

	l := createLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	_, err := resolveRunConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntConfigPath,
		cfg,
	)

	var typed config.IfExistsRequiresExperimentError

	require.ErrorAs(t, err, &typed)
}

// TestParseConfigGenerateBlockOverwriteTerragruntOrSkip verifies that the value parses into
// the expected enum once its experiment is enabled.
func TestParseConfigGenerateBlockOverwriteTerragruntOrSkip(t *testing.T) {
	t.Parallel()

	cfg := `generate "test" {
  path = "test.tf"
  if_exists = "overwrite_terragrunt_or_skip"
  contents = "test = 1"
}`

	l := createLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	require.NoError(t, pctx.Experiments.EnableExperiment(experiment.OverwriteTerragruntOrSkip))

	terragruntConfig, err := resolveRunConfigString(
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
	require.NotNil(t, terragruntConfig)

	generateConfig, ok := terragruntConfig.GenerateConfigs["test"]
	require.True(t, ok)
	assert.Equal(t, codegen.ExistsOverwriteTerragruntOrSkip, generateConfig.IfExists)
}

// remoteStateGenerateIfExistsConfigs returns the two ways remote_state.generate can be written.
// They decode through separate branches — the remote_state block populates RemoteState, while the
// remote_state attribute is decoded from RemoteStateAttr — so the experiment gate has to be
// asserted on both, not just on top-level generate blocks.
func remoteStateGenerateIfExistsConfigs() []struct {
	name string
	cfg  string
} {
	return []struct {
		name string
		cfg  string
	}{
		{
			name: "block-form",
			cfg: `
remote_state {
  backend = "s3"
  config  = {}
  generate = {
    path      = "backend.tf"
    if_exists = "overwrite_terragrunt_or_skip"
  }
}
`,
		},
		{
			name: "attribute-form",
			cfg: `
remote_state = {
  backend = "s3"
  config  = {}
  generate = {
    path      = "backend.tf"
    if_exists = "overwrite_terragrunt_or_skip"
  }
}
`,
		},
	}
}

// TestParseConfigRemoteStateGenerateOverwriteTerragruntOrSkipRequiresExperiment pins that the
// overwrite_terragrunt_or_skip gate rejects the value in both remote_state.generate forms while the
// experiment is disabled. TG_EXPERIMENT_MODE forces every experiment on, which defeats the
// disabled-state assertion, so skip it there.
func TestParseConfigRemoteStateGenerateOverwriteTerragruntOrSkipRequiresExperiment(t *testing.T) {
	t.Parallel()

	if helpers.IsExperimentMode(t) {
		t.Skip(
			"Skipping: TG_EXPERIMENT_MODE forces the overwrite-terragrunt-or-skip experiment on, so its disabled-state error can't be verified",
		)
	}

	for _, tc := range remoteStateGenerateIfExistsConfigs() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			l := createLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, "test-time-mock")

			_, err := resolveRunConfigString(
				t,
				ctx,
				l,
				v,
				new(config.Store),
				pctx,
				config.DefaultTerragruntConfigPath,
				tc.cfg,
			)

			var typed config.IfExistsRequiresExperimentError

			require.ErrorAs(t, err, &typed)
		})
	}
}

// TestParseConfigRemoteStateGenerateOverwriteTerragruntOrSkip verifies that both
// remote_state.generate forms accept the value once the experiment is enabled.
func TestParseConfigRemoteStateGenerateOverwriteTerragruntOrSkip(t *testing.T) {
	t.Parallel()

	for _, tc := range remoteStateGenerateIfExistsConfigs() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			l := createLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, "test-time-mock")
			require.NoError(t, pctx.Experiments.EnableExperiment(experiment.OverwriteTerragruntOrSkip))

			terragruntConfig, err := resolveRunConfigString(
				t,
				ctx,
				l,
				v,
				new(config.Store),
				pctx,
				config.DefaultTerragruntConfigPath,
				tc.cfg,
			)
			require.NoError(t, err)
			require.NotNil(t, terragruntConfig)

			require.NotNil(t, terragruntConfig.RemoteState)
			require.NotNil(t, terragruntConfig.RemoteState.Generate)
			assert.Equal(
				t,
				"overwrite_terragrunt_or_skip",
				terragruntConfig.RemoteState.Generate.IfExists,
			)
		})
	}
}

// TestParseConfigGenerateBlockWithHclFmt verifies that hcl_fmt is parsed from generate blocks.
func TestParseConfigGenerateBlockWithHclFmt(t *testing.T) {
	t.Parallel()

	cfg := `generate "test" {
  path = "test.tf"
  if_exists = "overwrite"
  contents = "test = 1"
  hcl_fmt = false
}`

	l := createLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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
	require.NotNil(t, terragruntConfig)

	generateConfig, ok := terragruntConfig.GenerateConfigs["test"]
	require.True(t, ok)
	require.NotNil(t, generateConfig.HclFmt)
	assert.False(t, *generateConfig.HclFmt)
}

// TestParseConfigGenerateAttrWithHclFmt verifies that hcl_fmt is parsed from generate attribute maps.
func TestParseConfigGenerateAttrWithHclFmt(t *testing.T) {
	t.Parallel()

	cfg := `generate = {
  test = {
    path = "test.tf"
    if_exists = "overwrite"
    contents = "test = 1"
    hcl_fmt = false
  }
}`

	l := createLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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
	require.NotNil(t, terragruntConfig)

	generateConfig, ok := terragruntConfig.GenerateConfigs["test"]
	require.True(t, ok)
	require.NotNil(t, generateConfig.HclFmt)
	assert.False(t, *generateConfig.HclFmt)
}

// TestParseConfigGenerateBlockWithMutable verifies that mutable is parsed from generate blocks.
func TestParseConfigGenerateBlockWithMutable(t *testing.T) {
	t.Parallel()

	cfg := `generate "test" {
  path = "test.tf"
  if_exists = "overwrite"
  contents = "test = 1"
  mutable = true
}`

	l := createLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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
	require.NotNil(t, terragruntConfig)

	generateConfig, ok := terragruntConfig.GenerateConfigs["test"]
	require.True(t, ok)
	require.NotNil(t, generateConfig.Mutable)
	assert.True(t, *generateConfig.Mutable)
}

// TestParseConfigGenerateAttrWithMutable verifies that mutable is parsed from generate attribute maps.
func TestParseConfigGenerateAttrWithMutable(t *testing.T) {
	t.Parallel()

	cfg := `generate = {
  test = {
    path = "test.tf"
    if_exists = "overwrite"
    contents = "test = 1"
    mutable = false
  }
}`

	l := createLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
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
	require.NotNil(t, terragruntConfig)

	generateConfig, ok := terragruntConfig.GenerateConfigs["test"]
	require.True(t, ok)
	require.NotNil(t, generateConfig.Mutable)
	assert.False(t, *generateConfig.Mutable)
}

// TestParseConfigWithMissingIfExists verifies that generate blocks require the if_exists attribute.
func TestParseConfigWithMissingIfExists(t *testing.T) {
	t.Parallel()

	cfg := `generate "test" {
  path     = "test.tf"
  contents = "foo"
}`

	l := createLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	terragruntConfig, err := resolveRunConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntConfigPath,
		cfg,
	)
	require.Error(t, err)

	errStr := err.Error()
	hasIfExistsError := strings.Contains(errStr, "if_exists")
	hasGenerateError := strings.Contains(errStr, "generate") ||
		strings.Contains(errStr, "Missing required argument")
	assert.True(
		t,
		hasIfExistsError || hasGenerateError,
		"Error message should mention missing if_exists attribute or generate block. Got: %s",
		errStr,
	)
	assert.NotNil(t, terragruntConfig)
}

func TestBestEffortParseConfigStringWDependency(t *testing.T) {
	t.Parallel()

	depCfg := `locals {
	simple = "value"
	fail   = run_cmd("bash", "-c", "exit 1") // intentional error
}`

	cfg := `locals {
	simple = "value"
	fail   = run_cmd("bash", "-c", "exit 1") // intentional error
}

dependency "dep" {
	config_path = "../dep"
}`

	tmpDir := helpers.TmpDirWOSymlinks(t)

	depPath := filepath.Join(tmpDir, "dep")
	require.NoError(t, os.MkdirAll(depPath, 0755))

	depCfgPath := filepath.Join(depPath, config.DefaultTerragruntConfigPath)
	require.NoError(t, os.WriteFile(depCfgPath, []byte(depCfg), 0644))

	unitPath := filepath.Join(tmpDir, "unit")
	require.NoError(t, os.MkdirAll(unitPath, 0755))

	unitCfgPath := filepath.Join(unitPath, config.DefaultTerragruntConfigPath)
	require.NoError(t, os.WriteFile(unitCfgPath, []byte(cfg), 0644))

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")

	pctx.WorkingDir = unitPath

	terragruntConfig, err := resolveRunConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntConfigPath,
		cfg,
	)
	require.Error(t, err)

	assert.Equal(t, &config.TerragruntConfig{
		Locals: map[string]any{
			"simple": "value",
		},
		GenerateConfigs:   map[string]codegen.GenerateConfig{},
		ProcessedIncludes: config.IncludeConfigsMap{},
		FieldsMetadata: map[string]map[string]any{
			"dependency-dep": {
				"found_in_file": "terragrunt.hcl",
			},
			"locals-simple": {
				"found_in_file": "terragrunt.hcl",
			},
		},
		TerragruntDependencies: config.Dependencies{
			config.Dependency{
				Name:       "dep",
				ConfigPath: cty.StringVal("../dep"),
			},
		},
	}, terragruntConfig)
}

// TestWriteTo verifies that a parsed Terragrunt config can be written and parsed again without losing supported fields.
func TestWriteTo(t *testing.T) {
	t.Parallel()

	cfg := `
locals {
	string = "value"
	bool   = true
	number = 123
	list   = ["a", "b", "c"]
}

terraform {
	source = "git::git@github.com:org/repo.git//modules/test?ref=v0.1.0"
	update_source_with_cas = true
	mutable = true

	extra_arguments "secrets" {
		commands = ["plan", "apply"]
		arguments = ["-var-file=secrets.tfvars"]
		required_var_files = ["common.tfvars"]
		optional_var_files = ["optional.tfvars"]
		env_vars = {
			TEST_VAR = "value"
		}
	}

	before_hook "before" {
		commands = ["plan", "apply"]
		execute  = ["echo", "before"]
		working_dir = "before_dir"
	}

	after_hook "after" {
		commands = ["plan", "apply"]
		execute  = ["echo", "after"]
		working_dir = "after_dir"
	}

	error_hook "error" {
		commands = ["plan", "apply"]
		execute  = ["echo", "error"]
		on_errors = [
			".*Error.*",
			".*Exception.*"
		]
		working_dir = "error_dir"
	}
}

engine {
	source = "github.com/gruntwork-io/terragrunt"
	version = "v0.1.0"
	type = "rpc"
	meta = {
		key = "value"
	}
}

exclude {
	exclude_dependencies = true
	actions = ["init", "plan"]
	if = true
}

errors {
	retry "test_retry" {
		max_attempts = 3
		sleep_interval_sec = 5
		retryable_errors = [
			".*Error.*",
			".*Exception.*"
		]
	}

	ignore "test_ignore" {
		ignorable_errors = [
			".*Warning.*",
			".*Deprecated.*"
		]
		message = "Ignoring warning messages"
		signals = {
			key = "value"
		}
	}
}

// The catalog block won't actually show up when parsing
// the config. It probably should, but that's not
// a problem for this test.
//
// catalog {
// 	default_template = "default.hcl"
// 	urls = [
// 		"github.com/org/repo//templates/template1.hcl",
// 		"github.com/org/repo//templates/template2.hcl"
// 	]
// }

remote_state {
	backend = "s3"
	disable_init = true
	disable_dependency_optimization = true
	config = {
		bucket = "my-bucket"
		key    = "terraform.tfstate"
		region = "us-east-1"
	}
}

// These aren't worth testing because they require filesystem operations
// as currently implemented, and we don't want to do that in this test.
//
// dependencies {
// 	paths = ["../vpc", "../database"]
// }

// dependency "vpc" {
// 	config_path = "../vpc"
// 	skip_outputs = true
// 	mock_outputs = {
// 		vpc_id = "mock-vpc-id"
// 	}
// }

generate "provider" {
	path = "provider.tf"
	if_exists = "overwrite"
	contents = <<EOF
provider "aws" {
	region = "us-east-1"
}
EOF
	comment_prefix = "//"
	disable_signature = true
	disable = false
	hcl_fmt = false
}

feature "test_feature" {
	default = true
}

terraform_binary = "terraform"
terraform_version_constraint = ">= 1.0.0"
terragrunt_version_constraint = ">= 0.36.0"
download_dir = ".terragrunt-cache"
prevent_destroy = true
iam_role = "arn:aws:iam::ACCOUNT_ID:role/ROLE_NAME"
iam_assume_role_duration = 3600
iam_assume_role_session_name = "terragrunt"

inputs = {
	string = "value"
	bool   = true
	number = 123
	list   = ["a", "b", "c"]
	map    = {
		key = "value"
	}
}
`

	l := createLogger()

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-time-mock")
	terragruntConfig, err := resolveRunConfigString(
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

	// Write the config to a buffer
	buf := &bytes.Buffer{}
	n, err := terragruntConfig.WriteTo(buf)
	require.NoError(t, err)
	assert.Positive(t, n)

	// Parse the written config back
	rereadConfig, err := resolveRunConfigString(
		t,
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntConfigPath,
		buf.String(),
	)
	require.NoError(t, err)

	// Verify the configs match
	assert.Equal(t, terragruntConfig.Locals, rereadConfig.Locals)
	assert.Equal(t, terragruntConfig.Terraform.Source, rereadConfig.Terraform.Source)
	assert.Equal(
		t,
		terragruntConfig.Terraform.UpdateSourceWithCAS,
		rereadConfig.Terraform.UpdateSourceWithCAS,
	)
	assert.Equal(t, terragruntConfig.Terraform.Mutable, rereadConfig.Terraform.Mutable)
	assert.Equal(t, terragruntConfig.Terraform.ExtraArgs, rereadConfig.Terraform.ExtraArgs)
	assert.Equal(t, terragruntConfig.Terraform.BeforeHooks, rereadConfig.Terraform.BeforeHooks)
	assert.Equal(t, terragruntConfig.Terraform.AfterHooks, rereadConfig.Terraform.AfterHooks)
	assert.Equal(t, terragruntConfig.Terraform.ErrorHooks, rereadConfig.Terraform.ErrorHooks)

	// Test engine block
	assert.Equal(t, terragruntConfig.Engine.Source, rereadConfig.Engine.Source)
	assert.Equal(t, terragruntConfig.Engine.Version, rereadConfig.Engine.Version)
	assert.Equal(t, terragruntConfig.Engine.Type, rereadConfig.Engine.Type)
	assert.Equal(t, terragruntConfig.Engine.Meta, rereadConfig.Engine.Meta)

	// Test exclude block
	assert.Equal(
		t,
		terragruntConfig.Exclude.ExcludeDependencies,
		rereadConfig.Exclude.ExcludeDependencies,
	)
	assert.Equal(t, terragruntConfig.Exclude.Actions, rereadConfig.Exclude.Actions)
	assert.Equal(t, terragruntConfig.Exclude.If, rereadConfig.Exclude.If)

	// Test errors block
	assert.Len(t, terragruntConfig.Errors.Retry, len(rereadConfig.Errors.Retry))

	if len(terragruntConfig.Errors.Retry) > 0 {
		assert.Equal(t, terragruntConfig.Errors.Retry[0].Label, rereadConfig.Errors.Retry[0].Label)
		assert.Equal(
			t,
			terragruntConfig.Errors.Retry[0].MaxAttempts,
			rereadConfig.Errors.Retry[0].MaxAttempts,
		)
		assert.Equal(
			t,
			terragruntConfig.Errors.Retry[0].SleepIntervalSec,
			rereadConfig.Errors.Retry[0].SleepIntervalSec,
		)
		assert.Equal(
			t,
			terragruntConfig.Errors.Retry[0].RetryableErrors,
			rereadConfig.Errors.Retry[0].RetryableErrors,
		)
	}

	assert.Len(t, terragruntConfig.Errors.Ignore, len(rereadConfig.Errors.Ignore))

	if len(terragruntConfig.Errors.Ignore) > 0 {
		assert.Equal(
			t,
			terragruntConfig.Errors.Ignore[0].Label,
			rereadConfig.Errors.Ignore[0].Label,
		)
		assert.Equal(
			t,
			terragruntConfig.Errors.Ignore[0].IgnorableErrors,
			rereadConfig.Errors.Ignore[0].IgnorableErrors,
		)
		assert.Equal(
			t,
			terragruntConfig.Errors.Ignore[0].Message,
			rereadConfig.Errors.Ignore[0].Message,
		)
		assert.Equal(
			t,
			terragruntConfig.Errors.Ignore[0].Signals,
			rereadConfig.Errors.Ignore[0].Signals,
		)
	}

	// The catalog block won't actually show up when parsing
	// the config. It probably should, but that's not
	// a problem for this test.
	//
	// assert.Equal(t, terragruntConfig.Catalog.DefaultTemplate, rereadConfig.Catalog.DefaultTemplate)
	// assert.Equal(t, terragruntConfig.Catalog.URLs, rereadConfig.Catalog.URLs)

	assert.Equal(t, terragruntConfig.RemoteState.BackendName, rereadConfig.RemoteState.BackendName)
	assert.Equal(t, terragruntConfig.RemoteState.DisableInit, rereadConfig.RemoteState.DisableInit)
	assert.Equal(
		t,
		terragruntConfig.RemoteState.DisableDependencyOptimization,
		rereadConfig.RemoteState.DisableDependencyOptimization,
	)
	assert.Equal(
		t,
		terragruntConfig.RemoteState.BackendConfig,
		rereadConfig.RemoteState.BackendConfig,
	)

	// We don't test dependencies here because they require filesystem operations.
	// assert.Equal(t, terragruntConfig.Dependencies.Paths, rereadConfig.Dependencies.Paths)
	// assert.Equal(t, terragruntConfig.TerragruntDependencies, rereadConfig.TerragruntDependencies)

	assert.Equal(t, terragruntConfig.GenerateConfigs, rereadConfig.GenerateConfigs)
	assert.Equal(t, terragruntConfig.FeatureFlags, rereadConfig.FeatureFlags)
	assert.Equal(t, terragruntConfig.TerraformBinary, rereadConfig.TerraformBinary)
	assert.Equal(
		t,
		terragruntConfig.TerraformVersionConstraint,
		rereadConfig.TerraformVersionConstraint,
	)
	assert.Equal(
		t,
		terragruntConfig.TerragruntVersionConstraint,
		rereadConfig.TerragruntVersionConstraint,
	)
	assert.Equal(t, terragruntConfig.DownloadDir, rereadConfig.DownloadDir)
	assert.Equal(t, terragruntConfig.PreventDestroy, rereadConfig.PreventDestroy)
	assert.Equal(t, terragruntConfig.IamRole, rereadConfig.IamRole)
	assert.Equal(t, terragruntConfig.IamAssumeRoleDuration, rereadConfig.IamAssumeRoleDuration)
	assert.Equal(
		t,
		terragruntConfig.IamAssumeRoleSessionName,
		rereadConfig.IamAssumeRoleSessionName,
	)
	assert.Equal(t, terragruntConfig.Inputs, rereadConfig.Inputs)
}

// TestWriteToExcludeNoRun verifies that the exclude no-run setting is preserved when writing config.
func TestWriteToExcludeNoRun(t *testing.T) {
	t.Parallel()

	src := `
exclude {
  if      = true
  actions = ["apply"]
  no_run  = true
}
`

	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, "test-exclude-no-run")
	cfg, err := resolveRunConfigString(
		t,
		ctx,
		createLogger(),
		v,
		new(config.Store),
		pctx,
		config.DefaultTerragruntConfigPath,
		src,
	)
	require.NoError(t, err)
	require.NotNil(t, cfg.Exclude)
	require.NotNil(t, cfg.Exclude.NoRun)

	var buf bytes.Buffer

	_, writeErr := cfg.WriteTo(&buf)
	require.NoError(t, writeErr)
	assert.Contains(t, buf.String(), "no_run")
}

// TestWriteToCatalogFields verifies that catalog fields are written to config output.
func TestWriteToCatalogFields(t *testing.T) {
	t.Parallel()

	noShell := true
	noHooks := true

	cfg := &config.TerragruntConfig{
		Catalog: &config.CatalogConfig{
			URLs:            []string{"github.com/example/modules"},
			DefaultTemplate: "github.com/example/template",
			NoShell:         &noShell,
			NoHooks:         &noHooks,
		},
	}

	var buf bytes.Buffer

	_, writeErr := cfg.WriteTo(&buf)
	require.NoError(t, writeErr)

	rendered := buf.String()
	assert.Contains(t, rendered, "default_template")
	assert.Contains(t, rendered, "no_shell")
	assert.Contains(t, rendered, "no_hooks")
}

func createLogger() log.Logger {
	formatter := format.NewFormatter(format.NewKeyValueFormatPlaceholders())
	formatter.SetDisabledColors(true)

	return log.New(log.WithLevel(log.DebugLevel), log.WithFormatter(formatter))
}

// copyIgnoreTerraformDataDirFixture copies the ignore-terraform-data-dir fixture into a temporary directory,
// adds a module under subdir/.terraform, and returns the directory's path.
func copyIgnoreTerraformDataDirFixture(t *testing.T) string {
	t.Helper()

	workingDir := helpers.TmpDirWOSymlinks(t)
	helpers.CopyDir(
		t,
		filepath.Join("..", "..", "test", "fixtures", "config-files", "ignore-terraform-data-dir"),
		workingDir,
	)

	fsys := vfs.NewOSFS()
	modDir := filepath.Join(workingDir, "subdir", ".terraform", "modules", "mod")

	// .gitignore excludes every .terraform directory, so the fixture cannot carry this module.
	for _, name := range []string{"main.tf", config.DefaultTerragruntConfigPath} {
		require.NoError(t, vfs.WriteFile(fsys, filepath.Join(modDir, name), nil, 0644))
	}

	return workingDir
}

func TestDependencyPaths(t *testing.T) {
	t.Parallel()

	cfg := &config.TerragruntConfig{
		TerragruntDependencies: config.Dependencies{
			{Name: "vpc", ConfigPath: cty.StringVal("../vpc")},
			{Name: "off", ConfigPath: cty.StringVal("../off"), Enabled: new(false)},
			{Name: "pending", ConfigPath: cty.UnknownVal(cty.String)},
			{Name: "empty", ConfigPath: cty.StringVal("")},
			{Name: "unset", ConfigPath: cty.NullVal(cty.String), Enabled: new(false)},
			{Name: "db", ConfigPath: cty.StringVal("../db")},
		},
		Dependencies: &config.ModuleDependencies{Paths: []string{"../db", "../legacy"}},
	}

	paths, unresolved := cfg.DependencyPaths()

	assert.Equal(t, []string{"../vpc", "../db", "../legacy"}, paths)
	assert.Equal(t, []string{"pending", "empty"}, unresolved)
}
