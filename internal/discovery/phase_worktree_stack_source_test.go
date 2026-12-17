package discovery_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/discovery"
	"github.com/gruntwork-io/terragrunt/internal/filter"
	"github.com/gruntwork-io/terragrunt/internal/stacks/generate"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/internal/worktrees"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/require"
)

const stackSourceFixture = "../../test/fixtures/filter/git-stack-component-source"

func TestWorktreePhase_Integration_StackComponentSourceChanges(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		base    map[string]string
		writes  map[string]string
		name    string
		removes []string
		want    []string
	}{
		{
			name:   "unit config in a unit source",
			writes: map[string]string{"catalog/units/app/terragrunt.hcl": "inputs = {\n  name = \"app-x\"\n}\n"},
			want:   []string{"live", "live/.terragrunt-stack/app"},
		},
		{
			name:   "file added beside the unit config of a unit source",
			writes: map[string]string{"catalog/units/app/extra.hcl": "locals {}\n"},
			want:   []string{"live", "live/.terragrunt-stack/app"},
		},
		{
			name:    "file removed from a unit source",
			removes: []string{"catalog/units/app/old.hcl"},
			want:    []string{"live", "live/.terragrunt-stack/app"},
		},
		{
			name:   "nested file in a unit source",
			writes: map[string]string{"catalog/units/app/files/data.json": "{\"size\": \"large\"}\n"},
			want:   []string{"live", "live/.terragrunt-stack/app"},
		},
		{
			name: "stack file in a stack source",
			writes: map[string]string{"catalog/stacks/data/terragrunt.stack.hcl": `unit "db" {
  source = "${get_repo_root()}/catalog/units/db"
  path   = "db"
}

unit "cache" {
  source = "${get_repo_root()}/catalog/units/db"
  path   = "cache"
}
`},
			want: []string{
				"live",
				"live/.terragrunt-stack/data",
				"live/.terragrunt-stack/data/.terragrunt-stack/cache",
			},
		},
		{
			name:   "unit config in the unit source of a nested stack",
			writes: map[string]string{"catalog/units/db/terragrunt.hcl": "inputs = {\n  name = \"db-x\"\n}\n"},
			want: []string{
				"live",
				"live/.terragrunt-stack/data",
				"live/.terragrunt-stack/data/.terragrunt-stack/db",
			},
		},
		{
			name: "unit config in a nested stack source that reads values",
			base: map[string]string{
				"catalog/stacks/valued/terragrunt.stack.hcl": `unit "db" {
  source = "${get_repo_root()}/catalog/units/${values.unit}"
  path   = "db"
}
`,
				"other/terragrunt.stack.hcl": `stack "valued" {
  source = "../catalog/stacks/valued"
  path   = "valued"

  values = {
    unit = "db"
  }
}
`,
			},
			writes: map[string]string{"catalog/units/db/terragrunt.hcl": "inputs = {\n  name = \"db-x\"\n}\n"},
			want: []string{
				"live",
				"live/.terragrunt-stack/data",
				"live/.terragrunt-stack/data/.terragrunt-stack/db",
				"other",
				"other/.terragrunt-stack/valued",
				"other/.terragrunt-stack/valued/.terragrunt-stack/db",
			},
		},
		{
			name: "unit config in a nested stack source built from the generated directory",
			base: map[string]string{
				"catalog/stacks/terragrunt-dir/terragrunt.stack.hcl": `unit "db" {
  source = "${get_terragrunt_dir()}/../../../catalog/units/db"
  path   = "db"
}
`,
				"other/terragrunt.stack.hcl": `stack "terragrunt-dir" {
  source = "../catalog/stacks/terragrunt-dir"
  path   = "terragrunt-dir"
}
`,
			},
			writes: map[string]string{"catalog/units/db/terragrunt.hcl": "inputs = {\n  name = \"db-x\"\n}\n"},
			want: []string{
				"live",
				"live/.terragrunt-stack/data",
				"live/.terragrunt-stack/data/.terragrunt-stack/db",
				"other",
				"other/.terragrunt-stack/terragrunt-dir",
				"other/.terragrunt-stack/terragrunt-dir/.terragrunt-stack/db",
			},
		},
		{
			name: "unit config in the last copy of a recursive stack",
			base: map[string]string{
				"catalog/units/u0/terragrunt.hcl": "inputs = {}\n",
				"catalog/units/u1/terragrunt.hcl": "inputs = {}\n",
				"catalog/units/u2/terragrunt.hcl": "inputs = {}\n",
				"catalog/stacks/repeat/terragrunt.stack.hcl": `unit "u" {
  source = "${get_repo_root()}/catalog/units/u${values.n}"
  path   = "u"
}

stack "next" {
  source  = "${get_repo_root()}/catalog/stacks/repeat"
  path    = "next"
  enabled = values.n > 0
  values  = { n = values.n - 1 }
}
`,
				"other/terragrunt.stack.hcl": `stack "first" {
  source = "../catalog/stacks/repeat"
  path   = "first"
  values = { n = 2 }
}
`,
			},
			writes: map[string]string{"catalog/units/u0/terragrunt.hcl": "inputs = { name = \"new\" }\n"},
			want: []string{
				"other",
				"other/.terragrunt-stack/first",
				"other/.terragrunt-stack/first/.terragrunt-stack/next",
				"other/.terragrunt-stack/first/.terragrunt-stack/next/.terragrunt-stack/next",
				"other/.terragrunt-stack/first/.terragrunt-stack/next/.terragrunt-stack/next/.terragrunt-stack/u",
			},
		},
		{
			name:   "module of a unit source",
			writes: map[string]string{"catalog/modules/app/main.tf": "variable \"name\" {}\n"},
			want:   []string{"live/.terragrunt-stack/app"},
		},
		{
			name: "source of a disabled unit",
			writes: map[string]string{
				"catalog/units/off/terragrunt.hcl": "inputs = {\n  name = \"off-x\"\n}\n",
				"live/standalone/terragrunt.hcl":   "inputs = {\n  name = \"standalone-x\"\n}\n",
			},
			want: []string{"live/standalone"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root, runner := setupGitRepo(t)
			helpers.CopyDir(t, stackSourceFixture, root)

			for path, contents := range tc.base {
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, filepath.FromSlash(path))), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), []byte(contents), 0o644))
			}

			commitChanges(t, runner, "Create the catalog and the stacks")

			for path, contents := range tc.writes {
				require.NoError(t, os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), []byte(contents), 0o644))
			}

			for _, path := range tc.removes {
				require.NoError(t, os.Remove(filepath.Join(root, filepath.FromSlash(path))))
			}

			commitChanges(t, runner, "Change the catalog")

			paths, _ := discoverChangedComponents(t, root, options.NewTerragruntOptions(), "!./catalog/**")
			require.ElementsMatch(t, tc.want, paths)
		})
	}
}

