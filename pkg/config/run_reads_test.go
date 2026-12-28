package config_test

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// runRead is a read FindRunReads reports, with the source text of its range.
type runRead struct {
	function string
	part     string
	text     string
}

// findRunReads parses source as native HCL and returns the reads FindRunReads reports in it.
func findRunReads(t *testing.T, source string) []runRead {
	t.Helper()

	file, diags := hclsyntax.ParseConfig([]byte(source), "terragrunt.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())

	found, diags := config.FindRunReads(file.Body)
	require.False(t, diags.HasErrors(), diags.Error())

	reads := make([]runRead, 0, len(found))

	for _, read := range found {
		reads = append(reads, runRead{
			function: read.Function,
			part:     read.Part,
			text:     string(read.Range.SliceBytes([]byte(source))),
		})
	}

	return reads
}

func TestFindRunReads(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		source string
		want   []runRead
	}{
		{
			name: "inputs",
			source: `inputs = {
  message = yamldecode(file("config.yml")).message
}
`,
			want: []runRead{{function: "file", part: "inputs", text: `file("config.yml")`}},
		},
		{
			name: "templatefile points at its path",
			source: `inputs = {
  policy = templatefile("policy.json.tftpl", { role = dependency.iam.outputs.role })
}
`,
			want: []runRead{{function: "templatefile", part: "inputs", text: `"policy.json.tftpl"`}},
		},
		{
			name: "generate block",
			source: `generate "provider" {
  path      = "provider.tf"
  if_exists = "overwrite"
  contents  = file("provider.tf")
}
`,
			want: []runRead{{function: "file", part: "generate", text: `file("provider.tf")`}},
		},
		{
			name: "generate attribute",
			source: `generate = {
  backend = {
    path     = "backend.tf"
    contents = join("\n", mark_glob_as_read("*.tf"))
  }
}
`,
			want: []runRead{{function: "mark_glob_as_read", part: "generate", text: `mark_glob_as_read("*.tf")`}},
		},
		{
			name: "remote_state block",
			source: `remote_state {
  backend = "s3"
  config  = { bucket = file("bucket.txt") }
}
`,
			want: []runRead{{function: "file", part: "remote_state", text: `file("bucket.txt")`}},
		},
		{
			name: "hooks and extra_arguments",
			source: `terraform {
  extra_arguments "vars" {
    commands  = ["plan"]
    arguments = [filemd5("vars.tfvars")]
  }

  before_hook "check" {
    commands = ["plan"]
    execute  = ["bash", mark_as_read("check.sh")]
  }

  after_hook "done" {
    commands = ["plan"]
    execute  = ["cat", file("after.txt")]
  }

  error_hook "fail" {
    commands  = ["plan"]
    execute   = ["cat", file("error.txt")]
    on_errors = [".*"]
  }
}
`,
			want: []runRead{
				{function: "filemd5", part: "extra_arguments", text: `filemd5("vars.tfvars")`},
				{function: "mark_as_read", part: "before_hook", text: `mark_as_read("check.sh")`},
				{function: "file", part: "after_hook", text: `file("after.txt")`},
				{function: "file", part: "error_hook", text: `file("error.txt")`},
			},
		},
		{
			name: "variables block",
			source: `variables {
  kind   = "tfvar"
  inputs = { config = file("config.yml") }
}
`,
			want: []runRead{{function: "file", part: "variables", text: `file("config.yml")`}},
		},
		{
			name:   "run attribute",
			source: `download_dir = trimspace(file("dir.txt"))` + "\n",
			want:   []runRead{{function: "file", part: "download_dir", text: `file("dir.txt")`}},
		},
		{
			name: "terraform block that reads a dependency",
			source: `terraform {
  version = "${file("version.txt")}-${dependency.mod.outputs.suffix}"
}
`,
			want: []runRead{{function: "file", part: "terraform", text: `file("version.txt")`}},
		},
		{
			name: "parts the parse evaluates",
			source: `locals {
  config = file("config.yml")
}

terraform_binary = file("binary.txt")

terraform {
  source = file("source.txt")
}

engine {
  source = file("engine.txt")
}

dependency "vpc" {
  config_path  = file("vpc.txt")
  mock_outputs = { id = file("mock.txt") }
}

exclude {
  if      = fileexists("skip")
  actions = ["all"]
}
`,
		},
		{
			name: "file name from a dependency output",
			source: `inputs = {
  config = file(dependency.config.outputs.path)
}
`,
		},
		{
			name: "function that reads no file",
			source: `inputs = {
  name = upper("name")
}
`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := findRunReads(t, tc.source)
			if len(tc.want) == 0 {
				assert.Empty(t, got)

				return
			}

			assert.Equal(t, tc.want, got)
		})
	}
}

