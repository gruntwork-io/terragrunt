package generate_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/configbridge"
	"github.com/gruntwork-io/terragrunt/internal/filter"
	"github.com/gruntwork-io/terragrunt/internal/stacks/generate"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGenerateStacksCyclicSource_FailsAtMaxLevel pins the cycle detection in
// GenerateStacks: a stack whose source resolves to a stack that sources itself
// nests one generation level per iteration, and the run must stop with a cycle
// error once the configured level cap is reached.
func TestGenerateStacksCyclicSource_FailsAtMaxLevel(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	liveDir := filepath.Join(tmpDir, "live")
	stackDir := filepath.Join(tmpDir, "stack")

	// Both stack files source the same absolute stack directory, so every
	// generated level discovers one more copy of the self-sourcing stack.
	stackConfig := fmt.Sprintf(`stack "stack" {
  source = %q
  path   = "stack"
}
`, stackDir)

	require.NoError(t, os.MkdirAll(liveDir, 0o755))
	require.NoError(t, os.MkdirAll(stackDir, 0o755))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(liveDir, "terragrunt.stack.hcl"), []byte(stackConfig), 0o644),
	)
	require.NoError(
		t,
		os.WriteFile(filepath.Join(stackDir, "terragrunt.stack.hcl"), []byte(stackConfig), 0o644),
	)

	l := logger.CreateLogger()

	opts := options.NewTerragruntOptions()
	opts.WorkingDir = liveDir
	opts.RootWorkingDir = liveDir
	opts.NoCAS = true

	const maxLevel = 5

	err := generate.NewGenerator().
		WithMaxLevel(maxLevel).
		GenerateStacks(t.Context(), l, venvtest.NewOSWithEmptyEnv(), new(config.Store), opts, nil)

	require.ErrorContains(
		t,
		err,
		fmt.Sprintf("cycle detected: maximum level (%d) exceeded", maxLevel),
		"self-sourcing stacks must trip the nesting cap instead of recursing until the filesystem gives up",
	)
}

// TestGeneratorDefaultMaxLevel pins the default nesting cap so it stays
// generous enough that real stack trees never trip cycle detection.
func TestGeneratorDefaultMaxLevel(t *testing.T) {
	t.Parallel()

	assert.Equal(
		t,
		1024,
		generate.DefaultMaxLevel,
		"default level cap must stay generous so only genuine cycles reach it",
	)
}

// TestGenerateStacksNestedNoDotStack checks a nested stack with no_dot_terragrunt_stack generates its units.
func TestGenerateStacksNestedNoDotStack(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	liveDir := filepath.Join(tmpDir, "live")
	childStackDir := filepath.Join(tmpDir, "stacks", "child")
	appUnitDir := filepath.Join(tmpDir, "units", "app")

	require.NoError(t, os.MkdirAll(liveDir, 0o755))
	require.NoError(t, os.MkdirAll(childStackDir, 0o755))
	require.NoError(t, os.MkdirAll(appUnitDir, 0o755))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(appUnitDir, "terragrunt.hcl"), []byte(`# app unit`), 0o644),
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(childStackDir, "terragrunt.stack.hcl"),
		fmt.Appendf(nil, `unit "app" {
  source = %q
  path   = "app"
}
`, appUnitDir),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(liveDir, "terragrunt.stack.hcl"),
		fmt.Appendf(nil, `stack "child" {
  source                  = %q
  path                    = "child"
  no_dot_terragrunt_stack = true
}
`, childStackDir),
		0o644,
	))

	l := logger.CreateLogger()

	opts := options.NewTerragruntOptions()
	opts.WorkingDir = liveDir
	opts.RootWorkingDir = liveDir
	opts.NoCAS = true

	require.NoError(
		t,
		generate.NewGenerator().GenerateStacks(t.Context(), l, venvtest.NewOSWithEmptyEnv(), new(config.Store), opts, nil),
	)

	assert.FileExists(
		t,
		filepath.Join(liveDir, "child", ".terragrunt-stack", "app", "terragrunt.hcl"),
		"the nested stack lands beside the parent stack file, so its units must still generate",
	)
}

