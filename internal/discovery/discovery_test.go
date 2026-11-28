package discovery_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/discovery"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/filter"
	"github.com/gruntwork-io/terragrunt/internal/strict/controls"
	"github.com/gruntwork-io/terragrunt/internal/tips"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCandidacyClassifier_Analyze(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                   string
		filterStrings          []string
		expectHasPositive      bool
		expectHasParseRequired bool
		expectHasGraphFilters  bool
		expectGraphExprCount   int
	}{
		{
			name:              "empty filters",
			filterStrings:     []string{},
			expectHasPositive: false,
		},
		{
			name:              "simple path filter",
			filterStrings:     []string{"./foo"},
			expectHasPositive: true,
		},
		{
			name:              "negated path filter only",
			filterStrings:     []string{"!./foo"},
			expectHasPositive: false,
		},
		{
			name:              "path filter with negation",
			filterStrings:     []string{"./foo", "!./bar"},
			expectHasPositive: true,
		},
		{
			name:                   "reading attribute filter",
			filterStrings:          []string{"reading=config/*"},
			expectHasPositive:      true,
			expectHasParseRequired: true,
		},
		{
			name:                  "dependency graph filter",
			filterStrings:         []string{"./foo..."},
			expectHasPositive:     true,
			expectHasGraphFilters: true,
			expectGraphExprCount:  1,
		},
		{
			name:                  "dependent graph filter",
			filterStrings:         []string{"..../foo"},
			expectHasPositive:     true,
			expectHasGraphFilters: true,
			expectGraphExprCount:  1,
		},
		{
			name:                  "exclude target graph filter",
			filterStrings:         []string{"^{./foo}..."},
			expectHasPositive:     true,
			expectHasGraphFilters: true,
			expectGraphExprCount:  1,
		},
		{
			name:                  "multiple graph filters",
			filterStrings:         []string{"./foo...", "..../bar"},
			expectHasPositive:     true,
			expectHasGraphFilters: true,
			expectGraphExprCount:  2,
		},
		{
			name:              "name attribute filter",
			filterStrings:     []string{"name=my-app"},
			expectHasPositive: true,
		},
		{
			name:              "type attribute filter",
			filterStrings:     []string{"type=unit"},
			expectHasPositive: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			filters, err := filter.ParseFilterQueries(l, tt.filterStrings)
			require.NoError(t, err)

			classifier := filter.NewClassifier(filters)

			assert.Equal(
				t,
				tt.expectHasPositive,
				classifier.HasPositiveFilters(),
				"HasPositiveFilters mismatch",
			)
			assert.Equal(
				t,
				tt.expectHasParseRequired,
				classifier.HasParseRequiredFilters(),
				"HasParseRequiredFilters mismatch",
			)
			assert.Equal(
				t,
				tt.expectHasGraphFilters,
				classifier.HasGraphFilters(),
				"HasGraphFilters mismatch",
			)

			if tt.expectGraphExprCount > 0 {
				assert.Len(
					t,
					classifier.GraphExpressions(),
					tt.expectGraphExprCount,
					"GraphExpressions count mismatch",
				)
			}
		})
	}
}

func TestCandidacyClassifier_ClassifyComponent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		componentPath string
		workingDir    string
		filterStrings []string
		expectStatus  filter.ClassificationStatus
		expectReason  filter.CandidacyReason
		expectIndex   int
	}{
		{
			name:          "no filters - include by default",
			filterStrings: []string{},
			componentPath: "/project/foo",
			workingDir:    "/project",
			expectStatus:  filter.StatusReadyForFilter,
			expectReason:  filter.CandidacyReasonNone,
			expectIndex:   -1,
		},
		{
			name:          "matching path filter",
			filterStrings: []string{"./foo"},
			componentPath: "/project/foo",
			workingDir:    "/project",
			expectStatus:  filter.StatusReadyForFilter,
			expectReason:  filter.CandidacyReasonNone,
			expectIndex:   -1,
		},
		{
			name:          "non-matching path filter - exclude by default",
			filterStrings: []string{"./bar"},
			componentPath: "/project/foo",
			workingDir:    "/project",
			expectStatus:  filter.StatusExcluded,
			expectReason:  filter.CandidacyReasonNone,
			expectIndex:   -1,
		},
		{
			name:          "negated filter only - exclude component",
			filterStrings: []string{"!./foo"},
			componentPath: "/project/foo",
			workingDir:    "/project",
			expectStatus:  filter.StatusExcluded,
			expectReason:  filter.CandidacyReasonNone,
			expectIndex:   -1,
		},
		{
			name:          "negated filter only - include other",
			filterStrings: []string{"!./foo"},
			componentPath: "/project/bar",
			workingDir:    "/project",
			expectStatus:  filter.StatusReadyForFilter,
			expectReason:  filter.CandidacyReasonNone,
			expectIndex:   -1,
		},
		{
			name:          "graph expression target - candidate",
			filterStrings: []string{"./foo..."},
			componentPath: "/project/foo",
			workingDir:    "/project",
			expectStatus:  filter.StatusCandidate,
			expectReason:  filter.CandidacyReasonGraphTarget,
			expectIndex:   0,
		},
		{
			name:          "parse required filter - candidate",
			filterStrings: []string{"reading=config/*"},
			componentPath: "/project/foo",
			workingDir:    "/project",
			expectStatus:  filter.StatusCandidate,
			expectReason:  filter.CandidacyReasonRequiresParse,
			expectIndex:   -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			filters, err := filter.ParseFilterQueries(l, tt.filterStrings)
			require.NoError(t, err)

			classifier := filter.NewClassifier(filters)

			// Create a test component
			c := component.NewUnit(tt.componentPath)
			c.SetDiscoveryContext(&component.DiscoveryContext{
				WorkingDir: tt.workingDir,
			})

			ctx := filter.ClassificationContext{}
			status, reason, index := classifier.Classify(c, ctx)

			assert.Equal(t, tt.expectStatus, status, "status mismatch")
			assert.Equal(t, tt.expectReason, reason, "reason mismatch")
			assert.Equal(t, tt.expectIndex, index, "index mismatch")
		})
	}
}