func TestWorktreePhase_Integration_StackSourceUnderSymlink(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("Windows requires permission to create symlinks")
	}

	app := []string{"live", "live/.terragrunt-stack/app"}

	for _, tc := range []struct {
		name    string
		link    string
		target  string
		changed string
		want    []string
		noCAS   bool
	}{
		{
			name:    "parent of the unit source",
			link:    "units",
			target:  "templates",
			changed: "templates/app/terragrunt.hcl",
			want:    app,
		},
		{
			name:    "unit source root",
			link:    "units/app",
			target:  "template",
			changed: "units/template/terragrunt.hcl",
			want:    app,
			noCAS:   true,
		},
		{
			name:    "directory inside the unit source",
			link:    "units/app/files",
			target:  "../assets",
			changed: "units/assets/data.json",
			want:    app,
			noCAS:   true,
		},
		{
			name:    "nested stack source root",
			link:    "stacks/data",
			target:  "template",
			changed: "units/db/terragrunt.hcl",
			want: []string{
				"live",
				"live/.terragrunt-stack/data",
				"live/.terragrunt-stack/data/.terragrunt-stack/db",
			},
			noCAS: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root, runner := setupGitRepo(t)
			helpers.CopyDir(t, stackSourceFixture, root)

			fsys := venvtest.NewOSWithEmptyEnv().FS
			link := filepath.Join(root, "catalog", tc.link)
			require.NoError(t, fsys.Rename(link, filepath.Join(filepath.Dir(link), tc.target)))
			require.NoError(t, vfs.Symlink(fsys, tc.target, link))
			commitChanges(t, runner, "Link the catalog source")

			file := filepath.Join(root, "catalog", tc.changed)
			contents, err := vfs.ReadFile(fsys, file)
			require.NoError(t, err)
			require.NoError(t, vfs.WriteFile(fsys, file, append(contents, '\n'), 0o644))
			commitChanges(t, runner, "Change the source file")

			opts := options.NewTerragruntOptions()
			opts.NoCAS = tc.noCAS
			paths, _ := discoverChangedComponents(t, root, opts, "!./catalog/**")
			require.ElementsMatch(t, tc.want, paths)
		})
	}
}

