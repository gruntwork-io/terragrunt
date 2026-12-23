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

// TestDiscovery_DependentsOfDeletedUnit pins that the dependents of a unit the Git diff deleted are found at the
// "to" reference.
func TestDiscovery_DependentsOfDeletedUnit(t *testing.T) {
	t.Parallel()

	const dependsOnDep = "dependency \"dep\" {\n  config_path = \"../dep\"\n}\n"

	tcs := []struct {
		name               string
		filters            []string
		want               []string
		untouchedDependent bool
		wantDeleted        bool
	}{
		{
			name:    "edited dependent",
			filters: []string{"...[HEAD~1...HEAD]"},
			want:    []string{"consumer@HEAD", "dep@HEAD~1"},
		},
		{
			name:    "edited dependent with dependency expansion",
			filters: []string{"...[HEAD~1...HEAD]..."},
			want:    []string{"consumer@HEAD", "dep@HEAD~1"},
		},
		{
			name:    "edited dependent without dependent expansion",
			filters: []string{"[HEAD~1...HEAD]"},
			want:    []string{"consumer@HEAD", "dep@HEAD~1"},
		},
		{
			name:               "untouched dependent",
			filters:            []string{"...[HEAD~1...HEAD]"},
			untouchedDependent: true,
			wantDeleted:        true,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmpDir, runner := setupGitRepo(t)

			createUnit(t, tmpDir, "dep", `# dep`)
			createUnit(t, tmpDir, "consumer", dependsOnDep)

			if tc.untouchedDependent {
				createUnit(t, tmpDir, "untouched", dependsOnDep)
			}

			commitChanges(t, runner, "Initial commit")

			require.NoError(t, os.RemoveAll(filepath.Join(tmpDir, "dep")))
			createUnit(t, tmpDir, "consumer", `# consumer`)
			commitChanges(t, runner, "Delete dep")

			components, err := discoverForRunAll(t, tmpDir, tc.filters...)
			if tc.wantDeleted {
				deleted, ok := errors.AsType[discovery.DeletedDependencyError](err)
				require.True(t, ok, "unexpected error %v", err)
				assert.Equal(t, "dep", deleted.Path)
				assert.Equal(t, "HEAD~1", deleted.Ref)

				return
			}

			require.NoError(t, err)

			got := make([]string, 0, len(components))

			for _, c := range components {
				dctx := c.DiscoveryContext()

				rel, err := filepath.Rel(dctx.WorkingDir, c.Path())
				require.NoError(t, err)

				got = append(got, rel+"@"+dctx.Ref)
			}

			assert.ElementsMatch(t, tc.want, got)
		})
	}
}
