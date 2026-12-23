package discovery_test

import (
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/discovery"
	"github.com/gruntwork-io/terragrunt/internal/filter"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/require"
)

func TestDiscovery_ReadingFilterMatchesStackSources(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		reading string
		want    []string
	}{
		{
			name:    "unit config in a relative unit source",
			reading: "catalog/units/app/terragrunt.hcl",
			want:    []string{"live"},
		},
		{
			name:    "nested file in a unit source",
			reading: "catalog/units/app/files/data.json",
			want:    []string{"live"},
		},
		{
			name:    "stack file in a stack source",
			reading: "catalog/stacks/data/terragrunt.stack.hcl",
			want:    []string{"live"},
		},
		{
			name:    "unit config in the unit source of a catalog stack",
			reading: "catalog/units/db/terragrunt.hcl",
			want:    []string{"catalog/stacks/data", "live"},
		},
		{
			name:    "unit config in the source of a disabled unit",
			reading: "catalog/units/off/terragrunt.hcl",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fsys, root := venvtest.LoadFS(t, stackSourceFixture)
			require.NoError(t, vfs.WriteFile(fsys, filepath.Join(root, ".git"), []byte("gitdir: /elsewhere/.git\n"), 0o644))

			l := logger.CreateLogger()

			filters, err := filter.ParseFilterQueries(l, []string{"reading=" + tc.reading})
			require.NoError(t, err)

			opts := options.NewTerragruntOptions()
			opts.WorkingDir = root
			opts.RootWorkingDir = root

			components, err := discovery.NewDiscovery(root).
				WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: root}).
				WithFilters(filters).
				Discover(config.WithCaches(t.Context()), l, venv.MemVenv().WithFS(fsys), new(config.Store), opts)
			require.NoError(t, err)

			paths := make([]string, 0, len(components))

			for _, c := range components {
				rel, err := filepath.Rel(root, c.Path())
				require.NoError(t, err)

				paths = append(paths, filepath.ToSlash(rel))
			}

			require.ElementsMatch(t, tc.want, paths)
		})
	}
}
