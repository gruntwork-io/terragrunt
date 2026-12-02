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
//   - values=undeclared: the unit has no values block, so the check parses the generated config and only looks for
//     values read inside try().
//   - values=declared: the unit declares its values, so the check resolves every value the stack sets against the
//     declarations.
func BenchmarkStackGenerate(b *testing.B) {
	helpers.UseFakeTofu(b)

	cases := []struct {
		name  string
		block fixture.ValuesBlock
	}{
		{name: "values=undeclared", block: fixture.WithoutValuesBlock},
		{name: "values=declared", block: fixture.WithValuesBlock},
	}

	for _, units := range []int{10, 100, 1000} {
		for _, tc := range cases {
			b.Run(fmt.Sprintf("%s/units=%d", tc.name, units), func(b *testing.B) {
				dir := b.TempDir()
				require.NoError(b, fixture.WriteStack(dir, tc.block, units))

				args := []string{"terragrunt", "stack", "generate", "--working-dir", filepath.Join(dir, fixture.LiveDir)}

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
