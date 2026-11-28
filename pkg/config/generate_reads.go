package config

import (
	"cmp"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// GenerateRead is a call to a function that marks a file as read, made in a generate block or attribute.
type GenerateRead struct {
	// Function is the name of the function called.
	Function string
	// Range is the whole call.
	Range hcl.Range
}

// FindGenerateReads returns the calls to mark_as_read and mark_glob_as_read in the generate blocks and the generate
// attribute of body, in source order, including calls nested in other expressions. Terragrunt evaluates generate after
// it builds the run queue, so these marks never reach [ParsingContext.FilesRead] and reading filters cannot see them.
// Other file-reading functions are left out: generate commonly reads a file to write it out, and only these two calls
// ask for the read to be tracked. A call whose file name depends on a dependency output is left out too: locals cannot
// reference dependency outputs, so that call cannot move. The result is nil when body is not native HCL syntax, as a
// JSON config is.
func FindGenerateReads(body hcl.Body) ([]GenerateRead, hcl.Diagnostics) {
	syntaxBody, ok := body.(*hclsyntax.Body)
	if !ok {
		return nil, nil
	}

	nodes := make([]hclsyntax.Node, 0, 1+len(syntaxBody.Blocks))

	if attr, ok := syntaxBody.Attributes[MetadataGenerateConfigs]; ok {
		nodes = append(nodes, attr.Expr)
	}

	for _, block := range syntaxBody.Blocks {
		if block.Type == MetadataGenerateConfigs {
			nodes = append(nodes, block.Body)
		}
	}

	var (
		reads []GenerateRead
		diags hcl.Diagnostics
	)

	for _, node := range nodes {
		calls, nodeDiags := findReadCalls(node, markAsReadFunctions)
		diags = append(diags, nodeDiags...)

		for _, call := range calls {
			reads = append(reads, GenerateRead{Function: call.Name, Range: call.Range()})
		}
	}

	slices.SortFunc(reads, func(a, b GenerateRead) int {
		return cmp.Compare(a.Range.Start.Byte, b.Range.Start.Byte)
	})

	return reads, diags
}

// markAsReadFunctions is the set of functions that read nothing and only record files in [ParsingContext.FilesRead].
var markAsReadFunctions = map[string]struct{}{
	FuncNameMarkAsRead:     {},
	FuncNameMarkGlobAsRead: {},
}