func TestDiscovery_SimpleFilesystem(t *testing.T) {
	t.Parallel()

	// Create a temporary directory structure
	tmpDir := t.TempDir()

	// Create some terragrunt.hcl files
	dirs := []string{"foo", "bar", "baz"}
	for _, dir := range dirs {
		dirPath := filepath.Join(tmpDir, dir)
		require.NoError(t, os.MkdirAll(dirPath, 0755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dirPath, "terragrunt.hcl"),
			[]byte("# Test config\n"),
			0644,
		))
	}

	l := logger.CreateLogger()
	opts := &options.TerragruntOptions{
		WorkingDir: tmpDir,
	}

	ctx := config.WithCaches(t.Context())

	// Test: discover all components
	d := discovery.NewDiscovery(tmpDir).WithDiscoveryContext(&component.DiscoveryContext{
		WorkingDir: tmpDir,
	})

	components, err := d.Discover(ctx, l, venvtest.NewOSWithEmptyEnv(), new(config.Store), opts)
	require.NoError(t, err)
	assert.Len(t, components, 3, "should discover 3 components")
}

func TestDiscovery_WithPathFilter(t *testing.T) {
	t.Parallel()

	// Create a temporary directory structure
	tmpDir := t.TempDir()

	// Create some terragrunt.hcl files
	dirs := []string{"apps/foo", "apps/bar", "infra/baz"}
	for _, dir := range dirs {
		dirPath := filepath.Join(tmpDir, dir)
		require.NoError(t, os.MkdirAll(dirPath, 0755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dirPath, "terragrunt.hcl"),
			[]byte("# Test config\n"),
			0644,
		))
	}

	l := logger.CreateLogger()
	opts := &options.TerragruntOptions{
		WorkingDir: tmpDir,
	}

	ctx := config.WithCaches(t.Context())

	// Test: filter to apps/* only
	filters, err := filter.ParseFilterQueries(l, []string{"./apps/*"})
	require.NoError(t, err)

	d := discovery.NewDiscovery(tmpDir).
		WithDiscoveryContext(&component.DiscoveryContext{
			WorkingDir: tmpDir,
		}).
		WithFilters(filters)

	components, err := d.Discover(ctx, l, venvtest.NewOSWithEmptyEnv(), new(config.Store), opts)
	require.NoError(t, err)
	assert.Len(t, components, 2, "should discover 2 components in apps/")
}

func TestDiscovery_WithNegatedFilter(t *testing.T) {
	t.Parallel()

	// Create a temporary directory structure
	tmpDir := t.TempDir()

	// Create some terragrunt.hcl files
	dirs := []string{"foo", "bar", "baz"}
	for _, dir := range dirs {
		dirPath := filepath.Join(tmpDir, dir)
		require.NoError(t, os.MkdirAll(dirPath, 0755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dirPath, "terragrunt.hcl"),
			[]byte("# Test config\n"),
			0644,
		))
	}

	l := logger.CreateLogger()
	opts := &options.TerragruntOptions{
		WorkingDir: tmpDir,
	}

	ctx := config.WithCaches(t.Context())

	// Test: exclude ./bar
	filters, err := filter.ParseFilterQueries(l, []string{"!./bar"})
	require.NoError(t, err)

	d := discovery.NewDiscovery(tmpDir).
		WithDiscoveryContext(&component.DiscoveryContext{
			WorkingDir: tmpDir,
		}).
		WithFilters(filters)

	components, err := d.Discover(ctx, l, venvtest.NewOSWithEmptyEnv(), new(config.Store), opts)
	require.NoError(t, err)
	assert.Len(t, components, 2, "should discover 2 components (excluding bar)")

	// Verify bar is not in results
	for _, c := range components {
		assert.NotContains(t, c.Path(), "bar", "bar should be excluded")
	}
}

