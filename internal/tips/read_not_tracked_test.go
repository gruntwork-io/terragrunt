package tips_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/tips"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view"
	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// untrackedRead builds an UntrackedRead pointing at the first occurrence of expr in source, which
// is in file.
func untrackedRead(
	t *testing.T,
	file, function, part string,
	place tips.ReadPlace,
	source, expr string,
) tips.UntrackedRead {
	t.Helper()

	return tips.UntrackedRead{
		File:     file,
		Function: function,
		Part:     part,
		Source:   []byte(source),
		Range:    rangeOf(t, file, source, expr),
		Place:    place,
	}
}

// rangeOf returns the range of the first occurrence of expr in source, which is in file.
func rangeOf(t *testing.T, file, source, expr string) hcl.Range {
	t.Helper()

	require.Contains(t, source, expr)

	start := strings.Index(source, expr)
	end := start + len(expr)

	pos := func(offset int) hcl.Pos {
		before := source[:offset]
		line := strings.Count(before, "\n") + 1
		column := offset - strings.LastIndex(before, "\n")

		return hcl.Pos{Line: line, Column: column, Byte: offset}
	}

	return hcl.Range{Filename: file, Start: pos(start), End: pos(end)}
}

func TestUntrackedReadsMessage(t *testing.T) {
	t.Parallel()

	const unitSource = `include "root" {
  path = find_in_parent_folders("root.hcl")
}

inputs = {
  message = yamldecode(file("../config.yml")).message
  policy  = templatefile("policy.json.tftpl", { role_arn = dependency.iam.outputs.role_arn })
}

generate "provider" {
  path     = "provider.tf"
  contents = file(mark_as_read("../provider.tf"))
}
`

	const stackSource = `unit "api" {
  autoinclude {
    inputs = {
      config = yamldecode(file(
        "config.yml",
      ))
    }
  }
}
`

	reads := []tips.UntrackedRead{
		untrackedRead(t, "app/terragrunt.hcl", "file", "inputs", tips.ReadInUnit, unitSource, `file("../config.yml")`),
		untrackedRead(
			t, "app/terragrunt.hcl", "templatefile", "inputs", tips.ReadInUnit, unitSource, `"policy.json.tftpl"`,
		),
		untrackedRead(
			t,
			"app/terragrunt.hcl",
			"mark_as_read",
			"generate",
			tips.ReadInUnit,
			unitSource,
			`mark_as_read("../provider.tf")`,
		),
		untrackedRead(
			t,
			"live/terragrunt.stack.hcl",
			"file",
			"inputs",
			tips.ReadInAutoInclude,
			stackSource,
			"file(\n        \"config.yml\",\n      )",
		),
	}

	msg, err := tips.UntrackedReadsMessage(view.NewHumanRender(venv.MemVenv(), true), reads)
	require.NoError(t, err)

	assert.Equal(
		t,
		"Terragrunt does not track files read in the parts of a config it evaluates only when it runs the "+
			"unit, such as `inputs`, `generate`, and hooks, so reading and Git filters miss the units and stacks "+
			"that read them.\n"+
			"\n"+
			"Untracked file read in `inputs`\n"+
			" --> app/terragrunt.hcl:6:24\n"+
			"  |\n"+
			"6 |   message = yamldecode(file(\"../config.yml\")).message\n"+
			"  |                        ^^^^^^^^^^^^^^^^^^^^^\n"+
			"  |\n"+
			"  = Call `file` in `locals` and reference the local here.\n"+
			"\n"+
			"Untracked file read in `inputs`\n"+
			" --> app/terragrunt.hcl:7:26\n"+
			"  |\n"+
			"7 |   policy  = templatefile(\"policy.json.tftpl\", { role_arn = dependency.iam.outputs.role_arn })\n"+
			"  |                          ^^^^^^^^^^^^^^^^^^^\n"+
			"  |\n"+
			"  = Mark the template as read with `mark_as_read` in `locals`, then pass the\n"+
			"    local as the path here.\n"+
			"\n"+
			"Untracked file read in `generate`\n"+
			"  --> app/terragrunt.hcl:12:19\n"+
			"   |\n"+
			"12 |   contents = file(mark_as_read(\"../provider.tf\"))\n"+
			"   |                   ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^\n"+
			"   |\n"+
			"   = Call `mark_as_read` in `locals` and reference the local here.\n"+
			"\n"+
			"Untracked file read in an `autoinclude` block's `inputs`\n"+
			" --> live/terragrunt.stack.hcl:4:27\n"+
			"  |\n"+
			"4 |       config = yamldecode(file(\n"+
			"  |                           ^^^^^\n"+
			"5 |         \"config.yml\",\n"+
			"  |         ^^^^^^^^^^^^^\n"+
			"6 |       ))\n"+
			"  |       ^ Call `file` in the stack's `locals` and reference the local here.\n"+
			"\n"+
			"See https://docs.terragrunt.com/features/filter/attributes#reading-based-expressions",
		msg,
	)
}

func TestUntrackedReadsMessageCapsListedReads(t *testing.T) {
	t.Parallel()

	const source = "inputs = {\n  message = file(\"config.yml\")\n}\n"

	reads := make([]tips.UntrackedRead, 0, 12)
	for i := range 12 {
		reads = append(reads, untrackedRead(
			t,
			fmt.Sprintf("unit-%02d/terragrunt.hcl", i),
			"file",
			"inputs",
			tips.ReadInUnit,
			source,
			`file("config.yml")`,
		))
	}

	msg, err := tips.UntrackedReadsMessage(view.NewHumanRender(venv.MemVenv(), true), reads)
	require.NoError(t, err)

	assert.Contains(t, msg, " --> unit-09/terragrunt.hcl:2:13\n")
	assert.NotContains(t, msg, "unit-10/terragrunt.hcl")
	assert.Contains(t, msg, "\n\n... and 2 more\n\nSee https://")
}
