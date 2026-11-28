package config

import (
	"cmp"
	"slices"

	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/patch"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// InputsRead is a call to a file-reading function in an inputs attribute.
type InputsRead struct {
	// Function is the name of the function called.
	Function string
	// Range is the expression that names the file read: the path argument of templatefile, since
	// the rest of that call may render dependency outputs and stays where it is, and the whole call
	// of any other function.
	Range hcl.Range
}

// FindInputsReads returns the calls to file-reading functions in the inputs attribute of body and in the inputs
// attribute of each of its variables blocks, in source order, including calls nested in other expressions. Terragrunt
// evaluates both after it builds the run queue, so these reads never reach [ParsingContext.FilesRead] and reading
// filters cannot see them. A call whose file name depends on a dependency output is left out: locals cannot reference
// dependency outputs, so that read cannot move. The result is nil when body is not native HCL syntax, as a JSON
// config is.
func FindInputsReads(body hcl.Body) ([]InputsRead, hcl.Diagnostics) {
	syntaxBody, ok := body.(*hclsyntax.Body)
	if !ok {
		return nil, nil
	}

	attrs := make([]*hclsyntax.Attribute, 0, 1)

	if attr, ok := syntaxBody.Attributes[MetadataInputs]; ok {
		attrs = append(attrs, attr)
	}

	for _, block := range syntaxBody.Blocks {
		if block.Type != MetadataVariables {
			continue
		}

		if attr, ok := block.Body.Attributes[MetadataInputs]; ok {
			attrs = append(attrs, attr)
		}
	}

	var (
		reads []InputsRead
		diags hcl.Diagnostics
	)

	for _, attr := range attrs {
		calls, attrDiags := findReadCalls(attr.Expr, fileReadingFunctions)
		diags = append(diags, attrDiags...)

		for _, call := range calls {
			reads = append(reads, InputsRead{Function: call.Name, Range: fileExpression(call).Range()})
		}
	}

	slices.SortFunc(reads, func(a, b InputsRead) int {
		return cmp.Compare(a.Range.Start.Byte, b.Range.Start.Byte)
	})

	return reads, diags
}

// findReadCalls returns the calls in node to the functions in functions, in the order the walk of node visits them,
// leaving out a call whose file name depends on a dependency output.
func findReadCalls(
	node hclsyntax.Node,
	functions map[string]struct{},
) ([]*hclsyntax.FunctionCallExpr, hcl.Diagnostics) {
	var calls []*hclsyntax.FunctionCallExpr

	diags := hclsyntax.VisitAll(node, func(node hclsyntax.Node) hcl.Diagnostics {
		call, ok := node.(*hclsyntax.FunctionCallExpr)
		if !ok {
			return nil
		}

		if _, ok := functions[call.Name]; !ok {
			return nil
		}

		if referencesDependency(fileExpression(call)) {
			return nil
		}

		calls = append(calls, call)

		return nil
	})

	return calls, diags
}

// fileExpression returns the expression of call that names the file it reads, as [InputsRead.Range]
// describes. A templatefile call with no arguments, which parses but cannot evaluate, is the expression itself.
func fileExpression(call *hclsyntax.FunctionCallExpr) hclsyntax.Expression {
	if call.Name == patch.FuncNameTemplateFile && len(call.Args) > 0 {
		return call.Args[0]
	}

	return call
}

// referencesDependency reports whether expr reads a dependency output.
func referencesDependency(expr hclsyntax.Expression) bool {
	for _, traversal := range expr.Variables() {
		if traversal.RootName() == MetadataDependency {
			return true
		}
	}

	return false
}

// fileReadingFunctions is the set of functions that record the file they read in [ParsingContext.FilesRead].
var fileReadingFunctions = fileReadingFunctionSet()

func fileReadingFunctionSet() map[string]struct{} {
	names := slices.Concat(patch.ReadingFunctionNames(), []string{
		FuncNameReadTerragruntConfig,
		FuncNameReadTfvarsFile,
		FuncNameSopsDecryptFile,
		FuncNameMarkAsRead,
		FuncNameMarkGlobAsRead,
	})

	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}

	return set
}
