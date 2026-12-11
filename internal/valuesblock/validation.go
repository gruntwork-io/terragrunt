package valuesblock

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/gruntwork-io/terragrunt/internal/ctyhelper"
	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/upstream/lang"
	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/upstream/lang/marks"
	"github.com/gruntwork-io/terragrunt/internal/view/tui"
)

const (
	validationBlockName = "validation"
	conditionAttr       = "condition"
	errorMessageAttr    = "error_message"
	valuesVariable      = "values"
	jsonDecodeFunction  = "jsondecode"
)

var validationBlockSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: conditionAttr, Required: true},
		{Name: errorMessageAttr, Required: true},
	},
}

// functions returns the functions a validation rule can call: the OpenTofu functions that read no files.
var functions = sync.OnceValue(func() map[string]function.Function {
	table := lang.MakeBaseFunctionTable("")
	table[jsonDecodeFunction] = ctyhelper.JSONDecodeFunc()

	return table
})

// Validation is one validation block of a value block.
type Validation struct {
	// Condition returns true for a value the rule accepts. It reads the value as values.<name>.
	Condition hcl.Expression
	// ErrorMessage returns the message for a value the rule rejects. It may read the value as values.<name>.
	ErrorMessage hcl.Expression
	// DefRange is the header of the validation block.
	DefRange hcl.Range
}

// disclosure says whether a failed validation rule may show errors from evaluating it.
type disclosure int

const (
	// showErrors shows the errors.
	showErrors disclosure = iota
	// hideErrors hides the errors, which can quote the sensitive value the rule checks.
	hideErrors
)

// ruleFailure is a validation rule that a value fails.
type ruleFailure struct {
	// message is the error message of the rule, or why its condition or error message failed to evaluate.
	message string
	// rule is the header of the rule.
	rule hcl.Range
}

// decodeValidation reads block, a validation block of d. It evaluates the condition and the error message with an
// unknown value of the type of d, so a rule that calls a function that does not exist, or reads an attribute that the
// type does not have, fails here instead of when a value is set.
func (d *Declaration) decodeValidation(block *hcl.Block) (Validation, hcl.Diagnostics) {
	content, diags := block.Body.Content(validationBlockSchema)
	if diags.HasErrors() {
		return Validation{}, diags
	}

	rule := Validation{
		Condition:    content.Attributes[conditionAttr].Expr,
		ErrorMessage: content.Attributes[errorMessageAttr].Expr,
		DefRange:     block.DefRange,
	}

	diags = append(diags, d.foreignReferences(rule.Condition)...)
	diags = append(diags, d.foreignReferences(rule.ErrorMessage)...)

	if !slices.ContainsFunc(rule.Condition.Variables(), d.isReadBy) {
		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Invalid validation condition",
			Detail: fmt.Sprintf(
				"The condition of a validation rule of value %q must read %q, the value it checks.",
				d.Name,
				valuesVariable+"."+d.Name,
			),
			Subject: rule.Condition.Range().Ptr(),
		})
	}

	if diags.HasErrors() {
		return rule, diags
	}

	return rule, append(diags, d.evaluateUnknown(&rule)...)
}

// foreignReferences reports each variable expr reads other than the value of d.
func (d *Declaration) foreignReferences(expr hcl.Expression) hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, traversal := range expr.Variables() {
		if d.isReadBy(traversal) {
			continue
		}

		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Invalid reference in validation rule",
			Detail: fmt.Sprintf(
				"A validation rule of value %q can read only %q.",
				d.Name,
				valuesVariable+"."+d.Name,
			),
			Subject: traversal.SourceRange().Ptr(),
		})
	}

	return diags
}

// isReadBy reports whether traversal reads the value of d, as values.<name> or values["<name>"].
func (d *Declaration) isReadBy(traversal hcl.Traversal) bool {
	if traversal.RootName() != valuesVariable || len(traversal) < 2 {
		return false
	}

	switch step := traversal[1].(type) {
	case hcl.TraverseAttr:
		return step.Name == d.Name
	case hcl.TraverseIndex:
		return step.Key.RawEquals(cty.StringVal(d.Name))
	}

	return false
}

