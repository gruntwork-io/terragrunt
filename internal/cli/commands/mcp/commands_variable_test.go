package mcp_test

import (
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const unitCommandsVariableConfig = `
inputs = {
  vars = commands.accept_vars
}
`

func TestRenderConfigToolResolvesCommandsVariable(t *testing.T) {
	t.Parallel()

	session := newCommandsVariableSession(t)

	var out struct {
		Config struct {
			Inputs map[string]any `json:"inputs"`
		} `json:"config"`
	}

	callTool(t, session, "render_config", map[string]any{"working_dir": "commands", "format": "full"}, &out)

	want := make([]any, 0, len(config.TerraformCommandsNeedVars))
	for _, command := range config.TerraformCommandsNeedVars {
		want = append(want, command)
	}

	require.Equal(t, want, out.Config.Inputs["vars"])
}

func newCommandsVariableSession(t *testing.T) *mcp.ClientSession {
	t.Helper()

	dir := newTestTree(t)
	unit := filepath.Join(dir, "commands")

	fsys := vfs.NewOSFS()
	require.NoError(t, fsys.MkdirAll(unit, 0o755))
	require.NoError(
		t,
		vfs.WriteFile(fsys, filepath.Join(unit, "terragrunt.hcl"), []byte(unitCommandsVariableConfig), 0o644),
	)

	return newTestSession(t, dir)
}
