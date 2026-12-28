package test_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/report"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testFixtureReportPath = "fixtures/report"
)

// TestTerragruntReportDisableSummary pins that --summary-disable drops the run summary, pass or fail.
func TestTerragruntReportDisableSummary(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		flag        string
		planExit    int
		wantSummary bool
	}{
		{name: "summary printed after a passing run", wantSummary: true},
		{name: "summary printed after a failing run", planExit: 1, wantSummary: true},
		{name: "summary disabled after a passing run", flag: " --summary-disable"},
		{name: "summary disabled after a failing run", flag: " --summary-disable", planExit: 1},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := venvtest.Root("/repo")
			stub := &reportStub{root: root, planExit: tc.planExit}

			v := venv.MemVenv().
				WithFS(venvtest.NewFS(t, root, map[string]string{
					filepath.Join("unit", "terragrunt.hcl"): "",
					filepath.Join("unit", "main.tf"):        "",
				})).
				WithExec(vexec.NewMemExec(stub.handler(), vexec.WithLookPath(reportStubLookPath)))

			stdout, _, err := helpers.RunTerragruntCommandWithOutputWithVenv(
				t,
				v,
				"terragrunt run --all plan --non-interactive --working-dir "+root+tc.flag,
			)

			switch tc.planExit {
			case 0:
				require.NoError(t, err)
			default:
				require.Error(t, err, "a failing plan must fail the run")
			}

			assert.Empty(t, stub.unexpectedCommands(), "the run must only spawn the commands the stub models")
			assert.Equal(t, int32(1), stub.planRuns.Load(), "the unit's plan must have run for the summary to describe it")

			if tc.wantSummary {
				assert.Contains(t, stdout, "Run Summary", "a run --all prints the summary unless told not to")

				return
			}

			assert.NotContains(t, stdout, "Run Summary", "--summary-disable must drop the summary")
		})
	}
}

// TestTerragruntReportFileWithUnknownExtensionWritesCSV pins that a --report-file extension other than .csv or
// .json writes a CSV report.
func TestTerragruntReportFileWithUnknownExtensionWritesCSV(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		reportFile string
	}{
		{name: "txt extension", reportFile: "report.txt"},
		{name: "xml extension", reportFile: "out.xml"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := venvtest.Root("/repo")
			stub := &reportStub{root: root}
			fsys := venvtest.NewFS(t, root, map[string]string{
				filepath.Join("unit", "terragrunt.hcl"): "",
				filepath.Join("unit", "main.tf"):        "",
			})

			v := venv.MemVenv().
				WithFS(fsys).
				WithExec(vexec.NewMemExec(stub.handler(), vexec.WithLookPath(reportStubLookPath)))

			_, _, err := helpers.RunTerragruntCommandWithOutputWithVenv(
				t,
				v,
				"terragrunt run --all plan --non-interactive --working-dir "+root+" --report-file "+tc.reportFile,
			)
			require.NoError(t, err)
			assert.Empty(t, stub.unexpectedCommands(), "the run must only spawn the commands the stub models")

			content, err := vfs.ReadFile(fsys, filepath.Join(root, tc.reportFile))
			require.NoError(t, err)

			runs, err := report.ParseCSVRuns(content)
			require.NoError(t, err)
			require.Len(t, runs, 1)
			assert.Equal(t, "unit", runs[0].Name)
			assert.Equal(t, string(report.ResultSucceeded), runs[0].Result)
		})
	}
}

// lineType represents the type of line we're processing
type lineType int

const (
	categoryHeaderLine lineType = iota
	unitLine
	otherLine
)

// getLineType determines what type of line we're dealing with
func getLineType(line string, inCategory bool) lineType {
	trimmed := strings.TrimSpace(line)

	// Check if this is a category header line (ends with a count in parentheses)
	if strings.Contains(line, "(") && strings.Contains(line, ")") &&
		(strings.Contains(line, "Succeeded") || strings.Contains(line, "Failed") ||
			strings.Contains(line, "Early Exits") || strings.Contains(line, "Excluded")) {
		return categoryHeaderLine
	}

	// Check if this is a unit line within a category
	if inCategory && strings.HasPrefix(line, "      ") && trimmed != "" {
		return unitLine
	}

	return otherLine
}

