package config_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
	inthclparse "github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const stackSourceFixture = "../../test/fixtures/filter/git-stack-component-source"

func TestMarkStackSourcesAsRead(t *testing.T) {
	t.Parallel()

	appFiles := []string{
		"catalog/units/app/files/data.json",
		"catalog/units/app/old.hcl",
		"catalog/units/app/terragrunt.hcl",
	}

	testCases := []struct {
		sourceMap map[string]string
		files     map[string]string
		stackCfg  func(root string) *config.StackConfig
		name      string
		want      []string
	}{
		{
			name: "relative unit source",
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Units: []*config.Unit{{Name: "app", Source: "../catalog/units/app"}}}
			},
			want: appFiles,
		},
		{
			name: "absolute stack source",
			stackCfg: func(root string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{
					{Name: "data", Source: filepath.Join(root, "catalog", "stacks", "data")},
				}}
			},
			want: []string{"catalog/stacks/data/terragrunt.stack.hcl", "catalog/units/db/terragrunt.hcl"},
		},
		{
			name: "stack source whose stack file reads values",
			files: map[string]string{
				"catalog/stacks/valued/terragrunt.stack.hcl": `unit "db" {
  source = "${get_repo_root()}/catalog/units/${values.unit}"
  path   = "db"
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{{
					Name:   "valued",
					Source: "../catalog/stacks/valued",
					Values: new(cty.ObjectVal(map[string]cty.Value{"unit": cty.StringVal("db")})),
				}}}
			},
			want: []string{"catalog/stacks/valued/terragrunt.stack.hcl", "catalog/units/db/terragrunt.hcl"},
		},
		{
			name: "relative source in a stack file resolved from its generated directory",
			files: map[string]string{
				"catalog/stacks/rel/terragrunt.stack.hcl": `unit "db" {
  source = "../../../../catalog/units/db"
  path   = "db"
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{
					Stacks: []*config.Stack{{Name: "rel", Source: "../catalog/stacks/rel", Path: "group/rel"}},
				}
			},
			want: []string{"catalog/stacks/rel/terragrunt.stack.hcl", "catalog/units/db/terragrunt.hcl"},
		},
		{
			name: "relative source in a stack file that exists only beside its catalog directory",
			files: map[string]string{
				"catalog/stacks/rel/terragrunt.stack.hcl": `unit "db" {
  source = "../../units/db"
  path   = "db"
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{{Name: "rel", Source: "../catalog/stacks/rel", Path: "rel"}}}
			},
			want: []string{"catalog/stacks/rel/terragrunt.stack.hcl"},
		},
		{
			name: "stack blocks that share a source with different values",
			files: map[string]string{
				"catalog/stacks/valued/terragrunt.stack.hcl": `unit "picked" {
  source = "${get_repo_root()}/catalog/units/${values.unit}"
  path   = "picked"
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{
					{
						Name:   "first",
						Source: "../catalog/stacks/valued",
						Path:   "first",
						Values: new(cty.ObjectVal(map[string]cty.Value{"unit": cty.StringVal("db")})),
					},
					{
						Name:   "second",
						Source: "../catalog/stacks/valued",
						Path:   "second",
						Values: new(cty.ObjectVal(map[string]cty.Value{"unit": cty.StringVal("off")})),
					},
				}}
			},
			want: []string{
				"catalog/stacks/valued/terragrunt.stack.hcl",
				"catalog/units/db/terragrunt.hcl",
				"catalog/units/off/terragrunt.hcl",
			},
		},
		{
			name: "stack blocks that share a source and read their generated directory",
			files: map[string]string{
				"catalog/stacks/by-dir/terragrunt.stack.hcl": `unit "picked" {
  source = "${get_terragrunt_dir()}/../../../catalog/units/${basename(get_terragrunt_dir())}"
  path   = "picked"
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{
					{Name: "db", Source: "../catalog/stacks/by-dir", Path: "db"},
					{Name: "off", Source: "../catalog/stacks/by-dir", Path: "off"},
				}}
			},
			want: []string{
				"catalog/stacks/by-dir/terragrunt.stack.hcl",
				"catalog/units/db/terragrunt.hcl",
				"catalog/units/off/terragrunt.hcl",
			},
		},
		{
			name: "nested stack block that two parents reach",
			files: map[string]string{
				"catalog/stacks/env/terragrunt.stack.hcl": `stack "data" {
  source = "${get_repo_root()}/catalog/stacks/pick"
  path   = "data"
}
`,
				"catalog/stacks/pick/terragrunt.stack.hcl": `unit "picked" {
  source = "${get_repo_root()}/catalog/units/${basename(dirname(dirname(get_terragrunt_dir())))}"
  path   = "picked"
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{
					{Name: "db", Source: "../catalog/stacks/env", Path: "db"},
					{Name: "off", Source: "../catalog/stacks/env", Path: "off"},
				}}
			},
			want: []string{
				"catalog/stacks/env/terragrunt.stack.hcl",
				"catalog/stacks/pick/terragrunt.stack.hcl",
				"catalog/units/db/terragrunt.hcl",
				"catalog/units/off/terragrunt.hcl",
			},
		},
		{
			name: "stack file that declares its values in a values block",
			files: map[string]string{
				"catalog/stacks/declared/terragrunt.stack.hcl": `values {
  value "unit" {
    type = string
  }
}

unit "db" {
  source = "${get_repo_root()}/catalog/units/${values.unit}"
  path   = "db"
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{{
					Name:   "declared",
					Source: "../catalog/stacks/declared",
					Path:   "declared",
					Values: new(cty.ObjectVal(map[string]cty.Value{"unit": cty.StringVal("db")})),
				}}}
			},
			want: []string{"catalog/stacks/declared/terragrunt.stack.hcl", "catalog/units/db/terragrunt.hcl"},
		},
		{
			name: "unit source built from the generated directory of a stack file",
			files: map[string]string{
				"catalog/stacks/terragrunt-dir/terragrunt.stack.hcl": `unit "db" {
  source = "${get_terragrunt_dir()}/../../../catalog/units/db"
  path   = "db"
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{
					{Name: "terragrunt-dir", Source: "../catalog/stacks/terragrunt-dir", Path: "terragrunt-dir"},
				}}
			},
			want: []string{"catalog/stacks/terragrunt-dir/terragrunt.stack.hcl", "catalog/units/db/terragrunt.hcl"},
		},
		{
			name: "two stack sources that alternate until the last unit",
			files: map[string]string{
				"catalog/stacks/a/terragrunt.stack.hcl": `unit "picked" {
  source = "${get_repo_root()}/catalog/units/${values.unit}"
  path   = "picked"
}

stack "b" {
  source  = "${get_repo_root()}/catalog/stacks/b"
  path    = "b"
  enabled = values.unit == "db"
}
`,
				"catalog/stacks/b/terragrunt.stack.hcl": `stack "a" {
  source = "${get_repo_root()}/catalog/stacks/a"
  path   = "a"
  values = { unit = "off" }
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{{
					Name:   "a",
					Source: "../catalog/stacks/a",
					Path:   "a",
					Values: new(cty.ObjectVal(map[string]cty.Value{"unit": cty.StringVal("db")})),
				}}}
			},
			want: []string{
				"catalog/stacks/a/terragrunt.stack.hcl",
				"catalog/stacks/b/terragrunt.stack.hcl",
				"catalog/units/db/terragrunt.hcl",
				"catalog/units/off/terragrunt.hcl",
			},
		},
		{
			name: "stack sources that form a cycle",
			files: map[string]string{
				"catalog/stacks/a/terragrunt.stack.hcl": `stack "b" {
  source = "${get_repo_root()}/catalog/stacks/b"
  path   = "b"
}
`,
				"catalog/stacks/b/terragrunt.stack.hcl": `stack "a" {
  source = "${get_repo_root()}/catalog/stacks/a"
  path   = "a"
}
`,
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Stacks: []*config.Stack{{Name: "a", Source: "../catalog/stacks/a"}}}
			},
			want: []string{"catalog/stacks/a/terragrunt.stack.hcl", "catalog/stacks/b/terragrunt.stack.hcl"},
		},
		{
			name: "units that share a source",
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Units: []*config.Unit{
					{Name: "app", Source: "../catalog/units/app"},
					{Name: "app-copy", Source: "../catalog/units/../units/app"},
				}}
			},
			want: appFiles,
		},
		{
			name: "disabled unit",
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Units: []*config.Unit{
					{Name: "off", Source: "../catalog/units/off", Enabled: new(false)},
					{Name: "db", Source: "../catalog/units/db"},
				}}
			},
			want: []string{"catalog/units/db/terragrunt.hcl"},
		},
		{
			name: "remote and missing sources",
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Units: []*config.Unit{
					{Name: "remote", Source: "git::https://example.com/catalog.git//units/app"},
					{Name: "missing", Source: "../catalog/units/missing"},
				}}
			},
		},
		{
			name: "remote source mapped to a local directory",
			sourceMap: map[string]string{
				"git::https://example.com/catalog.git": "catalog",
			},
			stackCfg: func(string) *config.StackConfig {
				return &config.StackConfig{Units: []*config.Unit{
					{Name: "app", Source: "git::https://example.com/catalog.git//units/app"},
				}}
			},
			want: appFiles,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fsys, root := loadStackSourceFixture(t)
			stackFile := filepath.Join(root, "live", config.DefaultStackFile)

			for path, contents := range tc.files {
				require.NoError(t, vfs.WriteFile(fsys, filepath.Join(root, filepath.FromSlash(path)), []byte(contents), 0o644))
			}

			ctx, pctx := newTestParsingContext(t, stackFile)
			pctx = pctx.WithFileReadTracking()

			for url, rel := range tc.sourceMap {
				pctx.SourceMap[url] = filepath.Join(root, filepath.FromSlash(rel))
			}

			v := venvtest.NewWithOSFS().WithFS(fsys)

			require.NoError(t, markFixtureStackSources(ctx, v, pctx, stackFile, tc.stackCfg(root)))
			require.ElementsMatch(t, fixturePaths(root, tc.want), pctx.FilesRead.Paths())
		})
	}
}

func TestMarkStackSourcesAsReadThroughSourceLink(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)
	link := filepath.Join(root, "catalog", "stacks", "alias")
	require.NoError(t, vfs.Symlink(fsys, "data", link))

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()
	require.NoError(t, pctx.Experiments.EnableExperiment(experiment.Symlinks))

	v := venvtest.NewWithOSFS().WithFS(fsys)
	stackCfg := &config.StackConfig{Stacks: []*config.Stack{{Name: "data", Source: "../catalog/stacks/alias"}}}

	require.NoError(t, markFixtureStackSources(ctx, v, pctx, stackFile, stackCfg))
	require.ElementsMatch(t, fixturePaths(root, []string{
		"catalog/stacks/alias",
		"catalog/stacks/alias/terragrunt.stack.hcl",
		"catalog/stacks/data/terragrunt.stack.hcl",
		"catalog/units/db/terragrunt.hcl",
	}), pctx.FilesRead.Paths())
}

func TestMarkStackSourcesAsReadThroughParentLinks(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)
	require.NoError(t, vfs.Symlink(fsys, "units", filepath.Join(root, "catalog", "current")))
	require.NoError(t, vfs.Symlink(fsys, "current", filepath.Join(root, "catalog", "alias")))

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()
	v := venvtest.NewWithOSFS().WithFS(fsys)
	stackCfg := &config.StackConfig{Units: []*config.Unit{{Name: "db", Source: "../catalog/alias/db"}}}

	require.NoError(t, markFixtureStackSources(ctx, v, pctx, stackFile, stackCfg))
	require.ElementsMatch(t, fixturePaths(root, []string{
		"catalog/alias",
		"catalog/current",
		"catalog/alias/db/terragrunt.hcl",
		"catalog/units/db/terragrunt.hcl",
	}), pctx.FilesRead.Paths())
}

func TestMarkStackSourcesAsReadRejectsLinkOutsideRepository(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)
	link := filepath.Join(root, "catalog", "stacks", "alias")
	outside := filepath.Join(filepath.Dir(root), "outside")
	require.NoError(t, vfs.WriteFile(fsys, filepath.Join(outside, config.DefaultStackFile), nil, 0o644))
	require.NoError(t, vfs.Symlink(fsys, outside, link))

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()
	v := venvtest.NewWithOSFS().WithFS(fsys)
	stackCfg := &config.StackConfig{Stacks: []*config.Stack{{Name: "data", Source: "../catalog/stacks/alias"}}}

	require.ErrorIs(t, markFixtureStackSources(ctx, v, pctx, stackFile, stackCfg), vfs.ErrSymlinkEscapes)
	require.Equal(t, []string{link}, pctx.FilesRead.Paths())
}

func TestMarkStackSourcesAsReadWithoutTracking(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)

	ctx, pctx := newTestParsingContext(t, stackFile)

	stackCfg := &config.StackConfig{Units: []*config.Unit{{Name: "app", Source: "../catalog/units/app"}}}

	require.NoError(t, markFixtureStackSources(ctx, venvtest.NewWithOSFS().WithFS(fsys), pctx, stackFile, stackCfg))
	require.Empty(t, pctx.FilesRead.Paths())
}

func TestMarkStackSourcesAsReadSkipsUnreadableDirectory(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()

	v := venvtest.NewWithOSFS().WithFS(openErrorFS{
		FS:       fsys,
		failPath: filepath.Join(root, "catalog", "units", "app", "files"),
	})

	stackCfg := &config.StackConfig{Units: []*config.Unit{{Name: "app", Source: "../catalog/units/app"}}}

	require.NoError(t, markFixtureStackSources(ctx, v, pctx, stackFile, stackCfg))
	require.ElementsMatch(
		t,
		fixturePaths(root, []string{"catalog/units/app/old.hcl", "catalog/units/app/terragrunt.hcl"}),
		pctx.FilesRead.Paths(),
	)
}

func TestMarkStackSourcesAsReadSkipsUnreadableDirectoryInNestedStack(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)
	unreadable := filepath.Join(root, "catalog", "stacks", "data", "private")
	require.NoError(t, vfs.WriteFile(fsys, filepath.Join(unreadable, "extra.hcl"), []byte("locals {}"), 0o644))

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()
	v := venvtest.NewWithOSFS().WithFS(openErrorFS{FS: fsys, failPath: unreadable})
	stackCfg := &config.StackConfig{Stacks: []*config.Stack{{Name: "data", Source: "../catalog/stacks/data"}}}

	require.NoError(t, markFixtureStackSources(ctx, v, pctx, stackFile, stackCfg))
	require.ElementsMatch(t, fixturePaths(root, []string{
		"catalog/stacks/data/terragrunt.stack.hcl",
		"catalog/units/db/terragrunt.hcl",
	}), pctx.FilesRead.Paths())
}

func TestMarkStackSourcesAsReadReportsUnreadableNestedStackFile(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)
	nestedFile := filepath.Join(root, "catalog", "stacks", "data", config.DefaultStackFile)

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()
	v := venvtest.NewWithOSFS().WithFS(openErrorFS{FS: fsys, failPath: nestedFile})
	stackCfg := &config.StackConfig{Stacks: []*config.Stack{{Name: "data", Source: "../catalog/stacks/data"}}}

	require.ErrorIs(t, markFixtureStackSources(ctx, v, pctx, stackFile, stackCfg), errOpenFailed)
}

func TestMarkStackSourcesAsReadReportsInvalidSource(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()
	pctx.SourceMap["git::https://example.com/catalog.git"] = filepath.Join(root, "catalog")

	stackCfg := &config.StackConfig{Units: []*config.Unit{
		{Name: "empty"},
		{Name: "db", Source: "../catalog/units/db"},
	}}

	err := markFixtureStackSources(ctx, venvtest.NewWithOSFS().WithFS(fsys), pctx, stackFile, stackCfg)
	require.ErrorAs(t, err, new(config.InvalidSourceURLWithMapError))
	require.ElementsMatch(t, fixturePaths(root, []string{"catalog/units/db/terragrunt.hcl"}), pctx.FilesRead.Paths())
}

func TestMarkStackSourcesAsReadReportsInvalidNestedStackFile(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)
	brokenFile := filepath.Join(root, "catalog", "stacks", "broken", config.DefaultStackFile)

	require.NoError(t, vfs.WriteFile(fsys, brokenFile, []byte("stack \"next\" {\n"), 0o644))

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()

	stackCfg := &config.StackConfig{Stacks: []*config.Stack{
		{Name: "broken", Source: "../catalog/stacks/broken"},
		{Name: "data", Source: "../catalog/stacks/data"},
	}}

	require.Error(t, markFixtureStackSources(ctx, venvtest.NewWithOSFS().WithFS(fsys), pctx, stackFile, stackCfg))
	require.ElementsMatch(
		t,
		fixturePaths(root, []string{
			"catalog/stacks/broken/terragrunt.stack.hcl",
			"catalog/stacks/data/terragrunt.stack.hcl",
			"catalog/units/db/terragrunt.hcl",
		}),
		pctx.FilesRead.Paths(),
	)
}

func TestMarkStackSourcesAsReadOverGeneratedStack(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)
	generatedDir := filepath.Join(root, "live", ".terragrunt-stack", "data")

	require.NoError(t, util.CopyFolderContentsWithFilter(
		logger.CreateLogger(),
		fsys,
		filepath.Join(root, "catalog", "stacks", "data"),
		generatedDir,
		".terragrunt-stack-manifest",
		func(string) bool { return true },
	))

	valuesFile := filepath.Join(generatedDir, "terragrunt.values.hcl")
	require.NoError(t, vfs.WriteFile(fsys, valuesFile, []byte("unit = \"old\"\n"), 0o644))

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()

	stackCfg := &config.StackConfig{Stacks: []*config.Stack{{
		Name:   "data",
		Source: "../catalog/stacks/data",
		Path:   "data",
		Values: new(cty.ObjectVal(map[string]cty.Value{"unit": cty.StringVal("db")})),
	}}}

	require.NoError(t, markFixtureStackSources(ctx, venvtest.NewWithOSFS().WithFS(fsys), pctx, stackFile, stackCfg))
	require.ElementsMatch(
		t,
		fixturePaths(root, []string{"catalog/stacks/data/terragrunt.stack.hcl", "catalog/units/db/terragrunt.hcl"}),
		pctx.FilesRead.Paths(),
	)
	require.True(t, vfs.IsFile(fsys, filepath.Join(generatedDir, ".terragrunt-stack-manifest")))

	values, err := vfs.ReadFile(fsys, valuesFile)
	require.NoError(t, err)
	require.Equal(t, "unit = \"old\"\n", string(values))
}

func TestMarkStackSourcesAsReadReportsStackGeneratedInsideItsSource(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()

	stackCfg := &config.StackConfig{Stacks: []*config.Stack{{Name: "self", Source: ".", Path: "self"}}}

	err := markFixtureStackSources(ctx, venvtest.NewWithOSFS().WithFS(fsys), pctx, stackFile, stackCfg)

	var insideErr util.CopyDestinationInsideSourceError
	require.ErrorAs(t, err, &insideErr)
	require.Contains(t, pctx.FilesRead.Paths(), stackFile)
}

func TestMarkStackSourcesAsReadStopsSiblingStacksWithGrowingValues(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)
	growFile := filepath.Join(root, "catalog", "stacks", "grow", config.DefaultStackFile)

	const grow = `stack "left" {
  source = "${get_repo_root()}/catalog/stacks/grow"
  path   = "left"
  values = {
    n = "${values.n}/left"
  }
}

stack "right" {
  source = "${get_repo_root()}/catalog/stacks/grow"
  path   = "right"
  values = {
    n = "${values.n}/right"
  }
}
`

	require.NoError(t, vfs.WriteFile(fsys, growFile, []byte(grow), 0o644))

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()

	stackCfg := &config.StackConfig{Stacks: []*config.Stack{{
		Name:   "grow",
		Source: "../catalog/stacks/grow",
		Path:   "grow",
		Values: new(cty.ObjectVal(map[string]cty.Value{"n": cty.StringVal("root")})),
	}}}

	const maxDepth = 12

	counter := &openCountFS{FS: fsys, path: growFile}

	err := config.MarkStackSourcesAsRead(
		ctx,
		logger.CreateLogger(),
		venvtest.NewWithOSFS().WithFS(counter),
		new(config.Store),
		pctx,
		stackFile,
		stackCfg,
		maxDepth,
	)

	require.NoError(t, err)
	require.Equal(t, []string{growFile}, pctx.FilesRead.Paths())
	require.Equal(t, 1, counter.opens)
}

func TestMarkStackSourcesAsReadReportsStacksDeeperThanMaxDepth(t *testing.T) {
	t.Parallel()

	fsys, root := loadStackSourceFixture(t)
	stackFile := filepath.Join(root, "live", config.DefaultStackFile)

	for i := range 4 {
		chainFile := filepath.Join(root, "catalog", "stacks", fmt.Sprintf("chain%d", i), config.DefaultStackFile)
		next := fmt.Sprintf(
			"stack \"next\" {\n  source = \"${get_repo_root()}/catalog/stacks/chain%d\"\n  path   = \"next\"\n}\n",
			i+1,
		)
		require.NoError(t, vfs.WriteFile(fsys, chainFile, []byte(next), 0o644))
	}

	ctx, pctx := newTestParsingContext(t, stackFile)
	pctx = pctx.WithFileReadTracking()

	stackCfg := &config.StackConfig{
		Stacks: []*config.Stack{{Name: "chain", Source: "../catalog/stacks/chain0", Path: "chain"}},
	}

	err := config.MarkStackSourcesAsRead(
		ctx,
		logger.CreateLogger(),
		venvtest.NewWithOSFS().WithFS(fsys),
		new(config.Store),
		pctx,
		stackFile,
		stackCfg,
		2,
	)

	var depthErr inthclparse.StackRecursionDepthExceededError
	require.ErrorAs(t, err, &depthErr)
	require.Equal(t, 2, depthErr.MaxDepth)
	require.ElementsMatch(
		t,
		fixturePaths(root, []string{
			"catalog/stacks/chain0/terragrunt.stack.hcl",
			"catalog/stacks/chain1/terragrunt.stack.hcl",
			"catalog/stacks/chain2/terragrunt.stack.hcl",
		}),
		pctx.FilesRead.Paths(),
	)
}

func markFixtureStackSources(
	ctx context.Context,
	v *venv.Venv,
	pctx *config.ParsingContext,
	stackFile string,
	stackCfg *config.StackConfig,
) error {
	return config.MarkStackSourcesAsRead(
		ctx,
		logger.CreateLogger(),
		v,
		new(config.Store),
		pctx,
		stackFile,
		stackCfg,
		inthclparse.DefaultMaxStackRecursionDepth,
	)
}

// loadStackSourceFixture returns the stack source fixture in memory, with directories that are never read added.
func loadStackSourceFixture(t *testing.T) (vfs.FS, string) {
	t.Helper()

	fsys, root := venvtest.LoadFS(t, stackSourceFixture)

	require.NoError(t, vfs.WriteFile(fsys, filepath.Join(root, ".git"), []byte("gitdir: /elsewhere/.git\n"), 0o644))

	for _, path := range []string{
		"catalog/units/app/.git/HEAD",
		"catalog/units/app/.terragrunt-cache/abc/main.tf",
		"catalog/units/app/.terraform/modules.json",
	} {
		require.NoError(t, vfs.WriteFile(fsys, filepath.Join(root, filepath.FromSlash(path)), []byte("{}"), 0o644))
	}

	return fsys, root
}

func fixturePaths(root string, rels []string) []string {
	paths := make([]string, 0, len(rels))

	for _, rel := range rels {
		paths = append(paths, filepath.Join(root, filepath.FromSlash(rel)))
	}

	return paths
}

// openCountFS counts the Open calls for one exact path and delegates every call.
type openCountFS struct {
	vfs.FS
	path  string
	opens int
}

func (fsys *openCountFS) Open(name string) (vfs.File, error) {
	if name == fsys.path {
		fsys.opens++
	}

	return fsys.FS.Open(name)
}

var errOpenFailed = errors.New("open failed")

// openErrorFS fails Open for one exact path and delegates every other call.
type openErrorFS struct {
	vfs.FS
	failPath string
}

func (fsys openErrorFS) Open(name string) (vfs.File, error) {
	if name == fsys.failPath {
		return nil, &os.PathError{Op: "open", Path: name, Err: errOpenFailed}
	}

	return fsys.FS.Open(name)
}