func TestDiscovery_CombinedFilters(t *testing.T) {
	t.Parallel()

	// Create a temporary directory structure
	tmpDir := t.TempDir()

	// Create some terragrunt.hcl files
	dirs := []string{"apps/foo", "apps/bar", "apps/baz", "infra/db"}
	for _, dir := range dirs {
		dirPath := filepath.Join(tmpDir, dir)
		require.NoError(t, os.MkdirAll(dirPath, 0755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dirPath, "terragrunt.hcl"),
			[]byte("# Test config\n"),
			0644,
		))
	}

	l := logger.CreateLogger()
	opts := &options.TerragruntOptions{
		WorkingDir: tmpDir,
	}

	ctx := config.WithCaches(t.Context())

	// Test: ./apps/* but not ./apps/baz
	filters, err := filter.ParseFilterQueries(l, []string{"./apps/*", "!./apps/baz"})
	require.NoError(t, err)

	d := discovery.NewDiscovery(tmpDir).
		WithDiscoveryContext(&component.DiscoveryContext{
			WorkingDir: tmpDir,
		}).
		WithFilters(filters)

	components, err := d.Discover(ctx, l, venvtest.NewOSWithEmptyEnv(), new(config.Store), opts)
	require.NoError(t, err)
	assert.Len(t, components, 2, "should discover 2 components (apps/* minus baz)")

	// Verify baz is not in results
	for _, c := range components {
		assert.NotContains(t, c.Path(), "baz", "baz should be excluded")
	}
}

func TestDiscoveryStatus_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		expected string
		status   filter.ClassificationStatus
	}{
		{expected: "discovered", status: filter.StatusReadyForFilter},
		{expected: "candidate", status: filter.StatusCandidate},
		{expected: "excluded", status: filter.StatusExcluded},
		{expected: "unknown", status: filter.ClassificationStatus(999)},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.expected, tt.status.String())
		})
	}
}

func TestCandidacyReason_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		expected string
		reason   filter.CandidacyReason
	}{
		{expected: "none", reason: filter.CandidacyReasonNone},
		{expected: "graph-target", reason: filter.CandidacyReasonGraphTarget},
		{expected: "requires-parse", reason: filter.CandidacyReasonRequiresParse},
		{expected: "unknown", reason: filter.CandidacyReason(999)},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.expected, tt.reason.String())
		})
	}
}

// TestDiscovery_PopulatesReadingField verifies that the Reading field is populated
// with files read during parsing via read_terragrunt_config() and read_tfvars_file().
func TestDiscovery_PopulatesReadingField(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)
	appDir := filepath.Join(tmpDir, "app")
	require.NoError(t, os.MkdirAll(appDir, 0755))

	// Create shared files that will be read
	sharedHCL := filepath.Join(tmpDir, "shared.hcl")
	sharedTFVars := filepath.Join(tmpDir, "shared.tfvars")

	require.NoError(t, os.WriteFile(sharedHCL, []byte(`
		locals {
			common_value = "test"
		}
	`), 0644))

	require.NoError(t, os.WriteFile(sharedTFVars, []byte(`
		test_var = "value"
	`), 0644))

	// Create terragrunt config that reads both files
	terragruntConfig := filepath.Join(appDir, "terragrunt.hcl")
	require.NoError(t, os.WriteFile(terragruntConfig, []byte(`
		locals {
			shared_config = read_terragrunt_config("../shared.hcl")
			tfvars = read_tfvars_file("../shared.tfvars")
		}
	`), 0644))

	opts := &options.TerragruntOptions{
		WorkingDir:     tmpDir,
		RootWorkingDir: tmpDir,
	}

	l := logger.CreateLogger()
	ctx := config.WithCaches(t.Context())

	// Discover components with ReadFiles enabled to populate Reading field
	d := discovery.NewDiscovery(tmpDir).
		WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: tmpDir}).
		WithReadFiles()

	components, err := d.Discover(ctx, l, venvtest.NewOSWithEmptyEnv(), new(config.Store), opts)
	require.NoError(t, err)

	// Find the app component
	var appComponent *component.Unit

	for _, c := range components {
		if c.Path() == appDir {
			if unit, ok := c.(*component.Unit); ok {
				appComponent = unit
			}

			break
		}
	}

	require.NotNil(t, appComponent, "app component should be discovered")
	require.NotNil(t, appComponent.Reading(), "Reading field should be initialized")

	// Verify Reading field contains the files that were read
	require.NotEmpty(t, appComponent.Reading(), "should have read files")
	assert.Contains(t, appComponent.Reading(), sharedHCL, "should contain shared.hcl")
	assert.Contains(t, appComponent.Reading(), sharedTFVars, "should contain shared.tfvars")
}

func TestDiscovery_BothHclAndStackFileInSameDir(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	subDir := filepath.Join(tmpDir, "app")
	require.NoError(t, os.MkdirAll(subDir, 0755))

	require.NoError(t, os.WriteFile(
		filepath.Join(subDir, "terragrunt.hcl"),
		[]byte("# empty unit config\n"),
		0644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(subDir, "terragrunt.stack.hcl"),
		[]byte("# empty stack config\n"),
		0644,
	))

	l := logger.CreateLogger()
	opts := &options.TerragruntOptions{
		WorkingDir: tmpDir,
	}

	d := discovery.NewDiscovery(tmpDir).
		WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: tmpDir})

	_, err := d.Discover(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv(), new(config.Store), opts)
	require.Error(t, err)

	var coexistErr discovery.CoexistenceError
	require.ErrorAs(t, err, &coexistErr)
	assert.Equal(t, subDir, coexistErr.ComponentPath)
}

