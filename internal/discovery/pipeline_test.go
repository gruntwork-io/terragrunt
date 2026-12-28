package discovery_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/discovery"
	"github.com/gruntwork-io/terragrunt/internal/filter"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
)

// pipelineRun is one discovery over a fixture.
type pipelineRun struct {
	// configure applies the options under test to the discovery.
	configure func(d *discovery.Discovery) *discovery.Discovery
	// exec runs the commands the configs call. When nil, the venv spawns nothing and every command fails.
	exec vexec.Exec
	// files maps each path below the corpus repo root to its contents.
	files map[string]string
	// links maps each symlink below the corpus repo root to the path below the root it points at.
	links map[string]string
	// workingDir is the directory below the corpus repo root that discovery runs from, the root itself when empty.
	workingDir string
	// queries are the filter queries the discovery runs with.
	queries []string
	// noGitIgnored turns on --no-git-ignored, with Git answered by exec.
	noGitIgnored bool
}

// discover runs the discovery with ctx and returns what it found.
func (r *pipelineRun) discover(ctx context.Context, t *testing.T) (component.Components, error) {
	t.Helper()

	v := memRepoRootVenv(t, corpusRepoRoot)
	writeFixture(t, v, prefixPaths(r.files))

	for link, target := range r.links {
		require.NoError(t, vfs.Symlink(v.FS, repoPath(target), repoPath(link)))
	}

	if r.exec != nil {
		v = v.WithExec(r.exec)
	}

	workingDir := repoPath(r.workingDir)

	opts := options.NewTerragruntOptions()
	opts.WorkingDir = workingDir
	opts.RootWorkingDir = workingDir
	opts.NoGitIgnored = r.noGitIgnored

	l := logger.CreateLogger()

	filters, err := filter.ParseFilterQueries(l, r.queries)
	require.NoError(t, err)

	d := discovery.NewDiscovery(workingDir).
		WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: workingDir}).
		WithGitRoot(corpusRepoRoot).
		WithFilters(filters)

	if r.configure != nil {
		d = r.configure(d)
	}

	return d.Discover(config.WithCaches(ctx), l, v, new(config.Store), opts)
}

func TestDiscoveryPipelineRelatesDependenciesOutsideTheFiltersWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"apps/api/terragrunt.hcl":      dependenciesOn("../web", "../../infra/vpc"),
			"apps/web/terragrunt.hcl":      dependenciesOn("../../infra/vpc"),
			"infra/vpc/terragrunt.hcl":     dependenciesOn("../network"),
			"infra/network/terragrunt.hcl": dependenciesOn("../account"),
			"infra/account/terragrunt.hcl": "",
		},
		queries: []string{"./apps/**"},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithRelationships()
		},
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	byPath := make(map[string]component.Component, len(got))
	for _, c := range got {
		byPath[c.Path()] = c
	}

	api := byPath[filepath.Join(corpusRepoRoot, "apps", "api")]
	web := byPath[filepath.Join(corpusRepoRoot, "apps", "web")]

	require.NotNil(t, api)
	require.NotNil(t, web)
	require.Len(t, web.Dependencies(), 1)

	vpc := web.Dependencies()[0]

	assert.Contains(t, api.Dependencies(), web)
	assert.Contains(t, api.Dependencies(), vpc)

	assert.Equal(
		t,
		[]string{
			filepath.Join(corpusRepoRoot, "infra", "vpc"),
			filepath.Join(corpusRepoRoot, "infra", "network"),
			filepath.Join(corpusRepoRoot, "infra", "account"),
		},
		dependencyChain(vpc),
	)
}

