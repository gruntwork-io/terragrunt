package config_test

import (
	"testing"

	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindRunPartMarks(t *testing.T) {
	t.Parallel()

	type mark struct {
		function string
		block    string
		expr     string
		line     int
	}

	testCases := []struct {
		name     string
		filename string
		content  string
		want     []mark
	}{
		{
			name:     "marks outside run parts",
			filename: "terragrunt.hcl",
			content: `
locals {
  marked = mark_as_read("read-by-tofu.txt")
}

terraform {
  source = mark_as_read("../modules/app")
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

remote_state {
  backend = "s3"
  config  = jsondecode(file("backend.json"))
}

terraform {
  before_hook "check" {
    commands = ["plan"]
    execute  = ["echo", file("message.txt")]
  }
}
`,
		},
		{
			name:     "marks in generate blocks and the attribute",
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
`,
			want: []mark{
				{
					function: "mark_glob_as_read",
					block:    "generate",
					expr:     `mark_glob_as_read("versions/*.tf")`,
					line:     6,
				},
				{function: "mark_as_read", block: "generate", expr: `mark_as_read("provider.tf")`, line: 13},
			},
		},
		{
			name:     "marks in remote_state",
			filename: "root.hcl",
			content: `
remote_state = {
  backend = "local"
  config  = { path = mark_as_read("state.json") }
}

remote_state {
  backend = "s3"
  config  = jsondecode(file(mark_as_read("backend.json")))
}
`,
			want: []mark{
				{function: "mark_as_read", block: "remote_state", expr: `mark_as_read("state.json")`, line: 4},
				{function: "mark_as_read", block: "remote_state", expr: `mark_as_read("backend.json")`, line: 9},
			},
		},
		{
			name:     "marks in terraform hooks and extra_arguments",
			filename: "terragrunt.hcl",
			content: `
terraform {
  include_in_copy = mark_glob_as_read("files/*")

  extra_arguments "vars" {
    commands           = ["plan"]
    required_var_files = [mark_as_read("../common.tfvars")]
  }

  before_hook "check" {
    commands = ["plan"]
    execute  = ["bash", mark_as_read("scripts/check.sh")]
  }

  after_hook "notify" {
    commands = ["apply"]
    execute  = ["bash", mark_as_read("scripts/notify.sh")]
  }

  error_hook "report" {
    commands  = ["apply"]
    execute   = ["bash", mark_as_read("scripts/report.sh")]
    on_errors = [".*"]
  }
}
`,
			want: []mark{
				{
					function: "mark_as_read",
					block:    "extra_arguments",
					expr:     `mark_as_read("../common.tfvars")`,
					line:     7,
				},
				{function: "mark_as_read", block: "before_hook", expr: `mark_as_read("scripts/check.sh")`, line: 12},
				{function: "mark_as_read", block: "after_hook", expr: `mark_as_read("scripts/notify.sh")`, line: 17},
				{function: "mark_as_read", block: "error_hook", expr: `mark_as_read("scripts/report.sh")`, line: 22},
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

			marks, diags := config.FindRunPartMarks(file.Body)
			require.False(t, diags.HasErrors(), diags.Error())

			got := make([]mark, 0, len(marks))
			for _, m := range marks {
				assert.Equal(t, tc.filename, m.Range.Filename)

				got = append(got, mark{
					function: m.Function,
					block:    m.Block,
					expr:     string(m.Range.SliceBytes(file.Bytes)),
					line:     m.Range.Start.Line,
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
