package run_test

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/runner/run"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingTip records the messages a run shows through it.
type recordingTip struct {
	msgs []string
}

func (tip *recordingTip) EvaluateWith(_ log.Logger, msg string) {
	tip.msgs = append(tip.msgs, msg)
}

// sizedValue returns a value that makes the environment variable name=value exactly size bytes, counting its NUL.
func sizedValue(t *testing.T, name string, size int) string {
	t.Helper()

	n := size - len(name) - len("=") - 1
	require.Positive(t, n)

	return strings.Repeat("fake-secret-", n/len("fake-secret-")+1)[:n]
}

func TestTFVarSizeTipMessage(t *testing.T) {
	t.Parallel()

	const (
		lead = "Terragrunt passes inputs to OpenTofu/Terraform as `TF_VAR_` environment variables, " +
			"and inputs this large can make OpenTofu/Terraform fail with `argument list too long`. "
		fix = "Pass large inputs in a `variables` block with `kind = \"tfvar\"` or `kind = \"json\"`, " +
			"which writes them to a variables file. " +
			"See https://docs.terragrunt.com/reference/hcl/blocks/variables"
	)

	manyVars := map[string]string{}

	for i := range 20 {
		name := fmt.Sprintf("TF_VAR_part_%02d", i)
		manyVars[name] = sizedValue(t, name, 30*1024)
	}

	testCases := []struct {
		envVars map[string]string
		name    string
		want    string
	}{
		{
			name:    "no inputs",
			envVars: map[string]string{},
		},
		{
			name: "every variable at the limit",
			envVars: map[string]string{
				"TF_VAR_policy": sizedValue(t, "TF_VAR_policy", run.MaxTFVarSize),
				"TF_VAR_region": "us-east-1",
			},
		},
		{
			name: "one variable over the limit",
			envVars: map[string]string{
				"TF_VAR_policy": sizedValue(t, "TF_VAR_policy", run.MaxTFVarSize+1),
				"TF_VAR_region": "us-east-1",
			},
			want: lead + "Over the 32 KiB soft limit for one variable: `TF_VAR_policy` (33 KiB). " + fix,
		},
		{
			name:    "variables over the limit together",
			envVars: manyVars,
			want: lead + "Together they take 600 KiB, over the 512 KiB soft limit. " +
				"The largest are `TF_VAR_part_00` (30 KiB), `TF_VAR_part_01` (30 KiB), `TF_VAR_part_02` (30 KiB), " +
				"`TF_VAR_part_03` (30 KiB), `TF_VAR_part_04` (30 KiB), and 15 more. " + fix,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			msg, large := run.TFVarSizeTipMessage(tc.envVars)

			assert.Equal(t, tc.want != "", large)
			assert.Equal(t, tc.want, msg)
			assert.NotContains(t, msg, "fake-secret")
		})
	}
}

func TestSetTerragruntInputsAsEnvVarsGivesVariablesBlockTip(t *testing.T) {
	t.Parallel()

	large := sizedValue(t, "TF_VAR_policy", run.MaxTFVarSize+1)

	testCases := []struct {
		env        map[string]string
		inputs     map[string]any
		name       string
		experiment bool
		wantTip    bool
	}{
		{
			name:       "large input",
			inputs:     map[string]any{"policy": large},
			experiment: true,
			wantTip:    true,
		},
		{
			name:   "large input without the experiment",
			inputs: map[string]any{"policy": large},
		},
		{
			name:       "small inputs",
			inputs:     map[string]any{"region": "us-east-1"},
			experiment: true,
		},
		{
			name:       "large input the environment already sets",
			env:        map[string]string{"TF_VAR_policy": "fake-token"},
			inputs:     map[string]any{"policy": large},
			experiment: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tip := &recordingTip{}

			opts := run.NewOptions()
			opts.CacheDir = "/module"
			opts.VariablesBlockTip = tip
			opts.Experiments = experiment.NewExperiments()

			if tc.experiment {
				require.NoError(t, opts.Experiments.EnableExperiment(experiment.VariablesBlock))
			}

			env := map[string]string{}
			maps.Copy(env, tc.env)

			cfg := &runcfg.RunConfig{Inputs: tc.inputs}

			require.NoError(t, run.SetTerragruntInputsAsEnvVars(logger.CreateLogger(), vfs.NewMemMapFS(), env, opts, cfg))

			if !tc.wantTip {
				assert.Empty(t, tip.msgs)

				return
			}

			require.Len(t, tip.msgs, 1)
			assert.Contains(t, tip.msgs[0], "`TF_VAR_policy` (33 KiB)")
		})
	}
}
