package discovery

import (
	"maps"
	"path/filepath"
	"slices"

	inthclparse "github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/tips"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/hashicorp/hcl/v2"
)

// InputsReads returns the calls to file-reading functions that parsing found in inputs
// attributes, ordered by file then position, which [Discovery.Discover] reports with the
// inputs-read-not-tracked tip. It is empty unless reads were tracked.
func (d *Discovery) InputsReads() []tips.InputsRead {
	return d.inputsReads.list()
}

// recordAutoIncludeInputsReads records the reads in the inputs attribute of each autoinclude block
// in autoIncludes, as [config.StackAutoIncludes] resolved them for the stack file at stackFilePath.
// The stack parser names the stack file by its basename in ranges, so a relative range filename is
// resolved against the stack directory.
func (d *Discovery) recordAutoIncludeInputsReads(
	l log.Logger,
	stackFilePath string,
	autoIncludes map[string]*inthclparse.AutoIncludeResolved,
) {
	stackDir := filepath.Dir(stackFilePath)

	for _, key := range slices.Sorted(maps.Keys(autoIncludes)) {
		resolved := autoIncludes[key]

		d.recordInputsReads(
			l,
			resolved.RawBody,
			resolved.SourceBytes,
			tips.InputsReadInAutoInclude,
			func(rangeFilename string) string {
				if filepath.IsAbs(rangeFilename) {
					return d.displayPath(rangeFilename)
				}

				return d.displayPath(filepath.Join(stackDir, rangeFilename))
			},
		)
	}
}

// recordInputsReads records the reads in the inputs attribute of body, which was parsed from
// source. fileOf spells the file a read's range names as the tip prints it.
func (d *Discovery) recordInputsReads(
	l log.Logger,
	body hcl.Body,
	source []byte,
	place tips.InputsReadPlace,
	fileOf func(rangeFilename string) string,
) {
	reads, diags := config.FindInputsReads(body)
	if diags.HasErrors() {
		l.Debugf("Discovery: inputs read scan reported: %v", diags)
	}

	for _, read := range reads {
		file := fileOf(read.Range.Filename)

		rng := read.Range
		rng.Filename = file

		d.inputsReads.add(readKey{file: file, byte: rng.Start.Byte}, tips.InputsRead{
			File:     file,
			Function: read.Function,
			Source:   source,
			Range:    rng,
			Place:    place,
		})
	}
}
