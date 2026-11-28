package discovery

import (
	"github.com/gruntwork-io/terragrunt/internal/tips"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// GenerateReads returns the calls to mark_as_read and mark_glob_as_read that parsing found in
// generate blocks and attributes, ordered by file then position, which [Discovery.Discover]
// reports with the generate-read-not-tracked tip. It is empty unless reads were tracked.
func (d *Discovery) GenerateReads() []tips.GenerateRead {
	return d.generateReads.list()
}

// recordGenerateReads records the calls that mark files as read in the generate blocks and
// attribute of file, which the tip prints as display.
func (d *Discovery) recordGenerateReads(l log.Logger, file *hclparse.File, display string) {
	reads, diags := config.FindGenerateReads(file.Body)
	if diags.HasErrors() {
		l.Debugf("Discovery: generate read scan reported: %v", diags)
	}

	for _, read := range reads {
		rng := read.Range
		rng.Filename = display

		d.generateReads.add(readKey{file: display, byte: rng.Start.Byte}, tips.GenerateRead{
			File:     display,
			Function: read.Function,
			Source:   file.Bytes,
			Range:    rng,
		})
	}
}