func TestFindRunReadsReportsStructure(t *testing.T) {
	t.Parallel()

	const source = `unsupported {}

inputs = {
  config = file("config.yml")
}
`

	file, diags := hclsyntax.ParseConfig([]byte(source), "terragrunt.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())

	reads, structural := config.FindRunReads(file.Body)

	require.Len(t, structural, 1)
	assert.Equal(t, 1, structural[0].Subject.Start.Line)
	require.Len(t, reads, 1)
	assert.Equal(t, "inputs", reads[0].Part)
}

func TestFindRunReadsSkipsJSON(t *testing.T) {
	t.Parallel()

	file, diags := hclparse.NewParser().ParseFromBytes(
		[]byte(`{"inputs": {"config": "${file(\"config.yml\")}"}}`),
		"terragrunt.hcl.json",
	)
	require.NoError(t, diags)

	reads, structural := config.FindRunReads(file.Body)
	require.False(t, structural.HasErrors(), structural.Error())
	assert.Empty(t, reads)
}

// TestFindRunReadsCoversReadingFunctions pins that FindRunReads reports a call to exactly the
// functions of a parse that record the file they are given in FilesRead, so a new reading
// function cannot go unreported.
func TestFindRunReadsCoversReadingFunctions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "target.hcl"), "value = 1\n")

	configPath := filepath.Join(dir, config.DefaultTerragruntConfigPath)
	writeFile(t, configPath, "")

	var (
		recording []string
		reported  []string
	)

	for _, name := range slices.Sorted(maps.Keys(parseFunctions(t, configPath))) {
		if recordsRead(t, configPath, name) {
			recording = append(recording, name)
		}

		if len(findRunReads(t, fmt.Sprintf("inputs = { x = %s() }\n", name))) > 0 {
			reported = append(reported, name)
		}
	}

	require.NotEmpty(t, recording)
	assert.Equal(t, recording, reported)
}

// parseFunctions returns every function a parse of the config at configPath can call that takes
// an argument, by name.
func parseFunctions(t *testing.T, configPath string) map[string]function.Function {
	t.Helper()

	ctx, pctx := newTestParsingContext(t, configPath)

	functions := map[string]function.Function{}

	evalCtx := config.TerragruntEvalContext(
		ctx, logger.CreateLogger(), venvtest.NewOSWithEmptyEnv(), new(config.Store), pctx, configPath,
		hclparse.AnyFunctionCalls(), nil,
	)

	for ; evalCtx != nil; evalCtx = evalCtx.Parent() {
		for name, fn := range evalCtx.Functions {
			if _, ok := functions[name]; ok {
				continue
			}

			if len(fn.Params()) == 0 && fn.VarParam() == nil {
				continue
			}

			functions[name] = fn
		}
	}

	return functions
}

// recordsRead reports whether calling the function name of a parse of the config at configPath
// with arguments naming target.hcl, or the directory holding it with a pattern matching it, records
// a read in FilesRead.
func recordsRead(t *testing.T, configPath, name string) bool {
	t.Helper()

	for _, strs := range [][]string{{"target.hcl"}, {".", "target.hcl"}} {
		ctx, pctx := newTestParsingContext(t, configPath)
		pctx = pctx.WithFileReadTracking()

		evalCtx := config.TerragruntEvalContext(
			ctx, logger.CreateLogger(), venvtest.NewOSWithEmptyEnv(), new(config.Store), pctx, configPath,
			hclparse.AnyFunctionCalls(), nil,
		)

		fn := lookupFunction(evalCtx, name)

		if _, err := fn.Call(functionArgs(fn, strs)); err != nil {
			t.Logf("%s: %v", name, err)
		}

		if pctx.FilesRead.Len() > 0 {
			return true
		}
	}

	return false
}

// lookupFunction returns the function name of evalCtx or of the nearest parent that defines it.
func lookupFunction(evalCtx *hcl.EvalContext, name string) function.Function {
	for ; evalCtx != nil; evalCtx = evalCtx.Parent() {
		if fn, ok := evalCtx.Functions[name]; ok {
			return fn
		}
	}

	panic("lookupFunction: no function " + name)
}

// functionArgs returns an argument for each parameter of fn, and one for its variadic parameter.
// The string parameters take strs in order, repeating the last.
func functionArgs(fn function.Function, strs []string) []cty.Value {
	params := fn.Params()
	if fn.VarParam() != nil {
		params = append(params, *fn.VarParam())
	}

	args := make([]cty.Value, 0, len(params))
	used := 0

	for _, param := range params {
		str := cty.StringVal(strs[min(used, len(strs)-1)])

		switch {
		case param.Type == cty.String || param.Type == cty.DynamicPseudoType:
			args = append(args, str)
			used++
		case param.Type.IsListType() || param.Type.IsSetType():
			args = append(args, cty.ListVal([]cty.Value{str}))
			used++
		case param.Type == cty.Number:
			args = append(args, cty.NumberIntVal(1))
		case param.Type == cty.Bool:
			args = append(args, cty.True)
		default:
			args = append(args, cty.EmptyObjectVal)
		}
	}

	return args
}
