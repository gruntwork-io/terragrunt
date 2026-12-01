package config_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

const validatedUnit = `values {
  value "name" {
    type = string

    validation {
      condition     = can(regex("^[a-z-]+$", values.name))
      error_message = "The name must be lowercase letters and dashes, not ${values.name}."
    }
  }

  value "instance_count" {
    type    = number
    default = 1

    validation {
      condition     = values.instance_count > 0
      error_message = "The instance count must be positive."
    }
  }
}

inputs = {
  name           = values.name
  instance_count = values.instance_count
}
`

const validatedStack = `unit "validated" {
  source = "../catalog/units/validated"
  path   = "validated"

  values = {
    name = "Payments"
  }
}
`

func TestGenerateStackFileReportsFailedValidationAtValue(t *testing.T) {
	t.Parallel()

	v, err := valuesGeneration{
		files: map[string]string{
			"catalog/units/validated/terragrunt.hcl": validatedUnit,
			"catalog/units/validated/main.tf":        "",
			"live/terragrunt.stack.hcl":              validatedStack,
		},
		experiment: valuesExperimentOn,
	}.run(t)

	diag := singleDiagnostic(t, err)
	assert.Equal(t, `Invalid value "name" for unit "validated"`, diag.Summary)
	assert.Equal(t, "The name must be lowercase letters and dashes, not Payments.\n\n"+
		"This was checked by the validation rule at "+filepath.FromSlash("./.terragrunt-stack/validated/terragrunt.hcl")+
		":5,5-15.", diag.Detail)
	assert.Equal(t, valuesStackPath, diag.Subject.Filename)
	assert.Equal(t, 6, diag.Subject.Start.Line)

	assert.False(t, vfs.Exists(v.FS, generatedValuesFile("validated")))
}

func TestGenerateStackFileWithoutExperimentSkipsValidation(t *testing.T) {
	t.Parallel()

	v, err := valuesGeneration{
		files: map[string]string{
			"catalog/units/validated/terragrunt.hcl": validatedUnit,
			"catalog/units/validated/main.tf":        "",
			"live/terragrunt.stack.hcl":              validatedStack,
		},
		experiment: valuesExperimentOff,
	}.run(t)
	require.NoError(t, err)

	written, err := vfs.ReadFile(v.FS, generatedValuesFile("validated"))
	require.NoError(t, err)
	assert.Contains(t, string(written), `name = "Payments"`)
}

func TestParseConfigReportsFailedValidationAtValuesFile(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/fixture")
	cfgPath := filepath.Join(root, "unit", config.DefaultTerragruntConfigPath)
	valuesPath := filepath.Join(root, "unit", "terragrunt.values.hcl")
	v := writeValuesFixture(t, root, map[string]string{
		"unit/terragrunt.hcl":        validatedUnit,
		"unit/terragrunt.values.hcl": "name           = \"api\"\ninstance_count = 0\n",
	})

	ctx, pctx := newValuesTestContext(t, cfgPath, valuesExperimentOn)

	_, err := new(config.Store).ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, cfgPath)

	var diags hcl.Diagnostics

	require.ErrorAs(t, err, &diags)
	require.Len(t, diags, 1)
	assert.Equal(t, `Invalid value "instance_count"`, diags[0].Summary)
	assert.Equal(t, "The instance count must be positive.\n\n"+
		"This was checked by the validation rule at "+filepath.FromSlash("./terragrunt.hcl")+":15,5-15.", diags[0].Detail)
	assert.Equal(t, valuesPath, diags[0].Subject.Filename)
	assert.Equal(t, 2, diags[0].Subject.Start.Line)
}

func TestParseConfigResolvesValuesThatPassValidation(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/fixture")
	cfgPath := filepath.Join(root, "unit", config.DefaultTerragruntConfigPath)
	v := writeValuesFixture(t, root, map[string]string{
		"unit/terragrunt.hcl":        validatedUnit,
		"unit/terragrunt.values.hcl": `name = "api"`,
	})

	ctx, pctx := newValuesTestContext(t, cfgPath, valuesExperimentOn)

	cfg, err := new(config.Store).ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, cfgPath)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"name": "api", "instance_count": json.Number("1")}, cfg.Inputs)
}

func TestParseConfigReportsDefaultThatFailsValidation(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/fixture")
	cfgPath := filepath.Join(root, "unit", config.DefaultTerragruntConfigPath)
	v := writeValuesFixture(t, root, map[string]string{
		"unit/terragrunt.hcl": `values {
  value "size" {
    default = "huge"

    validation {
      condition     = contains(["small", "large"], values.size)
      error_message = "The size must be small or large."
    }
  }
}
`,
	})

	ctx, pctx := newValuesTestContext(t, cfgPath, valuesExperimentOn)

	_, err := new(config.Store).ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, cfgPath)

	var diags hcl.Diagnostics

	require.ErrorAs(t, err, &diags)
	require.Len(t, diags, 1)
	assert.Equal(t, `Invalid default for value "size"`, diags[0].Summary)
	assert.Equal(t, cfgPath, diags[0].Subject.Filename)
	assert.Equal(t, 3, diags[0].Subject.Start.Line)
}

func TestParseConfigValidationRequiresExperiment(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/fixture")
	cfgPath := filepath.Join(root, "unit", config.DefaultTerragruntConfigPath)
	v := writeValuesFixture(t, root, map[string]string{
		"unit/terragrunt.hcl":        validatedUnit,
		"unit/terragrunt.values.hcl": `name = "api"`,
	})

	ctx, pctx := newValuesTestContext(t, cfgPath, valuesExperimentOff)

	_, err := new(config.Store).ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, cfgPath)

	var experimentErr config.ValuesBlockRequiresExperimentError

	require.ErrorAs(t, err, &experimentErr)
}

func TestReadValuesWithIgnoredDiagnosticsLeavesValuesThatFailValidationUnknown(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/fixture")
	cfgPath := filepath.Join(root, "unit", config.DefaultTerragruntConfigPath)
	v := writeValuesFixture(t, root, map[string]string{
		"unit/terragrunt.hcl":        validatedUnit,
		"unit/terragrunt.values.hcl": "name           = \"Payments\"\ninstance_count = 3\n",
	})

	l := logger.CreateLogger()

	ctx, pctx := newValuesTestContext(t, cfgPath, valuesExperimentOn)
	pctx.Parser.IgnoreDiagnostics = true

	file, err := pctx.NewParser(l, v).ParseFromFile(v.FS, cfgPath)
	require.NoError(t, err)

	values, err := config.ReadValues(ctx, l, v, new(config.Store), pctx, file, config.ComponentConfig)
	require.NoError(t, err)
	require.NotNil(t, values)

	assert.False(t, values.GetAttr("name").IsKnown())
	assert.True(t, cty.NumberIntVal(3).RawEquals(values.GetAttr("instance_count")))
}