func TestDiscoveryPipelineRelatesUnitsJoinedOutsideTheFiltersWithRacing(t *testing.T) {
	t.Parallel()

	middles := []struct {
		name     string
		filename string
		contents string
	}{
		{name: "hcl", filename: "terragrunt.hcl", contents: dependenciesOn("../c")},
		{name: "json", filename: "terragrunt.hcl.json", contents: `{"dependencies": {"paths": ["../c"]}}`},
	}

	for _, middle := range middles {
		t.Run(middle.name, func(t *testing.T) {
			t.Parallel()

			run := pipelineRun{
				files: map[string]string{
					"live/a/terragrunt.hcl":     dependenciesOn("../b"),
					"live/b/" + middle.filename: middle.contents,
					"live/c/terragrunt.hcl":     "",
				},
				queries: []string{"./live/**", "!./live/b"},
				configure: func(d *discovery.Discovery) *discovery.Discovery {
					return d.WithRelationships()
				},
			}

			got, err := run.discover(t.Context(), t)
			require.NoError(t, err)

			byPath := make(map[string]component.Component, len(got))
			for _, c := range got {
				byPath[c.Path()] = c
			}

			a := byPath[filepath.Join(corpusRepoRoot, "live", "a")]
			c := byPath[filepath.Join(corpusRepoRoot, "live", "c")]

			require.NotNil(t, a)
			require.NotNil(t, c)
			require.Len(t, got, 2)

			assert.Equal(
				t,
				[]string{
					filepath.Join(corpusRepoRoot, "live", "a"),
					filepath.Join(corpusRepoRoot, "live", "b"),
					filepath.Join(corpusRepoRoot, "live", "c"),
				},
				dependencyChain(a),
			)
			assert.Same(t, c, a.Dependencies()[0].Dependencies()[0])
		})
	}
}

func TestDiscoveryPipelineLeavesDependenciesOfALoneUnitUnreadWithRacing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		configure func(d *discovery.Discovery) *discovery.Discovery
		name      string
	}{
		{
			name: "run",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithRelationships()
			},
		},
		{
			name: "find and list",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithRelationships().WithSuppressParseErrors().WithBreakCycles()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			marks := &markRecorder{}

			run := pipelineRun{
				files:     outsideTheFiltersFixture(),
				queries:   []string{"./live/**"},
				configure: tt.configure,
				exec:      marks.exec(),
			}

			got, err := run.discover(t.Context(), t)
			require.NoError(t, err)
			require.Len(t, got, 1)

			a, ok := got[0].(*component.Unit)
			require.True(t, ok)
			require.NotNil(t, a.Config())
			require.Len(t, a.Dependencies(), 1)

			e := a.Dependencies()[0]

			assert.Equal(t, filepath.Join(corpusRepoRoot, "ext", "e"), e.Path())
			assert.Empty(t, e.Dependencies())
			assert.Empty(t, marks.marked())
		})
	}
}

func TestDiscoveryPipelineReadsDependenciesOutsideTheFiltersToRelateUnitsWithRacing(t *testing.T) {
	t.Parallel()

	marks := &markRecorder{}

	files := outsideTheFiltersFixture()
	files["live/b/terragrunt.hcl"] = ""

	run := pipelineRun{
		files:   files,
		queries: []string{"./live/**"},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithRelationships()
		},
		exec: marks.exec(),
	}

	_, err := run.discover(t.Context(), t)
	require.ErrorAs(t, err, new(hcl.Diagnostics))
	assert.Equal(t, []string{"e"}, marks.marked())
}

func TestDiscoveryPipelineStopsWalkingOnceEveryUnitIsReachedWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"live/a/terragrunt.hcl": dependenciesOn("../../ext/x"),
			"live/c/terragrunt.hcl": "",
			"ext/x/terragrunt.hcl":  dependenciesOn("../../live/c", "../y"),
			"ext/y/terragrunt.hcl":  "locals {\n",
		},
		queries: []string{"./live/**"},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithRelationships()
		},
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	a := got.FilterByPath(filepath.Join(corpusRepoRoot, "live", "a"))
	require.Len(t, a, 1)
	require.Len(t, a[0].Dependencies(), 1)

	x := a[0].Dependencies()[0]

	assert.ElementsMatch(
		t,
		[]string{filepath.Join(corpusRepoRoot, "live", "c"), filepath.Join(corpusRepoRoot, "ext", "y")},
		x.Dependencies().Paths(),
	)
}

