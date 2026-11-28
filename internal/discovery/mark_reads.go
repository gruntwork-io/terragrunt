package discovery

import (
	"github.com/gruntwork-io/terragrunt/internal/tips"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// MarkReads returns the calls to mark_as_read and mark_glob_as_read that parsing found in the
// parts of a config only a run evaluates, ordered by file then position, which
// [Discovery.Discover] reports with the mark-as-read-not-tracked tip. It is empty unless reads
// were tracked.
func (d *Discovery) MarkReads() []tips.MarkRead {
	return d.markReads.list()
}

// recordMarkReads records the calls that mark files as read in the parts of file only a run
// evaluates, which the tip prints as display.
func (d *Discovery) recordMarkReads(l log.Logger, file *hclparse.File, display string) {
	marks, diags := config.FindRunPartMarks(file.Body)
	if diags.HasErrors() {
		l.Debugf("Discovery: mark_as_read scan reported: %v", diags)
	}

	for _, mark := range marks {
		rng := mark.Range
		rng.Filename = display

		d.markReads.add(readKey{file: display, byte: rng.Start.Byte}, tips.MarkRead{
			File:     display,
			Function: mark.Function,
			Block:    mark.Block,
			Source:   file.Bytes,
			Range:    rng,
		})
	}
}
