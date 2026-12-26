package externalcmd_test

import (
	"os/exec"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/runner/run/creds/providers/externalcmd"
	"github.com/gruntwork-io/terragrunt/internal/shell"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"

	"github.com/stretchr/testify/require"
)

// TestGetCredentialsHandlesJSONNullResponse pins safe handling of stdout containing the JSON literal `null`.
func TestGetCredentialsHandlesJSONNullResponse(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("printf"); err != nil {
		t.Skipf("printf not found on PATH: %v", err)
	}

	l := logger.CreateLogger()
	opts := shell.NewShellOptions(map[string]string{})

	provider := externalcmd.NewProvider(l, "printf null", opts)
	ctx := externalcmd.ContextWithResponseCache(t.Context())

	creds, err := provider.GetCredentials(ctx, l, venvtest.NewOSWithEmptyEnv())

	require.NoError(t, err)
	require.NotNil(t, creds)
	require.NotNil(t, creds.Envs)
}