func TestDiscoveryPipelineWalksPastADiscoveredStackWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"live/a/terragrunt.hcl":       dependenciesOn("../s", "../../ext/x"),
			"live/c/terragrunt.hcl":       "",
			"live/s/terragrunt.stack.hcl": "",
			"ext/x/terragrunt.hcl":        dependenciesOn("../../live/c"),
		},
		queries: []string{"./live/**"},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithRelationships()
		},
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	a := got.FilterByPath(repoPath("live", "a"))
	require.Len(t, a, 1)

	c := got.FilterByPath(repoPath("live", "c"))
	require.Len(t, c, 1)

	x := a[0].Dependencies().FilterByPath(repoPath("ext", "x"))
	require.Len(t, x, 1)

	assert.Equal(t, component.Components{c[0]}, x[0].Dependencies())
}

func TestDiscoveryPipelineRelatesUnitsUnderASymlinkWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"real/live/a/terragrunt.hcl": dependenciesOn("../c"),
			"real/live/c/terragrunt.hcl": "",
		},
		links:      map[string]string{"link": "real"},
		workingDir: filepath.Join("link", "live"),
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithRelationships()
		},
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	a := got.FilterByPath(repoPath("link", "live", "a"))
	require.Len(t, a, 1)

	c := got.FilterByPath(repoPath("link", "live", "c"))
	require.Len(t, c, 1)

	assert.Equal(t, component.Components{c[0]}, a[0].Dependencies())
}

func TestDiscoveryPipelineRelatesDependencyCyclesOutsideTheFiltersWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"live/a/terragrunt.hcl": dependenciesOn("../../ext/x"),
			"live/b/terragrunt.hcl": "",
			"ext/x/terragrunt.hcl":  dependenciesOn("../y"),
			"ext/y/terragrunt.hcl":  dependenciesOn("../x"),
		},
		queries: []string{"./live/**"},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithRelationships()
		},
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	a := got.FilterByPath(filepath.Join(corpusRepoRoot, "live", "a"))
	require.Len(t, a, 1)
	require.Len(t, a[0].Dependencies(), 1)

	x := a[0].Dependencies()[0]

	require.Len(t, x.Dependencies(), 1)
	assert.Equal(t, component.Components{x}, x.Dependencies()[0].Dependencies())
}

func TestDiscoveryPipelineReportsDependenciesWithoutAConfigWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"live/a/terragrunt.hcl": dependenciesOn("../../ext/x"),
			"live/b/terragrunt.hcl": "",
			"ext/x/terragrunt.hcl":  dependenciesOn("../missing"),
		},
		queries: []string{"./live/**"},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithRelationships()
		},
	}

	_, err := run.discover(t.Context(), t)
	require.ErrorAs(t, err, new(config.TerragruntConfigNotFoundError))

	run.configure = func(d *discovery.Discovery) *discovery.Discovery {
		return d.WithRelationships().WithSuppressParseErrors()
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	a := got.FilterByPath(filepath.Join(corpusRepoRoot, "live", "a"))
	require.Len(t, a, 1)

	assert.Equal(
		t,
		[]string{
			filepath.Join(corpusRepoRoot, "live", "a"),
			filepath.Join(corpusRepoRoot, "ext", "x"),
			filepath.Join(corpusRepoRoot, "ext", "missing"),
		},
		dependencyChain(a[0]),
	)
}

func TestDiscoveryPipelineReadsDependenciesAGraphFilterTraversesWithRacing(t *testing.T) {
	t.Parallel()

	marks := &markRecorder{}

	run := pipelineRun{
		files:   outsideTheFiltersFixture(),
		queries: []string{"{./live/a}..."},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithRelationships()
		},
		exec: marks.exec(),
	}

	_, err := run.discover(t.Context(), t)
	require.ErrorAs(t, err, new(hcl.Diagnostics))
	assert.Contains(t, marks.marked(), "e")

	run.files["ext/f/terragrunt.hcl"] = ""

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	assert.ElementsMatch(
		t,
		[]string{
			filepath.Join(corpusRepoRoot, "live", "a"),
			filepath.Join(corpusRepoRoot, "ext", "e"),
			filepath.Join(corpusRepoRoot, "ext", "f"),
		},
		got.Paths(),
	)
}

