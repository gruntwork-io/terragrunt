package tips

import (
	"fmt"

	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/hashicorp/hcl/v2"
)

// GenerateRead is a call that marks a file as read in a generate block or attribute, as the
// GenerateReadNotTracked tip shows it.
type GenerateRead struct {
	// File is the configuration file the call is in, spelled as the tip prints it.
	File string
	// Function is the name of the function called.
	Function string
	// Source is the content of File.
	Source []byte
	// Range is the call in Source. Its Filename is File.
	Range hcl.Range
}

// GiveGenerateReadTip emits the GenerateReadNotTracked tip listing reads, rendered for the
// terminal v reports and without color when l has colors disabled. It does nothing when reads
// is empty.
func GiveGenerateReadTip(l log.Logger, v *venv.Venv, reads []GenerateRead, allTips Tips) {
	if len(reads) == 0 {
		return
	}

	giveRenderedTip(l, v, allTips, GenerateReadNotTracked, func(render view.Render) (string, error) {
		return GenerateReadMessage(render, reads)
	})
}

// GenerateReadMessage returns the GenerateReadNotTracked message for reads: each of the first
// maxListedReads of them as a diagnostic render draws pointing at the call, a count of the rest,
// then a link to the docs, as paragraphs.
func GenerateReadMessage(render view.Render, reads []GenerateRead) (string, error) {
	listed := make([]listedRead, 0, len(reads))
	for i := range reads {
		read := &reads[i]

		listed = append(listed, listedRead{
			source:  read.Source,
			rng:     read.Range,
			summary: "Untracked read in `generate`",
			detail:  fmt.Sprintf("Call `%s` in `locals` and reference the local here.", read.Function),
		})
	}

	return listedReadsMessage(
		render,
		"Terragrunt does not track files marked as read in `generate`, "+
			"so reading and Git filters miss the units that mark them.",
		listed,
	)
}