func TestWorktreePhase_Integration_ChangedParentLink(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("Windows requires permission to create symlinks")
	}

	for _, tc := range []struct {
		parent string
		config string
		want   []string
	}{
		{
			parent: "units",
			config: "app/terragrunt.hcl",
			want:   []string{"live", "live/.terragrunt-stack/app", "live/.terragrunt-stack/data"},
		},
		{
			parent: "stacks",
			config: "data/terragrunt.stack.hcl",
			want:   []string{"live", "live/.terragrunt-stack/data"},
		},
	} {
		t.Run(tc.parent, func(t *testing.T) {
			t.Parallel()

			root, runner := setupGitRepo(t)
			helpers.CopyDir(t, stackSourceFixture, root)

			fsys := venvtest.NewOSWithEmptyEnv().FS
			link := filepath.Join(root, "catalog", tc.parent)
			v1 := filepath.Join(root, "catalog", "templates-v1")
			v2 := filepath.Join(root, "catalog", "templates-v2")

			require.NoError(t, fsys.Rename(link, v1))
			helpers.CopyDir(t, v1, v2)

			path := filepath.Join(v2, tc.config)
			contents, err := vfs.ReadFile(fsys, path)
			require.NoError(t, err)
			require.NoError(t, vfs.WriteFile(fsys, path, append(contents, '\n'), 0o644))
			require.NoError(t, vfs.Symlink(fsys, "templates-v1", link))
			commitChanges(t, runner, "Add two templates and link the first")

			require.NoError(t, fsys.Remove(link))
			require.NoError(t, vfs.Symlink(fsys, "templates-v2", link))
			commitChanges(t, runner, "Change only the link to the second template")

			paths, _ := discoverChangedComponents(t, root, options.NewTerragruntOptions(), "!./catalog/**")
			require.ElementsMatch(t, tc.want, paths)
		})
	}
}

func TestWorktreePhase_Integration_StackNotGeneratedForUnreadChanges(t *testing.T) {
	t.Parallel()

	root, runner := setupGitRepo(t)
	helpers.CopyDir(t, stackSourceFixture, root)
	commitChanges(t, runner, "Create the catalog and the stacks")

	unitConfig := filepath.Join(root, "live", "standalone", "terragrunt.hcl")
	require.NoError(t, os.WriteFile(unitConfig, []byte("inputs = {\n  name = \"standalone-x\"\n}\n"), 0o644))
	commitChanges(t, runner, "Change the standalone unit")

	paths, w := discoverChangedComponents(t, root, options.NewTerragruntOptions())
	require.ElementsMatch(t, []string{"live/standalone"}, paths)
	require.Empty(t, w.ReadingAffectedStacks)

	for _, pair := range w.WorktreePairs {
		for _, wt := range []worktrees.Worktree{pair.FromWorktree, pair.ToWorktree} {
			require.NotEmpty(t, wt.Path)
			require.NoDirExists(t, filepath.Join(wt.Path, "live", ".terragrunt-stack"))
		}
	}
}

// discoverChangedComponents returns the repository paths of the components [HEAD~1...HEAD] selects, and the worktrees.
func discoverChangedComponents(
	t *testing.T, root string, opts *options.TerragruntOptions, extraFilters ...string,
) ([]string, *worktrees.Worktrees) {
	t.Helper()

	l := logger.CreateLogger()
	v := venvtest.NewOSWithEmptyEnv()
	s := new(config.Store)
	ctx := config.WithCaches(t.Context())

	filters, err := filter.ParseFilterQueries(l, append([]string{"[HEAD~1...HEAD]"}, extraFilters...))
	require.NoError(t, err)

	opts.WorkingDir = root
	opts.RootWorkingDir = root
	opts.Filters = filters

	w, err := worktrees.NewWorktrees(ctx, l, v, worktrees.WorktreeOpts{
		WorkingDir:     root,
		GitExpressions: filters.UniqueGitFilters(),
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, w.Cleanup(context.WithoutCancel(ctx), l, v))
	})

	require.NoError(t, generate.WorktreeStacks(ctx, l, v, s, opts, w))

	components, err := discovery.NewDiscovery(root).
		WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: root}).
		WithWorktrees(w).
		WithFilters(filters).
		Discover(ctx, l, v, s, opts)
	require.NoError(t, err)

	paths := make([]string, 0, len(components))

	for _, c := range components {
		rel, err := filepath.Rel(root, w.DisplayPath(c.Path()))
		require.NoError(t, err)

		paths = append(paths, filepath.ToSlash(rel))
	}

	return paths, w
}