// outsideTheFiltersFixture returns a unit under live that depends on a unit under ext, which calls run_cmd("mark",
// "e") and depends on a unit whose config does not parse.
func outsideTheFiltersFixture() map[string]string {
	return map[string]string{
		"live/a/terragrunt.hcl": dependenciesOn("../../ext/e"),
		"ext/e/terragrunt.hcl":  "locals {\n  mark = run_cmd(\"mark\", \"e\")\n}\n" + dependenciesOn("../f"),
		"ext/f/terragrunt.hcl":  "locals {\n",
	}
}

// markRecorder records the arguments of every command the configs of a discovery run.
type markRecorder struct {
	args []string
	mu   sync.Mutex
}

// exec returns an executor that records the arguments of each command it runs.
func (m *markRecorder) exec() vexec.Exec {
	return vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
		m.mu.Lock()
		defer m.mu.Unlock()

		m.args = append(m.args, inv.Args...)

		return vexec.Result{}
	})
}

// marked returns the arguments recorded so far.
func (m *markRecorder) marked() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Clone(m.args)
}

func TestDiscoveryPipelineTraversesADependencyOnAConfigFile(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"apps/api/terragrunt.hcl":      "dependency \"vpc\" {\n  config_path = \"../../infra/vpc/main.hcl\"\n}\n",
			"infra/vpc/main.hcl":           dependenciesOn("../network"),
			"infra/network/terragrunt.hcl": "",
		},
		queries: []string{"api..."},
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	assert.ElementsMatch(
		t,
		[]string{
			filepath.Join(corpusRepoRoot, "apps", "api"),
			filepath.Join(corpusRepoRoot, "infra", "vpc", "main.hcl"),
			filepath.Join(corpusRepoRoot, "infra", "network"),
		},
		got.Paths(),
	)
}

func TestDiscoveryPipelineSkipsUnitsOutsideTheDependentBoundaryWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"live/account/terragrunt.hcl":   "",
			"live/roles/terragrunt.hcl":     dependenciesOn("../account"),
			"catalog/roles/terragrunt.hcl":  "locals {\n",
			"catalog/users/terragrunt.hcl":  dependenciesOn("../../live/account"),
			"live/unrelated/terragrunt.hcl": "",
		},
		queries: []string{"...{./live/account}"},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithDiscoveryBoundary("live")
		},
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	assert.ElementsMatch(
		t,
		[]string{
			filepath.Join(corpusRepoRoot, "live", "account"),
			filepath.Join(corpusRepoRoot, "live", "roles"),
		},
		got.Paths(),
	)

	run.configure = nil

	_, err = run.discover(t.Context(), t)
	require.ErrorAs(t, err, new(hcl.Diagnostics))
}

func TestDiscoveryPipelineTraversesASharedDependencyToTheGreatestDepthWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"apps/web/terragrunt.hcl":    dependenciesOn("../db"),
			"apps/worker/terragrunt.hcl": dependenciesOn("../db"),
			"apps/db/terragrunt.hcl":     dependenciesOn("../../infra/vpc"),
			"infra/vpc/terragrunt.hcl":   "",
		},
	}

	want := []string{
		filepath.Join(corpusRepoRoot, "apps", "db"),
		filepath.Join(corpusRepoRoot, "apps", "web"),
		filepath.Join(corpusRepoRoot, "apps", "worker"),
		filepath.Join(corpusRepoRoot, "infra", "vpc"),
	}

	for _, queries := range [][]string{{"web...1", "worker..."}, {"worker...", "web...1"}} {
		run.queries = queries

		got, err := run.discover(t.Context(), t)
		require.NoError(t, err)

		assert.ElementsMatch(t, want, got.Paths(), "queries %q", queries)
	}
}

func TestDiscoveryPipelineTraversesEveryGraphExpressionOfAFilterWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"apps/web/terragrunt.hcl":    dependenciesOn("../../infra/db"),
			"apps/worker/terragrunt.hcl": dependenciesOn("../../infra/vpc"),
			"infra/db/terragrunt.hcl":    dependenciesOn("../vpc"),
			"infra/vpc/terragrunt.hcl":   "",
		},
	}

	want := []string{
		filepath.Join(corpusRepoRoot, "apps", "web"),
		filepath.Join(corpusRepoRoot, "infra", "db"),
		filepath.Join(corpusRepoRoot, "infra", "vpc"),
	}

	for _, queries := range [][]string{{"web... | worker...1", "web..."}, {"worker...1 | web...", "web..."}} {
		run.queries = queries

		got, err := run.discover(t.Context(), t)
		require.NoError(t, err)

		assert.ElementsMatch(t, want, got.Paths(), "queries %q", queries)
	}
}

