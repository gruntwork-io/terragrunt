package run_test

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/runner/run"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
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

// inputSource builds an InputSource for an input that source, the content of file, sets. Its subject is the first
// occurrence of subject in source, and its definition the first occurrence of definition, or the zero range when
// definition is empty.
func inputSource(
	t *testing.T,
	file, source, subject, definition string,
	setter runcfg.InputSetter,
	inputFile runcfg.InputFile,
) runcfg.InputSource {
	t.Helper()

	return runcfg.InputSource{
		Source:     []byte(source),
		Subject:    sourceRange(t, file, source, subject),
		Definition: sourceRange(t, file, source, definition),
		Setter:     setter,
		File:       inputFile,
	}
}

// sourceRange returns the range of the first occurrence of text in source, the content of file, or the zero range
// when text is empty.
func sourceRange(t *testing.T, file, source, text string) hcl.Range {
	t.Helper()

	if text == "" {
		return hcl.Range{}
	}

	require.Contains(t, source, text)

	start := strings.Index(source, text)

	pos := func(offset int) hcl.Pos {
		before := source[:offset]

		return hcl.Pos{
			Line:   strings.Count(before, "\n") + 1,
			Column: offset - strings.LastIndex(before, "\n"),
			Byte:   offset,
		}
	}

	return hcl.Range{Filename: file, Start: pos(start), End: pos(start + len(text))}
}

// terminalVenv returns a venv whose terminal is width columns wide.
func terminalVenv(width int) *venv.Venv {
	v := venv.MemVenv()
	v.Terminal = &venv.Terminal{
		StdinIsTTY:  func() bool { return false },
		StdoutIsTTY: func() bool { return false },
		StderrIsTTY: func() bool { return false },
		Width:       func() int { return width },
	}

	return v
}

