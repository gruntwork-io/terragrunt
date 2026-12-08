package discovery_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/discovery"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/filter"
	"github.com/gruntwork-io/terragrunt/internal/stacks/generate"
	"github.com/gruntwork-io/terragrunt/internal/worktrees"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// graphUnit is one unit of a [graphLayout] at one commit: the unit it depends on, if any, and a version that changes
// its configuration.
type graphUnit struct {
	dep     string
	version int
}

// graphLayout places each unit either in its own directory (an implicit stack) or in the explicit stack it names.
type graphLayout struct {
	homes map[string]string
	name  string
}

// unitPath returns the path of unit relative to the repository root.
func (g graphLayout) unitPath(unit string) string {
	if stack := g.homes[unit]; stack != "" {
		return filepath.Join("live", stack, ".terragrunt-stack", unit)
	}

	return filepath.Join("live", unit)
}

// write replaces the units of the repository at root with units.
func (g graphLayout) write(t *testing.T, root string, units map[string]graphUnit) {
	t.Helper()

	require.NoError(t, os.RemoveAll(filepath.Join(root, "live")))

	catalog := filepath.Join(root, "catalog", "units", "node")
	require.NoError(t, os.MkdirAll(catalog, 0o755))
	// Discovery also parses the catalog unit on its own, where values is not defined.
	require.NoError(t, os.WriteFile(filepath.Join(catalog, "terragrunt.hcl"), []byte(`locals {
  dep = try(values.dep, "")
}

dependency "dep" {
  enabled     = local.dep != ""
  config_path = local.dep != "" ? "${get_repo_root()}/${local.dep}" : ""
}
`), 0o644))

	stacks := map[string][]string{}

	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range units {
			if !yield(name) {
				return
			}
		}
	}) {
		unit := units[name]

		depPath := ""
		if unit.dep != "" {
			// HCL reads a backslash in a string as an escape, so the path is written with slashes on every platform.
			depPath = filepath.ToSlash(g.unitPath(unit.dep))
		}

		stack := g.homes[name]
		if stack == "" {
			content := fmt.Sprintf("# %s v%d\n", name, unit.version)
			if depPath != "" {
				content += fmt.Sprintf("dependency %q {\n  config_path = \"${get_repo_root()}/%s\"\n}\n", unit.dep, depPath)
			}

			createUnit(t, filepath.Join(root, "live"), name, content)

			continue
		}

		stacks[stack] = append(stacks[stack], fmt.Sprintf(`unit %q {
  source = "${get_repo_root()}/catalog/units/node"
  path   = %q

  values = {
    dep     = %q
    version = %d
  }
}
`, name, name, depPath, unit.version))
	}

	for stack, blocks := range stacks {
		dir := filepath.Join(root, "live", stack)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, config.DefaultStackFile),
			[]byte(strings.Join(blocks, "\n")),
			0o644,
		))
	}
}

