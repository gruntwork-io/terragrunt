// Package tips provides utilities for displaying helpful tips to users during specific workflows.
// Tips are informational messages that can help users troubleshoot issues or learn about features.
//
// Tips can be disabled globally using --no-tips or individually using --no-tip <tip-name>.
package tips

import (
	"slices"
	"sync"
	"sync/atomic"

	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// Tip represents a helpful tip displayed to users.
type Tip struct {
	// Name is a unique identifier for the tip
	Name string
	// Message is the message to display when the tip is triggered
	Message string
	// ReplacedBy names the tip that replaced this one. A replaced tip is never shown, and
	// disabling it disables its replacement, so an opt-out written for the old name keeps working.
	ReplacedBy string
	// OnceShow is a sync.Once to ensure the tip is only shown once per session
	OnceShow sync.Once
	// disabled is an atomic boolean to ensure the tip is only disabled once per session
	disabled atomic.Bool
}

// Tips is a collection of Tip pointers.
type Tips []*Tip

// Evaluate displays the tip if not disabled and not already shown.
func (tip *Tip) Evaluate(l log.Logger) {
	if tip == nil {
		return
	}

	tip.EvaluateWith(l, tip.Message)
}

// EvaluateWith displays the tip with the given message if not disabled and
// not already shown. Use this for tips whose message is computed at
// evaluation time, so the caller doesn't need to mutate the shared
// Tip.Message field. Mutation would be racy under concurrent evaluation
// (e.g. `run --all`).
func (tip *Tip) EvaluateWith(l log.Logger, msg string) {
	if tip == nil || tip.Disabled() || l == nil {
		return
	}

	tip.OnceShow.Do(func() {
		l.Infof("TIP (%s): %s", tip.Name, msg)
	})
}

// Disable disables this tip from being shown.
func (tip *Tip) Disable() {
	tip.disabled.Store(true)
}

// Disabled reports whether the tip is disabled.
func (tip *Tip) Disabled() bool {
	return tip.disabled.Load()
}

// Names returns all tip names.
func (t Tips) Names() []string {
	if len(t) == 0 {
		return []string{}
	}

	names := make([]string, 0, len(t))

	for _, tip := range t {
		names = append(names, tip.Name)
	}

	slices.Sort(names)

	return names
}

// Find searches and returns the tip by the given `name`.
func (t Tips) Find(name string) *Tip {
	if len(t) == 0 {
		return nil
	}

	for _, tip := range t {
		if tip.Name == name {
			return tip
		}
	}

	return nil
}

// DisableAll disables all tips such that they aren't shown.
func (t Tips) DisableAll() {
	if len(t) == 0 {
		return
	}

	for _, tip := range t {
		tip.Disable()
	}
}

// DisableTip validates that the specified tip name is valid and disables this tip.
func (t Tips) DisableTip(name string) error {
	found := t.Find(name)
	if found == nil {
		return NewInvalidTipNameError(name, t.Names())
	}

	found.Disable()

	if found.ReplacedBy != "" {
		t.Find(found.ReplacedBy).Disable()
	}

	return nil
}