func TestTFVarSizeTipMessage(t *testing.T) {
	t.Parallel()

	const (
		lead = "Terragrunt passes inputs to OpenTofu/Terraform as `TF_VAR_` environment variables, " +
			"and inputs this large can make OpenTofu/Terraform fail with `argument list too long`."
		docs = "See https://docs.terragrunt.com/reference/hcl/blocks/variables"

		unitSource = `inputs = {
  policy = local.policy
  region = "us-east-1"
}
`
		multiLineSource = `inputs = {
  policy = jsonencode({
            Version = "2012-10-17"
          })
}
`
		blockSource = `variables {
  inputs = {
    policy = local.policy
  }
}
`
		computedSource = `inputs = merge(local.common, local.policy)
`
		autoIncludeSource = `inputs = {
  policy = merge(dependency.iam.outputs.policy, { token = "fake-secret" })
}
`
	)

	literalSource := "inputs = {\n  policy = \"" + strings.Repeat("fake-policy-", 100) + "\"\n}\n"

	largePolicy := map[string]string{
		"TF_VAR_policy": sizedValue(t, "TF_VAR_policy", run.MaxTFVarSize+1),
		"TF_VAR_region": "us-east-1",
	}

	unitPolicy := inputSource(
		t, "app/terragrunt.hcl", unitSource, "policy", "policy = local.policy",
		runcfg.SetByInputsAttribute, runcfg.InputInConfig,
	)
	unitRegion := inputSource(
		t, "app/terragrunt.hcl", unitSource, "region", `region = "us-east-1"`,
		runcfg.SetByInputsAttribute, runcfg.InputInConfig,
	)

	manyVars := map[string]string{}
	manySources := map[string]runcfg.InputSource{}

	for i := range 20 {
		name := fmt.Sprintf("part_%02d", i)
		manyVars["TF_VAR_"+name] = sizedValue(t, "TF_VAR_"+name, 30*1024)
		manySources[name] = unitRegion
	}

	const policyRewrite = `    variables {
      kind     = "tfvar"
      nullable = true

      inputs = {
        policy = local.policy
      }
    }
`

	testCases := []struct {
		envVars map[string]string
		sources map[string]runcfg.InputSource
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
			name:    "one input over the limit",
			envVars: largePolicy,
			sources: map[string]runcfg.InputSource{"policy": unitPolicy, "region": unitRegion},
			want: lead + "\n\n" +
				"Input over the 32 KiB soft limit\n" +
				" --> app/terragrunt.hcl:2:3\n" +
				"  |\n" +
				"2 |   policy = local.policy\n" +
				"  |   ^^^^^^ `TF_VAR_policy` would be 33 KiB.\n" +
				"  |\n" +
				"  = Move it to a `variables` block, which writes it to a variables file:\n" +
				"\n" +
				policyRewrite +
				"\n" + docs,
		},
		{
			name:    "one input over the limit with a multi-line value",
			envVars: largePolicy,
			sources: map[string]runcfg.InputSource{
				"policy": inputSource(
					t, "app/terragrunt.hcl", multiLineSource, "policy",
					"policy = jsonencode({\n            Version = \"2012-10-17\"\n          })",
					runcfg.SetByInputsAttribute, runcfg.InputInConfig,
				),
			},
			want: lead + "\n\n" +
				"Input over the 32 KiB soft limit\n" +
				" --> app/terragrunt.hcl:2:3\n" +
				"  |\n" +
				"2 |   policy = jsonencode({\n" +
				"  |   ^^^^^^ `TF_VAR_policy` would be 33 KiB.\n" +
				"  |\n" +
				"  = Move it to a `variables` block, which writes it to a variables file:\n" +
				"\n" +
				`    variables {
      kind     = "tfvar"
      nullable = true

      inputs = {
        policy = jsonencode({
          Version = "2012-10-17"
        })
      }
    }
` +
				"\n" + docs,
		},
		{
			name:    "one input over the limit with a value too long to copy",
			envVars: largePolicy,
			sources: map[string]runcfg.InputSource{
				"policy": inputSource(
					t, "app/terragrunt.hcl", literalSource, "policy", strings.TrimSuffix(
						strings.TrimPrefix(literalSource, "inputs = {\n  "), "\n}\n",
					),
					runcfg.SetByInputsAttribute, runcfg.InputInConfig,
				),
			},
			want: lead + "\n\n" +
				"Input over the 32 KiB soft limit\n" +
				" --> app/terragrunt.hcl:2:3\n" +
				"  |\n" +
				"2 |   policy = \"" + strings.Repeat("fake-policy-", 9) + "...\n" +
				"  |   ^^^^^^ `TF_VAR_policy` would be 33 KiB.\n" +
				"  |\n" +
				"  = Move it to a `variables` block, which writes it to a variables file:\n" +
				"\n" +
				`    variables {
      kind     = "tfvar"
      nullable = true

      inputs = {
        policy = ...
      }
    }
` +
				"\n" + docs,
		},
		{
			name:    "one input over the limit in a computed map",
			envVars: largePolicy,
			sources: map[string]runcfg.InputSource{
				"policy": inputSource(
					t, "app/terragrunt.hcl", computedSource, "inputs", "",
					runcfg.SetByInputsAttribute, runcfg.InputInConfig,
				),
			},
			want: lead + "\n\n" +
				"Input over the 32 KiB soft limit\n" +
				" --> app/terragrunt.hcl:1:1\n" +
				"  |\n" +
				"1 | inputs = merge(local.common, local.policy)\n" +
				"  | ^^^^^^ `TF_VAR_policy` would be 33 KiB.\n" +
				"  |\n" +
				"  = Move it to a `variables` block, which writes it to a variables file:\n" +
				"\n" +
				`    variables {
      kind     = "tfvar"
      nullable = true

      inputs = {
        policy = ...
      }
    }
` +
				"\n" + docs,
		},
		{
			name:    "one input over the limit in a stack's autoinclude block",
			envVars: largePolicy,
			sources: map[string]runcfg.InputSource{
				"policy": inputSource(
					t, "app/terragrunt.autoinclude.hcl", autoIncludeSource, "policy",
					`policy = merge(dependency.iam.outputs.policy, { token = "fake-secret" })`,
					runcfg.SetByInputsAttribute, runcfg.InputInAutoInclude,
				),
			},
			want: lead + "\n\n" +
				"Input over the 32 KiB soft limit\n" +
				" --> app/terragrunt.autoinclude.hcl:2:3\n" +
				"  |\n" +
				"2 |   policy = ...\n" +
				"  |   ^^^^^^ `TF_VAR_policy` would be 33 KiB.\n" +
				"  |\n" +
				"  = Move it to a `variables` block in the stack's `autoinclude` block, which writes it to a\n" +
				"    variables file:\n" +
				"\n" +
				`    variables {
      kind     = "tfvar"
      nullable = true

      inputs = {
        policy = ...
      }
    }
` +
				"\n" + docs,
		},
		{
			name:    "one input over the limit in a variables block",
			envVars: largePolicy,
			sources: map[string]runcfg.InputSource{
				"policy": inputSource(
					t, "app/terragrunt.hcl", blockSource, "policy", "policy = local.policy",
					runcfg.SetByVariablesBlock, runcfg.InputInConfig,
				),
			},
			want: lead + "\n\n" +
				"Input over the 32 KiB soft limit\n" +
				" --> app/terragrunt.hcl:3:5\n" +
				"  |\n" +
				"3 |     policy = local.policy\n" +
				"  |     ^^^^^^ `TF_VAR_policy` would be 33 KiB.\n" +
				"  |\n" +
				"  = Set `kind = \"tfvar\"` in this `variables` block, which writes its inputs to a variables file.\n" +
				"\n" + docs,
		},
		{
			name:    "inputs over the limit together",
			envVars: manyVars,
			sources: manySources,
			want: lead + " Together they would be 600 KiB, over the 512 KiB soft limit. " +
				"The largest are `TF_VAR_part_00` (30 KiB), `TF_VAR_part_01` (30 KiB), `TF_VAR_part_02` (30 KiB), " +
				"`TF_VAR_part_03` (30 KiB), `TF_VAR_part_04` (30 KiB), and 15 more.\n\n" +
				"Wrap the `inputs` map in a `variables` block, which writes it to a variables file:\n\n" +
				`variables {
  kind     = "tfvar"
  nullable = true

  inputs = {
    ...
  }
}
` +
				"\n" + docs,
		},
	}

	render := view.NewHumanRender(terminalVenv(100), true)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			msg, large, err := run.TFVarSizeTipMessage(render, tc.envVars, tc.sources)
			require.NoError(t, err)

			assert.Equal(t, tc.want != "", large)
			assert.Equal(t, tc.want, msg)
			assert.NotContains(t, msg, "fake-secret")
		})
	}
}