// TestDiscovery_BothHclAndJSONInSameDir pins that a directory holding both terragrunt.hcl and
// terragrunt.hcl.json is discovered once, from terragrunt.hcl.
func TestDiscovery_BothHclAndJSONInSameDir(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/repo")

	tests := []struct {
		name          string
		relationships bool
	}{
		{name: "walk"},
		{name: "walk with relationships", relationships: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := venvtest.NewFS(t, root, map[string]string{
				"app/terragrunt.hcl":      "",
				"app/terragrunt.hcl.json": "{",
				"web/terragrunt.hcl":      "dependency \"app\" {\n  config_path = \"../app\"\n}\n",
			})

			opts := &options.TerragruntOptions{WorkingDir: root}

			d := discovery.NewDiscovery(root).
				WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: root})

			if tt.relationships {
				d = d.WithRelationships()
			}

			components, err := d.Discover(
				config.WithCaches(t.Context()),
				logger.CreateLogger(),
				venv.MemVenv().WithFS(fsys),
				new(config.Store),
				opts,
			)
			require.NoError(t, err)
			require.Len(t, components, 2)

			app := components.FilterByPath(filepath.Join(root, "app"))
			require.Len(t, app, 1)
			assert.Equal(t, config.DefaultTerragruntConfigPath, app[0].ConfigFile())

			if !tt.relationships {
				return
			}

			web := components.FilterByPath(filepath.Join(root, "web"))
			require.Len(t, web, 1)
			assert.Equal(t, component.Components{app[0]}, web[0].Dependencies())
		})
	}
}

// TestDiscovery_ReachesTerragruntHCLBesideTheJSONConfig pins that discovery reads terragrunt.hcl from a dependency
// or dependent directory that also holds terragrunt.hcl.json. Each terragrunt.hcl.json fails to parse.
func TestDiscovery_ReachesTerragruntHCLBesideTheJSONConfig(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/repo")

	tests := []struct {
		files         map[string]string
		name          string
		walkDir       string
		wantPath      string
		filterQueries []string
		relationships bool
	}{
		{
			name: "dependency found while building relationships",
			files: map[string]string{
				"live/app/terragrunt.hcl": "dependency \"dep\" {\n  config_path = \"../../dep\"\n}\n",
				"dep/terragrunt.hcl":      "",
				"dep/terragrunt.hcl.json": "{",
			},
			walkDir:       "live",
			relationships: true,
			wantPath:      filepath.Join(root, "dep"),
		},
		{
			name: "dependency found through a dependency filter",
			files: map[string]string{
				"live/app/terragrunt.hcl": "dependency \"dep\" {\n  config_path = \"../../dep\"\n}\n",
				"dep/terragrunt.hcl":      "",
				"dep/terragrunt.hcl.json": "{",
			},
			walkDir:       "live",
			filterQueries: []string{"app..."},
			wantPath:      filepath.Join(root, "dep"),
		},
		{
			name: "dependent found above the walk",
			files: map[string]string{
				".git":                     "gitdir: /elsewhere/.git\n",
				"svc/vpc/terragrunt.hcl":   "",
				"dual/terragrunt.hcl":      "dependency \"vpc\" {\n  config_path = \"../svc/vpc\"\n}\n",
				"dual/terragrunt.hcl.json": "{",
			},
			walkDir:       "svc",
			filterQueries: []string{"...vpc"},
			wantPath:      filepath.Join(root, "dual"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			walkDir := filepath.Join(root, tt.walkDir)
			opts := &options.TerragruntOptions{WorkingDir: walkDir}

			d := discovery.NewDiscovery(walkDir).
				WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: walkDir})

			if tt.relationships {
				d = d.WithRelationships()
			}

			if len(tt.filterQueries) > 0 {
				filters, err := filter.ParseFilterQueries(l, tt.filterQueries)
				require.NoError(t, err)

				d = d.WithFilters(filters)
			}

			components, err := d.Discover(
				config.WithCaches(t.Context()),
				l,
				venv.MemVenv().WithFS(venvtest.NewFS(t, root, tt.files)),
				new(config.Store),
				opts,
			)
			require.NoError(t, err)

			reached := slices.Clone(components)
			for _, c := range components {
				reached = append(reached, c.Dependencies()...)
			}

			found := reached.FilterByPath(tt.wantPath)
			require.NotEmpty(t, found)
			assert.Equal(t, config.DefaultTerragruntConfigPath, found[0].ConfigFile())
		})
	}
}