// TestGenerateStacksSkipsExcludedStackUnderGeneratedStack checks the nested stack walk keeps user filters,
// also when the working directory is reached through a symlink, as /tmp is on macOS.
func TestGenerateStacksSkipsExcludedStackUnderGeneratedStack(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		symlinked bool
	}{
		{name: "real_working_dir"},
		{name: "symlinked_working_dir", symlinked: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tmpDir := t.TempDir()
			realDir := filepath.Join(tmpDir, "real")
			liveDir := filepath.Join(realDir, "live")
			landMineDir := filepath.Join(liveDir, "land-mine")
			appUnitDir := filepath.Join(realDir, "units", "app")

			require.NoError(t, os.MkdirAll(landMineDir, 0o755))
			require.NoError(t, os.MkdirAll(appUnitDir, 0o755))
			require.NoError(
				t,
				os.WriteFile(filepath.Join(appUnitDir, "terragrunt.hcl"), []byte(`# app unit`), 0o644),
			)

			stackConfig := fmt.Appendf(nil, `unit "app" {
  source = %q
  path   = "app"
}
`, appUnitDir)

			require.NoError(t, os.WriteFile(filepath.Join(liveDir, "terragrunt.stack.hcl"), stackConfig, 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(landMineDir, "terragrunt.stack.hcl"), stackConfig, 0o644))

			workingDir := liveDir

			if tt.symlinked {
				linkDir := filepath.Join(tmpDir, "link")
				require.NoError(t, os.Symlink(realDir, linkDir))

				workingDir = filepath.Join(linkDir, "live")
			}

			l := logger.CreateLogger()

			filters, err := filter.ParseFilterQueries(l, []string{"!./land-mine | type=stack"})
			require.NoError(t, err)

			opts := options.NewTerragruntOptions()
			opts.WorkingDir = workingDir
			opts.RootWorkingDir = workingDir
			opts.NoCAS = true
			opts.Filters = filters

			require.NoError(
				t,
				generate.NewGenerator().GenerateStacks(t.Context(), l, venvtest.NewOSWithEmptyEnv(), new(config.Store), opts, nil),
			)

			assert.FileExists(
				t,
				filepath.Join(liveDir, ".terragrunt-stack", "app", "terragrunt.hcl"),
				"the selected stack must generate, or the exclusion check below proves nothing",
			)
			assert.NoDirExists(
				t,
				filepath.Join(landMineDir, ".terragrunt-stack"),
				"a stack excluded by the filter must not generate just because it sits under a generated stack",
			)
		})
	}
}

