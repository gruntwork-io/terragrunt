package tips_test

import (
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/tips"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateReadMessage(t *testing.T) {
	t.Parallel()

	const source = `generate "provider" {
  path      = "provider.tf"
  if_exists = "overwrite"
  contents  = file(mark_as_read("../provider.tf"))
}

generate "versions" {
  path      = "versions.tf"
  if_exists = "overwrite"
  contents  = join("\n", [for f in mark_glob_as_read("../versions/*.tf") : file(f)])
}
`

	const file = "app/terragrunt.hcl"

	reads := []tips.GenerateRead{
		{
			File:     file,
			Function: "mark_as_read",
			Source:   []byte(source),
			Range:    rangeOf(t, file, source, `mark_as_read("../provider.tf")`),
		},
		{
			File:     file,
			Function: "mark_glob_as_read",
			Source:   []byte(source),
			Range:    rangeOf(t, file, source, `mark_glob_as_read("../versions/*.tf")`),
		},
	}

	msg, err := tips.GenerateReadMessage(view.NewHumanRender(venv.MemVenv(), true), reads)
	require.NoError(t, err)

	assert.Equal(
		t,
		"Terragrunt does not track files marked as read in `generate`, "+
			"so reading and Git filters miss the units that mark them.\n"+
			"\n"+
			"Untracked read in `generate`\n"+
			" --> app/terragrunt.hcl:4:20\n"+
			"  |\n"+
			"4 |   contents  = file(mark_as_read(\"../provider.tf\"))\n"+
			"  |                    ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^\n"+
			"  |\n"+
			"  = Call `mark_as_read` in `locals` and reference the local here.\n"+
			"\n"+
			"Untracked read in `generate`\n"+
			"  --> app/terragrunt.hcl:10:36\n"+
			"   |\n"+
			"10 |   contents  = join(\"\\n\", [for f in mark_glob_as_read(\"../versions/*.tf\") : file(f)])\n"+
			"   |                                    ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^\n"+
			"   |\n"+
			"   = Call `mark_glob_as_read` in `locals` and reference the local here.\n"+
			"\n"+
			"See https://docs.terragrunt.com/features/filter/attributes#reading-based-expressions",
		msg,
	)
}