// TestDiscovery_RelationshipsAcceptDependencyNamingConfigFile pins that discovering relationships accepts a
// dependency whose config_path names a terragrunt.hcl file.
func TestDiscovery_RelationshipsAcceptDependencyNamingConfigFile(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)
	appDir := filepath.Join(tmpDir, "app")
	dbDir := filepath.Join(tmpDir, "db")

	for path, content := range map[string]string{
		filepath.Join(appDir, "terragrunt.hcl"): "dependency \"db\" {\n  config_path = \"../db/terragrunt.hcl\"\n}\n",
		filepath.Join(dbDir, "terragrunt.hcl"):  "",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0644))
	}

	d := discovery.NewDiscovery(tmpDir).
		WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: tmpDir}).
		WithRelationships()

	components, err := d.Discover(
		config.WithCaches(t.Context()),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		new(config.Store),
		&options.TerragruntOptions{WorkingDir: tmpDir, StrictControls: controls.New()},
	)
	require.NoError(t, err)

	app := components.FilterByPath(appDir)
	require.Len(t, app, 1)
	assert.Len(t, app[0].Dependencies(), 1)
}

// TestDiscovery_SingleUnitNoDuplicateError verifies that a directory with only
// a single config file does not trigger a coexistence error.
func TestDiscovery_SingleUnitNoDuplicateError(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	subDir := filepath.Join(tmpDir, "app")
	require.NoError(t, os.MkdirAll(subDir, 0755))

	require.NoError(t, os.WriteFile(
		filepath.Join(subDir, "terragrunt.hcl"),
		[]byte("# config\n"),
		0644,
	))

	l := logger.CreateLogger()
	opts := &options.TerragruntOptions{
		WorkingDir: tmpDir,
	}

	d := discovery.NewDiscovery(tmpDir).
		WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: tmpDir})

	components, err := d.Discover(
		config.WithCaches(t.Context()),
		l,
		venvtest.NewOSWithEmptyEnv(),
		new(config.Store),
		opts,
	)
	require.NoError(t, err)
	assert.Len(t, components, 1)
	assert.Equal(t, component.UnitKind, components[0].Kind())
}

// TestDiscovery_ParsesStackConfigs verifies that WithParseStackConfigs stores
// parsed stack configs on discovered stack components, and that parse failures
// are skipped without failing discovery.
func TestDiscovery_ParsesStackConfigs(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)
	stackDir := filepath.Join(tmpDir, "stack")
	brokenDir := filepath.Join(tmpDir, "broken")

	require.NoError(t, os.MkdirAll(stackDir, 0755))
	require.NoError(t, os.MkdirAll(brokenDir, 0755))

	require.NoError(t, os.WriteFile(
		filepath.Join(stackDir, "terragrunt.stack.hcl"),
		[]byte(`
unit "app" {
	source = "../units/app"
	path   = "app"
}
`),
		0644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(brokenDir, "terragrunt.stack.hcl"),
		[]byte("unit {\n"),
		0644,
	))

	l := logger.CreateLogger()
	opts := &options.TerragruntOptions{
		WorkingDir:     tmpDir,
		RootWorkingDir: tmpDir,
	}

	d := discovery.NewDiscovery(tmpDir).
		WithDiscoveryContext(&component.DiscoveryContext{WorkingDir: tmpDir}).
		WithParseStackConfigs()

	components, err := d.Discover(
		config.WithCaches(t.Context()),
		l,
		venvtest.NewOSWithEmptyEnv(),
		new(config.Store),
		opts,
	)
	require.NoError(t, err)

	stacks := make(map[string]*component.Stack)

	for _, c := range components {
		if s, ok := c.(*component.Stack); ok {
			stacks[s.Path()] = s
		}
	}

	parsed := stacks[stackDir]
	require.NotNil(t, parsed, "stack component should be discovered")
	require.NotNil(t, parsed.Config(), "stack config should be parsed and stored")
	require.Len(t, parsed.Config().Units, 1)
	assert.Equal(t, "app", parsed.Config().Units[0].Name)

	broken := stacks[brokenDir]
	require.NotNil(t, broken, "broken stack component should still be discovered")
	assert.Nil(t, broken.Config(), "unparsable stack config should be skipped")
}

