package config_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHCLGetRepoRoot drives `get_repo_root()` through full HCL evaluation
// against an in-memory repository, so the test runs independently of any
// checkout on the machine.
func TestHCLGetRepoRoot(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()
	repoRoot := venvtest.Root("/synthetic/repo/root")
	v := venv.MemVenv().WithFS(memRepoFS(t, repoRoot, "unit"))
	ctx, pctx := newTestParsingContext(t, filepath.Join(repoRoot, "unit", "terragrunt.hcl"))
	ctx = config.WithCaches(ctx)

	const hcl = `locals {
  repo = get_repo_root()
}
terraform {
  source = local.repo
}`

	out, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, "test.hcl", hcl)
	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.Locals)
	assert.Equal(t, repoRoot, out.Locals["repo"])
}

// TestHCLGetPathFromRepoRoot drives `get_path_from_repo_root()` through
// full HCL evaluation. The function computes the working dir relative
// to the git top-level dir, so the test stubs git to return a path that
// is an ancestor of pctx.WorkingDir.
func TestHCLGetPathFromRepoRoot(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()
	workingDir := venvtest.Root("/repo/services/api")
	v := venv.MemVenv().WithFS(memRepoFS(t, venvtest.Root("/repo"), "services/api"))
	ctx, pctx := newTestParsingContext(t, filepath.Join(workingDir, "terragrunt.hcl"))
	ctx = config.WithCaches(ctx)
	pctx.WorkingDir = workingDir

	const hcl = `locals {
  rel = get_path_from_repo_root()
}`

	out, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, "test.hcl", hcl)
	require.NoError(t, err)
	assert.Equal(t, filepath.FromSlash("services/api"), out.Locals["rel"])
}

// TestHCLGetPathToRepoRoot drives `get_path_to_repo_root()` through
// full HCL evaluation. It is the inverse of get_path_from_repo_root:
// the path from the working dir back up to the repo root.
func TestHCLGetPathToRepoRoot(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()
	workingDir := venvtest.Root("/repo/services/api")
	v := venv.MemVenv().WithFS(memRepoFS(t, venvtest.Root("/repo"), "services/api"))
	ctx, pctx := newTestParsingContext(t, filepath.Join(workingDir, "terragrunt.hcl"))
	ctx = config.WithCaches(ctx)
	pctx.WorkingDir = workingDir

	const hcl = `locals {
  up = get_path_to_repo_root()
}`

	out, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, "test.hcl", hcl)
	require.NoError(t, err)
	assert.Equal(t, filepath.FromSlash("../.."), out.Locals["up"])
}

// TestHCLGetRepoRootPropagatesLookupFailure pins the contract that a working
// directory outside any repository surfaces as an error from
// the parse rather than silently producing an empty string.
func TestHCLGetRepoRootPropagatesLookupFailure(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()
	v := venv.MemVenv().
		WithFS(venvtest.NewFS(t, venvtest.Root("/not/a/repo"), map[string]string{"terragrunt.hcl": ""}))
	ctx, pctx := newTestParsingContext(t, venvtest.Root("/not/a/repo/terragrunt.hcl"))
	ctx = config.WithCaches(ctx)

	const hcl = `locals {
  repo = get_repo_root()
}`

	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, "test.hcl", hcl)
	require.Error(t, err)
}

// TestHCLRunCmd drives `run_cmd()` through full HCL evaluation,
// replacing the old TestTFRunCommand harness with the mem-backed exec.
// The local resolves to the subprocess stdout.
func TestHCLRunCmd(t *testing.T) {
	t.Parallel()

	exec := vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
		assert.Equal(t, "describe", inv.Name)
		assert.Equal(t, []string{"--account", "prod"}, inv.Args)

		return vexec.Result{Stdout: []byte("account-1234\n")}
	})

	l := logger.CreateLogger()
	v := venv.MemVenv().WithExec(exec)
	ctx, pctx := newTestParsingContext(t, t.TempDir()+"/terragrunt.hcl")

	ctx = config.WithCaches(ctx)

	const hcl = `locals {
  account = run_cmd("--terragrunt-quiet", "describe", "--account", "prod")
}`

	out, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, "test.hcl", hcl)
	require.NoError(t, err)
	assert.Equal(t, "account-1234", out.Locals["account"])
}

func TestHCLRunCmdConditional(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		wantInputs map[string]any
		name       string
		hcl        string
		wantSource string
		commands   []string
		wantErr    bool
	}{
		{
			name: "selected branches only",
			hcl: `locals {
  enabled = true
  secret  = sensitive("s")
  name    = local.enabled ? run_cmd("--terragrunt-quiet", "local") : run_cmd("--terragrunt-quiet", "fail")
}

terraform {
  source = local.enabled ? "../modules/app" : nonsensitive(local.secret)
}

inputs = {
  name   = local.name
  input  = local.enabled ? run_cmd("--terragrunt-quiet", "input") : run_cmd("--terragrunt-quiet", "fail")
  plain  = !local.enabled ? run_cmd("--terragrunt-quiet", "fail") : "default"
  port   = local.enabled ? 8080 : run_cmd("--terragrunt-quiet", "fail")
  nested = "id-${local.enabled ? upper(run_cmd("--terragrunt-quiet", "nested")) : run_cmd("--terragrunt-quiet", "fail")}"
}`,
			wantInputs: map[string]any{
				"name":   "local",
				"input":  "input",
				"plain":  "default",
				"port":   "8080",
				"nested": "id-NESTED",
			},
			wantSource: "../modules/app",
			commands:   []string{"local", "input", "nested"},
		},
		{
			name: "failing selected branch",
			hcl: `locals {
  name = true ? run_cmd("--terragrunt-quiet", "fail") : run_cmd("--terragrunt-quiet", "other")
}`,
			commands: []string{"fail"},
			wantErr:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu       sync.Mutex
				commands []string
			)

			exec := vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
				mu.Lock()
				defer mu.Unlock()

				commands = append(commands, inv.Name)

				if inv.Name == "fail" {
					return vexec.Result{ExitCode: 1, Stderr: []byte("command failed\n")}
				}

				return vexec.Result{Stdout: []byte(inv.Name + "\n")}
			})

			l := logger.CreateLogger()
			v := venv.MemVenv().WithExec(exec)
			ctx, pctx := newTestParsingContext(t, t.TempDir()+"/terragrunt.hcl")

			ctx = config.WithCaches(ctx)

			out, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, "test.hcl", tc.hcl)

			mu.Lock()
			defer mu.Unlock()

			assert.Equal(t, tc.commands, commands)

			if tc.wantErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.wantInputs, out.Inputs)
			require.NotNil(t, out.Terraform)
			require.NotNil(t, out.Terraform.Source)
			assert.Equal(t, tc.wantSource, *out.Terraform.Source)
		})
	}
}

// memRepoFS returns an in-memory repository rooted at root, with unitDir
// beneath it. `.git` is written as a file, the shape a submodule and a linked
// worktree both use.
func memRepoFS(t *testing.T, root, unitDir string) vfs.FS {
	t.Helper()

	return venvtest.NewFS(t, root, map[string]string{
		".git":                                   "gitdir: /elsewhere/.git\n",
		filepath.Join(unitDir, "terragrunt.hcl"): "",
	})
}
