package tf_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/configbridge"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunCommandWithOutput_JSONFlagSpellings pins that stdout is forwarded unchanged for each spelling tofu reads as
// `-json`, and is logged for the others.
func TestRunCommandWithOutput_JSONFlagSpellings(t *testing.T) {
	t.Parallel()

	const stdout = `{"valid":true}` + "\n"

	testCases := []struct {
		flag      string
		forwarded bool
	}{
		{flag: tf.FlagNameJSON, forwarded: true},
		{flag: "--json", forwarded: true},
		{flag: "-json=true", forwarded: true},
		{flag: "--json=1", forwarded: true},
		{flag: "-json=false", forwarded: false},
		{flag: "-no-color", forwarded: false},
	}

	for _, tc := range testCases {
		for _, jsonLogFormat := range []bool{false, true} {
			name := tc.flag + " with text logs"
			if jsonLogFormat {
				name = tc.flag + " with JSON logs"
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				opts, err := options.NewTerragruntOptionsForTest("")
				require.NoError(t, err)

				opts.TFPath = "tofu"
				opts.JSONLogFormat = jsonLogFormat

				var out bytes.Buffer

				v := venv.MemVenv().
					WithHandler(func(context.Context, vexec.Invocation) vexec.Result {
						return vexec.Result{Stdout: []byte(stdout)}
					}).
					WithWriter(&out)

				_, err = tf.RunCommandWithOutput(
					t.Context(),
					logger.CreateLogger(),
					v,
					configbridge.TFRunOptsFromOpts(v.Exec, map[string]string{}, opts, tfimpl.Unknown),
					tf.CommandNameValidate,
					tc.flag,
				)
				require.NoError(t, err)

				if tc.forwarded {
					assert.Equal(t, stdout, out.String())

					return
				}

				assert.NotEqual(t, stdout, out.String())
			})
		}
	}
}
