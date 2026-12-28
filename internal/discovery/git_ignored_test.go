package discovery_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/vexec"
)

// gitIgnoring returns a Git that lists exactly paths as ignored, as ls-files
// spells them, and records the directory each command ran from in ranFrom.
func gitIgnoring(ranFrom *[]string, paths ...string) vexec.Exec {
	return vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
		if inv.Args[0] != "ls-files" {
			return vexec.Result{}
		}

		*ranFrom = append(*ranFrom, inv.Dir)

		return vexec.Result{Stdout: []byte(strings.Join(paths, "\x00") + "\x00")}
	})
}

// gitFailing returns a Git that fails every command with err.
func gitFailing(err error) vexec.Exec {
	return vexec.NewMemExec(func(context.Context, vexec.Invocation) vexec.Result {
		return vexec.Result{Err: err, ExitCode: 128}
	})
}

// readsRoot makes a unit read root.hcl, so a reading= filter selects it.
const readsRoot = `include "root" {
  path = find_in_parent_folders("root.hcl")
}
`

// readsMissingRoot is a template that is not valid where it sits: no unit above it provides the file it reads.
const readsMissingRoot = `include "root" {
  path = find_in_parent_folders("template-root.hcl")
}
`

// gitIgnoredFixture is a repository whose Git ignores a template directory, a
// generated stack directory, a unit a stack generates beside itself, and one
// config file, while a unit force-added under the ignored template directory
// stays tracked. The template is not valid where it sits: it fails to parse.
func gitIgnoredFixture() map[string]string {
	return map[string]string{
		"root.hcl":                              "",
		"dev/terragrunt.hcl":                    readsRoot,
		"dev/legacy/terragrunt.hcl":             readsRoot,
		"vendor/tracked/terragrunt.hcl":         readsRoot,
		"vendor/templates/child/terragrunt.hcl": readsMissingRoot,
		".terragrunt-stack/gen/terragrunt.hcl":  readsRoot,
		"stack/terragrunt.stack.hcl":            "stack \"unit\" {\n  source = \"./unit\"\n  path = \"unit\"\n}\n",
		"stack/service/terragrunt.hcl":          readsRoot,
	}
}

// gitIgnoredListing is what ls-files --others --ignored --exclude-standard
// --directory reports for gitIgnoredFixture: the tracked unit under vendor/
// keeps vendor/ from collapsing, so only its ignored sibling is listed.
func gitIgnoredListing() []string {
	return []string{
		"vendor/templates/",
		".terragrunt-stack/",
		"stack/service/",
		"dev/legacy/terragrunt.hcl",
	}
}

func TestDiscoveryPipelineLeavesGitIgnoredPathsAlone(t *testing.T) {
	t.Parallel()

	var ranFrom []string

	run := pipelineRun{
		files:        gitIgnoredFixture(),
		queries:      []string{"reading=./root.hcl"},
		noGitIgnored: true,
		exec:         gitIgnoring(&ranFrom, gitIgnoredListing()...),
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err, "the template under vendor/ must not be parsed")
	assert.ElementsMatch(t, repoPaths([]string{
		"dev",
		"vendor/tracked",
		".terragrunt-stack/gen",
		"stack/service",
	}), got.Paths())
	assert.Equal(t, []string{corpusRepoRoot}, ranFrom, "ls-files runs once, from the repository root")
}

func TestDiscoveryPipelineParsesGitIgnoredPathsByDefault(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files:   gitIgnoredFixture(),
		queries: []string{"reading=./root.hcl"},
	}

	_, err := run.discover(t.Context(), t)
	require.Error(t, err, "without --no-git-ignored the template is parsed, and fails")
}

func TestDiscoveryPipelineKeepsEveryPathWhenGitFails(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"dev/terragrunt.hcl":                    "",
			"vendor/templates/child/terragrunt.hcl": "",
		},
		noGitIgnored: true,
		exec:         gitFailing(errors.New("fatal: not a git repository")),
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)
	assert.ElementsMatch(t, repoPaths([]string{"dev", "vendor/templates/child"}), got.Paths())
}

func TestDiscoveryPipelineKeepsTheWorkingDirectoryGitIgnores(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"vendor/templates/child/terragrunt.hcl": "",
		},
		workingDir:   "vendor/templates/child",
		noGitIgnored: true,
		exec:         gitIgnoring(&[]string{}, "vendor/templates/"),
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)
	assert.Equal(
		t,
		repoPaths([]string{"vendor/templates/child"}),
		got.Paths(),
		"the directory a run starts in is never skipped",
	)
}

func TestDiscoveryPipelineSkipsGitIgnoredPathsForDependents(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"dev/terragrunt.hcl":                    dependenciesOn("../vendor/templates/child"),
			"vendor/templates/child/terragrunt.hcl": "",
			"live/terragrunt.hcl":                   dependenciesOn("../dev"),
			"vendor/other/terragrunt.hcl":           dependenciesOn("../../live"),
		},
		queries:      []string{"...{./dev}"},
		noGitIgnored: true,
		exec:         gitIgnoring(&[]string{}, "vendor/"),
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)
	assert.ElementsMatch(t, repoPaths([]string{"dev", "live"}), got.Paths(), "a dependent Git ignores is not walked up to")

	// Without the flag, the same walk also reaches the dependent Git ignores.
	defaultRun := pipelineRun{files: run.files, queries: run.queries}

	got, err = defaultRun.discover(t.Context(), t)
	require.NoError(t, err)
	assert.ElementsMatch(t, repoPaths([]string{"dev", "live", "vendor/other"}), got.Paths())
}

func TestDiscoveryPipelineKeepsTheListedDirectoryItself(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files:        map[string]string{"vendor/child/terragrunt.hcl": ""},
		workingDir:   "vendor",
		noGitIgnored: true,
		exec:         gitIgnoring(&[]string{}, "vendor/"),
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)
	assert.Equal(t, repoPaths([]string{"vendor/child"}), got.Paths())
}
