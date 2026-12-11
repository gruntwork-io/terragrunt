package tips

import (
	"fmt"
	"strings"

	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/patch"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view"
	"github.com/gruntwork-io/terragrunt/internal/view/diagnostic"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/hashicorp/hcl/v2"
)

// readingDocsURL is the docs section the ReadNotTracked tip links to.
const readingDocsURL = "https://docs.terragrunt.com/features/filter/attributes#reading-based-expressions"

// maxListedReads caps the reads the ReadNotTracked tip lists, so a repository that repeats a read
// in every unit does not fill the terminal.
const maxListedReads = 10

// UntrackedRead is a call to a file-reading function in a part of a config that only a run
// evaluates, as the ReadNotTracked tip shows it.
type UntrackedRead struct {
	// File is the configuration file the call is in, spelled as the tip prints it.
	File string
	// Function is the name of the function called.
	Function string
	// Part is the block or attribute the call is in, such as `generate` or `inputs`.
	Part string
	// Source is the content of File.
	Source []byte
	// Range is the expression the tip points at in Source: the path argument of a templatefile
	// call, or the whole call of any other function. Its Filename is File.
	Range hcl.Range
	// Place is the kind of configuration the call is in.
	Place ReadPlace
}

// ReadPlace is the kind of configuration an untracked read is in, which picks the advice the tip
// gives for it.
type ReadPlace int

const (
	// ReadInUnit is a read in a unit config or in a file it includes.
	ReadInUnit ReadPlace = iota
	// ReadInAutoInclude is a read in an autoinclude block of a stack file.
	ReadInAutoInclude
)

// GiveReadNotTrackedTip emits the ReadNotTracked tip listing reads, rendered for the terminal v
// reports and without color when l has colors disabled. It does nothing when reads is empty.
func GiveReadNotTrackedTip(l log.Logger, v *venv.Venv, reads []UntrackedRead, allTips Tips) {
	if len(reads) == 0 {
		return
	}

	msg, err := UntrackedReadsMessage(view.NewHumanRender(v, l.Formatter().DisabledColors()), reads)
	if err != nil {
		l.Debugf("Skipping the %s tip: %v", ReadNotTracked, err)

		return
	}

	allTips.Find(ReadNotTracked).EvaluateWith(l, msg)
}

// UntrackedReadsMessage returns the ReadNotTracked message for reads: each of the first
// maxListedReads of them as a diagnostic render draws pointing at the call, a count of the rest,
// then a link to the docs, as paragraphs.
func UntrackedReadsMessage(render view.Render, reads []UntrackedRead) (string, error) {
	var b strings.Builder

	b.WriteString(readNotTrackedIntro + "\n")

	for i := range min(len(reads), maxListedReads) {
		read := &reads[i]

		diag, err := diagnostic.NewDiagnostic(&hcl.File{Bytes: read.Source}, &hcl.Diagnostic{
			Severity: hcl.DiagInvalid,
			Summary:  read.summary(),
			Detail:   read.advice(),
			Subject:  &read.Range,
		})
		if err != nil {
			return "", err
		}

		rendered, err := render.Diagnostics(diagnostic.Diagnostics{diag})
		if err != nil {
			return "", err
		}

		fmt.Fprintf(&b, "\n%s\n", strings.Trim(rendered, "\n"))
	}

	if rest := len(reads) - maxListedReads; rest > 0 {
		fmt.Fprintf(&b, "\n... and %d more\n", rest)
	}

	b.WriteString("\nSee " + readingDocsURL)

	return b.String(), nil
}

// summary is the heading of the diagnostic for read.
func (read *UntrackedRead) summary() string {
	if read.Place == ReadInAutoInclude {
		return fmt.Sprintf("Untracked file read in an `autoinclude` block's `%s`", read.Part)
	}

	return fmt.Sprintf("Untracked file read in `%s`", read.Part)
}

// advice is the detail of the diagnostic for read: where to move what it points at. A templatefile
// call may render dependency outputs, which locals cannot reference, so the call stays and only its
// path moves, marked as read.
func (read *UntrackedRead) advice() string {
	locals := "`locals`"
	if read.Place == ReadInAutoInclude {
		locals = "the stack's `locals`"
	}

	if read.Function == patch.FuncNameTemplateFile {
		return fmt.Sprintf(
			"Mark the template as read with `mark_as_read` in %s, then pass the local as the path here.",
			locals,
		)
	}

	return fmt.Sprintf("Call `%s` in %s and reference the local here.", read.Function, locals)
}
