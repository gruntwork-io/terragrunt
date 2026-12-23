package hclhelper_test

import (
	"errors"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/hclhelper"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

func TestDeferConditionalBranches(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		want    cty.Value
		name    string
		expr    string
		calls   []string
		wantErr bool
	}{
		{
			name:  "true condition",
			expr:  `var.yes ? call("a") : call("b")`,
			want:  cty.StringVal("a"),
			calls: []string{"a"},
		},
		{
			name:  "false condition",
			expr:  `var.no ? call("a") : call("b")`,
			want:  cty.StringVal("b"),
			calls: []string{"b"},
		},
		{
			name:  "failing branch not selected",
			expr:  `var.yes ? call("a") : fail("b")`,
			want:  cty.StringVal("a"),
			calls: []string{"a"},
		},
		{
			name:    "failing branch selected",
			expr:    `var.yes ? fail("a") : call("b")`,
			calls:   []string{"a"},
			wantErr: true,
		},
		{
			name:  "string condition",
			expr:  `var.text ? call("a") : call("b")`,
			want:  cty.StringVal("a"),
			calls: []string{"a"},
		},
		{
			name:  "condition with a function call",
			expr:  `call("c") == "c" ? call("a") : call("b")`,
			want:  cty.StringVal("a"),
			calls: []string{"c", "a"},
		},
		{
			name:  "function argument",
			expr:  `call(var.no ? call("a") : call("b"))`,
			want:  cty.StringVal("b"),
			calls: []string{"b", "b"},
		},
		{
			name:  "template",
			expr:  `"x-${var.yes ? call("a") : call("b")}"`,
			want:  cty.StringVal("x-a"),
			calls: []string{"a"},
		},
		{
			name:  "object in a list",
			expr:  `[{ k = var.yes ? call("a") : call("b") }]`,
			want:  cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{"k": cty.StringVal("a")})}),
			calls: []string{"a"},
		},
		{
			name:  "for expression",
			expr:  `[for x in ["p", "q"] : x == "p" ? call(x) : call("z")]`,
			want:  cty.TupleVal([]cty.Value{cty.StringVal("p"), cty.StringVal("z")}),
			calls: []string{"p", "z"},
		},
		{
			name:  "nested conditional",
			expr:  `var.yes ? (var.no ? call("a") : call("b")) : call("c")`,
			want:  cty.StringVal("b"),
			calls: []string{"b"},
		},
		{
			name:  "conditional chain",
			expr:  `var.no ? call("a") : var.yes ? call("b") : call("c")`,
			want:  cty.StringVal("b"),
			calls: []string{"b"},
		},
		{
			name:  "conditional in a condition",
			expr:  `(var.yes ? call("t") : call("f")) == "t" ? call("a") : call("b")`,
			want:  cty.StringVal("a"),
			calls: []string{"t", "a"},
		},
		{
			name: "try around a failing branch",
			expr: `try(var.yes ? fail("a") : call("b"), "fallback")`,
			want: cty.StringVal("fallback"),
			// try evaluates its arguments once for the result type and once for the value.
			calls: []string{"a", "a"},
		},
		{
			name:  "template directive",
			expr:  `"%{ if var.no }${call("a")}%{ else }${call("b")}%{ endif }"`,
			want:  cty.StringVal("b"),
			calls: []string{"b"},
		},
		{
			name: "index key",
			expr: `["p", "q"][var.yes ? 0 : call("1")]`,
			want: cty.StringVal("p"),
		},
		{
			name: "object key",
			expr: `{ var.yes ? "k" : call("x") = "v" }`,
			want: cty.ObjectVal(map[string]cty.Value{"k": cty.StringVal("v")}),
		},
		{
			name: "template directive condition",
			expr: `"%{ if var.no ? call("x") == "x" : true }a%{ endif }"`,
			want: cty.StringVal("a"),
		},
		{
			name: "skipped branch result type",
			expr: `var.yes ? 8080 : call("x")`,
			want: cty.StringVal("8080"),
		},
		{
			name:    "skipped branch with an inconsistent type",
			expr:    `var.yes ? call("a") : [call("b")]`,
			calls:   []string{"a"},
			wantErr: true,
		},
		{
			name:  "type check in a selected branch",
			expr:  `var.no ? "a" : probe("b")`,
			want:  cty.StringVal("b"),
			calls: []string{"type b"},
		},
		{
			name: "type check in a skipped branch",
			expr: `var.yes ? "a" : probe("b")`,
			want: cty.StringVal("a"),
		},
		{
			name: "skipped try",
			expr: `var.yes ? 8080 : try(var.missing, "y")`,
			want: cty.StringVal("8080"),
		},
		{
			name: "skipped try with a function call",
			expr: `var.yes ? 8080 : try(call(var.missing), "y")`,
			want: cty.StringVal("8080"),
		},
		{
			name: "skipped branch marks",
			expr: `var.yes ? "a" : keep(var.secret)`,
			want: cty.StringVal("a").Mark("sensitive"),
		},
		{
			name: "skipped unmark",
			expr: `var.yes ? "a" : unmark(var.secret)`,
			want: cty.StringVal("a"),
		},
		{
			name: "skipped unmark with a function call",
			expr: `var.yes ? "a" : unmark(call("x"))`,
			want: cty.StringVal("a"),
		},
		{
			name: "skipped mark",
			expr: `var.yes ? "a" : mark("x")`,
			want: cty.StringVal("a").Mark("sensitive"),
		},
		{
			name: "unknown condition",
			expr: `var.unknown ? call("a") : call("b")`,
			want: cty.UnknownVal(cty.String),
		},
		{
			name:    "null condition",
			expr:    `var.null ? call("a") : call("b")`,
			wantErr: true,
		},
		{
			name:    "condition error",
			expr:    `var.missing ? call("a") : call("b")`,
			wantErr: true,
		},
		{
			name:  "marked condition",
			expr:  `var.marked ? call("a") : call("b")`,
			want:  cty.StringVal("a").Mark("sensitive"),
			calls: []string{"a"},
		},
		{
			name: "branches without function calls",
			expr: `var.yes ? 1 : "a"`,
			want: cty.StringVal("1"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls []string

			got, err := evalDeferred(t, tc.expr, conditionalEvalContext(&calls))
			assert.Equal(t, tc.calls, calls)

			if tc.wantErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.True(t, tc.want.RawEquals(got), "got %#v", got)
		})
	}
}