func TestTFVarSizeTipMessageListsFiveInputs(t *testing.T) {
	t.Parallel()

	const source = `inputs = {
  policy = local.policy
}
`

	envVars := map[string]string{}
	sources := map[string]runcfg.InputSource{}

	for i := range 7 {
		name := fmt.Sprintf("part_%02d", i)
		envVars["TF_VAR_"+name] = sizedValue(t, "TF_VAR_"+name, run.MaxTFVarSize+1)
		sources[name] = inputSource(
			t, "app/terragrunt.hcl", source, "policy", "policy = local.policy",
			runcfg.SetByInputsAttribute, runcfg.InputInConfig,
		)
	}

	msg, large, err := run.TFVarSizeTipMessage(view.NewHumanRender(terminalVenv(100), true), envVars, sources)
	require.NoError(t, err)

	assert.True(t, large)
	assert.Equal(t, 5, strings.Count(msg, "Input over the 32 KiB soft limit\n"))
	assert.Contains(t, msg, "`TF_VAR_part_04` would be 33 KiB.")
	assert.NotContains(t, msg, "`TF_VAR_part_05`")
	assert.True(t, strings.HasSuffix(msg, "\n... and 2 more inputs over the limit\n\n"+
		"See https://docs.terragrunt.com/reference/hcl/blocks/variables"))
}

func TestSetTerragruntInputsAsEnvVarsGivesVariablesBlockTip(t *testing.T) {
	t.Parallel()

	const source = `inputs = {
  policy = local.policy
}
`

	large := sizedValue(t, "TF_VAR_policy", run.MaxTFVarSize+1)
	sources := map[string]runcfg.InputSource{
		"policy": inputSource(
			t, "/live/app/terragrunt.hcl", source, "policy", "policy = local.policy",
			runcfg.SetByInputsAttribute, runcfg.InputInConfig,
		),
	}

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
			inputs:     map[string]any{"policy": "fake-policy"},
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
			opts.RootWorkingDir = "/live"
			opts.VariablesBlockTip = tip
			opts.Experiments = experiment.NewExperiments()

			if tc.experiment {
				require.NoError(t, opts.Experiments.EnableExperiment(experiment.VariablesBlock))
			}

			v := terminalVenv(100)
			maps.Copy(v.Env, tc.env)

			cfg := &runcfg.RunConfig{Inputs: tc.inputs, InputSources: sources}

			require.NoError(t, run.SetTerragruntInputsAsEnvVars(logger.CreateLogger(), v, opts, cfg))

			if !tc.wantTip {
				assert.Empty(t, tip.msgs)

				return
			}

			require.Len(t, tip.msgs, 1)
			assert.Contains(t, tip.msgs[0], " --> "+filepath.FromSlash("./app/terragrunt.hcl")+":2:3\n")
			assert.Contains(t, tip.msgs[0], "`TF_VAR_policy` would be 33 KiB.")
		})
	}
}