// TestDiscovery_GitFilterGraphExpectations pins what each Git expression combined with a graph expression selects,
// in implicit stacks, in an explicit stack and across explicit stacks. A component the diff removed runs at the "from"
// reference with -destroy, and every other component it selects runs at the "to" reference, once.
//
// The units are vpc, db that depends on vpc, and app that depends on db.
func TestDiscovery_GitFilterGraphExpectations(t *testing.T) {
	t.Parallel()

	layouts := []graphLayout{
		{name: "implicit", homes: map[string]string{}},
		{name: "explicit", homes: map[string]string{"vpc": "stack", "db": "stack", "app": "stack"}},
		{name: "explicit across stacks", homes: map[string]string{"vpc": "network", "db": "data", "app": "data"}},
	}

	base := map[string]graphUnit{
		"vpc": {version: 1},
		"db":  {dep: "vpc", version: 1},
		"app": {dep: "db", version: 1},
	}

	// want lists "<unit>@<ref>", with " -destroy" for a unit run with -destroy.
	type check struct {
		query       string
		wantDeleted string
		want        []string
	}

	scenarios := []struct {
		name   string
		head   map[string]graphUnit
		checks []check
	}{
		{
			name: "edit vpc",
			head: map[string]graphUnit{
				"vpc": {version: 2},
				"db":  {dep: "vpc", version: 1},
				"app": {dep: "db", version: 1},
			},
			checks: []check{
				{query: "[HEAD~1...HEAD]", want: []string{"vpc@HEAD"}},
				{query: "...[HEAD~1...HEAD]", want: []string{"vpc@HEAD", "db@HEAD", "app@HEAD"}},
				{query: "1...[HEAD~1...HEAD]", want: []string{"vpc@HEAD", "db@HEAD"}},
				{query: "[HEAD~1...HEAD]...", want: []string{"vpc@HEAD"}},
			},
		},
		{
			name: "edit db",
			head: map[string]graphUnit{
				"vpc": {version: 1},
				"db":  {dep: "vpc", version: 2},
				"app": {dep: "db", version: 1},
			},
			checks: []check{
				{query: "[HEAD~1...HEAD]", want: []string{"db@HEAD"}},
				{query: "...[HEAD~1...HEAD]", want: []string{"db@HEAD", "app@HEAD"}},
				{query: "[HEAD~1...HEAD]...", want: []string{"db@HEAD", "vpc@HEAD"}},
			},
		},
		{
			name: "delete app",
			head: map[string]graphUnit{
				"vpc": {version: 1},
				"db":  {dep: "vpc", version: 1},
			},
			checks: []check{
				{query: "[HEAD~1...HEAD]", want: []string{"app@HEAD~1 -destroy"}},
				{query: "...[HEAD~1...HEAD]", want: []string{"app@HEAD~1 -destroy"}},
				{query: "[HEAD~1...HEAD]...", want: []string{"app@HEAD~1 -destroy", "db@HEAD", "vpc@HEAD"}},
			},
		},
		{
			name: "delete db, app drops it",
			head: map[string]graphUnit{
				"vpc": {version: 1},
				"app": {dep: "vpc", version: 2},
			},
			checks: []check{
				{query: "[HEAD~1...HEAD]", want: []string{"db@HEAD~1 -destroy", "app@HEAD"}},
				{query: "...[HEAD~1...HEAD]", want: []string{"db@HEAD~1 -destroy", "app@HEAD"}},
				{query: "[HEAD~1...HEAD]...", want: []string{"db@HEAD~1 -destroy", "app@HEAD", "vpc@HEAD"}},
				{query: "...[HEAD~1...HEAD]...", want: []string{"db@HEAD~1 -destroy", "app@HEAD", "vpc@HEAD"}},
			},
		},
		{
			name: "delete db, app still depends on it",
			head: map[string]graphUnit{
				"vpc": {version: 1},
				"app": {dep: "db", version: 1},
			},
			checks: []check{
				{query: "[HEAD~1...HEAD]", want: []string{"db@HEAD~1 -destroy"}},
				{query: "...[HEAD~1...HEAD]", wantDeleted: "db"},
				{query: "[HEAD~1...HEAD]...", want: []string{"db@HEAD~1 -destroy", "vpc@HEAD"}},
			},
		},
		{
			name: "delete db, edit vpc, app drops db",
			head: map[string]graphUnit{
				"vpc": {version: 2},
				"app": {dep: "vpc", version: 2},
			},
			checks: []check{
				{query: "[HEAD~1...HEAD]...", want: []string{"db@HEAD~1 -destroy", "app@HEAD", "vpc@HEAD"}},
				{query: "...[HEAD~1...HEAD]", want: []string{"db@HEAD~1 -destroy", "app@HEAD", "vpc@HEAD"}},
			},
		},
		{
			name: "delete db and app",
			head: map[string]graphUnit{
				"vpc": {version: 1},
			},
			checks: []check{
				{query: "[HEAD~1...HEAD]", want: []string{"db@HEAD~1 -destroy", "app@HEAD~1 -destroy"}},
				{query: "...[HEAD~1...HEAD]", want: []string{"db@HEAD~1 -destroy", "app@HEAD~1 -destroy"}},
				{query: "[HEAD~1...HEAD]...", want: []string{"db@HEAD~1 -destroy", "app@HEAD~1 -destroy", "vpc@HEAD"}},
			},
		},
	}

	// plan runs a removed unit with -destroy, as `run --all -- plan` does. find runs nothing, so it marks a removed unit
	// with nothing, and it tolerates a dependency on a deleted unit.
	for _, cmd := range []string{"plan", "find"} {
		for _, layout := range layouts {
			for _, sc := range scenarios {
				for _, ck := range sc.checks {
					t.Run(cmd+"/"+layout.name+"/"+sc.name+"/"+ck.query, func(t *testing.T) {
						t.Parallel()

						// Only the stacks a diff changes are generated in its worktrees, so the units of the deleted data
						// stack cannot resolve their dependency on vpc in the unchanged network stack.
						if layout.name == "explicit across stacks" && sc.name == "delete db and app" {
							t.Skip("a deleted stack that depends on an unchanged stack cannot resolve that dependency")
						}

						if cmd == "find" && ck.wantDeleted != "" {
							t.Skip("find tolerates a dependency on a deleted unit")
						}

						root, runner := setupGitRepo(t)

						layout.write(t, root, base)
						commitChanges(t, runner, "base")

						layout.write(t, root, sc.head)
						commitChanges(t, runner, sc.name)

						got, err := discoverGitGraph(t, root, cmd, ck.query)
						if ck.wantDeleted != "" {
							deleted, ok := errors.AsType[discovery.DeletedDependencyError](err)
							require.True(t, ok, "unexpected error %v, discovered %v", err, got)
							assert.Equal(t, filepath.ToSlash(layout.unitPath(ck.wantDeleted)), deleted.Path)

							return
						}

						require.NoError(t, err)

						want := make([]string, 0, len(ck.want))

						for _, w := range ck.want {
							unit, rest, _ := strings.Cut(w, "@")
							if cmd == "find" {
								rest = strings.TrimSuffix(rest, " -destroy")
							}

							want = append(want, filepath.ToSlash(layout.unitPath(unit))+"@"+rest)
						}

						assert.ElementsMatch(t, want, got)
					})
				}
			}
		}
	}
}

