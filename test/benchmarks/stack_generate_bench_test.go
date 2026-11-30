package test_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/test/benchmarks/fixture"
	"github.com/gruntwork-io/terragrunt/test/benchmarks/helpers"
	"github.com/stretchr/testify/require"
)

// BenchmarkStackGenerate runs `terragrunt stack generate` in process and against faketofu, over a stack whose unit
// blocks all generate one catalog unit and set its values. Each sub-benchmark is named <values>/units=<count>, where
// <values> is one of:
//
//   - values=unchecked: the values-block experiment is off, so nothing checks the values.
//   - values=undeclared: the experiment is on and the unit has no values block, so the check parses the generated
//     config and only looks for values read inside try().
//   - values=declared: the experiment is on and the unit declares its values, so the check resolves every value the
//     stack sets against the declarations.
func BenchmarkStackGenerate(b *testing.B) {
	helpers.UseFakeTofu(b)

	experiment := []string{"--experiment", "values-block"}

	cases := []struct {
		name  string
		flags []string
		block fixture.ValuesBlock
	}{
		{name: "values=unchecked", block: fixture.WithoutValuesBlock},
		{name: "values=undeclared", block: fixture.WithoutValuesBlock, flags: experiment},
		{name: "values=declared", block: fixture.WithValuesBlock, flags: experiment},
	}

	for _, units := range []int{10, 100, 1000} {
		for _, tc := range cases {
			b.Run(fmt.Sprintf("%s/units=%d", tc.name, units), func(b *testing.B) {
				dir := b.TempDir()
				require.NoError(b, fixture.WriteStack(dir, tc.block, units))

				args := append([]string{"terragrunt", "stack", "generate"}, tc.flags...)
				args = append(args, "--working-dir", filepath.Join(dir, fixture.LiveDir))

				// Every timed run then writes over the output of an earlier one, as a repeated stack generate does.
				helpers.RunTerragruntCommand(b, args...)

				b.ReportAllocs()

				for b.Loop() {
					helpers.RunTerragruntCommand(b, args...)
				}
			})
		}
	}
}
