package run

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view"
	"github.com/gruntwork-io/terragrunt/internal/view/diagnostic"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

const (
	// MaxTFVarSize is the soft limit, in bytes, on one TF_VAR_ environment variable Terragrunt sets for an input.
	// Windows caps one environment variable at 32,767 characters, and Linux caps one environment string at
	// 128 KiB (MAX_ARG_STRLEN).
	MaxTFVarSize = 32 * 1024

	// MaxTFVarsSize is the soft limit, in bytes, on all the TF_VAR_ environment variables Terragrunt sets for inputs
	// together. macOS caps the arguments and environment of a new process at 1 MiB together (ARG_MAX), and Linux at
	// a quarter of the stack size limit, 2 MiB by default. Half the macOS cap leaves room for the rest of the
	// environment and the arguments.
	MaxTFVarsSize = 512 * 1024
)

const (
	bytesPerKiB = 1024

	// maxListedTFVars caps the variables one tip names, so a unit with many large inputs does not fill the terminal.
	maxListedTFVars = 5

	// maxCopiedDefinitionLines and maxCopiedDefinitionBytes cap the source of an input the tip copies into its
	// rewrite. A larger definition, such as a long literal, shows as `...`.
	maxCopiedDefinitionLines = 10
	maxCopiedDefinitionBytes = 1024

	// maxShownLineBytes caps the line the diagnostic for an input shows, so a long literal on that line does not
	// fill the terminal.
	maxShownLineBytes = 120

	tfVarPrefix = "TF_VAR_"

	// elidedValue stands in for a value the rewrite leaves out while hclwrite formats it, which writes `= ...`
	// without its space. The rewrite shows it as `...`.
	elidedValue = "__terragrunt_elided_value__"

	variablesBlockDocs = "See https://docs.terragrunt.com/reference/hcl/blocks/variables"
)

// Tip shows a message to the user at most once. The *Tip type of internal/tips satisfies it.
type Tip interface {
	// EvaluateWith shows msg unless the tip is disabled or already shown.
	EvaluateWith(l log.Logger, msg string)
}

// TFVarSizeTipMessage returns the variables-block tip message for envVars, the TF_VAR_ environment variables
// Terragrunt sets for inputs, keyed by variable name. It names the variables and their sizes, not their values.
//
// sources maps the name of each input in envVars to where a config sets it, with the Filename the tip prints. Each
// variable over [MaxTFVarSize] gets a diagnostic, drawn by render, that points at its input, then the `variables`
// block to move it to. When only all the variables together are over [MaxTFVarsSize], the message points at no
// input.
//
// Reports false when no variable is over [MaxTFVarSize] and all of them together are not over [MaxTFVarsSize].
// Sizes count each variable as NAME=value and its terminating NUL, as the kernel counts an environment string.
//
// Returns the error of render when it cannot draw a diagnostic.
func TFVarSizeTipMessage(
	render view.Render,
	envVars map[string]string,
	sources map[string]runcfg.InputSource,
) (string, bool, error) {
	sizes := make([]tfVarSize, 0, len(envVars))
	total := 0

	for name, value := range envVars {
		size := len(name) + len("=") + len(value) + 1
		sizes = append(sizes, tfVarSize{name: name, size: size})
		total += size
	}

	slices.SortFunc(sizes, func(a, b tfVarSize) int {
		return cmp.Or(cmp.Compare(b.size, a.size), cmp.Compare(a.name, b.name))
	})

	overVariable := 0
	for overVariable < len(sizes) && sizes[overVariable].size > MaxTFVarSize {
		overVariable++
	}

	if overVariable == 0 && total <= MaxTFVarsSize {
		return "", false, nil
	}

	var b strings.Builder

	b.WriteString("Terragrunt passes inputs to OpenTofu/Terraform as `TF_VAR_` environment variables, " +
		"and inputs this large can make OpenTofu/Terraform fail with `argument list too long`.")

	if total > MaxTFVarsSize {
		fmt.Fprintf(&b, " Together they would be %d KiB, over the %d KiB soft limit.", kib(total), kib(MaxTFVarsSize))
	}

	if overVariable == 0 {
		fmt.Fprintf(&b, " The largest are %s.\n\n%s", listTFVarSizes(sizes), wrapAdvice(sources))
		b.WriteString("\n" + variablesBlockDocs)

		return b.String(), true, nil
	}

	b.WriteString("\n")

	for _, size := range sizes[:min(overVariable, maxListedTFVars)] {
		source := sources[strings.TrimPrefix(size.name, tfVarPrefix)]

		rendered, err := renderLargeInput(render, size, &source)
		if err != nil {
			return "", false, err
		}

		b.WriteString("\n" + rendered)
	}

	if rest := overVariable - maxListedTFVars; rest > 0 {
		fmt.Fprintf(&b, "\n... and %d more inputs over the limit\n", rest)
	}

	b.WriteString("\n" + variablesBlockDocs)

	return b.String(), true, nil
}