func TestDeferConditionalBranchesDiagnosticVariables(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		expr string
	}{
		{
			name: "null condition",
			expr: `var.null ? call("a") : call("b")`,
		},
		{
			name: "inconsistent result types",
			expr: `var.yes ? call("a") : [call("b")]`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls []string

			_, err := evalDeferred(t, tc.expr, conditionalEvalContext(&calls))

			var diags hcl.Diagnostics

			require.ErrorAs(t, err, &diags)
			require.Len(t, diags, 1)
			require.NotNil(t, diags[0].Expression)

			vars := diags[0].Expression.Variables()
			require.Len(t, vars, 1)
			assert.Equal(t, "var", vars[0].RootName())
		})
	}
}

func evalDeferred(t *testing.T, expr string, evalCtx *hcl.EvalContext) (cty.Value, error) {
	t.Helper()

	file, diags := hclsyntax.ParseConfig([]byte("value = "+expr), "terragrunt.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())

	hclhelper.DeferConditionalBranches(file)

	attrs, diags := file.Body.JustAttributes()
	require.False(t, diags.HasErrors(), diags.Error())
	require.Contains(t, attrs, "value")

	val, diags := attrs["value"].Expr.Value(evalCtx)
	if diags.HasErrors() {
		return val, diags
	}

	return val, nil
}

func conditionalEvalContext(calls *[]string) *hcl.EvalContext {
	record := func(fail bool) function.Function {
		return function.New(&function.Spec{
			Params: []function.Parameter{{Name: "name", Type: cty.String}},
			Type:   function.StaticReturnType(cty.String),
			Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
				*calls = append(*calls, args[0].AsString())

				if fail {
					return cty.NilVal, errors.New("call failed")
				}

				return args[0], nil
			},
		})
	}

	return &hcl.EvalContext{
		Functions: map[string]function.Function{
			"call": record(false),
			"fail": record(true),
			"try":  tryfunc.TryFunc,
			"keep": function.New(&function.Spec{
				Params: []function.Parameter{{Name: "value", Type: cty.String, AllowMarked: true}},
				Type:   function.StaticReturnType(cty.String),
				Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
					return args[0], nil
				},
			}),
			"mark": function.New(&function.Spec{
				Params: []function.Parameter{{Name: "value", Type: cty.String, AllowMarked: true, AllowUnknown: true}},
				Type:   function.StaticReturnType(cty.String),
				Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
					return args[0].Mark("sensitive"), nil
				},
			}),
			"unmark": function.New(&function.Spec{
				Params: []function.Parameter{{Name: "value", Type: cty.String, AllowMarked: true, AllowUnknown: true}},
				Type:   function.StaticReturnType(cty.String),
				Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
					val, _ := args[0].UnmarkDeep()

					return val, nil
				},
			}),
			"probe": function.New(&function.Spec{
				Params: []function.Parameter{{Name: "name", Type: cty.String}},
				Type: func(args []cty.Value) (cty.Type, error) {
					if args[0].IsKnown() {
						*calls = append(*calls, "type "+args[0].AsString())
					}

					return cty.String, nil
				},
				Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
					return args[0], nil
				},
			}),
		},
		Variables: map[string]cty.Value{
			"var": cty.ObjectVal(map[string]cty.Value{
				"yes":     cty.True,
				"no":      cty.False,
				"text":    cty.StringVal("true"),
				"unknown": cty.UnknownVal(cty.Bool),
				"null":    cty.NullVal(cty.Bool),
				"marked":  cty.True.Mark("sensitive"),
				"secret":  cty.StringVal("s").Mark("sensitive"),
			}),
		},
	}
}
