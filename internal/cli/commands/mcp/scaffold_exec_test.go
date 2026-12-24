//go:build exec

package mcp_test

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	tgmcp "github.com/gruntwork-io/terragrunt/internal/cli/commands/mcp"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExecScaffoldRefusesASourceLinkingOutsideItself pins that a source whose
// clone holds a link out of it is refused before anything is written. A local
// copy follows links, so the source is a git repository, which keeps them.
func TestExecScaffoldRefusesASourceLinkingOutsideItself(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		link   string
		subdir string
	}{
		{name: "at the top", link: "secret.txt"},
		{name: "in a generated directory", link: ".terragrunt-cache/provider"},
		{name: "in a subdirectory", link: "units/app/leak.txt", subdir: "//units/app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fsys := vfs.NewOSFS()

			outside := writeTree(t, map[string]string{"secret.txt": "secret\n"})
			repo := writeTree(t, map[string]string{
				"terragrunt.hcl":           unitValuesConfig,
				"units/app/terragrunt.hcl": unitValuesConfig,
			})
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
				"source":        "git::file://" + filepath.ToSlash(repo) + tc.subdir + "?ref=main",
				"output_folder": "live/app",
				"values":        map[string]any{"name": `"app"`},
			}, tgmcp.ErrScaffoldUnsafeTemplate)

			assert.NoDirExists(t, filepath.Join(dir, "live"))
		})
	}
}

func TestExecScaffoldChecksTheLinksOfARedirectedSource(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		wantErr error
		name    string
		target  string
	}{
		{name: "link out of the source", target: "outside", wantErr: tgmcp.ErrScaffoldUnsafeTemplate},
		{name: "link in the source", target: "../../shared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			outside := writeTree(t, map[string]string{"common.hcl": "# common\n"})
			repo := writeTree(t, map[string]string{
				"shared/common.hcl":        "# common\n",
				"units/app/terragrunt.hcl": unitValuesConfig,
			})

			target := tc.target
			if target == "outside" {
				target = outside
			}

			require.NoError(t, vfs.Symlink(
				vfs.NewOSFS(),
				filepath.Join(target, "common.hcl"),
				filepath.Join(repo, "units", "app", "common.hcl"),
			))

			gitInDir(t, repo, "init", "-q", "-b", "main")
			gitInDir(t, repo, "add", ".")
			gitInDir(t, repo, "commit", "-q", "-m", "unit")

			client := vhttp.NewMemClient(func(_ context.Context, _ *http.Request) (*http.Response, error) {
				return vhttp.Respond(http.StatusOK, nil, http.Header{
					"X-Terraform-Get": {"git::file://" + filepath.ToSlash(repo) + "//units/app?ref=main"},
				}), nil
			})

			dir := t.TempDir()
			session := newTestSessionWith(t, dir, venvtest.NewOSWithEmptyEnv().WithHTTP(client), func(o *tgmcp.Options) {
				o.Allow = []string{"exec", "fs-rw", "http"}
			}, nil)
			args := map[string]any{
				"source":        "https://example.com/app/",
				"output_folder": "live/app",
				"values":        map[string]any{"name": `"app"`},
			}

			if tc.wantErr != nil {
				callToolRefused(t, session, "scaffold", args, tc.wantErr)
				assert.NoDirExists(t, filepath.Join(dir, "live"))

				return
			}

			var out scaffoldOutput

			callTool(t, session, "scaffold", args, &out)
			assert.Equal(t, "# common\n", readTreeFile(t, filepath.Join(dir, "live", "app", "common.hcl")))
		})
	}
}
