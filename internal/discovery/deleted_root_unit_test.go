package discovery_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/discovery"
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
