package config_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// TestFeatureFlagDeepMergeHandlesNilDefaults verifies DeepMerge does not panic on nil defaults.
func TestFeatureFlagDeepMergeHandlesNilDefaults(t *testing.T) {
	t.Parallel()

	sourceDefault := cty.MapVal(map[string]cty.Value{
		"enabled": cty.BoolVal(true),
	})
	target := &config.FeatureFlag{Name: "target"}
	source := &config.FeatureFlag{Name: "source", Default: &sourceDefault}

	require.NoError(t, target.DeepMerge(source))

	require.NotNil(t, target.Default)
	assert.Equal(t, sourceDefault, *target.Default)

	require.NoError(t, target.DeepMerge(&config.FeatureFlag{}))
	assert.Equal(t, sourceDefault, *target.Default)
}

func TestParseConfigDeepMergesIncludedFeatureDefaults(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		expected    any
		name        string
		rootDefault string
		unitDefault string
	}{
		{
			name:        "unit bool replaces the included bool",
			rootDefault: "true",
			unitDefault: "false",
			expected:    false,
		},
		{
			name:        "unit number replaces the included number",
			rootDefault: "5",
			unitDefault: "7",
			expected:    json.Number("7"),
		},
		{
			name:        "unit string replaces the included string",
			rootDefault: `"1.0"`,
			unitDefault: `"2.0"`,
			expected:    "2.0",
		},
		{
			name:        "unit string replaces the included map",
			rootDefault: `{ name = "root" }`,
			unitDefault: `"unit"`,
			expected:    "unit",
		},
		{
			name:        "lists append",
			rootDefault: `["root"]`,
			unitDefault: `["unit"]`,
			expected:    []any{"root", "unit"},
		},
		{
			name:        "maps merge key by key",
			rootDefault: `{ root = "a", both = "root" }`,
			unitDefault: `{ unit = "b", both = "unit" }`,
			expected:    map[string]any{"root": "a", "unit": "b", "both": "unit"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v, rootDir := newMemTestDir(t)

			files := map[string]string{
				"root.hcl": `
feature "flag" {
  default = ` + tc.rootDefault + `
}
`,
				filepath.Join("unit", "terragrunt.hcl"): `
include "root" {
  path           = find_in_parent_folders("root.hcl")
  merge_strategy = "deep"
}

feature "flag" {
  default = ` + tc.unitDefault + `
}

inputs = {
  flag = feature.flag.value
}
`,
			}

			for name, contents := range files {
				path := filepath.Join(rootDir, name)
				require.NoError(t, v.FS.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, vfs.WriteFile(v.FS, path, []byte(contents), 0o644))
			}

			unitPath := filepath.Join(rootDir, "unit", config.DefaultTerragruntConfigPath)
			ctx, pctx := newTestParsingContext(t, unitPath)

			s := new(config.Store)

			cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, unitPath)
			require.NoError(t, err)

			assert.Equal(t, tc.expected, cfg.Inputs["flag"])
		})
	}
}
