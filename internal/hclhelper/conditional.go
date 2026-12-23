package hclhelper

import (
	"bytes"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/customdecode"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"
)

// DeferConditionalBranches makes each conditional in file with a function call in a branch a [LazyConditionalExpr].
func DeferConditionalBranches(file *hcl.File) {
	// A conditional needs a "?" token or a "%{" template directive.
	if bytes.IndexByte(file.Bytes, '?') < 0 && !bytes.Contains(file.Bytes, []byte("%{")) {
		return
	}

	var (
		fields []*hclsyntax.Expression
		calls  []*hclsyntax.FunctionCallExpr
	)

	diags := hclsyntax.VisitAll(file.Body.(*hclsyntax.Body), func(node hclsyntax.Node) hcl.Diagnostics {
		if call, ok := node.(*hclsyntax.FunctionCallExpr); ok {
			calls = append(calls, call)
		}

		fields = appendConditionalFields(fields, node)

		return nil
	})
	if diags.HasErrors() {
		panic("hclhelper.DeferConditionalBranches: a visitor that reports nothing reported " + diags.Error())
	}

	for _, field := range fields {
		cond := (*field).(*hclsyntax.ConditionalExpr)
		lazy := &LazyConditionalExpr{
			ConditionalExpr: cond,
			trueFunctions:   functionsIn(cond.TrueResult.Range(), calls),
			falseFunctions:  functionsIn(cond.FalseResult.Range(), calls),
		}

		if len(lazy.trueFunctions) > 0 || len(lazy.falseFunctions) > 0 {
			*field = lazy
		}
	}
}

// LazyConditionalExpr is a conditional that evaluates a skipped branch with stub functions.
type LazyConditionalExpr struct {
	*hclsyntax.ConditionalExpr
	trueFunctions  []string
	falseFunctions []string
}

// Value evaluates the condition once, then the conditional with stub functions in each skipped branch.
func (expr *LazyConditionalExpr) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	cond, condDiags := expr.Condition.Value(ctx)
	trueSelected, falseSelected := selectedBranches(cond, condDiags)

	resolved := &hclsyntax.ConditionalExpr{
		Condition:   &evaluatedExpr{Expression: expr.Condition, val: cond, diags: condDiags},
		TrueResult:  skipUnselected(expr.TrueResult, expr.trueFunctions, trueSelected),
		FalseResult: skipUnselected(expr.FalseResult, expr.falseFunctions, falseSelected),
		SrcRange:    expr.SrcRange,
	}

	val, diags := resolved.Value(ctx)

	for _, diag := range diags {
		if diag.Expression == resolved {
			diag.Expression = expr
		}
	}

	return val, diags
}

// evaluatedExpr is an expression with a value that is already evaluated.
type evaluatedExpr struct {
	hclsyntax.Expression
	val   cty.Value
	diags hcl.Diagnostics
}

func (expr *evaluatedExpr) Value(*hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	return expr.val, expr.diags
}

// skippedExpr is a branch that evaluates with stub functions.
type skippedExpr struct {
	hclsyntax.Expression
	functions []string
}

// Value evaluates the branch with stubs in place of its functions, except the functions that run in a skipped branch.
func (expr *skippedExpr) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	child := ctx.NewChild()
	child.Functions = make(map[string]function.Function, len(expr.functions))

	for _, name := range expr.functions {
		fn, ok := contextFunction(ctx, name)
		if !ok || runsInSkippedBranch(fn) {
			continue
		}

		child.Functions[name] = stubFunction(fn)
	}

	return expr.Expression.Value(child)
}