// tfVarSize is the size in bytes of one TF_VAR_ environment variable.
type tfVarSize struct {
	name string
	size int
}

// giveVariablesBlockTip shows the variables-block tip when envVars, the TF_VAR_ environment variables set for
// inputs, are over a soft size limit. It renders for the terminal v reports, without color when l has colors
// disabled.
func giveVariablesBlockTip(
	l log.Logger,
	v *venv.Venv,
	opts *Options,
	envVars map[string]string,
	sources map[string]runcfg.InputSource,
) {
	if opts.VariablesBlockTip == nil || !opts.Experiments.Evaluate(experiment.VariablesBlock) {
		return
	}

	shown := make(map[string]runcfg.InputSource, len(sources))

	for name := range sources {
		source := sources[name]
		source.Subject.Filename = util.RelPathForLog(
			opts.RootWorkingDir,
			source.Subject.Filename,
			opts.LogShowAbsPaths,
		)
		shown[name] = source
	}

	render := view.NewHumanRender(v, l.Formatter().DisabledColors())

	msg, large, err := TFVarSizeTipMessage(render, envVars, shown)
	if err != nil {
		l.Debugf("Skipping the variables-block tip: %v", err)

		return
	}

	if !large {
		return
	}

	opts.VariablesBlockTip.EvaluateWith(l, msg)
}

// renderLargeInput renders the diagnostic for size, a variable over [MaxTFVarSize] that source sets, and the
// `variables` block that sets it when the inputs attribute sets it.
func renderLargeInput(render view.Render, size tfVarSize, source *runcfg.InputSource) (string, error) {
	diag, err := diagnostic.NewDiagnostic(&hcl.File{Bytes: shownLine(source)}, &hcl.Diagnostic{
		Severity: hcl.DiagInvalid,
		Summary:  fmt.Sprintf("Input over the %d KiB soft limit", kib(MaxTFVarSize)),
		Detail:   fmt.Sprintf("`%s` would be %d KiB.\n%s", size.name, kib(size.size), largeInputAdvice(source)),
		Subject:  &source.Subject,
	})
	if err != nil {
		return "", err
	}

	rendered, err := render.Diagnostics(diagnostic.Diagnostics{diag})
	if err != nil {
		return "", err
	}

	rendered = strings.Trim(rendered, "\n") + "\n"

	if source.Setter == runcfg.SetByVariablesBlock {
		return rendered, nil
	}

	name := strings.TrimPrefix(size.name, tfVarPrefix)
	block := variablesBlock("{\n" + definition(name, source) + "\n}")

	return rendered + "\n" + indentLines(block, view.HumanNoteIndent(diag)), nil
}

// largeInputAdvice is the advice for an input over [MaxTFVarSize] that source sets.
func largeInputAdvice(source *runcfg.InputSource) string {
	if source.Setter == runcfg.SetByVariablesBlock {
		if source.File == runcfg.InputInAutoInclude {
			return "Set `kind = \"tfvar\"` in this `variables` block of the stack's `autoinclude` block, " +
				"which writes its inputs to a variables file."
		}

		return "Set `kind = \"tfvar\"` in this `variables` block, which writes its inputs to a variables file."
	}

	if source.File == runcfg.InputInAutoInclude {
		return "Move it to a `variables` block in the stack's `autoinclude` block, " +
			"which writes it to a variables file:"
	}

	return "Move it to a `variables` block, which writes it to a variables file:"
}

