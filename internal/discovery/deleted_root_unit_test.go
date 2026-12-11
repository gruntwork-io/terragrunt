package discovery_test

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/discovery"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDiscovery_DependencyOnDeletedRootUnit pins that a unit at the root of the repository is reported like any
// other deleted unit when a dependency block still points at it.
func TestDiscovery_DependencyOnDeletedRootUnit(t *testing.T) {
	t.Parallel()

	const dependsOnRoot = "dependency \"root\" {\n  config_path = \"..\"\n}\n"

	tcs := []struct {
		name      string
		filters   []string
		modifyApp bool
	}{
		{
			name:    "untouched dependent",
			filters: []string{"...[HEAD~1...HEAD]"},
		},
		{
			name:    "untouched dependent in the working tree",
			filters: []string{"...[HEAD~1...HEAD]... | ./**"},
		},
		{
			name:      "modified dependent",
			filters:   []string{"[HEAD~1...HEAD]"},
			modifyApp: true,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmpDir, runner := setupGitRepo(t)

			createUnit(t, tmpDir, ".", `# root`)
			createUnit(t, tmpDir, "app", dependsOnRoot)
			commitChanges(t, runner, "Initial commit")

			require.NoError(t, os.Remove(filepath.Join(tmpDir, "terragrunt.hcl")))

			if tc.modifyApp {
				createUnit(t, tmpDir, "app", dependsOnRoot+"# modified\n")
			}

			commitChanges(t, runner, "Delete the root unit")

			_, err := discoverForRunAll(t, tmpDir, tc.filters...)

			deleted, ok := errors.AsType[discovery.DeletedDependencyError](err)
			require.True(t, ok, "unexpected error %v", err)
			assert.Equal(t, ".", deleted.Path)
			assert.Equal(t, "HEAD~1", deleted.Ref)
			assert.Contains(t, deleted.Error(), "points at the configuration at the repository root, which exists at HEAD~1")
		})
	}
}

// TestDiscovery_DependencyOnUnitKeepingJSONConfig pins that removing terragrunt.hcl beside terragrunt.hcl.json changes
// the unit instead of removing it, so a dependency on it is not reported as deleted and it is not destroyed.
func TestDiscovery_DependencyOnUnitKeepingJSONConfig(t *testing.T) {
	t.Parallel()

	for _, unitDir := range []string{".", "vpc"} {
		t.Run(unitDir, func(t *testing.T) {
			t.Parallel()

			tmpDir, runner := setupGitRepo(t)

			createUnit(t, tmpDir, unitDir, `# unit`)
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, unitDir, "terragrunt.hcl.json"), []byte(`{}`), 0o644))
			createUnit(t, tmpDir, filepath.Join(unitDir, "app"), "dependency \"unit\" {\n  config_path = \"..\"\n}\n")
			commitChanges(t, runner, "Initial commit")

			require.NoError(t, os.Remove(filepath.Join(tmpDir, unitDir, "terragrunt.hcl")))
			commitChanges(t, runner, "Keep only the JSON configuration")

			components, err := discoverForRunAll(t, tmpDir, "...[HEAD~1...HEAD]")
			require.NoError(t, err)

			got := make([]string, 0, len(components))

			for _, c := range components {
				dctx := c.DiscoveryContext()
				assert.False(t, dctx.RemovedInRef(), "%s is planned as removed", c.Path())

				rel, err := filepath.Rel(dctx.WorkingDir, c.Path())
				require.NoError(t, err)

				got = append(got, filepath.ToSlash(rel)+"@"+dctx.Ref)
			}

			// The unit runs at "to" as a changed unit, and its dependent is found in the working tree like that of
			// any changed unit.
			assert.ElementsMatch(t, []string{unitDir + "@HEAD", path.Join(unitDir, "app") + "@"}, got)
		})
	}
}

// TestDiscovery_DependencyOnDeletedJSONUnit pins that the error for a deleted unit configured only by
// terragrunt.hcl.json names that file.
func TestDiscovery_DependencyOnDeletedJSONUnit(t *testing.T) {
	t.Parallel()

	tmpDir, runner := setupGitRepo(t)

	depDir := filepath.Join(tmpDir, "dep")
	require.NoError(t, os.MkdirAll(depDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "terragrunt.hcl.json"), []byte(`{}`), 0o644))
	createUnit(t, tmpDir, "app", "dependency \"dep\" {\n  config_path = \"../dep\"\n}\n")
	commitChanges(t, runner, "Initial commit")

	require.NoError(t, os.RemoveAll(depDir))
	commitChanges(t, runner, "Delete dep")

	_, err := discoverForRunAll(t, tmpDir, "...[HEAD~1...HEAD]")

	deleted, ok := errors.AsType[discovery.DeletedDependencyError](err)
	require.True(t, ok, "unexpected error %v", err)
	assert.Equal(t, "dep", deleted.Path)

	notFound, ok := errors.AsType[config.TerragruntConfigNotFoundError](err)
	require.True(t, ok, "unexpected error %v", err)
	assert.Equal(t, "terragrunt.hcl.json", filepath.Base(notFound.Path))
}