// appendConditionalFields appends to fields each field of node that holds a conditional expression.
func appendConditionalFields(fields []*hclsyntax.Expression, node hclsyntax.Node) []*hclsyntax.Expression {
	switch node := node.(type) {
	case *hclsyntax.Attribute:
		return appendIfConditional(fields, &node.Expr)
	case *hclsyntax.ParenthesesExpr:
		return appendIfConditional(fields, &node.Expression)
	case *hclsyntax.TemplateWrapExpr:
		return appendIfConditional(fields, &node.Wrapped)
	case *hclsyntax.IndexExpr:
		return appendIfConditional(fields, &node.Key)
	case *hclsyntax.ObjectConsKeyExpr:
		return appendIfConditional(fields, &node.Wrapped)
	case *hclsyntax.ConditionalExpr:
		return appendIfConditional(fields, &node.Condition, &node.TrueResult, &node.FalseResult)
	case *hclsyntax.ForExpr:
		return appendIfConditional(fields, &node.CollExpr, &node.KeyExpr, &node.ValExpr, &node.CondExpr)
	case *hclsyntax.FunctionCallExpr:
		for i := range node.Args {
			fields = appendIfConditional(fields, &node.Args[i])
		}
	case *hclsyntax.TupleConsExpr:
		for i := range node.Exprs {
			fields = appendIfConditional(fields, &node.Exprs[i])
		}
	case *hclsyntax.TemplateExpr:
		for i := range node.Parts {
			fields = appendIfConditional(fields, &node.Parts[i])
		}
	case *hclsyntax.ObjectConsExpr:
		for i := range node.Items {
			fields = appendIfConditional(fields, &node.Items[i].ValueExpr)
		}
	}

	return fields
}

func appendIfConditional(fields []*hclsyntax.Expression, candidates ...*hclsyntax.Expression) []*hclsyntax.Expression {
	for _, candidate := range candidates {
		if _, ok := (*candidate).(*hclsyntax.ConditionalExpr); ok {
			fields = append(fields, candidate)
		}
	}

	return fields
}

func functionsIn(rng hcl.Range, calls []*hclsyntax.FunctionCallExpr) []string {
	var names []string

	for _, call := range calls {
		callRange := call.Range()
		if callRange.Start.Byte < rng.Start.Byte || callRange.End.Byte > rng.End.Byte || slices.Contains(names, call.Name) {
			continue
		}

		names = append(names, call.Name)
	}

	return names
}

// selectedBranches reports the branch cond selects, and neither when cond has errors or is not a known bool.
func selectedBranches(cond cty.Value, diags hcl.Diagnostics) (trueSelected, falseSelected bool) {
	cond, _ = cond.Unmark()

	if diags.HasErrors() || !cond.IsKnown() || cond.IsNull() {
		return false, false
	}

	cond, err := convert.Convert(cond, cty.Bool)
	if err != nil {
		return false, false
	}

	return cond.True(), cond.False()
}

func skipUnselected(branch hclsyntax.Expression, functions []string, selected bool) hclsyntax.Expression {
	if selected || len(functions) == 0 {
		return branch
	}

	return &skippedExpr{Expression: branch, functions: functions}
}

func contextFunction(ctx *hcl.EvalContext, name string) (function.Function, bool) {
	for ; ctx != nil; ctx = ctx.Parent() {
		if fn, ok := ctx.Functions[name]; ok {
			return fn, true
		}
	}

	return function.Function{}, false
}

// runsInSkippedBranch reports whether fn takes an expression or allows marked unknown values in all its parameters.
func runsInSkippedBranch(fn function.Function) bool {
	params := fn.Params()
	if varParam := fn.VarParam(); varParam != nil {
		params = append(params, *varParam)
	}

	takesExpression := slices.ContainsFunc(params, func(param function.Parameter) bool {
		return customdecode.CustomExpressionDecoderForType(param.Type) != nil
	})
	handlesMarks := len(params) > 0 && !slices.ContainsFunc(params, func(param function.Parameter) bool {
		return !param.AllowMarked || !param.AllowUnknown
	})

	return takesExpression || handlesMarks
}

// stubFunction returns fn with an unknown result that keeps the argument marks, typed from the argument types alone.
func stubFunction(fn function.Function) function.Function {
	params := fn.Params()
	for i := range params {
		params[i].AllowMarked = false
	}

	varParam := fn.VarParam()
	if varParam != nil {
		varParam.AllowMarked = false
	}

	return function.New(&function.Spec{
		Params:   params,
		VarParam: varParam,
		Type: func(args []cty.Value) (cty.Type, error) {
			types := make([]cty.Type, len(args))
			for i, arg := range args {
				types[i] = arg.Type()
			}

			return fn.ReturnType(types)
		},
		Impl: func(_ []cty.Value, retType cty.Type) (cty.Value, error) {
			return cty.UnknownVal(retType), nil
		},
	})
}