// TestDiscovery_TracksReadsOnlyWhenRequested pins read tracking to the callers that
// consume it. Recording reads costs a walk of every local module source, so a
// discovery that parses for an unrelated reason leaves the Reading field empty.
func TestDiscovery_TracksReadsOnlyWhenRequested(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)
	appDir := filepath.Join(tmpDir, "app")
	require.NoError(t, os.MkdirAll(appDir, 0755))

	sharedHCL := filepath.Join(tmpDir, "shared.hcl")
	require.NoError(t, os.WriteFile(sharedHCL, []byte(`
		locals {
			common_value = "test"
		}
	`), 0644))

	require.NoError(t, os.WriteFile(filepath.Join(appDir, "terragrunt.hcl"), []byte(`
		locals {
			shared_config = read_terragrunt_config("../shared.hcl")
		}
	`), 0644))

	readingExpr, err := filter.NewAttributeExpression(filter.AttributeReading, "shared.hcl")
	require.NoError(t, err)

	readingFilters := filter.Filters{filter.NewFilter(readingExpr, readingExpr.String())}

	testCases := []struct {
		configure   func(*discovery.Discovery) *discovery.Discovery
		name        string
		wantTracked bool
	}{
		{
			name: "parsed for an unrelated reason",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithRequiresParse().WithRelationships()
			},
			wantTracked: false,
		},
		{
			name: "tracking requested outright",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithRequiresParse().WithRelationships().WithTrackReads()
			},
			wantTracked: true,
		},
		{
			name: "reading filter asks for it",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithFilters(readingFilters)
			},
			wantTracked: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := &options.TerragruntOptions{
				WorkingDir:     tmpDir,
				RootWorkingDir: tmpDir,
			}

			d := tc.configure(discovery.NewDiscovery(tmpDir))

			components, err := d.Discover(
				config.WithCaches(t.Context()),
				logger.CreateLogger(),
				venvtest.NewOSWithEmptyEnv(), new(config.Store), opts,
			)
			require.NoError(t, err)

			var app component.Component

			for _, c := range components {
				if c.Path() == appDir {
					app = c

					break
				}
			}

			require.NotNil(t, app, "app unit should be discovered")

			if !tc.wantTracked {
				assert.Empty(t, app.Reading())

				return
			}

			assert.Contains(t, app.Reading(), sharedHCL)
		})
	}
}

func TestDiscovery_TracksStackReads(t *testing.T) {
	t.Parallel()

	const includedStackFile = `
unit "included" {
  source = "../units/echo"
  path   = "included"

  values = {
    message = yamldecode(file("shared.yml")).message
  }
}
`

	testCases := []struct {
		name      string
		stackFile string
		wantReads []string
	}{
		{
			name: "file in locals",
			stackFile: `
locals {
  config = yamldecode(file("shared.yml"))
}

unit "echo" {
  source = "../units/echo"
  path   = "echo"

  values = {
    message = local.config.message
  }
}
`,
			wantReads: []string{"shared.yml"},
		},
		{
			name: "file in values",
			stackFile: `
unit "echo" {
  source = "../units/echo"
  path   = "echo"

  values = {
    message = yamldecode(file("shared.yml")).message
  }
}
`,
			wantReads: []string{"shared.yml"},
		},
		{
			name: "mark_as_read in values",
			stackFile: `
unit "echo" {
  source = "../units/echo"
  path   = "echo"

  values = {
    config = mark_as_read("shared.yml")
  }
}
`,
			wantReads: []string{"shared.yml"},
		},
		{
			name: "file in stack values",
			stackFile: `
stack "nested" {
  source = "../stacks/nested"
  path   = "nested"

  values = {
    message = yamldecode(file("shared.yml")).message
  }
}
`,
			wantReads: []string{"shared.yml"},
		},
		{
			name: "file in expansion",
			stackFile: `
unit "echo" {
  expansion {
    for_each = toset([yamldecode(file("shared.yml")).message])
  }

  source = "../units/echo"
  path   = "echo-${each.key}"
}
`,
			wantReads: []string{"shared.yml"},
		},
		{
			name: "file in values referencing a sibling path",
			stackFile: `
unit "vpc" {
  source = "../units/echo"
  path   = "vpc"
}

unit "echo" {
  source = "../units/echo"
  path   = "echo"

  values = {
    vpc_path = unit.vpc.path
    message  = yamldecode(file("shared.yml")).message
  }
}
`,
			wantReads: []string{"shared.yml"},
		},
		{
			name: "file in values beside an autoinclude dependency",
			stackFile: `
unit "vpc" {
  source = "../units/echo"
  path   = "vpc"
}

unit "echo" {
  source = "../units/echo"
  path   = "echo"

  values = {
    message = yamldecode(file("shared.yml")).message
  }

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path

      mock_outputs = {
        vpc_id = "vpc-mock"
      }
    }

    inputs = {
      vpc_id = dependency.vpc.outputs.vpc_id
    }
  }
}
`,
			wantReads: []string{"shared.yml"},
		},
		{
			name: "file in autoinclude dependency expansion",
			stackFile: `
unit "vpc" {
  expansion {
    for_each = toset(["v2"])
  }

  source = "../units/echo"
  path   = "vpc-${each.key}"
}

unit "echo" {
  source = "../units/echo"
  path   = "echo"

  autoinclude {
    dependency "vpc" {
      expansion {
        for_each = toset([yamldecode(file("shared.yml")).message])
      }

      config_path = unit.vpc[each.key].path
    }
  }
}
`,
			wantReads: []string{"shared.yml"},
		},
		{
			name: "included stack file",
			stackFile: `
include "shared" {
  path = "shared.stack.hcl"
}

unit "echo" {
  source = "../units/echo"
  path   = "echo"
}
`,
			wantReads: []string{"shared.stack.hcl", "shared.yml"},
		},
		{
			name: "file in values beside a values reference with no values file",
			stackFile: `
unit "echo" {
  source = "../units/echo"
  path   = "echo"

  values = {
    region  = values.region
    message = yamldecode(file("shared.yml")).message
  }
}
`,
			wantReads: []string{"shared.yml"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmpDir := helpers.TmpDirWOSymlinks(t)
			liveDir := filepath.Join(tmpDir, "live")

			files := map[string]string{
				filepath.Join(liveDir, "shared.yml"):                              "message: v2\n",
				filepath.Join(liveDir, "shared.stack.hcl"):                        includedStackFile,
				filepath.Join(liveDir, "terragrunt.stack.hcl"):                    tc.stackFile,
				filepath.Join(tmpDir, "units", "echo", "terragrunt.hcl"):          "",
				filepath.Join(tmpDir, "stacks", "nested", "terragrunt.stack.hcl"): "",
			}

			for path, contents := range files {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
				require.NoError(t, os.WriteFile(path, []byte(contents), 0644))
			}

			opts := &options.TerragruntOptions{
				WorkingDir:     tmpDir,
				RootWorkingDir: tmpDir,
			}

			components, err := discovery.NewDiscovery(tmpDir).
				WithReadFiles().
				Discover(
					config.WithCaches(t.Context()),
					logger.CreateLogger(),
					venvtest.NewOSWithEmptyEnv(), new(config.Store), opts,
				)
			require.NoError(t, err)

			var live component.Component

			for _, c := range components {
				if c.Path() == liveDir {
					live = c

					break
				}
			}

			require.NotNil(t, live, "live stack should be discovered")

			for _, read := range tc.wantReads {
				assert.Contains(t, live.Reading(), filepath.Join(liveDir, read))
			}
		})
	}
}

