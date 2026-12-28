package test_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// gitIgnoredSuffix is --no-git-ignored with the experiment that gates it, to append to a command line.
	gitIgnoredSuffix = " --experiment git-ignored-discovery --no-git-ignored"
	// gitIgnoredReadsRoot makes a unit read root.hcl, so a reading= filter selects it.
	gitIgnoredReadsRoot = `include "root" {
  path = find_in_parent_folders("root.hcl")
}
`
)

// gitIgnoredFound are the paths discovery finds once Git decides, before any stack generates.
var gitIgnoredFound = []string{"dev", "packages/tracked", "beside", "inside"}

// gitIgnoredVenv returns the venv every command of a test runs through. The
// host's Git configuration stays out of it: the flag asks Git what it ignores,
// so an ignore file on the machine running the test must not answer.
func gitIgnoredVenv(t *testing.T) *venv.Venv {
	t.Helper()

	v := helpers.RunVenv(t).WithEnvCloned()
	v.Env["GIT_CONFIG_GLOBAL"] = os.DevNull
	v.Env["GIT_CONFIG_SYSTEM"] = os.DevNull
	v.Env["XDG_CONFIG_HOME"] = t.TempDir()

	return v
}

// newGitIgnoredRepo returns a repository in which Git ignores the directory a
// template package was installed into, the stack output Terragrunt generates,
// and the unit a stack generates beside itself, while a unit force-added under
// the ignored directory stays tracked. The template is not valid where it
// sits, so a run that parses it fails. Every Git command runs through v.
func newGitIgnoredRepo(t *testing.T, v *venv.Venv) string {
	t.Helper()

	repo := helpers.TmpDirWOSymlinks(t)
	runner := helpers.InitTestGitRunnerWithVenv(t, v, repo)

	write := func(rel, contents string) {
		path := filepath.Join(repo, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
	}

	write(".gitignore", "packages/\n.terragrunt-stack/\nservice\n")
	write("root.hcl", "")
	write("dev/terragrunt.hcl", gitIgnoredReadsRoot)
	write("packages/templates/child/terragrunt.hcl", `include "root" {
  path = find_in_parent_folders("template-root.hcl")
}
`)
	write("beside/terragrunt.stack.hcl", `unit "service" {
  source = "../dev"
  path   = "service"

  no_dot_terragrunt_stack = true
}
`)
	write("inside/terragrunt.stack.hcl", `unit "service" {
  source = "../dev"
  path   = "service"
}
`)

	require.NoError(t, runner.Add(t.Context(), "."))
	require.NoError(t, runner.Commit(t.Context(), "tracked configurations"))

	write("packages/tracked/terragrunt.hcl", gitIgnoredReadsRoot)

	// git add -f has no GitRunner method, so it runs through the venv like the rest.
	for _, args := range [][]string{
		{"add", "-f", "packages/tracked/terragrunt.hcl"},
		{"commit", "-m", "force-added unit"},
	} {
		cmd := v.Exec.Command(t.Context(), "git", append([]string{"-C", repo}, args...)...)
		cmd.SetEnv(venv.Environ(v.Env))

		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}

	return repo
}

// findInGitIgnoredRepo returns the paths terragrunt find prints in repo.
func findInGitIgnoredRepo(t *testing.T, v *venv.Venv, repo, args string) []string {
	t.Helper()

	stdout, stderr, err := helpers.RunTerragruntCommandWithOutputWithVenv(
		t,
		v,
		"terragrunt find --no-color --log-level warn --working-dir "+repo+args,
	)
	require.NoError(t, err, stderr)

	return helpers.ToSlashAll(discoveredPaths(stdout))
}

// validateGitIgnoredRepo runs hcl validate over the units reading root.hcl in repo.
func validateGitIgnoredRepo(t *testing.T, v *venv.Venv, repo, args string) error {
	t.Helper()

	_, _, err := helpers.RunTerragruntCommandWithOutputWithVenv(
		t,
		v,
		"terragrunt hcl validate --no-color --log-level warn --working-dir "+repo+" --filter ./dev --filter reading=./root.hcl"+args,
	)

	return err
}

func TestNoGitIgnoredParsesIgnoredTemplateByDefault(t *testing.T) {
	t.Parallel()

	v := gitIgnoredVenv(t)
	repo := newGitIgnoredRepo(t, v)

	assert.Contains(t, findInGitIgnoredRepo(t, v, repo, ""), "packages/templates/child")
	require.Error(t, validateGitIgnoredRepo(t, v, repo, ""))
}

func TestNoGitIgnoredLeavesIgnoredPathsOutBeforeParsing(t *testing.T) {
	t.Parallel()

	v := gitIgnoredVenv(t)
	repo := newGitIgnoredRepo(t, v)

	assert.ElementsMatch(t, gitIgnoredFound, findInGitIgnoredRepo(t, v, repo, gitIgnoredSuffix))
	require.NoError(t, validateGitIgnoredRepo(t, v, repo, gitIgnoredSuffix))
}

func TestNoGitIgnoredRequiresExperiment(t *testing.T) {
	t.Parallel()

	v := gitIgnoredVenv(t)
	repo := newGitIgnoredRepo(t, v)

	_, _, err := helpers.RunTerragruntCommandWithOutputWithVenv(
		t,
		v,
		"terragrunt find --no-color --working-dir "+repo+" --no-git-ignored",
	)
	require.Error(t, err)
}

func TestNoGitIgnoredKeepsGeneratedUnitsInIgnoredDirectories(t *testing.T) {
	t.Parallel()

	v := gitIgnoredVenv(t)
	repo := newGitIgnoredRepo(t, v)

	_, stderr, err := helpers.RunTerragruntCommandWithOutputWithVenv(
		t,
		v,
		"terragrunt stack generate --no-color --log-level warn --working-dir "+repo+gitIgnoredSuffix,
	)
	require.NoError(t, err, stderr)

	assert.ElementsMatch(t, slices.Concat(
		[]string{"beside/service", "inside/.terragrunt-stack/service"},
		gitIgnoredFound,
	), findInGitIgnoredRepo(t, v, repo, gitIgnoredSuffix))
}