// evaluateUnknown evaluates the condition and the error message of rule with an unknown value of the type of d. It
// reports their errors, a condition that can't return a bool, and an error message that can't be a string.
func (d *Declaration) evaluateUnknown(rule *Validation) hcl.Diagnostics {
	evalCtx := d.evalContext(d.placeholder())

	condition, diags := rule.Condition.Value(evalCtx)
	if !diags.HasErrors() && !convertsTo(condition, cty.Bool) {
		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Invalid validation condition",
			Detail:   fmt.Sprintf("The condition must return true or false, not %s.", condition.Type().FriendlyName()),
			Subject:  rule.Condition.Range().Ptr(),
		})
	}

	message, messageDiags := rule.ErrorMessage.Value(evalCtx)
	diags = append(diags, messageDiags...)

	if !messageDiags.HasErrors() && !convertsTo(message, cty.String) {
		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Invalid error message",
			Detail:   fmt.Sprintf("The error message must be a string, not %s.", message.Type().FriendlyName()),
			Subject:  rule.ErrorMessage.Range().Ptr(),
		})
	}

	return diags
}

// failures returns the validation rules of d that val fails, in source order. A rule whose condition is unknown for
// val passes. When val holds a sensitive value, a failure hides errors from evaluating its rule, and an error message
// that reads a sensitive value.
func (d *Declaration) failures(val cty.Value) []ruleFailure {
	if len(d.Validations) == 0 {
		return nil
	}

	evalCtx := d.evalContext(val)

	errs := showErrors
	if marks.Contains(val, marks.Sensitive) {
		errs = hideErrors
	}

	var failures []ruleFailure

	for i := range d.Validations {
		rule := &d.Validations[i]

		message, ok := rule.check(evalCtx, errs)
		if ok {
			continue
		}

		failures = append(failures, ruleFailure{
			message: tui.SanitizeText(message),
			rule:    rule.DefRange,
		})
	}

	return failures
}

// evalContext returns the context validation rules of d evaluate in, with val as the value of d.
func (d *Declaration) evalContext(val cty.Value) *hcl.EvalContext {
	return &hcl.EvalContext{
		Variables: map[string]cty.Value{
			valuesVariable: cty.ObjectVal(map[string]cty.Value{d.Name: val}),
		},
		Functions: functions(),
	}
}

// check evaluates v in evalCtx. It returns true when the condition holds or is unknown, and otherwise the message that
// explains the failure.
func (v *Validation) check(evalCtx *hcl.EvalContext, errs disclosure) (string, bool) {
	result, diags := v.Condition.Value(evalCtx)
	if diags.HasErrors() && errs == hideErrors {
		return "The condition failed to evaluate. The error is not shown because the value is sensitive.", false
	}

	if diags.HasErrors() {
		return "The condition failed to evaluate: " + describe(diags), false
	}

	result, _ = result.UnmarkDeep()

	if !result.IsKnown() {
		return "", true
	}

	if result.IsNull() {
		return "The condition returned null, not true or false.", false
	}

	converted, err := convert.Convert(result, cty.Bool)
	if err != nil {
		return fmt.Sprintf("The condition returned %s, not true or false.", result.Type().FriendlyName()), false
	}

	if converted.True() {
		return "", true
	}

	return v.message(evalCtx, errs), false
}

// message evaluates the error message of v in evalCtx, or explains why it does not evaluate to a string. It withholds
// an error message that reads a sensitive value.
func (v *Validation) message(evalCtx *hcl.EvalContext, errs disclosure) string {
	val, diags := v.ErrorMessage.Value(evalCtx)
	if diags.HasErrors() && errs == hideErrors {
		return "The value fails the condition, and the error message failed to evaluate. " +
			"The error is not shown because the value is sensitive."
	}

	if diags.HasErrors() {
		return "The value fails the condition, and the error message failed to evaluate: " + describe(diags)
	}

	if marks.Contains(val, marks.Sensitive) {
		return "The value fails the condition. The error message is not shown because it includes a sensitive value."
	}

	val, _ = val.UnmarkDeep()

	message, err := convert.Convert(val, cty.String)
	if err != nil || !message.IsKnown() || message.IsNull() {
		return "The value fails the condition, and the error message does not evaluate to a string."
	}

	return strings.TrimSpace(message.AsString())
}

// convertsTo reports whether val converts to ty. An unknown value converts when its type does.
func convertsTo(val cty.Value, ty cty.Type) bool {
	_, err := convert.Convert(val, ty)

	return err == nil
}

// describe renders the first error of diags, which has at least one.
func describe(diags hcl.Diagnostics) string {
	i := slices.IndexFunc(diags, func(diag *hcl.Diagnostic) bool { return diag.Severity == hcl.DiagError })
	diag := diags[i]

	if diag.Detail == "" {
		return diag.Summary + "."
	}

	return diag.Summary + ": " + diag.Detail
}