func TestDiscoveryTraversesDependentsOfAUnitAnotherFilterReachedWithRacing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		files   map[string]string
		name    string
		queries []string
		want    []string
	}{
		{
			name: "dependent of a target in the working directory",
			files: map[string]string{
				"apps/worker/terragrunt.hcl": dependenciesOn("../../infra/web"),
				"infra/web/terragrunt.hcl":   dependenciesOn("../db"),
				"infra/db/terragrunt.hcl":    "",
			},
			queries: []string{"...db", "web...1"},
			want: []string{
				filepath.Join(corpusRepoRoot, "infra", "db"),
				filepath.Join(corpusRepoRoot, "infra", "web"),
				filepath.Join(corpusRepoRoot, "apps", "worker"),
			},
		},
		{
			name: "dependent of a dependent outside the working directory",
			files: map[string]string{
				"apps/worker/terragrunt.hcl": dependenciesOn("../web"),
				"apps/web/terragrunt.hcl":    dependenciesOn("../../infra/db"),
				"infra/app/terragrunt.hcl":   dependenciesOn("../../apps/web"),
				"infra/db/terragrunt.hcl":    "",
			},
			queries: []string{"...db", "app...1"},
			want: []string{
				filepath.Join(corpusRepoRoot, "infra", "app"),
				filepath.Join(corpusRepoRoot, "infra", "db"),
				filepath.Join(corpusRepoRoot, "apps", "web"),
				filepath.Join(corpusRepoRoot, "apps", "worker"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			run := pipelineRun{
				files:      tt.files,
				workingDir: "infra",
			}

			for _, queries := range [][]string{tt.queries, {tt.queries[1], tt.queries[0]}} {
				run.queries = queries

				got, err := run.discover(t.Context(), t)
				require.NoError(t, err)

				assert.ElementsMatch(t, tt.want, got.Paths(), "queries %q", queries)
			}
		})
	}
}

func TestDiscoveryPipelineFindsDependentsBehindAnotherTarget(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"infra/vpc/terragrunt.hcl": "",
			"apps/app/terragrunt.hcl":  dependenciesOn("../../infra/vpc"),
			"apps/web/terragrunt.hcl":  dependenciesOn("../app"),
			"apps/edge/terragrunt.hcl": dependenciesOn("../web"),
		},
	}

	want := []string{
		filepath.Join(corpusRepoRoot, "infra", "vpc"),
		filepath.Join(corpusRepoRoot, "apps", "app"),
		filepath.Join(corpusRepoRoot, "apps", "web"),
		filepath.Join(corpusRepoRoot, "apps", "edge"),
	}

	for _, queries := range [][]string{{"...vpc", "app..."}, {"app...", "...vpc"}} {
		run.queries = queries

		got, err := run.discover(t.Context(), t)
		require.NoError(t, err)

		assert.ElementsMatch(t, want, got.Paths())
	}
}

func TestDiscoveryPipelineFindsDependentsAboveTheWorkingDirectory(t *testing.T) {
	t.Parallel()

	files := map[string]string{
		"live/prod/vpc/terragrunt.hcl":      "",
		"live/prod/app/terragrunt.hcl":      dependenciesOn("../vpc"),
		"live/dev/app/terragrunt.hcl":       dependenciesOn("../../prod/vpc"),
		"tools/audit/report/terragrunt.hcl": dependenciesOn("../../../live/dev/app"),
		"tools/unrelated/terragrunt.hcl":    "",
	}

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "every dependent",
			query: "...vpc",
			want:  []string{"live/prod/vpc", "live/prod/app", "live/dev/app", "tools/audit/report"},
		},
		{
			name:  "depth counts dependencies, not directories",
			query: "1...vpc",
			want:  []string{"live/prod/vpc", "live/prod/app", "live/dev/app"},
		},
		{
			name:  "boundary",
			query: "(../../live)...vpc",
			want:  []string{"live/prod/vpc", "live/prod/app", "live/dev/app"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.ElementsMatch(t, repoPaths(tt.want), discoverFromRepoDir(t, files, "live/prod", tt.query))
		})
	}
}

