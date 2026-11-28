package tips

import (
	"fmt"

	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/hashicorp/hcl/v2"
)

// MarkRead is a call that marks a file as read in a part of a config that only a run evaluates,
// as the MarkAsReadNotTracked tip shows it.
type MarkRead struct {
	// File is the configuration file the call is in, spelled as the tip prints it.
	File string
	// Function is the name of the function called.
	Function string
	// Block is the name of the block or attribute the call is in, such as `generate`.
	Block string
	// Source is the content of File.
	Source []byte
	// Range is the call in Source. Its Filename is File.
	Range hcl.Range
}

// GiveMarkReadTip emits the MarkAsReadNotTracked tip listing reads, rendered for the terminal
// v reports and without color when l has colors disabled. It does nothing when reads is empty.
func GiveMarkReadTip(l log.Logger, v *venv.Venv, reads []MarkRead, allTips Tips) {
	if len(reads) == 0 {
		return
	}

	giveRenderedTip(l, v, allTips, MarkAsReadNotTracked, func(render view.Render) (string, error) {
		return MarkReadMessage(render, reads)
	})
}

// MarkReadMessage returns the MarkAsReadNotTracked message for reads: each of the first
// maxListedReads of them as a diagnostic render draws pointing at the call, a count of the rest,
// then a link to the docs, as paragraphs.
func MarkReadMessage(render view.Render, reads []MarkRead) (string, error) {
	listed := make([]listedRead, 0, len(reads))
	for i := range reads {
		read := &reads[i]

		listed = append(listed, listedRead{
			source:  read.Source,
			rng:     read.Range,
			summary: fmt.Sprintf("Untracked read in `%s`", read.Block),
			detail:  fmt.Sprintf("Call `%s` in `locals` and reference the local here.", read.Function),
		})
	}

	return listedReadsMessage(
		render,
		"Terragrunt does not track files marked as read in `generate`, `remote_state`, "+
			"hooks, or `extra_arguments`, so reading and Git filters miss the units that mark them.",
		listed,
	)
}
