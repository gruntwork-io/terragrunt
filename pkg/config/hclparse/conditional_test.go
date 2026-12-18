package hclparse_test

import (
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

func TestParseEvaluatesOnlyTheSelectedConditionalBranch(t *testing.T) {
	t.Parallel()

	const (
		configPath = "/unit/terragrunt.hcl"
		content    = `
value = var.enabled ? call("top") : call("unselected")

locals {
  value = !var.enabled ? call("unselected") : call("local")
}
`
	)

	fsys := vfs.NewMemMapFS()
	require.NoError(t, vfs.WriteFile(fsys, configPath, []byte(content), 0o644))

	parser := hclparse.NewParser()

	for range 2 {
		file, err := parser.ParseFromFile(fsys, configPath)
		require.NoError(t, err)

		var calls []string

		evalCtx := recordingEvalContext(&calls)

		content, _, diags := file.Body.PartialContent(&hcl.BodySchema{
			Attributes: []hcl.AttributeSchema{{Name: "value", Required: true}},
		})
		require.False(t, diags.HasErrors(), diags.Error())

		top, diags := content.Attributes["value"].Expr.Value(evalCtx)
		require.False(t, diags.HasErrors(), diags.Error())
		assert.Equal(t, cty.StringVal("top"), top)

		blocks, err := file.Blocks("locals", false)
		require.NoError(t, err)
		require.Len(t, blocks, 1)

		locals, err := blocks[0].JustAttributes()
		require.NoError(t, err)
		require.Len(t, locals, 1)

		local, err := locals[0].Value(evalCtx)
		require.NoError(t, err)
		assert.Equal(t, cty.StringVal("local"), local)

		assert.Equal(t, []string{"top", "local"}, calls)
	}
}

func recordingEvalContext(calls *[]string) *hcl.EvalContext {
	return &hcl.EvalContext{
		Functions: map[string]function.Function{
			"call": function.New(&function.Spec{
				Params: []function.Parameter{{Name: "name", Type: cty.String}},
				Type:   function.StaticReturnType(cty.String),
				Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
					*calls = append(*calls, args[0].AsString())

					return args[0], nil
				},
			}),
		},
		Variables: map[string]cty.Value{
			"var": cty.ObjectVal(map[string]cty.Value{"enabled": cty.True}),
		},
	}
}