func TestDiscoveryPipelineCountsDependentDepthPastSameNamedDependents(t *testing.T) {
	t.Parallel()

	files := map[string]string{
		"live/a/vpc/terragrunt.hcl": "",
		"live/b/vpc/terragrunt.hcl": dependenciesOn("../../a/vpc"),
		"live/c/vpc/terragrunt.hcl": dependenciesOn("../../b/vpc"),
		"live/d/vpc/terragrunt.hcl": dependenciesOn("../../c/vpc"),
	}

	tests := []struct {
		name       string
		workingDir string
		query      string
		want       []string
	}{
		{
			name:       "one dependent",
			workingDir: "live/a",
			query:      "1...vpc",
			want:       []string{"live/a/vpc", "live/b/vpc"},
		},
		{
			name:       "two dependents",
			workingDir: "live/a",
			query:      "2...vpc",
			want:       []string{"live/a/vpc", "live/b/vpc", "live/c/vpc"},
		},
		{
			name:       "one dependent excluding the target",
			workingDir: "live/a",
			query:      "1...^vpc",
			want:       []string{"live/b/vpc"},
		},
		{
			name:       "one dependency",
			workingDir: "live/d",
			query:      "vpc...1",
			want:       []string{"live/d/vpc", "live/c/vpc"},
		},
		{
			name:       "every dependent",
			workingDir: "live/a",
			query:      "...vpc",
			want:       []string{"live/a/vpc", "live/b/vpc", "live/c/vpc", "live/d/vpc"},
		},
		{
			name:       "every same-named unit below the working directory",
			workingDir: "live",
			query:      "1...vpc",
			want:       []string{"live/a/vpc", "live/b/vpc", "live/c/vpc", "live/d/vpc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.ElementsMatch(t, repoPaths(tt.want), discoverFromRepoDir(t, files, tt.workingDir, tt.query))
		})
	}
}

func TestDiscoveryPipelineTraversesEveryGraphExpressionOfAnIntersection(t *testing.T) {
	t.Parallel()

	files := map[string]string{
		"live/east/vpc/terragrunt.hcl": "",
		"live/east/app/terragrunt.hcl": dependenciesOn("../vpc"),
		"live/west/vpc/terragrunt.hcl": dependenciesOn("../../east/vpc"),
		"live/west/app/terragrunt.hcl": dependenciesOn("../vpc"),
	}

	tests := []struct {
		name       string
		workingDir string
		query      string
		want       []string
	}{
		{
			name:       "dependents without the dependencies of every target",
			workingDir: "live",
			query:      "...vpc | !^vpc...",
			want:       []string{"live/east/app", "live/west/vpc", "live/west/app"},
		},
		{
			name:       "dependents without the dependencies of a target below the working directory",
			workingDir: "live/west",
			query:      "...vpc | !^vpc...",
			want:       []string{"live/west/vpc", "live/west/app"},
		},
		{
			name:       "dependents narrowed to a dependency traversal",
			workingDir: "live/east",
			query:      "...vpc | vpc...",
			want:       []string{"live/east/vpc", "live/west/vpc"},
		},
		{
			name:       "no target below the working directory",
			workingDir: "live/east/vpc",
			query:      "app... | ...vpc",
			want:       []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.ElementsMatch(t, repoPaths(tt.want), discoverFromRepoDir(t, files, tt.workingDir, tt.query))
		})
	}
}

