package config

import (
	"cmp"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// RunPartMark is a call to mark_as_read or mark_glob_as_read in a part of a config that only a run evaluates.
type RunPartMark struct {
	// Function is the name of the function called.
	Function string
	// Block is the name of the block or attribute the call is in, such as `generate` or `before_hook`.
	Block string
	// Range is the whole call.
	Range hcl.Range
}

// FindRunPartMarks returns the calls to mark_as_read and mark_glob_as_read in the generate and remote_state blocks and
// attributes of body, and in the extra_arguments, before_hook, after_hook, and error_hook blocks of its terraform
// block, in source order, including calls nested in other expressions. Terragrunt evaluates these after it builds the
// run queue, so the marks never reach [ParsingContext.FilesRead] and reading filters cannot see them. Other
// file-reading functions are left out: these parts commonly read a file to write it out or hand it to a command, and
// only these two calls ask for the read to be tracked. A call whose file name depends on a dependency output is left
// out too: locals cannot reference dependency outputs, so that call cannot move. The result is nil when body is not
// native HCL syntax, as a JSON config is.
func FindRunPartMarks(body hcl.Body) ([]RunPartMark, hcl.Diagnostics) {
	syntaxBody, ok := body.(*hclsyntax.Body)
	if !ok {
		return nil, nil
	}

	var (
		marks []RunPartMark
		diags hcl.Diagnostics
	)

	for _, part := range markScanParts(syntaxBody) {
		calls, partDiags := findReadCalls(part.node, markAsReadFunctions)
		diags = append(diags, partDiags...)

		for _, call := range calls {
			marks = append(marks, RunPartMark{Function: call.Name, Block: part.block, Range: call.Range()})
		}
	}

	slices.SortFunc(marks, func(a, b RunPartMark) int {
		return cmp.Compare(a.Range.Start.Byte, b.Range.Start.Byte)
	})

	return marks, diags
}

// markScanPart is a block or attribute that [FindRunPartMarks] scans, with the name it reports for it.
type markScanPart struct {
	node  hclsyntax.Node
	block string
}

// markScanParts returns the blocks and attributes of body that [FindRunPartMarks] scans.
func markScanParts(body *hclsyntax.Body) []markScanPart {
	var parts []markScanPart

	for _, name := range []string{MetadataGenerateConfigs, MetadataRemoteState} {
		if attr, ok := body.Attributes[name]; ok {
			parts = append(parts, markScanPart{node: attr.Expr, block: name})
		}
	}

	for _, block := range body.Blocks {
		switch block.Type {
		case MetadataGenerateConfigs, MetadataRemoteState:
			parts = append(parts, markScanPart{node: block.Body, block: block.Type})
		case MetadataTerraform:
			for _, nested := range block.Body.Blocks {
				if _, ok := terraformRunBlocks[nested.Type]; ok {
					parts = append(parts, markScanPart{node: nested.Body, block: nested.Type})
				}
			}
		}
	}

	return parts
}

// terraformRunBlocks is the set of blocks nested in a terraform block that only a run evaluates.
var terraformRunBlocks = map[string]struct{}{
	"extra_arguments": {},
	"before_hook":     {},
	"after_hook":      {},
	"error_hook":      {},
}

// markAsReadFunctions is the set of functions that read nothing and only record files in [ParsingContext.FilesRead].
var markAsReadFunctions = map[string]struct{}{
	FuncNameMarkAsRead:     {},
	FuncNameMarkGlobAsRead: {},
}