// TestDiscovery_GitFilterGraphSharedReference pins that two Git expressions sharing a reference keep their components
// apart: HEAD~1 is the "to" reference of the first and the "from" reference of the second, and only a component the
// second removed counts as removed.
func TestDiscovery_GitFilterGraphSharedReference(t *testing.T) {
	t.Parallel()

	root, runner := setupGitRepo(t)
	layout := graphLayout{homes: map[string]string{}}

	layout.write(t, root, map[string]graphUnit{
		"vpc": {version: 1},
		"app": {dep: "vpc", version: 1},
		"old": {version: 1},
	})
	commitChanges(t, runner, "base")

	layout.write(t, root, map[string]graphUnit{
		"vpc": {version: 2},
		"app": {dep: "vpc", version: 1},
		"old": {version: 1},
	})
	commitChanges(t, runner, "edit vpc")

	layout.write(t, root, map[string]graphUnit{
		"vpc": {version: 2},
		"app": {dep: "vpc", version: 3},
	})
	commitChanges(t, runner, "edit app, delete old")

	got, err := discoverGitGraph(t, root, "plan", "...[HEAD~2...HEAD~1]", "[HEAD~1...HEAD]")
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{
		"live/vpc@HEAD~1",
		"live/app@HEAD~1",
		"live/app@HEAD",
		"live/old@HEAD~1 -destroy",
	}, got)
}

// discoverGitGraph discovers the units of the repository at root for queries the way `run --all -- plan` does for
// cmd "plan", and `find` does for cmd "find". It returns each unit as "<path>@<ref>", with " -destroy" when it runs
// with -destroy. The ref is the one of the worktree the unit was found in.
func discoverGitGraph(t *testing.T, root, cmd string, queries ...string) ([]string, error) {
	t.Helper()

	l := logger.CreateLogger()
	ctx := config.WithCaches(t.Context())
	v := venvtest.NewOSWithEmptyEnv()

	filters, err := filter.ParseFilterQueries(l, queries)
	require.NoError(t, err)

	w, err := worktrees.NewWorktrees(ctx, l, v, worktrees.WorktreeOpts{
		WorkingDir:     root,
		GitExpressions: filters.UniqueGitFilters(),
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, w.Cleanup(context.WithoutCancel(ctx), l, v))
	})

	opts := options.NewTerragruntOptions()
	opts.WorkingDir = root
	opts.RootWorkingDir = root
	opts.Filters = filters
	opts.Experiments = experiment.NewExperiments()

	require.NoError(t, generate.WorktreeStacks(ctx, l, v, new(config.Store), opts, w))

	discoveryContext := &component.DiscoveryContext{WorkingDir: root}
	if cmd == "plan" {
		discoveryContext.Cmd = "plan"
	}

	components, err := discovery.NewDiscovery(root).
		WithRelationships().
		WithDiscoveryContext(discoveryContext).
		WithWorktrees(w).
		WithFilters(filters).
		Discover(ctx, l, v, new(config.Store), opts)

	refs := map[string]string{}

	for _, pair := range w.WorktreePairs {
		refs[pair.FromWorktree.Path] = pair.FromWorktree.Ref
		refs[pair.ToWorktree.Path] = pair.ToWorktree.Ref
	}

	got := make([]string, 0, len(components))

	for _, c := range components.Filter(component.UnitKind) {
		ref, rel := "working tree", c.Path()

		for wtPath, wtRef := range refs {
			if r, relErr := filepath.Rel(wtPath, c.Path()); relErr == nil && filepath.IsLocal(r) {
				ref, rel = wtRef, r
			}
		}

		if r, relErr := filepath.Rel(root, c.Path()); ref == "working tree" && relErr == nil {
			rel = r
		}

		label := filepath.ToSlash(rel) + "@" + ref
		if slices.Contains(c.DiscoveryContext().Args, "-destroy") {
			label += " -destroy"
		}

		got = append(got, label)
	}

	return got, err
}
