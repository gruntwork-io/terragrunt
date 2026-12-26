package flags_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/gruntwork-io/terragrunt/internal/cli/flags"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
)

const gatedUsage = "Do the thing."

func TestExperimentUsageWhileOngoing(t *testing.T) {
	t.Parallel()

	exps := experiment.Experiments{{Name: "an-experiment", Status: experiment.StatusOngoing}}

	assert.Equal(t,
		gatedUsage+" Requires the 'an-experiment' experiment.",
		flags.ExperimentUsage(exps, "an-experiment", gatedUsage))
}

// TestExperimentUsageDropsNoteOnGraduation pins the reason the note is built
// rather than written: moving the experiment to completed is the only edit
// graduation needs, so no flag is left advertising a gate that is gone.
func TestExperimentUsageDropsNoteOnGraduation(t *testing.T) {
	t.Parallel()

	exps := experiment.Experiments{{Name: "an-experiment", Status: experiment.StatusCompleted}}

	assert.Equal(t, gatedUsage, flags.ExperimentUsage(exps, "an-experiment", gatedUsage))
}

func TestExperimentUsageUnknownExperiment(t *testing.T) {
	t.Parallel()

	assert.Equal(t, gatedUsage, flags.ExperimentUsage(experiment.Experiments{}, "absent", gatedUsage))
}
