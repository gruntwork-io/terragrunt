package run

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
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

const bytesPerKiB = 1024

// maxListedTFVars caps the variables one tip names, so a unit with many large inputs does not fill the terminal.
const maxListedTFVars = 5

// Tip shows a message to the user at most once. The *Tip type of internal/tips satisfies it.
type Tip interface {
	// EvaluateWith shows msg unless the tip is disabled or already shown.
	EvaluateWith(l log.Logger, msg string)
}

// TFVarSizeTipMessage returns the variables-block tip message for envVars, the TF_VAR_ environment variables
// Terragrunt sets for inputs, keyed by variable name. It names the variables and their sizes, not their contents.
//
// Reports false when no variable is over [MaxTFVarSize] and all of them together are not over [MaxTFVarsSize].
// Sizes count each variable as NAME=value and its terminating NUL, as the kernel counts an environment string.
func TFVarSizeTipMessage(envVars map[string]string) (string, bool) {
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
		return "", false
	}

	var b strings.Builder

	b.WriteString("Terragrunt passes inputs to OpenTofu/Terraform as `TF_VAR_` environment variables, " +
		"and inputs this large can make OpenTofu/Terraform fail with `argument list too long`. ")

	if total > MaxTFVarsSize {
		fmt.Fprintf(&b, "Together they take %d KiB, over the %d KiB soft limit. ", kib(total), kib(MaxTFVarsSize))
	}

	if overVariable > 0 {
		fmt.Fprintf(
			&b,
			"Over the %d KiB soft limit for one variable: %s. ",
			kib(MaxTFVarSize),
			listTFVarSizes(sizes[:overVariable]),
		)
	}

	if overVariable == 0 {
		fmt.Fprintf(&b, "The largest are %s. ", listTFVarSizes(sizes))
	}

	b.WriteString("Pass large inputs in a `variables` block with `kind = \"tfvar\"` or `kind = \"json\"`, " +
		"which writes them to a variables file. " +
		"See https://docs.terragrunt.com/reference/hcl/blocks/variables")

	return b.String(), true
}

// tfVarSize is the size in bytes of one TF_VAR_ environment variable.
type tfVarSize struct {
	name string
	size int
}

// giveVariablesBlockTip shows the variables-block tip when envVars, the TF_VAR_ environment variables set for
// inputs, are over a soft size limit.
func giveVariablesBlockTip(l log.Logger, opts *Options, envVars map[string]string) {
	// pkg/config builds the options for a run that reads a dependency's outputs and cannot import the tips, so that
	// run has no tip.
	if opts.VariablesBlockTip == nil || !opts.Experiments.Evaluate(experiment.VariablesBlock) {
		return
	}

	msg, large := TFVarSizeTipMessage(envVars)
	if !large {
		return
	}

	opts.VariablesBlockTip.EvaluateWith(l, msg)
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
