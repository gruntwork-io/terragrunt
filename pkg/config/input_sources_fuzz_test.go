package config_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/runner/run"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/view"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
)

// FuzzResolveRunConfig resolves a unit config that includes root.hcl and has an autoinclude file, with the
// variables-block experiment on, from arbitrary contents of all three files.
//
// Asserts that resolving never panics. When it succeeds, asserts that each input passed as a TF_VAR_ environment
// variable has a source whose ranges lie within its file, and that the variables-block tip renders for that input
// when it is over [run.MaxTFVarSize].
func FuzzResolveRunConfig(f *testing.F) {
	const includeRoot = `
include "root" {
  path = find_in_parent_folders("root.hcl")
}
`

	seeds := []struct {
		unit, root, autoInclude string
	}{
		{},
		{unit: `inputs = { name = "value" }`},
		{unit: "inputs = {\n  \"quoted\" = \"value\"\n  multi = [\n    1,\n    2,\n  ]\n}\n"},
		{unit: `inputs = merge({ name = "value" }, {})`},
		{unit: "locals {\n  name = \"value\"\n}\n\ninputs = { (local.name) = local.name }\n"},
		{unit: "variables {\n  inputs = { name = \"value\" }\n}\n"},
		{unit: "variables {\n  kind   = \"tfvar\"\n  inputs = { name = \"value\" }\n}\n"},
		{unit: "variables {\n  kind   = \"json\"\n  inputs = { name = \"value\" }\n}\n"},
		{unit: "variables {\n  nullable = true\n  inputs   = { name = null }\n}\n"},
		{unit: "variables {\n  inputs = null\n}\n"},
		{unit: "variables {\n  kind = \"tfvar\"\n}\n"},
		{unit: "inputs = { name = \"first\" }\n\nvariables {\n  inputs = { name = \"second\" }\n}\n"},
		{unit: "inputs = { name = \"héllo wörld\" }\n"},
		{
			unit: includeRoot + "inputs = { name = \"unit\" }\n",
			root: "inputs = { name = \"root\", other = \"root\" }\n\nvariables {\n  inputs = { from_root = 1 }\n}\n",
		},
		{
			unit: includeRoot + "\nvariables {\n  inputs = { name = { nested = \"unit\" } }\n}\n",
			root: "inputs = { name = { nested = \"root\", other = \"root\" } }\n",
		},
		{
			unit: strings.Replace(includeRoot, "\n}", "\n  merge_strategy = \"deep\"\n}", 1),
			root: "inputs = { name = { nested = \"root\" } }\n",
		},
		{
			unit:        `inputs = { name = "unit" }`,
			autoInclude: "inputs = { name = \"stack\" }\n\nvariables {\n  inputs = { other = \"stack\" }\n}\n",
		},
		{unit: includeRoot, root: "variables {\n  kind = \"tfvar\"\n}\n"},
		{unit: `inputs = { name = "unit" }`, autoInclude: "variables {\n  kind = \"tfvar\"\n}\n"},
	}

	for _, seed := range seeds {
		f.Add(seed.unit, seed.root, seed.autoInclude)
	}

	f.Fuzz(func(t *testing.T, unit, root, autoInclude string) {
		v, cfgPath := newVariablesFixture(t, map[string]string{
			config.DefaultTerragruntConfigPath: unit,
			"root.hcl":                         root,
			filepath.Join("unit", config.DefaultAutoIncludeFile): autoInclude,
		})

		ctx, pctx := newTestParsingContext(t, cfgPath)
		require.NoError(t, pctx.Experiments.EnableExperiment(experiment.VariablesBlock))

		l := logger.CreateLogger()

		cfg, err := new(config.Store).ResolveRunConfig(ctx, l, v, pctx, cfgPath)
		if err != nil {
			return
		}

		runCfg := cfg.ToRunConfig(l, v.FS)
		render := view.NewHumanRender(v, true)

		for name := range runCfg.Inputs {
			source, found := runCfg.InputSources[name]
			require.True(t, found, "no source for input %q", name)
			require.NotEmpty(t, source.Subject.Filename, "no source for input %q", name)
			requireRangeInSource(t, source.Subject, source.Source)

			if source.Definition != (hcl.Range{}) {
				requireRangeInSource(t, source.Definition, source.Source)
			}

			envVar := "TF_VAR_" + name

			_, shown, err := run.TFVarSizeTipMessage(
				render,
				map[string]string{envVar: strings.Repeat("x", run.MaxTFVarSize)},
				map[string]runcfg.InputSource{name: source},
			)
			require.NoError(t, err)
			require.True(t, shown, "no tip for input %q", name)
		}
	})
}

// requireRangeInSource requires that r spans bytes of source.
func requireRangeInSource(t *testing.T, r hcl.Range, source []byte) {
	t.Helper()

	require.LessOrEqual(t, 0, r.Start.Byte, "range %s", r)
	require.LessOrEqual(t, r.Start.Byte, r.End.Byte, "range %s", r)
	require.LessOrEqual(t, r.End.Byte, len(source), "range %s", r)
}