// discoverFromRepoDir writes files below the repository root, runs discovery with query from workingDir, which is
// relative to the root, and returns the paths of the components it returns.
func discoverFromRepoDir(t *testing.T, files map[string]string, workingDir, query string) []string {
	t.Helper()

	dir := filepath.Join(corpusRepoRoot, filepath.FromSlash(workingDir))

	v := memRepoRootVenv(t, corpusRepoRoot)
	writeFixture(t, v, prefixPaths(files))

	opts := options.NewTerragruntOptions()
	opts.WorkingDir = dir
	opts.RootWorkingDir = dir

	l := logger.CreateLogger()

	filters, err := filter.ParseFilterQueries(l, []string{query})
	require.NoError(t, err)

	got, err := discovery.NewDiscovery(dir).
		WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: dir}).
		WithGitRoot(corpusRepoRoot).
		WithFilters(filters).
		Discover(config.WithCaches(t.Context()), l, v, new(config.Store), opts)
	require.NoError(t, err)

	return got.Paths()
}

// repoPaths returns each of paths, which are relative to the repository root, as an absolute path.
func repoPaths(paths []string) []string {
	abs := make([]string, 0, len(paths))
	for _, path := range paths {
		abs = append(abs, filepath.Join(corpusRepoRoot, filepath.FromSlash(path)))
	}

	return abs
}

func TestDiscoveryPipelineLinksADependencyAboveTheWorkingDirectoryOnce(t *testing.T) {
	t.Parallel()

	workingDir := filepath.Join(corpusRepoRoot, "live", "prod")

	v := memRepoRootVenv(t, corpusRepoRoot)
	writeFixture(t, v, prefixPaths(map[string]string{
		"live/prod/vpc/terragrunt.hcl":   dependenciesOn("../../shared/net"),
		"live/prod/app/terragrunt.hcl":   dependenciesOn("../vpc"),
		"live/shared/net/terragrunt.hcl": "",
	}))

	opts := options.NewTerragruntOptions()
	opts.WorkingDir = workingDir
	opts.RootWorkingDir = workingDir

	l := logger.CreateLogger()

	filters, err := filter.ParseFilterQueries(l, []string{"...vpc"})
	require.NoError(t, err)

	got, err := discovery.NewDiscovery(workingDir).
		WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: workingDir}).
		WithGitRoot(corpusRepoRoot).
		WithFilters(filters).
		Discover(config.WithCaches(t.Context()), l, v, new(config.Store), opts)
	require.NoError(t, err)

	vpc := filepath.Join(workingDir, "vpc")

	assert.Equal(t, map[string][]string{
		vpc:                              {filepath.Join(corpusRepoRoot, "live", "shared", "net")},
		filepath.Join(workingDir, "app"): {vpc},
	}, dependenciesByPath(got))
}

// dependenciesOn returns a unit config that depends on the units at paths.
func dependenciesOn(paths ...string) string {
	quoted := make([]string, 0, len(paths))
	for _, path := range paths {
		quoted = append(quoted, strconv.Quote(path))
	}

	return "dependencies {\n  paths = [" + strings.Join(quoted, ", ") + "]\n}\n"
}

// dependencyChain returns the path of c and of each component after it on a chain of single dependencies.
func dependencyChain(c component.Component) []string {
	var chain []string

	for range 16 {
		chain = append(chain, c.Path())

		if len(c.Dependencies()) != 1 {
			break
		}

		c = c.Dependencies()[0]
	}

	return chain
}

func TestDiscoveryPipelineReportsParseErrorsWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"ok/terragrunt.hcl":     "",
			"broken/terragrunt.hcl": "locals {\n",
		},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithParseExclude()
		},
	}

	_, err := run.discover(t.Context(), t)
	require.ErrorAs(t, err, new(hcl.Diagnostics))
}

func TestDiscoveryPipelineReportsCoexistenceWithRacing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		configure func(d *discovery.Discovery) *discovery.Discovery
		name      string
	}{
		{name: "parse errors reported"},
		{
			name: "parse errors suppressed",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithSuppressParseErrors()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			run := pipelineRun{
				files: map[string]string{
					"both/terragrunt.hcl":       "",
					"both/terragrunt.stack.hcl": "",
				},
				configure: tt.configure,
			}

			_, err := run.discover(t.Context(), t)
			require.ErrorAs(t, err, new(discovery.CoexistenceError))
		})
	}
}

