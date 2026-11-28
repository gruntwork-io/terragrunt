package tips

import (
	"fmt"
	"strings"

	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view"
	"github.com/gruntwork-io/terragrunt/internal/view/diagnostic"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/hashicorp/hcl/v2"
)

// readingDocsURL is the docs section the tips about untracked reads link to.
const readingDocsURL = "https://docs.terragrunt.com/features/filter/attributes#reading-based-expressions"

// maxListedReads caps the reads one tip lists, so a repository that repeats a read in every
// unit does not fill the terminal.
const maxListedReads = 10

// listedRead is one read a tip points at, drawn as a diagnostic.
type listedRead struct {
	source  []byte
	summary string
	detail  string
	rng     hcl.Range
}

// giveRenderedTip emits the tip of allTips named name with the message that message renders for
// the terminal v reports, without color when l has colors disabled. A message that fails to
// render skips the tip.
func giveRenderedTip(
	l log.Logger,
	v *venv.Venv,
	allTips Tips,
	name string,
	message func(view.Render) (string, error),
) {
	msg, err := message(view.NewHumanRender(v, l.Formatter().DisabledColors()))
	if err != nil {
		l.Debugf("Skipping the %s tip: %v", name, err)

		return
	}

	allTips.Find(name).EvaluateWith(l, msg)
}

// listedReadsMessage returns intro, then each of the first maxListedReads of reads as a
// diagnostic render draws, a count of the rest, then a link to the docs, as paragraphs.
func listedReadsMessage(render view.Render, intro string, reads []listedRead) (string, error) {
	var b strings.Builder

	b.WriteString(intro + "\n")

	for i := range min(len(reads), maxListedReads) {
		read := &reads[i]

		diag, err := diagnostic.NewDiagnostic(&hcl.File{Bytes: read.source}, &hcl.Diagnostic{
			Severity: hcl.DiagInvalid,
			Summary:  read.summary,
			Detail:   read.detail,
			Subject:  &read.rng,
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
