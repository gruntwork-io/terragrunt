package config_test

import (
	"testing"

	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindGenerateReads(t *testing.T) {
	t.Parallel()

	type read struct {
		function string
		expr     string
		line     int
	}

	testCases := []struct {
		name     string
		filename string
		content  string
		want     []read
	}{
		{
			name:     "no generate",
			filename: "terragrunt.hcl",
			content: `
locals {
  marked = mark_as_read("read-by-tofu.txt")
}

inputs = {
  marked = mark_as_read("read-by-tofu.txt")
}
`,
		},
		{
			name:     "file reads without marks",
			filename: "terragrunt.hcl",
			content: `
generate "provider" {
  path      = "provider.tf"
  if_exists = "overwrite"
  contents  = file("provider.tf")
}

generate "backend" {
  path      = "backend.tf"
  if_exists = "overwrite"
  contents  = templatefile("backend.tf.tftpl", { config = read_terragrunt_config("backend.hcl") })
}
`,
		},
		{
			name:     "marks in blocks and the attribute",
			filename: "terragrunt.hcl",
			content: `
generate = {
  versions = {
    path      = "versions.tf"
    if_exists = "overwrite"
    contents  = join("\n", [for f in mark_glob_as_read("versions/*.tf") : file(f)])
  }
}

generate "provider" {
  path      = "provider.tf"
  if_exists = "overwrite"
  contents  = file(mark_as_read("provider.tf"))
}

generate "backend" {
  path      = mark_as_read("backend.tf")
  if_exists = "overwrite"
  contents  = ""
}
`,
			want: []read{
				{function: "mark_glob_as_read", expr: `mark_glob_as_read("versions/*.tf")`, line: 6},
				{function: "mark_as_read", expr: `mark_as_read("provider.tf")`, line: 13},
				{function: "mark_as_read", expr: `mark_as_read("backend.tf")`, line: 17},
			},
		},
		{
			name:     "file named by a dependency output",
			filename: "terragrunt.hcl",
			content: `
generate "provider" {
  path      = "provider.tf"
  if_exists = "overwrite"
  contents  = file(mark_as_read(dependency.vpc.outputs.provider_file))
}
`,
		},
		{
			name:     "json config",
			filename: "terragrunt.hcl.json",
			content: `{"generate": {"provider": {"path": "provider.tf", "if_exists": "overwrite", ` +
				`"contents": "${mark_as_read(\"provider.tf\")}"}}}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			file, err := hclparse.NewParser().ParseFromString(tc.content, tc.filename)
			require.NoError(t, err)

			reads, diags := config.FindGenerateReads(file.Body)
			require.False(t, diags.HasErrors(), diags.Error())

			got := make([]read, 0, len(reads))
			for _, r := range reads {
				assert.Equal(t, tc.filename, r.Range.Filename)

				got = append(got, read{
					function: r.Function,
					expr:     string(r.Range.SliceBytes(file.Bytes)),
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