// TestDiscovery_ReportsInputsReads pins the reads in inputs attributes that discovery reports
// for the inputs-read-not-tracked tip: those of a unit, of the files it includes, and of the
// autoinclude blocks of a stack, each once, and none when reads are not tracked.
func TestDiscovery_ReportsInputsReads(t *testing.T) {
	t.Parallel()

	const unitFile = `include "root" {
  path = "../root.hcl"
}

locals {
  tracked = yamldecode(file("../shared.yml"))
}

inputs = {
  message = local.tracked.message
  region  = yamldecode(file("../shared.yml")).region
  config  = read_terragrunt_config("../shared.hcl")
}
`

	const rootFile = `inputs = {
  account = yamldecode(file("account.yml")).name
}
`

	const stackFile = `unit "iam" {
  source = "../units/service"
  path   = "iam"
}

unit "api" {
  source = "../units/service"
  path   = "api"

  autoinclude {
    dependency "iam" {
      config_path = unit.iam.path
    }

    inputs = {
      policy  = templatefile("policy.json.tftpl", { role_arn = dependency.iam.outputs.role_arn })
      message = yamldecode(file("shared.yml")).message
    }
  }
}
`

	tmpDir := helpers.TmpDirWOSymlinks(t)

	files := map[string]string{
		filepath.Join(tmpDir, "root.hcl"):                           rootFile,
		filepath.Join(tmpDir, "account.yml"):                        "name: dev\n",
		filepath.Join(tmpDir, "shared.yml"):                         "message: v2\nregion: us-east-1\n",
		filepath.Join(tmpDir, "shared.hcl"):                         "",
		filepath.Join(tmpDir, "app", "terragrunt.hcl"):              unitFile,
		filepath.Join(tmpDir, "other", "terragrunt.hcl"):            unitFile,
		filepath.Join(tmpDir, "live", "terragrunt.stack.hcl"):       stackFile,
		filepath.Join(tmpDir, "live", "shared.yml"):                 "message: v2\n",
		filepath.Join(tmpDir, "units", "service", "terragrunt.hcl"): "",
	}

	for path, contents := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0644))
	}

	type read struct {
		file  string
		expr  string
		line  int
		place tips.InputsReadPlace
	}

	testCases := []struct {
		configure func(*discovery.Discovery) *discovery.Discovery
		name      string
		want      []read
	}{
		{
			name: "reads tracked",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithReadFiles()
			},
			want: []read{
				{file: filepath.Join("app", "terragrunt.hcl"), expr: `file("../shared.yml")`, line: 11},
				{file: filepath.Join("app", "terragrunt.hcl"), expr: `read_terragrunt_config("../shared.hcl")`, line: 12},
				{
					file:  filepath.Join("live", "terragrunt.stack.hcl"),
					expr:  `"policy.json.tftpl"`,
					line:  16,
					place: tips.InputsReadInAutoInclude,
				},
				{
					file:  filepath.Join("live", "terragrunt.stack.hcl"),
					expr:  `file("shared.yml")`,
					line:  17,
					place: tips.InputsReadInAutoInclude,
				},
				{file: filepath.Join("other", "terragrunt.hcl"), expr: `file("../shared.yml")`, line: 11},
				{file: filepath.Join("other", "terragrunt.hcl"), expr: `read_terragrunt_config("../shared.hcl")`, line: 12},
				{file: "root.hcl", expr: `file("account.yml")`, line: 2},
			},
		},
		{
			name: "reads not tracked",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithRequiresParse().WithRelationships()
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			exps := experiment.NewExperiments()
			require.NoError(t, exps.EnableExperiment(experiment.StackDependencies))

			opts := &options.TerragruntOptions{
				WorkingDir:     tmpDir,
				RootWorkingDir: tmpDir,
				Experiments:    exps,
			}

			d := tc.configure(discovery.NewDiscovery(tmpDir))

			_, err := d.Discover(
				config.WithCaches(t.Context()),
				logger.CreateLogger(),
				venvtest.NewOSWithEmptyEnv(), new(config.Store), opts,
			)
			require.NoError(t, err)

			got := make([]read, 0, len(d.InputsReads()))
			for _, r := range d.InputsReads() {
				assert.Equal(t, r.File, r.Range.Filename)

				got = append(got, read{
					file:  r.File,
					expr:  string(r.Range.SliceBytes(r.Source)),
					line:  r.Range.Start.Line,
					place: r.Place,
				})
			}

			if len(tc.want) == 0 {
				assert.Empty(t, got)

				return
			}

			assert.Equal(t, tc.want, got)
		})
	}
}

