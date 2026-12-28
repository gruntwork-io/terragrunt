package tui

import (
	"context"
	"errors"
	"io"

	tea "charm.land/bubbletea/v2"

	"github.com/gruntwork-io/terragrunt/internal/vfs"
	viewtui "github.com/gruntwork-io/terragrunt/internal/view/tui"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// Run launches the Miller-columns browser over the given tree, blocking until
// the user quits. fsys backs the on-demand reads of surrounding entries and file
// previews, and stdin carries the keystrokes. resultCh delivers the background
// discovery result, which annotates the tree once it arrives, and warnCh the
// warnings logged while it runs, shown as toasts; both are required (see
// [NewModel]). A cancelled context is treated as a clean exit.
func Run(
	ctx context.Context,
	l log.Logger,
	fsys vfs.FS,
	stdin io.Reader,
	userHomeDir func() (string, error),
	root *Node,
	color ColorMode,
	resultCh <-chan DiscoveryResult,
	warnCh <-chan viewtui.Warning,
) error {
	_, err := tea.NewProgram(
		NewModel(l, fsys, userHomeDir, root, color, resultCh, warnCh),
		tea.WithContext(ctx),
		// Without an input, bubbletea opens the console itself when stdin is not
		// a terminal, and on Windows closing that handle blocks behind a console
		// read it cannot cancel, so Run never returns.
		tea.WithInput(stdin),
	).Run()
	if err == nil {
		return nil
	}

	cause := context.Cause(ctx)
	if errors.Is(cause, context.Canceled) {
		return nil
	}

	if cause != nil {
		return cause
	}

	return err
}