// wrapAdvice is the advice for inputs over [MaxTFVarsSize] together that sources set.
func wrapAdvice(sources map[string]runcfg.InputSource) string {
	var inAttribute, inBlock, inAutoInclude bool

	for name := range sources {
		source := sources[name]
		inAttribute = inAttribute || source.Setter == runcfg.SetByInputsAttribute
		inBlock = inBlock || source.Setter == runcfg.SetByVariablesBlock
		inAutoInclude = inAutoInclude || source.File == runcfg.InputInAutoInclude
	}

	var b strings.Builder

	if inBlock {
		b.WriteString("Set `kind = \"tfvar\"` in each `variables` block that passes inputs as environment " +
			"variables, which writes its inputs to a variables file.\n")
	}

	if !inAttribute {
		return b.String()
	}

	if inBlock {
		b.WriteString("\n")
	}

	b.WriteString("Wrap the `inputs` map in a `variables` block, which writes it to a variables file")

	if inAutoInclude {
		b.WriteString(", in the unit or in the stack's `autoinclude` block that sets it")
	}

	b.WriteString(":\n\n" + variablesBlock("{\n...\n}"))

	return b.String()
}

// definition returns the source of the key and value that source sets name with, or name set to [elidedValue] when
// the source is computed, JSON, too large to copy, or one that [hidesValues].
func definition(name string, source *runcfg.InputSource) string {
	if source.Definition == (hcl.Range{}) || hidesValues(source) {
		return name + " = " + elidedValue
	}

	text := source.Source[source.Definition.Start.Byte:source.Definition.End.Byte]

	lines := source.Definition.End.Line - source.Definition.Start.Line + 1
	if len(text) > maxCopiedDefinitionBytes || lines > maxCopiedDefinitionLines {
		return name + " = " + elidedValue
	}

	return string(text)
}

// hidesValues reports whether the tip shows only the keys that source sets inputs with. Stack generation writes an
// autoinclude file with its expressions resolved, so its values can hold secrets, such as one that get_env read.
func hidesValues(source *runcfg.InputSource) bool {
	return source.File == runcfg.InputInAutoInclude
}

// shownLine returns the source of source up to the line that its subject ends on, with the rest of the file dropped.
// That line stops after the subject, followed by ` = ...`, when source is one that [hidesValues]. Otherwise it is cut
// to [maxShownLineBytes], at a UTF-8 boundary after the subject.
func shownLine(source *runcfg.InputSource) []byte {
	subject := source.Subject

	if hidesValues(source) {
		return append(slices.Clip(source.Source[:subject.End.Byte]), " = ..."...)
	}

	lineStart := bytes.LastIndexByte(source.Source[:subject.End.Byte], '\n') + 1

	end := len(source.Source)
	if newline := bytes.IndexByte(source.Source[subject.End.Byte:], '\n'); newline >= 0 {
		end = subject.End.Byte + newline
	}

	cut := max(lineStart+maxShownLineBytes, subject.End.Byte)
	if end <= cut {
		return source.Source[:end]
	}

	for cut > subject.End.Byte && !utf8.RuneStart(source.Source[cut]) {
		cut--
	}

	return append(slices.Clip(source.Source[:cut]), "..."...)
}

// indentLines returns text with indent before each line that is not empty.
func indentLines(text, indent string) string {
	lines := strings.SplitAfter(text, "\n")

	for i, line := range lines {
		if strings.TrimSpace(line) != "" {
			lines[i] = indent + line
		}
	}

	return strings.Join(lines, "")
}

// variablesBlock returns a formatted `variables` block that writes inputs, the source of a map, to a tfvars file and
// keeps its null values, as the inputs attribute does.
func variablesBlock(inputs string) string {
	formatted := hclwrite.Format([]byte(
		"variables {\nkind = \"tfvar\"\nnullable = true\n\ninputs = " + inputs + "\n}\n",
	))

	return strings.ReplaceAll(string(formatted), elidedValue, "...")
}

// listTFVarSizes names the first maxListedTFVars variables with their sizes, then counts the rest.
func listTFVarSizes(sizes []tfVarSize) string {
	listed := make([]string, 0, min(len(sizes), maxListedTFVars))

	for _, s := range sizes[:min(len(sizes), maxListedTFVars)] {
		listed = append(listed, fmt.Sprintf("`%s` (%d KiB)", s.name, kib(s.size)))
	}

	if rest := len(sizes) - maxListedTFVars; rest > 0 {
		listed = append(listed, fmt.Sprintf("and %d more", rest))
	}

	return strings.Join(listed, ", ")
}

// kib returns size in KiB, rounded up so a size just over a limit never prints as the limit.
func kib(size int) int {
	return (size + bytesPerKiB - 1) / bytesPerKiB
}