// sortLinesWithinCategories sorts the unit lines within each category alphabetically
// to make the test deterministic regardless of actual execution timing
func sortLinesWithinCategories(input string) string {
	lines := strings.Split(input, "\n")

	var (
		result               []string
		currentCategoryLines []string
	)

	inCategory := false

	for _, line := range lines {
		switch getLineType(line, inCategory) {
		case categoryHeaderLine:
			// If we were in a category, sort and add those lines first
			if inCategory && len(currentCategoryLines) > 0 {
				sort.Strings(currentCategoryLines)
				result = append(result, currentCategoryLines...)
				currentCategoryLines = nil
			}
			// Add the category header
			result = append(result, line)
			inCategory = true
		case unitLine:
			// This is a unit line within a category
			currentCategoryLines = append(currentCategoryLines, line)
		case otherLine:
			// If we were in a category, sort and add those lines first
			if inCategory && len(currentCategoryLines) > 0 {
				sort.Strings(currentCategoryLines)
				result = append(result, currentCategoryLines...)
				currentCategoryLines = nil
				inCategory = false
			}
			// Add non-category lines as-is
			result = append(result, line)
		}
	}

	// Handle any remaining category lines
	if inCategory && len(currentCategoryLines) > 0 {
		sort.Strings(currentCategoryLines)
		result = append(result, currentCategoryLines...)
	}

	return strings.Join(result, "\n")
}

// createReportTestUnit creates a unit directory with terragrunt.hcl and main.tf files.
func createReportTestUnit(t *testing.T, dir, comment string) {
	t.Helper()

	err := os.MkdirAll(dir, 0755)
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(dir, "terragrunt.hcl"), []byte(comment), 0644)
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(dir, "main.tf"), []byte(`# Minimal terraform config`), 0644)
	require.NoError(t, err)
}

// reportStub stands in for OpenTofu and git, counts plan runs, and records every command it does not model.
type reportStub struct {
	root       string
	unexpected []string
	mu         sync.Mutex
	planExit   int
	planRuns   atomic.Int32
}

// handler answers the modeled commands and fails any other one, so a new subprocess shows up in the test.
func (s *reportStub) handler() vexec.Handler {
	return func(_ context.Context, inv vexec.Invocation) vexec.Result {
		name := filepath.Base(inv.Name)
		isTofu := name == "tofu" || name == "terraform"

		switch {
		case isTofu && slices.ContainsFunc(inv.Args, isReportVersionArg):
			return vexec.Result{Stdout: []byte("OpenTofu v1.10.0\non linux_amd64\n")}
		case isTofu && slices.Contains(inv.Args, tf.CommandNameInit):
			return vexec.Result{}
		case isTofu && slices.Contains(inv.Args, tf.CommandNamePlan):
			s.planRuns.Add(1)

			return vexec.Result{ExitCode: s.planExit}
		case name == "git" && slices.Contains(inv.Args, "--show-toplevel"):
			return vexec.Result{Stdout: []byte(s.root + "\n")}
		}

		command := name + " " + strings.Join(inv.Args, " ")

		s.mu.Lock()
		s.unexpected = append(s.unexpected, command)
		s.mu.Unlock()

		return vexec.Result{ExitCode: 1, Stderr: []byte("unexpected subprocess: " + command + "\n")}
	}
}

// unexpectedCommands returns every command the stub refused, in call order.
func (s *reportStub) unexpectedCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.unexpected)
}

func reportStubLookPath(file string) (string, error) {
	return "/usr/bin/" + file, nil
}

func isReportVersionArg(arg string) bool {
	return arg == tf.FlagNameVersion || arg == tf.CommandNameVersion
}
