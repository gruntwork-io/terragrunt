package list_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/cli/commands/list"
	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/discovery"
	"github.com/gruntwork-io/terragrunt/internal/spinner"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view/dag"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBasicDiscovery(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	// Create test directory structure
	testDirs := []string{
		"unit1",
		"unit2",
		"stack1",
		".hidden/unit3",
		"nested/unit4",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	// Create test files
	testFiles := map[string]string{
		"unit1/terragrunt.hcl":         "",
		"unit2/terragrunt.hcl":         "",
		"stack1/terragrunt.stack.hcl":  "",
		".hidden/unit3/terragrunt.hcl": "",
		"nested/unit4/terragrunt.hcl":  "",
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	expectedPaths := []string{"unit1", "unit2", filepath.Join("nested", "unit4"), "stack1"}

	tgOpts := options.NewTerragruntOptions()
	tgOpts.WorkingDir = tmpDir

	// Create options
	opts := list.NewOptions(tgOpts)
	opts.Format = "text"
	opts.Mode = "normal"
	opts.NoHidden = true
	opts.Dependencies = false

	// Create a pipe to capture output
	r, w, err := os.Pipe()
	require.NoError(t, err)

	writer := w

	l := logger.CreateLogger()

	l.Formatter().SetDisabledColors(true)

	err = list.Run(
		config.WithCaches(t.Context()),
		l,
		venvtest.NewOSWithEmptyEnv().WithWriter(writer),
		new(config.Store),
		opts,
	)
	require.NoError(t, err)

	// Close the write end of the pipe
	w.Close()

	// Read all output
	output, err := io.ReadAll(r)
	require.NoError(t, err)

	// Split output into fields and trim whitespace
	fields := strings.Fields(string(output))

	// Verify we have the expected number of lines
	assert.Len(t, fields, len(expectedPaths))

	// Verify each line is a clean path without any formatting
	for _, field := range fields {
		assert.NotEmpty(t, field)
	}

	// Verify all expected paths are present
	assert.ElementsMatch(t, expectedPaths, fields)
}

// TestRunPropagatesCoexistenceError pins that Run returns the error for a directory holding
// both terragrunt.hcl and terragrunt.stack.hcl.
func TestRunPropagatesCoexistenceError(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/repo")
	fsys := venvtest.NewFS(t, root, map[string]string{
		"dual/terragrunt.hcl":       "",
		"dual/terragrunt.stack.hcl": "",
	})

	tgOpts := options.NewTerragruntOptions()
	tgOpts.WorkingDir = root
	tgOpts.RootWorkingDir = root

	err := list.Run(
		config.WithCaches(t.Context()),
		logger.CreateLogger(),
		venv.MemVenv().WithFS(fsys),
		new(config.Store),
		list.NewOptions(tgOpts),
	)

	var coexistenceErr discovery.CoexistenceError
	require.ErrorAs(t, err, &coexistenceErr)
	assert.Equal(t, filepath.Join(root, "dual"), coexistenceErr.ComponentPath)
}

func TestHiddenDiscovery(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	// Create test directory structure
	testDirs := []string{
		"unit1",
		"unit2",
		"stack1",
		".hidden/unit3",
		"nested/unit4",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	// Create test files
	testFiles := map[string]string{
		"unit1/terragrunt.hcl":         "",
		"unit2/terragrunt.hcl":         "",
		"stack1/terragrunt.stack.hcl":  "",
		".hidden/unit3/terragrunt.hcl": "",
		"nested/unit4/terragrunt.hcl":  "",
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	expectedPaths := []string{
		"unit1", "unit2", filepath.Join("nested", "unit4"),
		"stack1", filepath.Join(".hidden", "unit3"),
	}

	tgOpts := options.NewTerragruntOptions()
	tgOpts.WorkingDir = tmpDir

	l := logger.CreateLogger()
	l.Formatter().SetDisabledColors(true)

	// Create options
	opts := list.NewOptions(tgOpts)
	opts.Format = "text"

	// Create a pipe to capture output
	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	// Close the write end of the pipe
	w.Close()

	// Read all output
	output, err := io.ReadAll(r)
	require.NoError(t, err)

	// Split output into fields and trim whitespace
	fields := strings.Fields(string(output))

	// Verify we have the expected number of lines
	assert.Len(t, fields, len(expectedPaths))

	// Verify all expected paths are present
	assert.ElementsMatch(t, expectedPaths, fields)
}

func TestDAGSortingSimpleDependencies(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	// Create test directory structure with dependencies:
	// unit2 -> unit1
	// unit3 -> unit2
	testDirs := []string{
		"unit1",
		"unit2",
		"unit3",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	// Create test files with dependencies
	testFiles := map[string]string{
		"unit1/terragrunt.hcl": "",
		"unit2/terragrunt.hcl": `
dependency "unit1" {
  config_path = "../unit1"
}`,
		"unit3/terragrunt.hcl": `
dependency "unit2" {
  config_path = "../unit2"
}`,
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	expectedPaths := []string{"unit1", "unit2", "unit3"}

	tgOpts := options.NewTerragruntOptions()
	tgOpts.WorkingDir = tmpDir

	l := logger.CreateLogger()
	l.Formatter().SetDisabledColors(true)

	// Create options
	opts := list.NewOptions(tgOpts)
	opts.Format = "text"
	opts.Mode = "dag"
	opts.Dependencies = true

	// Create a pipe to capture output
	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	// Close the write end of the pipe
	w.Close()

	// Read all output
	output, err := io.ReadAll(r)
	require.NoError(t, err)

	// Split output into fields and trim whitespace
	fields := strings.Fields(string(output))

	// Verify we have the expected number of lines
	assert.Len(t, fields, len(expectedPaths))

	// For DAG sorting, order matters - verify exact order
	assert.Equal(t, expectedPaths, fields)
}

func TestDAGSortingReversedDependencies(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	// Create test directory structure where unit3 depends on unit2,
	// which depends on unit1.
	testDirs := []string{
		"unit1",
		"unit2",
		"unit3",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	// Create test files with dependencies
	testFiles := map[string]string{
		"unit1/terragrunt.hcl": `
dependency "unit2" {
  config_path = "../unit2"
}`,
		"unit2/terragrunt.hcl": `
dependency "unit3" {
  config_path = "../unit3"
}`,
		"unit3/terragrunt.hcl": "",
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	expectedPaths := []string{"unit3", "unit2", "unit1"}

	tgOpts := options.NewTerragruntOptions()
	tgOpts.WorkingDir = tmpDir

	l := logger.CreateLogger()
	l.Formatter().SetDisabledColors(true)

	// Create options
	opts := list.NewOptions(tgOpts)
	opts.Format = "text"
	opts.Mode = "dag"
	opts.Dependencies = true

	// Create a pipe to capture output
	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	// Close the write end of the pipe
	w.Close()

	// Read all output
	output, err := io.ReadAll(r)
	require.NoError(t, err)

	// Split output into fields and trim whitespace
	fields := strings.Fields(string(output))

	// Verify we have the expected number of lines
	assert.Len(t, fields, len(expectedPaths))

	// For DAG sorting, order matters - verify exact order
	assert.Equal(t, expectedPaths, fields)

	// Helper to find index of a path
	findIndex := func(path string) int {
		for i, field := range fields {
			if field == path {
				return i
			}
		}

		return -1
	}

	// Verify dependency ordering
	unit1Index := findIndex("unit1")
	unit2Index := findIndex("unit2")
	unit3Index := findIndex("unit3")

	assert.Less(
		t,
		unit3Index,
		unit2Index,
		"unit3 (no deps) should come before unit2 (depends on unit3)",
	)
	assert.Less(t, unit2Index, unit1Index, "unit2 should come before unit1 (depends on unit2)")
}

func TestDAGSortingComplexDependencies(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	// Create test directory structure with complex dependencies:
	// A (no deps)
	// B (no deps)
	// C -> A
	// D -> A,B
	// E -> C
	// F -> C
	testDirs := []string{
		"A", "B", "C", "D", "E", "F",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	// Create test files with dependencies
	testFiles := map[string]string{
		"A/terragrunt.hcl": "",
		"B/terragrunt.hcl": "",
		"C/terragrunt.hcl": `
dependency "A" {
  config_path = "../A"
}`,
		"D/terragrunt.hcl": `
dependency "A" {
  config_path = "../A"
}
dependency "B" {
  config_path = "../B"
}`,
		"E/terragrunt.hcl": `
dependency "C" {
  config_path = "../C"
}`,
		"F/terragrunt.hcl": `
dependency "C" {
  config_path = "../C"
}`,
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	expectedPaths := []string{"A", "B", "C", "D", "E", "F"}

	tgOpts := options.NewTerragruntOptions()
	tgOpts.WorkingDir = tmpDir

	l := logger.CreateLogger()

	l.Formatter().SetDisabledColors(true)

	// Create options
	opts := list.NewOptions(tgOpts)
	opts.Format = "text"
	opts.Mode = "dag"
	opts.Dependencies = true

	// Create a pipe to capture output
	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	// Close the write end of the pipe
	w.Close()

	// Read all output
	output, err := io.ReadAll(r)
	require.NoError(t, err)

	// Split output into fields and trim whitespace
	fields := strings.Fields(string(output))

	// Verify we have the expected number of lines
	assert.Len(t, fields, len(expectedPaths))

	// For DAG sorting, order matters - verify exact order
	// and also verify relative ordering constraints
	assert.Equal(t, expectedPaths, fields)

	// Helper to find index of a path
	findIndex := func(path string) int {
		for i, line := range fields {
			if line == path {
				return i
			}
		}

		return -1
	}

	// Verify dependency ordering
	aIndex := findIndex("A")
	bIndex := findIndex("B")
	cIndex := findIndex("C")
	dIndex := findIndex("D")
	eIndex := findIndex("E")
	fIndex := findIndex("F")

	// Level 0 items should be before their dependents
	assert.Less(t, aIndex, cIndex, "A should come before C")
	assert.Less(t, aIndex, dIndex, "A should come before D")
	assert.Less(t, bIndex, dIndex, "B should come before D")

	// Level 1 items should be before their dependents
	assert.Less(t, cIndex, eIndex, "C should come before E")
	assert.Less(t, cIndex, fIndex, "C should come before F")
}

func TestColorizer(t *testing.T) {
	t.Parallel()

	colorizer := dag.NewColorizer(true)

	tests := []struct {
		name   string
		config *dag.ListedComponent
		// We can't test exact ANSI codes as they might vary by environment,
		// so we'll test that different types result in different outputs
		shouldBeDifferent []component.Kind
	}{
		{
			name: "unit config",
			config: &dag.ListedComponent{
				Type: component.UnitKind,
				Path: "path/to/unit",
			},
			shouldBeDifferent: []component.Kind{component.StackKind},
		},
		{
			name: "stack config",
			config: &dag.ListedComponent{
				Type: component.StackKind,
				Path: "path/to/stack",
			},
			shouldBeDifferent: []component.Kind{component.UnitKind},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := colorizer.Colorize(tt.config)
			assert.NotEmpty(t, result)

			// Test that different types produce different colorized outputs
			for _, diffType := range tt.shouldBeDifferent {
				diffConfig := &dag.ListedComponent{
					Type: diffType,
					Path: tt.config.Path,
				}
				diffResult := colorizer.Colorize(diffConfig)
				assert.NotEqual(t, result, diffResult)
			}
		})
	}
}

func TestDotFormat(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	testDirs := []string{
		"unit1",
		"unit2",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	testFiles := map[string]string{
		"unit1/terragrunt.hcl": "",
		"unit2/terragrunt.hcl": `
dependency "unit1" {
  config_path = "../unit1"
}
`,
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	l := logger.CreateLogger()
	tgOptions, err := options.NewTerragruntOptionsForTest(tmpDir)
	require.NoError(t, err)

	opts := list.NewOptions(tgOptions)
	opts.Format = list.FormatDot
	opts.Mode = list.ModeDAG
	opts.Dependencies = true

	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	w.Close()

	output, err := io.ReadAll(r)
	require.NoError(t, err)

	outputStr := filepath.ToSlash(string(output))

	assert.Equal(
		t,
		`digraph {
	"001/unit1" ;
	"001/unit2" ;
	"001/unit2" -> "001/unit1";
}
`,
		outputStr,
	)
}

func TestDotFormatWithoutDependencies(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	testDirs := []string{
		"unit1",
		"unit2",
		"unit3",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	testFiles := map[string]string{
		"unit1/terragrunt.hcl": "",
		"unit2/terragrunt.hcl": "",
		"unit3/terragrunt.hcl": "",
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	l := logger.CreateLogger()
	tgOptions, err := options.NewTerragruntOptionsForTest(tmpDir)
	require.NoError(t, err)

	opts := list.NewOptions(tgOptions)
	opts.Format = list.FormatDot
	opts.Dependencies = false

	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	w.Close()

	output, err := io.ReadAll(r)
	require.NoError(t, err)

	outputStr := filepath.ToSlash(string(output))

	assert.Equal(
		t,
		`digraph {
	"001/unit1" ;
	"001/unit2" ;
	"001/unit3" ;
}
`,
		outputStr,
	)
}

func TestDotFormatWithComplexDependencies(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	testDirs := []string{
		"unit1",
		"unit2",
		"unit3",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	testFiles := map[string]string{
		"unit1/terragrunt.hcl": "",
		"unit2/terragrunt.hcl": `
dependency "unit1" {
  config_path = "../unit1"
}
`,
		"unit3/terragrunt.hcl": `
dependency "unit1" {
  config_path = "../unit1"
}

dependency "unit2" {
  config_path = "../unit2"
}
`,
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	l := logger.CreateLogger()
	tgOptions, err := options.NewTerragruntOptionsForTest(tmpDir)
	require.NoError(t, err)

	opts := list.NewOptions(tgOptions)
	opts.Format = list.FormatDot
	opts.Mode = list.ModeDAG
	opts.Dependencies = true

	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	w.Close()

	output, err := io.ReadAll(r)
	require.NoError(t, err)

	outputStr := filepath.ToSlash(string(output))

	assert.Equal(
		t,
		`digraph {
	"001/unit1" ;
	"001/unit2" ;
	"001/unit2" -> "001/unit1";
	"001/unit3" ;
	"001/unit3" -> "001/unit1";
	"001/unit3" -> "001/unit2";
}
`,
		outputStr,
	)
}

func TestDotFormatWithExcludedComponents(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	testDirs := []string{
		"unit1",
		"unit2",
		"unit3",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	testFiles := map[string]string{
		"unit1/terragrunt.hcl": "",
		"unit2/terragrunt.hcl": `
dependency "unit1" {
  config_path = "../unit1"
}

exclude {
  if      = true
  actions = ["apply"]
}
`,
		"unit3/terragrunt.hcl": `
dependency "unit2" {
  config_path = "../unit2"
}
`,
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	l := logger.CreateLogger()
	tgOptions, err := options.NewTerragruntOptionsForTest(tmpDir)
	require.NoError(t, err)

	opts := list.NewOptions(tgOptions)
	opts.Format = list.FormatDot
	opts.Mode = list.ModeDAG
	opts.Dependencies = true
	opts.QueueConstructAs = "apply"

	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	w.Close()

	output, err := io.ReadAll(r)
	require.NoError(t, err)

	outputStr := filepath.ToSlash(string(output))

	assert.Equal(
		t,
		`digraph {
	"001/unit1" ;
	"001/unit2" [color=red];
	"001/unit2" -> "001/unit1";
	"001/unit3" ;
	"001/unit3" -> "001/unit2";
}
`,
		outputStr,
	)
}

func TestDotFormatWithExcludedDependency(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	testDirs := []string{
		"unit1",
		"unit2",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	testFiles := map[string]string{
		"unit1/terragrunt.hcl": `
exclude {
  if      = true
  actions = ["plan"]
}
`,
		"unit2/terragrunt.hcl": `
dependency "unit1" {
  config_path = "../unit1"
}
`,
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	l := logger.CreateLogger()
	tgOptions, err := options.NewTerragruntOptionsForTest(tmpDir)
	require.NoError(t, err)

	opts := list.NewOptions(tgOptions)
	opts.Format = list.FormatDot
	opts.Mode = list.ModeDAG
	opts.Dependencies = true
	opts.QueueConstructAs = "plan"

	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	w.Close()

	output, err := io.ReadAll(r)
	require.NoError(t, err)

	outputStr := filepath.ToSlash(string(output))

	assert.Equal(
		t,
		`digraph {
	"001/unit1" [color=red];
	"001/unit2" ;
	"001/unit2" -> "001/unit1";
}
`,
		outputStr,
	)
}

func TestTextFormatExcludesExcludedComponents(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	testDirs := []string{
		"unit1",
		"unit2",
		"unit3",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	testFiles := map[string]string{
		"unit1/terragrunt.hcl": "",
		"unit2/terragrunt.hcl": `
exclude {
  if      = true
  actions = ["destroy"]
}
`,
		"unit3/terragrunt.hcl": "",
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	l := logger.CreateLogger()
	l.Formatter().SetDisabledColors(true)

	tgOptions, err := options.NewTerragruntOptionsForTest(tmpDir)
	require.NoError(t, err)

	opts := list.NewOptions(tgOptions)
	opts.Format = list.FormatText
	opts.QueueConstructAs = "destroy"

	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	w.Close()

	output, err := io.ReadAll(r)
	require.NoError(t, err)

	outputStr := filepath.ToSlash(string(output))

	expectedPaths := []string{"001/unit1", "001/unit3"}

	fields := strings.Fields(outputStr)

	assert.Len(t, fields, len(expectedPaths))
	assert.ElementsMatch(t, expectedPaths, fields)
}

func TestDotFormatWithMultipleExcludedComponents(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	testDirs := []string{
		"unit1",
		"unit2",
		"unit3",
		"unit4",
	}

	for _, dir := range testDirs {
		err := os.MkdirAll(filepath.Join(tmpDir, dir), 0755)
		require.NoError(t, err)
	}

	testFiles := map[string]string{
		"unit1/terragrunt.hcl": `
exclude {
  if      = true
  actions = ["all"]
}
`,
		"unit2/terragrunt.hcl": `
dependency "unit1" {
  config_path = "../unit1"
}
`,
		"unit3/terragrunt.hcl": `
dependency "unit2" {
  config_path = "../unit2"
}

exclude {
  if      = true
  actions = ["all"]
}
`,
		"unit4/terragrunt.hcl": `
dependency "unit3" {
  config_path = "../unit3"
}
`,
	}

	for path, content := range testFiles {
		err := os.WriteFile(filepath.Join(tmpDir, path), []byte(content), 0644)
		require.NoError(t, err)
	}

	l := logger.CreateLogger()
	tgOptions, err := options.NewTerragruntOptionsForTest(tmpDir)
	require.NoError(t, err)

	opts := list.NewOptions(tgOptions)
	opts.Format = list.FormatDot
	opts.Mode = list.ModeDAG
	opts.Dependencies = true
	opts.QueueConstructAs = "apply"

	r, w, err := os.Pipe()
	require.NoError(t, err)

	err = list.Run(config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv().WithWriter(w), new(config.Store), opts)
	require.NoError(t, err)

	w.Close()

	output, err := io.ReadAll(r)
	require.NoError(t, err)

	outputStr := filepath.ToSlash(string(output))

	assert.Equal(
		t,
		`digraph {
	"001/unit1" [color=red];
	"001/unit2" ;
	"001/unit2" -> "001/unit1";
	"001/unit3" [color=red];
	"001/unit3" -> "001/unit2";
	"001/unit4" ;
	"001/unit4" -> "001/unit3";
}
`,
		outputStr,
	)
}

// TestLongFormat pins the column layout of the long format, dependency padding included.
func TestLongFormat(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		wantOutput   string
		dependencies bool
	}{
		{
			name:       "without dependencies",
			wantOutput: "Type  Path\nunit  alpha\nunit  zulu\n",
		},
		{
			name:         "with dependencies",
			dependencies: true,
			wantOutput:   "Type  Path   Dependencies\nunit  alpha  zulu\nunit  zulu\n",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := "/list-long"
			fsys := venvtest.NewFS(t, root, map[string]string{
				"alpha/terragrunt.hcl": `
dependency "zulu" {
  config_path = "../zulu"
}
`,
				"zulu/terragrunt.hcl": "",
			})

			tgOpts := options.NewTerragruntOptions()
			tgOpts.WorkingDir = root
			tgOpts.RootWorkingDir = root

			opts := list.NewOptions(tgOpts)
			opts.Format = list.FormatLong
			opts.Dependencies = tc.dependencies

			var buf strings.Builder

			v := venv.MemVenv().WithFS(fsys).WithWriter(&buf)

			require.NoError(t, list.Run(config.WithCaches(t.Context()), newTestLogger(t), v, new(config.Store), opts))
			assert.Equal(t, tc.wantOutput, buf.String())
		})
	}
}

// TestTreeFormat pins how each mode shapes the tree: by path segment, or by dependency.
func TestTreeFormat(t *testing.T) {
	t.Parallel()

	nestedZulu := filepath.Join("nested", "zulu")

	testCases := []struct {
		name         string
		mode         string
		wantLabels   []string
		dependencies bool
	}{
		{
			name:       "normal mode nests by path segment",
			mode:       list.ModeNormal,
			wantLabels: []string{".", "alpha", "nested", "zulu"},
		},
		{
			name:         "dag mode nests by dependency",
			mode:         list.ModeDAG,
			dependencies: true,
			wantLabels:   []string{".", ".", nestedZulu, "alpha"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := "/list-tree"
			fsys := venvtest.NewFS(t, root, map[string]string{
				// The unit at the root of the walk has path ".", which the segment tree cannot hang.
				"terragrunt.hcl": "",
				"alpha/terragrunt.hcl": `
dependency "zulu" {
  config_path = "../nested/zulu"
}
`,
				"nested/zulu/terragrunt.hcl": "",
			})

			tgOpts := options.NewTerragruntOptions()
			tgOpts.WorkingDir = root
			tgOpts.RootWorkingDir = root

			opts := list.NewOptions(tgOpts)
			opts.Format = list.FormatTree
			opts.Mode = tc.mode
			opts.Dependencies = tc.dependencies

			var buf strings.Builder

			v := venv.MemVenv().WithFS(fsys).WithWriter(&buf)

			require.NoError(t, list.Run(config.WithCaches(t.Context()), newTestLogger(t), v, new(config.Store), opts))
			assert.Equal(t, tc.wantLabels, treeLabels(buf.String()))
		})
	}
}

// TestTreeFormatNestsEveryUnitInQueueConstructAsOrder pins that a DAG tree built
// as if a command was run lists every unit, nesting each below its dependencies
// for an apply and below its dependents for a destroy.
func TestTreeFormatNestsEveryUnitInQueueConstructAsOrder(t *testing.T) {
	t.Parallel()

	const (
		dependsOnVPC = `
dependency "vpc" {
  config_path = "../vpc"
}
`
		dependsOnDB = `
dependency "db" {
  config_path = "../db"
}
`
	)

	chain := map[string]string{
		"vpc/terragrunt.hcl":        "",
		"standalone/terragrunt.hcl": "",
		"db/terragrunt.hcl":         dependsOnVPC,
		"app/terragrunt.hcl":        dependsOnDB,
	}

	chainDestroyTree := `.
├── standalone
╰── app
    ╰── db
        ╰── vpc
`

	testCases := []struct {
		files            map[string]string
		name             string
		queueConstructAs string
		wantTree         string
	}{
		{
			name:             "apply nests dependents below dependencies",
			files:            chain,
			queueConstructAs: "apply",
			wantTree: `.
├── standalone
╰── vpc
    ╰── db
        ╰── app
`,
		},
		{
			name:             "destroy nests dependencies below dependents",
			files:            chain,
			queueConstructAs: "destroy",
			wantTree:         chainDestroyTree,
		},
		{
			name:             "plan with the destroy flag nests dependencies below dependents",
			files:            chain,
			queueConstructAs: "plan -destroy",
			wantTree:         chainDestroyTree,
		},
		{
			name: "destroy repeats a shared dependency below each dependent",
			files: map[string]string{
				"vpc/terragrunt.hcl":   "",
				"db/terragrunt.hcl":    dependsOnVPC,
				"cache/terragrunt.hcl": dependsOnVPC,
				"app/terragrunt.hcl": dependsOnDB + `
dependency "cache" {
  config_path = "../cache"
}
`,
			},
			queueConstructAs: "destroy",
			wantTree: `.
╰── app
    ├── cache
    │   ╰── vpc
    ╰── db
        ╰── vpc
`,
		},
		{
			name: "destroy keeps the units on both sides of an excluded unit",
			files: map[string]string{
				"vpc/terragrunt.hcl": "",
				"db/terragrunt.hcl": dependsOnVPC + `
exclude {
  if      = true
  actions = ["destroy"]
}
`,
				"app/terragrunt.hcl": dependsOnDB,
			},
			queueConstructAs: "destroy",
			wantTree: `.
├── app
╰── vpc
`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := "/list-tree-as"
			fsys := venvtest.NewFS(t, root, tc.files)

			tgOpts := options.NewTerragruntOptions()
			tgOpts.WorkingDir = root
			tgOpts.RootWorkingDir = root

			opts := list.NewOptions(tgOpts)
			opts.Format = list.FormatTree
			opts.Mode = list.ModeDAG
			opts.QueueConstructAs = tc.queueConstructAs

			var buf strings.Builder

			v := venv.MemVenv().WithFS(fsys).WithWriter(&buf)

			require.NoError(t, list.Run(config.WithCaches(t.Context()), newTestLogger(t), v, new(config.Store), opts))
			assert.Equal(t, tc.wantTree, buf.String())
		})
	}
}

// TestTextFormatGivesAWidePathItsOwnLine pins that an over-wide path still gets a column.
func TestTextFormatGivesAWidePathItsOwnLine(t *testing.T) {
	t.Parallel()

	root := "/list-wide"
	fsys := venvtest.NewFS(t, root, map[string]string{
		filepath.Join(widePathPrefix, "one", "terragrunt.hcl"): "",
		filepath.Join(widePathPrefix, "two", "terragrunt.hcl"): "",
	})

	tgOpts := options.NewTerragruntOptions()
	tgOpts.WorkingDir = root
	tgOpts.RootWorkingDir = root

	opts := list.NewOptions(tgOpts)
	opts.Format = list.FormatText

	var buf strings.Builder

	v := venv.MemVenv().WithFS(fsys).WithWriter(&buf)

	require.NoError(t, list.Run(config.WithCaches(t.Context()), newTestLogger(t), v, new(config.Store), opts))

	wantPaths := []string{
		filepath.Join(widePathPrefix, "one"),
		filepath.Join(widePathPrefix, "two"),
	}

	assert.Equal(t, wantPaths, strings.Fields(buf.String()))
	assert.Len(t, strings.Split(strings.TrimRight(buf.String(), "\n"), "\n"), len(wantPaths))
}

// TestRunRejectsUnsupportedOptions pins that Run refuses an option it cannot honor.
func TestRunRejectsUnsupportedOptions(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		format           string
		mode             string
		queueConstructAs string
	}{
		{name: "unsupported format", format: "yaml", mode: list.ModeNormal},
		{name: "unsupported mode", format: list.FormatText, mode: "topological"},
		{
			name:             "unparsable queue construct as",
			format:           list.FormatText,
			mode:             list.ModeNormal,
			queueConstructAs: `"plan`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := "/list-invalid"
			fsys := venvtest.NewFS(t, root, map[string]string{"unit1/terragrunt.hcl": ""})

			tgOpts := options.NewTerragruntOptions()
			tgOpts.WorkingDir = root
			tgOpts.RootWorkingDir = root

			opts := list.NewOptions(tgOpts)
			opts.Format = tc.format
			opts.Mode = tc.mode
			opts.QueueConstructAs = tc.queueConstructAs

			var buf strings.Builder

			v := venv.MemVenv().WithFS(fsys).WithWriter(&buf)

			require.Error(t, list.Run(config.WithCaches(t.Context()), newTestLogger(t), v, new(config.Store), opts))
			assert.Empty(t, buf.String())
		})
	}
}

// TestRunFailsWhenTheWriterFails pins that a failed write is reported rather than swallowed.
func TestRunFailsWhenTheWriterFails(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		format string
	}{
		{name: "text", format: list.FormatText},
		{name: "tree", format: list.FormatTree},
		{name: "long", format: list.FormatLong},
		{name: "dot", format: list.FormatDot},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := "/list-writer"
			fsys := venvtest.NewFS(t, root, map[string]string{"unit1/terragrunt.hcl": ""})

			tgOpts := options.NewTerragruntOptions()
			tgOpts.WorkingDir = root
			tgOpts.RootWorkingDir = root

			opts := list.NewOptions(tgOpts)
			opts.Format = tc.format

			v := venv.MemVenv().WithFS(fsys).WithWriter(failingWriter{})
			require.ErrorIs(
				t,
				list.Run(config.WithCaches(t.Context()), newTestLogger(t), v, new(config.Store), opts),
				errWriteFailed,
			)
		})
	}
}

// TestRunDiscoveryProgress checks that unit discovery is drawn with a reporter and prints the same units without one.
func TestRunDiscoveryProgress(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		reported bool
	}{
		{name: "reporter on the context", reported: true},
		{name: "plain context"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := "/list-progress"
			fsys := venvtest.NewFS(t, root, map[string]string{
				"alpha/terragrunt.hcl": "",
				"zulu/terragrunt.hcl":  "",
			})

			tgOpts := options.NewTerragruntOptions()
			tgOpts.WorkingDir = root
			tgOpts.RootWorkingDir = root

			opts := list.NewOptions(tgOpts)
			opts.Format = list.FormatLong

			l := newTestLogger(t)
			term := new(bytes.Buffer)

			ctx := t.Context()
			if tc.reported {
				ctx = spinner.ContextWithReporter(ctx, drawingReporter(term))
			}

			var buf strings.Builder

			v := venv.MemVenv().WithFS(fsys).WithWriter(&buf)
			require.NoError(t, list.Run(ctx, l, v, new(config.Store), opts))

			assert.Equal(
				t,
				"Type  Path\nunit  alpha\nunit  zulu\n",
				buf.String(),
				"stdout is the same with and without a reporter",
			)

			if tc.reported {
				assert.NotEmpty(t, term.String())
			}
		})
	}
}

// widePathPrefix is longer than any terminal the tabular renderer assumes.
const widePathPrefix = "a-directory-with-a-deliberately-long-name/" +
	"a-directory-with-a-deliberately-long-name/" +
	"a-directory-with-a-deliberately-long-name"

// errWriteFailed is what failingWriter returns, so a rejected write is told apart.
var errWriteFailed = errors.New("write failed")

// failingWriter rejects every write with errWriteFailed.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errWriteFailed
}

// newTestLogger returns a logger with colors off, so output is comparable byte for byte.
func newTestLogger(t *testing.T) log.Logger {
	t.Helper()

	l := logger.CreateLogger()
	l.Formatter().SetDisabledColors(true)

	return l
}

// treeLabels returns the label of every rendered tree line, dropping the box-drawing prefix.
func treeLabels(output string) []string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	labels := make([]string, 0, len(lines))

	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		labels = append(labels, fields[len(fields)-1])
	}

	return labels
}

// TestRunQueueConstructAsKeepsUnitsWhoseExcludeIfIsFalse pins that an exclude
// block only drops a unit from the output when its `if` is true.
func TestRunQueueConstructAsKeepsUnitsWhoseExcludeIfIsFalse(t *testing.T) {
	t.Parallel()

	root := "/list-exclude-if"
	fsys := venvtest.NewFS(t, root, map[string]string{
		"dropped/terragrunt.hcl": `
exclude {
  if      = true
  actions = ["plan", "apply", "destroy"]
}
`,
		"kept/terragrunt.hcl": `
exclude {
  if      = false
  actions = ["plan", "apply", "destroy"]
}
`,
		"plain/terragrunt.hcl": "",
	})

	tgOpts := options.NewTerragruntOptions()
	tgOpts.WorkingDir = root
	tgOpts.RootWorkingDir = root

	opts := list.NewOptions(tgOpts)
	opts.Format = list.FormatText
	opts.QueueConstructAs = "apply"

	var buf strings.Builder

	v := venv.MemVenv().WithFS(fsys).WithWriter(&buf)
	require.NoError(t, list.Run(config.WithCaches(t.Context()), newTestLogger(t), v, new(config.Store), opts))

	assert.Equal(t, []string{"kept", "plain"}, strings.Fields(buf.String()))
}

// TestDotFormatOnlyColorsDependenciesWhoseExcludeIfIsTrue pins that a dependency
// with a false `if` in its exclude block is drawn as a plain node.
func TestDotFormatOnlyColorsDependenciesWhoseExcludeIfIsTrue(t *testing.T) {
	t.Parallel()

	root := "/list-exclude-if-dot"
	fsys := venvtest.NewFS(t, root, map[string]string{
		"app/terragrunt.hcl": `
dependency "dropped" {
  config_path = "../dropped"
}

dependency "kept" {
  config_path = "../kept"
}
`,
		"dropped/terragrunt.hcl": `
exclude {
  if      = true
  actions = ["apply"]
}
`,
		"kept/terragrunt.hcl": `
exclude {
  if      = false
  actions = ["apply"]
}
`,
	})

	tgOpts := options.NewTerragruntOptions()
	tgOpts.WorkingDir = root
	tgOpts.RootWorkingDir = root

	opts := list.NewOptions(tgOpts)
	opts.Format = list.FormatDot
	opts.Mode = list.ModeDAG
	opts.Dependencies = true
	opts.QueueConstructAs = "apply"

	var buf strings.Builder

	v := venv.MemVenv().WithFS(fsys).WithWriter(&buf)
	require.NoError(t, list.Run(config.WithCaches(t.Context()), newTestLogger(t), v, new(config.Store), opts))

	assert.Equal(
		t,
		`digraph {
	"app" ;
	"app" -> "dropped";
	"app" -> "kept";
	"dropped" [color=red];
	"kept" ;
}
`,
		buf.String(),
	)
}

// drawingReporter returns a reporter that draws its progress line on term from the start.
func drawingReporter(term io.Writer) *spinner.Reporter {
	v := venv.MemVenv().WithErrWriter(term).WithEnv(map[string]string{"TERM": "xterm"}).WithGOOS("linux")
	v.Terminal.StderrIsTTY = func() bool { return true }
	v.Terminal.StderrHandlesEscapes = func() bool { return true }
	v.Terminal.ErrWidth = func() int { return 120 }

	return spinner.New(v, spinner.Options{LogsForHumans: true})
}