func TestDiscoveryReportsConfigConflictsBeforeParsingWithRacing(t *testing.T) {
	t.Parallel()

	flows := []struct {
		configure func(d *discovery.Discovery) *discovery.Discovery
		name      string
	}{
		{
			name: "parse errors reported",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithParseExclude()
			},
		},
		{
			name: "parse errors suppressed",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithParseExclude().WithSuppressParseErrors()
			},
		},
	}

	for _, flow := range flows {
		t.Run(flow.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu     sync.Mutex
				marked []string
			)

			run := pipelineRun{
				files: map[string]string{
					"both/terragrunt.hcl":       `locals { mark = run_cmd("mark", "unit") }`,
					"both/terragrunt.stack.hcl": `locals { mark = run_cmd("mark", "stack") }`,
				},
				configure: flow.configure,
				exec: vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
					mu.Lock()
					defer mu.Unlock()

					marked = append(marked, inv.Args...)

					return vexec.Result{}
				}),
			}

			_, err := run.discover(t.Context(), t)
			require.ErrorAs(t, err, new(discovery.CoexistenceError))

			assert.Empty(t, marked)
		})
	}
}

func TestDiscoveryParsesOnlyTerragruntHCLBesideTheJSONConfigWithRacing(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		marked []string
	)

	run := pipelineRun{
		files: map[string]string{
			"both/terragrunt.hcl":      `locals { mark = run_cmd("mark", "hcl") }`,
			"both/terragrunt.hcl.json": `{"locals": {"mark": "${run_cmd(\"mark\", \"json\")}"}}`,
		},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithParseExclude()
		},
		exec: vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
			mu.Lock()
			defer mu.Unlock()

			marked = append(marked, inv.Args...)

			return vexec.Result{}
		}),
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	require.Len(t, got, 1)
	assert.Equal(t, repoPath("both"), got[0].Path())
	assert.Equal(t, config.DefaultTerragruntConfigPath, got[0].ConfigFile())
	assert.Equal(t, []string{"hcl"}, marked)
}

func TestDiscoveryFindsJSONUnitsWithRacing(t *testing.T) {
	t.Parallel()

	run := pipelineRun{
		files: map[string]string{
			"hcl-unit/terragrunt.hcl":       "",
			"json-unit/terragrunt.hcl.json": "{}",
		},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithParseExclude()
		},
	}

	got, err := run.discover(t.Context(), t)
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{repoPath("hcl-unit"), repoPath("json-unit")}, got.Paths())
}

func TestDiscoveryPipelineStopsOnCancellationWithRacing(t *testing.T) {
	t.Parallel()

	files := make(map[string]string)
	for i := range 256 {
		files[fmt.Sprintf("units/unit-%d/terragrunt.hcl", i)] = ""
	}

	run := pipelineRun{
		files: files,
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithParseExclude()
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := run.discover(ctx, t)
	require.ErrorIs(t, err, context.Canceled)
}
func TestDiscoveryPipelineReportsCancellationDuringParsingWithRacing(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	run := pipelineRun{
		files: map[string]string{"unit/terragrunt.hcl": `locals { mark = run_cmd("cancel") }`},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithParseExclude()
		},
		exec: vexec.NewMemExec(func(context.Context, vexec.Invocation) vexec.Result {
			cancel()

			return vexec.Result{}
		}),
	}

	_, err := run.discover(ctx, t)
	require.ErrorIs(t, err, context.Canceled)
}

func TestDiscoveryReportsConfigConflictsBeforeReadingDependenciesWithRacing(t *testing.T) {
	t.Parallel()

	marks := &markRecorder{}

	run := pipelineRun{
		files: map[string]string{
			"a/terragrunt.hcl":       `locals { mark = run_cmd("mark", "a") }`,
			"z/terragrunt.hcl":       "",
			"z/terragrunt.stack.hcl": "",
		},
		configure: func(d *discovery.Discovery) *discovery.Discovery {
			return d.WithRelationships()
		},
		exec: marks.exec(),
	}

	_, err := run.discover(t.Context(), t)
	require.ErrorAs(t, err, new(discovery.CoexistenceError))
	assert.Empty(t, marks.marked())
}