// TestStackDiscoveryFilters pins how a generation run composes its stack filters. A user
// filter that already narrows to stacks must stand on its own, because unioning a blanket
// type=stack alongside it would re-select the stacks it excludes.
func TestStackDiscoveryFilters(t *testing.T) {
	t.Parallel()

	stacks := component.Components{
		component.NewStack("./live/land-mine"),
		component.NewStack("./live/normal"),
	}

	for _, c := range stacks {
		c.SetDiscoveryContext(&component.DiscoveryContext{WorkingDir: "."})
	}

	tests := []struct {
		name     string
		filters  []string
		expected []string
	}{
		{
			name:     "no filters selects every stack",
			filters:  nil,
			expected: []string{"./live/land-mine", "./live/normal"},
		},
		{
			name:     "stack filters that exclude keep excluding",
			filters:  []string{"!./live/land-mine | type=stack"},
			expected: []string{"./live/normal"},
		},
		{
			name:     "filters that do not narrow to stacks fall back to every stack",
			filters:  []string{"[HEAD~1...HEAD]"},
			expected: []string{"./live/land-mine", "./live/normal"},
		},
		{
			name:     "a path filter alone still leaves generation permissive",
			filters:  []string{"./apps/*"},
			expected: []string{"./live/land-mine", "./live/normal"},
		},
		{
			name:     "another filter's stacks survive alongside a stack filter",
			filters:  []string{"type=stack | name=normal", "name=land-mine"},
			expected: []string{"./live/normal", "./live/land-mine"},
		},
		{
			name:     "a git expression never narrows the stacks a stack filter selects",
			filters:  []string{"[HEAD~1...HEAD]", "!./live/land-mine | type=stack"},
			expected: []string{"./live/normal"},
		},
		{
			name:     "a filter that only excludes keeps subtracting",
			filters:  []string{"!./live/land-mine | type=stack", "!name=normal"},
			expected: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()

			parsed, err := filter.ParseFilterQueries(l, tt.filters)
			require.NoError(t, err)

			selected, err := generate.StackDiscoveryFilters(parsed).Evaluate(l, filter.EvaluationContext{}, stacks)
			require.NoError(t, err)

			selectedPaths := make([]string, 0, len(selected))
			for _, c := range selected {
				selectedPaths = append(selectedPaths, c.Path())
			}

			assert.ElementsMatch(t, tt.expected, selectedPaths)
		})
	}
}

func TestGenerateStacksDropsRegeneratedUnitsFromTheParseStore(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	liveDir := filepath.Join(tmpDir, "live")
	appUnitDir := filepath.Join(tmpDir, "units", "app")
	source := filepath.Join(appUnitDir, "terragrunt.hcl")

	require.NoError(t, os.MkdirAll(liveDir, 0o755))
	require.NoError(t, os.MkdirAll(appUnitDir, 0o755))
	require.NoError(t, os.WriteFile(source, []byte(`locals { name = "one" }`), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(liveDir, "terragrunt.stack.hcl"),
		fmt.Appendf(nil, `unit "app" {
  source = %q
  path   = "app"
}
`, appUnitDir),
		0o644,
	))

	l := logger.CreateLogger()
	v := venvtest.NewOSWithEmptyEnv()
	ctx := config.WithCaches(t.Context())
	s := new(config.Store)

	opts := options.NewTerragruntOptions()
	opts.WorkingDir = liveDir
	opts.RootWorkingDir = liveDir
	opts.NoCAS = true

	resolvedLiveDir, err := filepath.EvalSymlinks(liveDir)
	require.NoError(t, err)

	generated := filepath.Join(resolvedLiveDir, ".terragrunt-stack", "app", "terragrunt.hcl")

	name := func() any {
		_, pctx, err := configbridge.NewParsingContext(opts).WithConfigPath(l, generated)
		require.NoError(t, err)

		cfg, err := s.ResolveUnitQueueConfig(ctx, l, v, pctx, generated)
		require.NoError(t, err)

		return cfg.Locals["name"]
	}

	require.NoError(t, generate.NewGenerator().GenerateStacks(ctx, l, v, s, opts, nil))
	assert.Equal(t, "one", name())

	require.NoError(t, os.WriteFile(source, []byte(`locals { name = "two" }`), 0o644))
	require.NoError(t, generate.NewGenerator().GenerateStacks(ctx, l, v, s, opts, nil))
	assert.Equal(t, "two", name())
}

const (
	// nestedStackRoots is the number of stack files the working directory holds.
	nestedStackRoots = 2
	// nestedStackDepth is the number of stack levels generated below each root stack file.
	nestedStackDepth = 3
	// nestedStackFanout is the number of stacks each stack file above the deepest level declares.
	nestedStackFanout = 3
	// nestedStackUnits is the number of units each stack file declares.
	nestedStackUnits = 4
)