// TestDiscovery_ReportsMarkReads pins the calls that mark files as read in the run-only parts of
// a config that discovery reports for the mark-as-read-not-tracked tip: those of a unit and of the
// files it includes, each once, none for a plain file read, and none when reads are not tracked.
func TestDiscovery_ReportsMarkReads(t *testing.T) {
	t.Parallel()

	const unitFile = `include "root" {
  path = "../root.hcl"
}

locals {
  tracked = mark_as_read("../tracked.txt")
}

generate "provider" {
  path      = "provider.tf"
  if_exists = "overwrite"
  contents  = file(mark_as_read("../provider.tf"))
}

generate "versions" {
  path      = "versions.tf"
  if_exists = "overwrite"
  contents  = file("../versions.tf")
}

terraform {
  before_hook "check" {
    commands = ["plan"]
    execute  = ["bash", mark_as_read("../check.sh")]
  }
}
`

	const rootFile = `generate = {
  backend = {
    path      = "backend.tf"
    if_exists = "overwrite"
    contents  = join("\n", mark_glob_as_read("*.tf"))
  }
}

remote_state {
  backend = "local"
  config  = { path = mark_as_read("state.json") }
}
`

	root := venvtest.Root("/repo")

	files := map[string]string{
		"root.hcl":             rootFile,
		"tracked.txt":          "",
		"provider.tf":          "",
		"versions.tf":          "",
		"check.sh":             "",
		"app/terragrunt.hcl":   unitFile,
		"other/terragrunt.hcl": unitFile,
	}

	type read struct {
		file     string
		function string
		block    string
		expr     string
		line     int
	}

	testCases := []struct {
		configure func(*discovery.Discovery) *discovery.Discovery
		name      string
		want      []read
	}{
		{
			name: "reads tracked",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithReadFiles()
			},
			want: []read{
				{
					file:     filepath.Join("app", "terragrunt.hcl"),
					function: "mark_as_read",
					block:    "generate",
					expr:     `mark_as_read("../provider.tf")`,
					line:     12,
				},
				{
					file:     filepath.Join("app", "terragrunt.hcl"),
					function: "mark_as_read",
					block:    "before_hook",
					expr:     `mark_as_read("../check.sh")`,
					line:     24,
				},
				{
					file:     filepath.Join("other", "terragrunt.hcl"),
					function: "mark_as_read",
					block:    "generate",
					expr:     `mark_as_read("../provider.tf")`,
					line:     12,
				},
				{
					file:     filepath.Join("other", "terragrunt.hcl"),
					function: "mark_as_read",
					block:    "before_hook",
					expr:     `mark_as_read("../check.sh")`,
					line:     24,
				},
				{
					file:     "root.hcl",
					function: "mark_glob_as_read",
					block:    "generate",
					expr:     `mark_glob_as_read("*.tf")`,
					line:     5,
				},
				{
					file:     "root.hcl",
					function: "mark_as_read",
					block:    "remote_state",
					expr:     `mark_as_read("state.json")`,
					line:     11,
				},
			},
		},
		{
			name: "reads not tracked",
			configure: func(d *discovery.Discovery) *discovery.Discovery {
				return d.WithRequiresParse().WithRelationships()
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := &options.TerragruntOptions{
				WorkingDir:     root,
				RootWorkingDir: root,
			}

			d := tc.configure(discovery.NewDiscovery(root))

			_, err := d.Discover(
				config.WithCaches(t.Context()),
				logger.CreateLogger(),
				venv.MemVenv().WithFS(venvtest.NewFS(t, root, files)),
				new(config.Store),
				opts,
			)
			require.NoError(t, err)

			got := make([]read, 0, len(d.MarkReads()))
			for _, r := range d.MarkReads() {
				assert.Equal(t, r.File, r.Range.Filename)

				got = append(got, read{
					file:     r.File,
					function: r.Function,
					block:    r.Block,
					expr:     string(r.Range.SliceBytes(r.Source)),
					line:     r.Range.Start.Line,
				})
			}

			if len(tc.want) == 0 {
				assert.Empty(t, got)

				return
			}

			assert.Equal(t, tc.want, got)
		})
	}
}
