//go:build exec

package mcp_test

import (
	"path/filepath"
	"testing"

	tgmcp "github.com/gruntwork-io/terragrunt/internal/cli/commands/mcp"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExecScaffoldRefusesASourceLinkingOutsideItself pins that a source whose
// clone holds a link out of it is refused before anything is written, wherever
// the link sits: the check on the copy leaves no directory out. A local copy
// follows links, so the source is a git repository, which keeps them.
func TestExecScaffoldRefusesASourceLinkingOutsideItself(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		link string
	}{
		{name: "at the top", link: "secret.txt"},
		{name: "under a regenerated directory", link: ".terragrunt-cache/provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fsys := vfs.NewOSFS()

			outside := writeTree(t, map[string]string{"secret.txt": "secret\n"})
			repo := writeTree(t, map[string]string{"terragrunt.hcl": unitValuesConfig})
			link := filepath.Join(repo, filepath.FromSlash(tc.link))
			require.NoError(t, fsys.MkdirAll(filepath.Dir(link), 0o755))
			require.NoError(t, vfs.Symlink(fsys, filepath.Join(outside, "secret.txt"), link))

			gitInDir(t, repo, "init", "-q", "-b", "main")
			gitInDir(t, repo, "add", "-f", ".")
			gitInDir(t, repo, "commit", "-q", "-m", "unit")

			dir := writeTree(t, map[string]string{})

			session := newRealExecSession(t, dir, func(o *tgmcp.Options) {
				o.Allow = []string{"exec", "fs-rw"}
			})

			callToolRefused(t, session, "scaffold", map[string]any{
				"source":        "git::file://" + filepath.ToSlash(repo) + "?ref=main",
				"output_folder": "live/app",
				"values":        map[string]any{"name": `"app"`},
			}, tgmcp.ErrScaffoldUnsafeTemplate)

			assert.NoDirExists(t, filepath.Join(dir, "live"))
		})
	}
}