// TestGenerateStacksParallelWithRacing generates a nested stack tree with no parallelism limit, where every stack
// at a level shares one catalog source and every unit shares one of two unit sources. Every unit and stack must land
// in its own directory with the values its parent passed it. After the unit sources change, a regeneration must leave
// every unit parsing to the new source through the same store.
func TestGenerateStacksParallelWithRacing(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)
	liveDir := filepath.Join(tmpDir, "live")
	catalogDir := filepath.Join(tmpDir, "catalog")
	unitSources := []string{filepath.Join(catalogDir, "units", "app"), filepath.Join(catalogDir, "units", "db")}
	want := writeNestedStackTree(t, catalogDir, liveDir, unitSources)

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	opts := options.NewTerragruntOptions()
	opts.WorkingDir = liveDir
	opts.RootWorkingDir = liveDir
	opts.NoCAS = true

	ctx := config.WithCaches(t.Context())
	v := venvtest.NewOSWithEmptyEnv()
	s := new(config.Store)
	gen := generate.NewGenerator()

	for _, revision := range []string{"one", "two"} {
		writeUnitSources(t, unitSources, revision)

		require.NoError(t, gen.GenerateStacks(ctx, l, v, s, opts, nil), revision)
		assert.Equal(t, want, generatedComponents(t, liveDir), revision)
		assert.Equal(t, unitsAt(want, revision), unitRevisions(ctx, t, l, v, s, opts, want), revision)
	}
}

// writeUnitSources writes a unit whose revision local is revision into each of unitSources.
func writeUnitSources(t *testing.T, unitSources []string, revision string) {
	t.Helper()

	for _, src := range unitSources {
		writeTestFile(
			t,
			filepath.Join(src, config.DefaultTerragruntConfigPath),
			fmt.Sprintf("locals { revision = %q }\n", revision),
		)
		writeTestFile(t, filepath.Join(src, "main.tf"), "")
	}
}

// unitsAt returns revision for every unit in want, keyed by unit directory.
func unitsAt(want map[string]generatedComponent, revision string) map[string]any {
	units := make(map[string]any, len(want))

	for _, dir := range unitDirs(want) {
		units[dir] = revision
	}

	return units
}

// unitDirs returns the directory of every unit in want.
func unitDirs(want map[string]generatedComponent) []string {
	dirs := make([]string, 0, len(want))

	for dir, c := range want {
		if c.configFile == config.DefaultTerragruntConfigPath {
			dirs = append(dirs, dir)
		}
	}

	return dirs
}

// unitRevisions parses every unit in want through s and returns its revision local, keyed by unit directory.
func unitRevisions(
	ctx context.Context,
	t *testing.T,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	opts *options.TerragruntOptions,
	want map[string]generatedComponent,
) map[string]any {
	t.Helper()

	revisions := make(map[string]any, len(want))

	for _, dir := range unitDirs(want) {
		path := filepath.Join(dir, config.DefaultTerragruntConfigPath)

		_, pctx, err := configbridge.NewParsingContext(opts).WithConfigPath(l, path)
		require.NoError(t, err)

		cfg, err := s.ResolveUnitQueueConfig(ctx, l, v, pctx, path)
		require.NoError(t, err)

		revisions[dir] = cfg.Locals["revision"]
	}

	return revisions
}

// writeNestedStackTree writes the stack catalog TestGenerateStacksParallelWithRacing generates from into catalogDir
// and the root stack files into liveDir, with units sourced from unitSources. It returns the components the tree must
// generate, keyed by directory.
func writeNestedStackTree(
	t *testing.T,
	catalogDir, liveDir string,
	unitSources []string,
) map[string]generatedComponent {
	t.Helper()

	stackSource := func(level int) string {
		return filepath.Join(catalogDir, "stacks", fmt.Sprintf("level-%d", level))
	}

	for level := 1; level <= nestedStackDepth; level++ {
		writeTestFile(
			t,
			filepath.Join(stackSource(level), config.DefaultStackFile),
			nestedStackFile(unitSources, stackSource(level+1), level, "${values.name}"),
		)
	}

	want := make(map[string]generatedComponent)

	for root := range nestedStackRoots {
		name := fmt.Sprintf("root-%d", root)
		rootDir := filepath.Join(liveDir, name)

		writeTestFile(
			t,
			filepath.Join(rootDir, config.DefaultStackFile),
			nestedStackFile(unitSources, stackSource(1), 0, name),
		)
		expectNestedStack(want, rootDir, name, 0)
	}

	return want
}

