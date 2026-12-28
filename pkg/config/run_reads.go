package config

import (
	"cmp"
	"slices"

	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/patch"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// RunRead is a call to a file-reading function in a part of a config that only a run evaluates.
type RunRead struct {
	// Function is the name of the function called.
	Function string
	// Part is the block or attribute the call is in: the innermost block, such as `generate` or `before_hook`, or the
	// top-level attribute, such as `inputs`.
	Part string
	// Range is the expression that names the file read: the path argument of templatefile, since the rest of that call
	// may render dependency outputs and stays where it is, and the whole call of any other function.
	Range hcl.Range
}

// FindRunReads returns the calls to file-reading functions in the parts of the config body that only a run evaluates,
// in source order, including calls nested in other expressions. Terragrunt evaluates these parts after it builds the
// run queue, so their reads never reach [ParsingContext.FilesRead] and reading filters cannot see them.
//
// The parts are those the run decodes and the parse never does. FindRunReads finds them by running that decode over
// body while evaluating no expression, so it calls no function of body.
//
// A call whose file name depends on a dependency output is left out: locals cannot reference dependency outputs, so
// that read cannot move. Expressions that are not native HCL syntax, as in a JSON config, are skipped.
//
// Returns the diagnostics of the structure of body, such as an unsupported block, which the parse reports too.
func FindRunReads(body hcl.Body) ([]RunRead, hcl.Diagnostics) {
	rec := &exprRecorder{evaluated: map[hcl.Range]struct{}{}}
	c := &UnitConfig{}

	diags := c.decodeBlocks(nil, recordingBody{Body: body, rec: rec})
	rec.recording = true

	diags = append(diags, c.decodeRunOnly(nil, &RunBodies{})...)

	var reads []RunRead

	for _, recorded := range rec.exprs {
		syntax, ok := recorded.expr.(hclsyntax.Expression)
		if !ok {
			continue
		}

		walkNodes(syntax, func(node hclsyntax.Node) {
			call, ok := node.(*hclsyntax.FunctionCallExpr)
			if !ok {
				return
			}

			if _, ok := fileReadingFunctions[call.Name]; !ok {
				return
			}

			file := fileExpression(call)
			if referencesDependency(file) {
				return
			}

			reads = append(reads, RunRead{Function: call.Name, Part: recorded.part, Range: file.Range()})
		})
	}

	slices.SortFunc(reads, func(a, b RunRead) int {
		return cmp.Compare(a.Range.Start.Byte, b.Range.Start.Byte)
	})

	return reads, rec.structural(diags)
}

// exprRecorder holds the expressions a decode over a [recordingBody] evaluated.
type exprRecorder struct {
	// evaluated is the range of every expression the decode evaluated, recording or not.
	evaluated map[hcl.Range]struct{}
	// exprs is the expressions evaluated while recording, in the order the decode evaluated them.
	exprs []recordedExpr
	// recording reports whether an evaluated expression is added to exprs.
	recording bool
}

// structural returns diags without those of converting the unknown value of an evaluated expression, which
// [gohcl.DecodeExpression] reports with the expression's range as their context.
func (r *exprRecorder) structural(diags hcl.Diagnostics) hcl.Diagnostics {
	return slices.DeleteFunc(diags, func(diag *hcl.Diagnostic) bool {
		if diag.Context == nil {
			return false
		}

		_, ok := r.evaluated[*diag.Context]

		return ok
	})
}

// recordedExpr is an expression a decode evaluated.
type recordedExpr struct {
	// expr is the expression as parsed.
	expr hcl.Expression
	// part is the part of the config expr is in, as [RunRead.Part] names it.
	part string
}

// recordingBody is a body whose attribute expressions record themselves when evaluated, evaluating nothing.
type recordingBody struct {
	hcl.Body

	// rec is where the expressions record themselves.
	rec *exprRecorder
	// part is the type of the innermost block the body is in, empty for the top level of a config.
	part string
}

func (b recordingBody) Content(schema *hcl.BodySchema) (*hcl.BodyContent, hcl.Diagnostics) {
	content, diags := b.Body.Content(schema)

	return b.wrapContent(content), diags
}

func (b recordingBody) PartialContent(schema *hcl.BodySchema) (*hcl.BodyContent, hcl.Body, hcl.Diagnostics) {
	content, remain, diags := b.Body.PartialContent(schema)

	return b.wrapContent(content), recordingBody{Body: remain, rec: b.rec, part: b.part}, diags
}

func (b recordingBody) JustAttributes() (hcl.Attributes, hcl.Diagnostics) {
	attrs, diags := b.Body.JustAttributes()

	return b.wrapAttributes(attrs), diags
}

// wrapContent returns a copy of content whose attributes and blocks record through b.
func (b recordingBody) wrapContent(content *hcl.BodyContent) *hcl.BodyContent {
	wrapped := *content
	wrapped.Attributes = b.wrapAttributes(content.Attributes)
	wrapped.Blocks = make(hcl.Blocks, 0, len(content.Blocks))

	for _, block := range content.Blocks {
		nested := *block
		nested.Body = recordingBody{Body: block.Body, rec: b.rec, part: block.Type}
		wrapped.Blocks = append(wrapped.Blocks, &nested)
	}

	return &wrapped
}

// wrapAttributes returns copies of attrs whose expressions record through b. An attribute at the top level of a
// config is its own part.
func (b recordingBody) wrapAttributes(attrs hcl.Attributes) hcl.Attributes {
	wrapped := make(hcl.Attributes, len(attrs))

	for name, attr := range attrs {
		part := cmp.Or(b.part, name)

		recording := *attr
		recording.Expr = recordingExpr{Expression: attr.Expr, rec: b.rec, part: part}
		wrapped[name] = &recording
	}

	return wrapped
}

// recordingExpr is an expression that records itself when evaluated and evaluates to an unknown value.
type recordingExpr struct {
	hcl.Expression

	// rec is where the expression records itself.
	rec *exprRecorder
	// part is the part of the config the expression is in, as [RunRead.Part] names it.
	part string
}

func (e recordingExpr) Value(*hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	e.rec.evaluated[e.Range()] = struct{}{}

	if e.rec.recording {
		e.rec.exprs = append(e.rec.exprs, recordedExpr{expr: e.Expression, part: e.part})
	}

	return cty.DynamicVal, nil
}

// fileExpression returns the expression of call that names the file it reads, as [RunRead.Range] describes. A
// templatefile call with no arguments, which parses but cannot evaluate, is the expression itself.
func fileExpression(call *hclsyntax.FunctionCallExpr) hclsyntax.Expression {
	if call.Name == patch.FuncNameTemplateFile && len(call.Args) > 0 {
		return call.Args[0]
	}

	return call
}

// referencesDependency reports whether expr reads a dependency output.
func referencesDependency(expr hclsyntax.Expression) bool {
	return slices.ContainsFunc(expr.Variables(), isDependencyTraversal)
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
