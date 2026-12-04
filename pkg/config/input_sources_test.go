package config_test

import (
	"path/filepath"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
)

// shownInputSource is a [runcfg.InputSource] as its source text shows it.
type shownInputSource struct {
	file       string
	subject    string
	definition string
	setter     runcfg.InputSetter
	inputFile  runcfg.InputFile
}

func TestToRunConfigInputSources(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		files    map[string]string
		expected map[string]shownInputSource
		name     string
	}{
		{
			name: "the inputs attribute",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `
inputs = {
  policy = "fake-policy"
  "region" = "us-east-1"
}
`,
			},
			expected: map[string]shownInputSource{
				"policy": {
					file:       config.DefaultTerragruntConfigPath,
					subject:    "policy",
					definition: `policy = "fake-policy"`,
				},
				"region": {
					file:       config.DefaultTerragruntConfigPath,
					subject:    `"region"`,
					definition: `"region" = "us-east-1"`,
				},
			},
		},
		{
			name: "a computed inputs map",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `
inputs = merge({ policy = "fake-policy" }, {})
`,
			},
			expected: map[string]shownInputSource{
				"policy": {file: config.DefaultTerragruntConfigPath, subject: "inputs"},
			},
		},
		{
			name: "an env variables block, leaving out a tfvar one",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `
variables {
  kind   = "tfvar"
  inputs = { region = "us-east-1" }
}

variables {
  inputs = { policy = "fake-policy" }
}
`,
			},
			expected: map[string]shownInputSource{
				"policy": {
					file:       config.DefaultTerragruntConfigPath,
					subject:    "policy",
					definition: `policy = "fake-policy"`,
					setter:     runcfg.SetByVariablesBlock,
				},
			},
		},
		{
			name: "a unit overrides an include with a shallow merge",
			files: map[string]string{
				"root.hcl": `
inputs = {
  policy = "root-policy"
  region = "us-east-1"
}
`,
				config.DefaultTerragruntConfigPath: `
include "root" {
  path = find_in_parent_folders("root.hcl")
}

inputs = {
  policy = "unit-policy"
}
`,
			},
			expected: map[string]shownInputSource{
				"policy": {
					file:       config.DefaultTerragruntConfigPath,
					subject:    "policy",
					definition: `policy = "unit-policy"`,
				},
				"region": {file: "root.hcl", subject: "region", definition: `region = "us-east-1"`},
			},
		},
		{
			name: "a unit overrides an include with a deep merge",
			files: map[string]string{
				"root.hcl": `
inputs = {
  policy = { root = "fake-policy" }
}
`,
				config.DefaultTerragruntConfigPath: `
include "root" {
  path           = find_in_parent_folders("root.hcl")
  merge_strategy = "deep"
}

inputs = {
  policy = { unit = "fake-policy" }
}
`,
			},
			expected: map[string]shownInputSource{
				"policy": {
					file:       config.DefaultTerragruntConfigPath,
					subject:    "policy",
					definition: `policy = { unit = "fake-policy" }`,
				},
			},
		},
		{
			name: "an autoinclude overrides a unit",
			files: map[string]string{
				filepath.Join("unit", config.DefaultAutoIncludeFile): `
inputs = {
  policy = "stack-policy"
}
`,
				config.DefaultTerragruntConfigPath: `
inputs = {
  policy = "unit-policy"
}
`,
			},
			expected: map[string]shownInputSource{
				"policy": {
					file:       config.DefaultAutoIncludeFile,
					subject:    "policy",
					definition: `policy = "stack-policy"`,
					inputFile:  runcfg.InputInAutoInclude,
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := parseVariablesFixture(t, tc.files, variablesExperimentOn)
			require.NoError(t, err)

			runCfg := cfg.ToRunConfig(logger.CreateLogger(), venv.MemVenv().FS)

			shown := make(map[string]shownInputSource, len(runCfg.InputSources))

			for name := range runCfg.InputSources {
				source := runCfg.InputSources[name]

				shown[name] = shownInputSource{
					file:       filepath.Base(source.Subject.Filename),
					subject:    sourceText(&source, source.Subject),
					definition: sourceText(&source, source.Definition),
					setter:     source.Setter,
					inputFile:  source.File,
				}
			}

			assert.Equal(t, tc.expected, shown)
		})
	}
}

// sourceText returns the text of rng in the file source is in.
func sourceText(source *runcfg.InputSource, rng hcl.Range) string {
	return string(source.Source[rng.Start.Byte:rng.End.Byte])
}