// nestedStackFile returns a stack file at level of the nested stack tree. Each unit sources one of unitSources, each
// stack sources stackSource, and each gets a name under namePrefix as values.
func nestedStackFile(unitSources []string, stackSource string, level int, namePrefix string) string {
	var b strings.Builder

	for i := range nestedStackUnits {
		fmt.Fprintf(&b, `unit "unit_%[1]d" {
  source = %[2]q
  path   = "unit-%[1]d"
  values = { name = "%[3]s/unit-%[1]d" }
}
`, i, unitSources[i%len(unitSources)], namePrefix)
	}

	if level == nestedStackDepth {
		return b.String()
	}

	for i := range nestedStackFanout {
		fmt.Fprintf(&b, `stack "stack_%[1]d" {
  source = %[2]q
  path   = "stack-%[1]d"
  values = { name = "%[3]s/stack-%[1]d" }
}
`, i, stackSource, namePrefix)
	}

	return b.String()
}

// generatedComponent is a unit or stack directory that stack generation writes.
type generatedComponent struct {
	configFile string
	valuesName string
}

// expectNestedStack adds to want the components generated by the stack file in dir, which sits at level of the
// nested stack tree and is named name.
func expectNestedStack(want map[string]generatedComponent, dir, name string, level int) {
	stackDir := filepath.Join(dir, config.StackDir)

	for i := range nestedStackUnits {
		want[filepath.Join(stackDir, fmt.Sprintf("unit-%d", i))] = generatedComponent{
			configFile: config.DefaultTerragruntConfigPath,
			valuesName: fmt.Sprintf("%s/unit-%d", name, i),
		}
	}

	if level == nestedStackDepth {
		return
	}

	for i := range nestedStackFanout {
		childDir := filepath.Join(stackDir, fmt.Sprintf("stack-%d", i))
		childName := fmt.Sprintf("%s/stack-%d", name, i)

		want[childDir] = generatedComponent{configFile: config.DefaultStackFile, valuesName: childName}
		expectNestedStack(want, childDir, childName, level+1)
	}
}

// generatedComponents returns every directory under liveDir that holds a values file, with its config file and the
// name its values file sets.
func generatedComponents(t *testing.T, liveDir string) map[string]generatedComponent {
	t.Helper()

	got := make(map[string]generatedComponent)

	require.NoError(t, filepath.WalkDir(liveDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != "terragrunt.values.hcl" {
			return err
		}

		dir := filepath.Dir(path)

		configFile := config.DefaultStackFile

		_, err = os.Stat(filepath.Join(dir, configFile))
		if errors.Is(err, fs.ErrNotExist) {
			configFile = config.DefaultTerragruntConfigPath
			_, err = os.Stat(filepath.Join(dir, configFile))
		}

		require.NoError(t, err, dir)

		got[dir] = generatedComponent{configFile: configFile, valuesName: valuesName(t, path)}

		return nil
	}))

	return got
}

// valuesName returns the string the name key sets in the generated values file at path.
func valuesName(t *testing.T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path)
	require.NoError(t, err)

	for line := range strings.Lines(string(content)) {
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "name" {
			continue
		}

		name, err := strconv.Unquote(strings.TrimSpace(value))
		require.NoError(t, err, path)

		return name
	}

	require.FailNow(t, "values file sets no name", "%s:\n%s", path, content)

	return ""
}

// writeTestFile writes content to path, creating its parent directories.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}
