package run_test

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/configbridge"
	"github.com/gruntwork-io/terragrunt/internal/iacargs"
	"github.com/gruntwork-io/terragrunt/internal/runner/run"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetTerragruntInputsAsEnvVars(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		envVarsInOpts  map[string]string
		inputsInConfig map[string]any
		moduleFiles    map[string]string
		expected       map[string]string
		description    string
	}{
		{
			description:    "No env vars in opts, no inputs",
			envVarsInOpts:  nil,
			inputsInConfig: nil,
			expected:       map[string]string{},
		},
		{
			description:    "A few env vars in opts, no inputs",
			envVarsInOpts:  map[string]string{"foo": "bar"},
			inputsInConfig: nil,
			expected:       map[string]string{"foo": "bar"},
		},
		{
			description:    "No env vars in opts, one input",
			envVarsInOpts:  nil,
			inputsInConfig: map[string]any{"foo": "bar"},
			expected:       map[string]string{"TF_VAR_foo": "bar"},
		},
		{
			description:   "No env vars in opts, a few inputs",
			envVarsInOpts: nil,
			inputsInConfig: map[string]any{
				"foo":  "bar",
				"list": []int{1, 2, 3},
				"map":  map[string]any{"a": "b"},
			},
			expected: map[string]string{
				"TF_VAR_foo":  "bar",
				"TF_VAR_list": "[1,2,3]",
				"TF_VAR_map":  `{"a":"b"}`,
			},
		},
		{
			description:   "A few env vars in opts, a few inputs, no overlap",
			envVarsInOpts: map[string]string{"foo": "bar", "something": "else"},
			inputsInConfig: map[string]any{
				"foo":  "bar",
				"list": []int{1, 2, 3},
				"map":  map[string]any{"a": "b"},
			},
			expected: map[string]string{
				"foo":         "bar",
				"something":   "else",
				"TF_VAR_foo":  "bar",
				"TF_VAR_list": "[1,2,3]",
				"TF_VAR_map":  `{"a":"b"}`,
			},
		},
		{
			description: "A few env vars in opts, a few inputs, with overlap",
			envVarsInOpts: map[string]string{
				"foo":         "bar",
				"TF_VAR_foo":  "original",
				"TF_VAR_list": "original",
			},
			inputsInConfig: map[string]any{
				"foo":  "bar",
				"list": []int{1, 2, 3},
				"map":  map[string]any{"a": "b"},
			},
			expected: map[string]string{
				"foo":         "bar",
				"TF_VAR_foo":  "original",
				"TF_VAR_list": "original",
				"TF_VAR_map":  `{"a":"b"}`,
			},
		},
		{
			description:    "input with an interpolation pattern for a string variable",
			inputsInConfig: map[string]any{"foo": `{"a": "${b}"}`},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" { type = string }`},
			expected:       map[string]string{"TF_VAR_foo": `{"a": "${b}"}`},
		},
		{
			description:    "input with an interpolation pattern for an untyped variable",
			inputsInConfig: map[string]any{"foo": `{"a": "${b}"}`},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" {}`},
			expected:       map[string]string{"TF_VAR_foo": `{"a": "${b}"}`},
		},
		{
			description:    "input with an interpolation pattern for a variable of any type",
			inputsInConfig: map[string]any{"foo": `{"a": "${b}"}`},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" { type = any }`},
			expected:       map[string]string{"TF_VAR_foo": `{"a": "$${b}"}`},
		},
		{
			description:    "input with a template directive for a string variable",
			inputsInConfig: map[string]any{"foo": `{"a": "%{b}"}`},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" { type = string }`},
			expected:       map[string]string{"TF_VAR_foo": `{"a": "%{b}"}`},
		},
		{
			description:    "input with a template directive for a variable of any type",
			inputsInConfig: map[string]any{"foo": `{"a": "%{b}"}`},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" { type = any }`},
			expected:       map[string]string{"TF_VAR_foo": `{"a": "%%{b}"}`},
		},
		{
			description:    "map input with template sequences for a map variable",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "${b}", "c": "%{d}"}},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" { type = map(string) }`},
			expected:       map[string]string{"TF_VAR_foo": `{"a":"$${b}","c":"%%{d}"}`},
		},
		{
			description:    "map input with template sequences for a string variable",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "${b}", "c": "%{d}"}},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" { type = string }`},
			expected:       map[string]string{"TF_VAR_foo": `{"a":"${b}","c":"%{d}"}`},
		},
		{
			description:    "list input with template sequences for a list variable",
			inputsInConfig: map[string]any{"foo": []any{"${b}", "%{d}"}},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" { type = list(string) }`},
			expected:       map[string]string{"TF_VAR_foo": `["$${b}","%%{d}"]`},
		},
		{
			description:    "list input with template sequences for a string variable",
			inputsInConfig: map[string]any{"foo": []any{"${b}", "%{d}"}},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" { type = string }`},
			expected:       map[string]string{"TF_VAR_foo": `["${b}","%{d}"]`},
		},
		{
			description:    "map input with template sequences for an untyped variable",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "${b}", "c": "%{d}"}},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" {}`},
			expected:       map[string]string{"TF_VAR_foo": `{"a":"${b}","c":"%{d}"}`},
		},
		{
			description:    "map input with template sequences for a map variable with a default in an override file",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "${b}", "c": "%{d}"}},
			moduleFiles: map[string]string{
				"main.tf":     `variable "foo" { type = map(string) }`,
				"override.tf": `variable "foo" { default = {} }`,
			},
			expected: map[string]string{"TF_VAR_foo": `{"a":"$${b}","c":"%%{d}"}`},
		},
		{
			description:    "map input with template sequences for a variable an override file retypes as a map",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "${b}", "c": "%{d}"}},
			moduleFiles: map[string]string{
				"main.tf":          `variable "foo" { type = string }`,
				"foo_override.tf":  `variable "foo" { type = map(string) }`,
				"zzz_unrelated.tf": `variable "bar" { type = string }`,
			},
			expected: map[string]string{"TF_VAR_foo": `{"a":"$${b}","c":"%%{d}"}`},
		},
		{
			description:    "map input with template sequences for a variable an override file retypes as a string",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "${b}", "c": "%{d}"}},
			moduleFiles: map[string]string{
				"main.tf":         `variable "foo" { type = map(string) }`,
				"foo_override.tf": `variable "foo" { type = string }`,
			},
			expected: map[string]string{"TF_VAR_foo": `{"a":"${b}","c":"%{d}"}`},
		},
		{
			description:    "string input with template sequences for a variable an override file retypes as any",
			inputsInConfig: map[string]any{"foo": `{"a": "${b}", "c": "%{d}"}`},
			moduleFiles: map[string]string{
				"main.tf":     `variable "foo" { type = string }`,
				"override.tf": `variable "foo" { type = any }`,
			},
			expected: map[string]string{"TF_VAR_foo": `{"a": "$${b}", "c": "%%{d}"}`},
		},
		{
			description:    "map input with template sequences for an undeclared variable",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "${b}", "c": "%{d}"}},
			moduleFiles:    map[string]string{"main.tf": `variable "other" { type = string }`},
			expected:       map[string]string{"TF_VAR_foo": `{"a":"$${b}","c":"%%{d}"}`},
		},
		{
			description:    "list input with template sequences for an undeclared variable",
			inputsInConfig: map[string]any{"foo": []any{"${b}", "%{d}"}},
			moduleFiles:    map[string]string{"main.tf": `variable "other" { type = string }`},
			expected:       map[string]string{"TF_VAR_foo": `["$${b}","%%{d}"]`},
		},
		{
			description:    "already escaped map input for a map variable",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "$${b}", "c": "%%{d}"}},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" { type = map(string) }`},
			expected:       map[string]string{"TF_VAR_foo": `{"a":"$${b}","c":"%%{d}"}`},
		},
		{
			description:    "input with an interpolation pattern for an unparseable module",
			inputsInConfig: map[string]any{"foo": `{"a": "${b}"}`},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" {`},
			expected:       map[string]string{"TF_VAR_foo": `{"a": "${b}"}`},
		},
		{
			description:    "map input with template sequences for an unparseable module",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "${b}", "c": "%{d}"}},
			moduleFiles:    map[string]string{"main.tf": `variable "foo" {`},
			expected:       map[string]string{"TF_VAR_foo": `{"a":"$${b}","c":"%%{d}"}`},
		},
		{
			description:    "map input with template sequences for a module with no files",
			inputsInConfig: map[string]any{"foo": map[string]any{"a": "${b}", "c": "%{d}"}},
			expected:       map[string]string{"TF_VAR_foo": `{"a":"$${b}","c":"%%{d}"}`},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()

			cfg := &runcfg.RunConfig{Inputs: tc.inputsInConfig}

			// Copy envVarsInOpts so the assertion observes the merge result
			// rather than the test-table fixture, which is shared across cases.
			v := venv.MemVenv()
			maps.Copy(v.Env, tc.envVarsInOpts)

			fsys := v.FS
			moduleDir := "/module"

			require.NoError(t, fsys.MkdirAll(moduleDir, 0755))

			for filename, content := range tc.moduleFiles {
				path := filepath.Join(moduleDir, filename)
				require.NoError(t, vfs.WriteFile(fsys, path, []byte(content), 0644))
			}

			opts := run.NewOptions()
			opts.CacheDir = moduleDir

			l := logger.CreateLogger()
			require.NoError(t, run.SetTerragruntInputsAsEnvVars(l, v, opts, cfg))

			assert.Equal(t, tc.expected, v.Env)
		})
	}
}

func TestTerragruntTerraformCodeCheck(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		files       map[string]string
		description string
		valid       bool
	}{
		{
			description: "Directory with plain Terraform",
			files: map[string]string{
				"main.tf": `# Terraform file`,
			},
			valid: true,
		},
		{
			description: "Directory with plain OpenTofu",
			files: map[string]string{
				"main.tofu": `# OpenTofu file`,
			},
			valid: true,
		},
		{
			description: "Directory with plain OpenTofu and Terraform",
			files: map[string]string{
				"main.tf":   `# Terraform file`,
				"main.tofu": `# OpenTofu file`,
			},
			valid: true,
		},
		{
			description: "Directory with JSON formatted Terraform",
			files: map[string]string{
				"main.tf.json": `{"terraform": {"backend": {"s3": {}}}}`,
			},
			valid: true,
		},
		{
			description: "Directory with JSON formatted OpenTofu",
			files: map[string]string{
				"main.tofu.json": `{"terraform": {"backend": {"s3": {}}}}`,
			},
			valid: true,
		},
		{
			description: "Directory with JSON formatted OpenTofu and Terraform",
			files: map[string]string{
				"main.tf.json":   `{"terraform": {"backend": {"s3": {}}}}`,
				"main.tofu.json": `{"terraform": {"backend": {"s3": {}}}}`,
			},
			valid: true,
		},
		{
			description: "Directory with no OpenTofu/Terraform",
			files: map[string]string{
				"main.yaml": `# Not a terraform file`,
			},
			valid: false,
		},
		{
			description: "Directory with no files",
			files:       map[string]string{},
			valid:       false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()

			fsys := vfs.NewMemMapFS()
			tmpDir := "/work"

			require.NoError(t, fsys.MkdirAll(tmpDir, 0755))

			for filename, content := range tc.files {
				filePath := filepath.Join(tmpDir, filename)
				require.NoError(t, vfs.WriteFile(fsys, filePath, []byte(content), 0644))
			}

			opts, err := options.NewTerragruntOptionsForTest("mock-path-for-test.hcl")
			require.NoError(t, err)

			opts.WorkingDir = tmpDir

			err = run.CheckFolderContainsTerraformCode(fsys, configbridge.NewRunOptions(opts, tfimpl.Unknown))
			if tc.valid {
				assert.NoError(t, err, "valid terraform returned error")
				return
			}

			assert.Error(t, err, "invalid terraform did not return error")
		})
	}
}

// Legacy retry tests removed; retries now handled via errors blocks

func TestToTerraformEnvVars(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		vars        map[string]any
		declared    map[string]tf.ModuleVariable
		expected    map[string]string
		description string
	}{
		{
			description: "empty",
			vars:        map[string]any{},
			expected:    map[string]string{},
		},
		{
			description: "string value",
			vars:        map[string]any{"foo": "bar"},
			expected:    map[string]string{"TF_VAR_foo": `bar`},
		},
		{
			description: "int value",
			vars:        map[string]any{"foo": 42},
			expected:    map[string]string{"TF_VAR_foo": `42`},
		},
		{
			description: "bool value",
			vars:        map[string]any{"foo": true},
			expected:    map[string]string{"TF_VAR_foo": `true`},
		},
		{
			description: "list value",
			vars:        map[string]any{"foo": []string{"a", "b", "c"}},
			expected:    map[string]string{"TF_VAR_foo": `["a","b","c"]`},
		},
		{
			description: "map value",
			vars:        map[string]any{"foo": map[string]any{"a": "b", "c": "d"}},
			expected:    map[string]string{"TF_VAR_foo": `{"a":"b","c":"d"}`},
		},
		{
			description: "nested map value",
			vars: map[string]any{
				"foo": map[string]any{"a": []int{1, 2, 3}, "b": "c", "d": map[string]any{"e": "f"}},
			},
			expected: map[string]string{"TF_VAR_foo": `{"a":[1,2,3],"b":"c","d":{"e":"f"}}`},
		},
		{
			description: "multiple values",
			vars: map[string]any{
				"str":  "bar",
				"int":  42,
				"bool": false,
				"list": []int{1, 2, 3},
				"map":  map[string]any{"a": "b"},
			},
			expected: map[string]string{
				"TF_VAR_str":  `bar`,
				"TF_VAR_int":  `42`,
				"TF_VAR_bool": `false`,
				"TF_VAR_list": `[1,2,3]`,
				"TF_VAR_map":  `{"a":"b"}`,
			},
		},
		{
			description: "map value with interpolation pattern for an HCL parsed variable",
			vars:        map[string]any{"stuff": map[string]any{"foo": "test ${bar} test"}},
			declared:    map[string]tf.ModuleVariable{"stuff": {ParsingMode: tf.VariableParseHCL}},
			expected:    map[string]string{"TF_VAR_stuff": `{"foo":"test $${bar} test"}`},
		},
		{
			description: "map value with interpolation pattern for a literally read variable",
			vars:        map[string]any{"stuff": map[string]any{"foo": "test ${bar} test"}},
			declared:    map[string]tf.ModuleVariable{"stuff": {ParsingMode: tf.VariableParseLiteral}},
			expected:    map[string]string{"TF_VAR_stuff": `{"foo":"test ${bar} test"}`},
		},
		{
			description: "map value with interpolation pattern for an undeclared variable",
			vars:        map[string]any{"stuff": map[string]any{"foo": "test ${bar} test"}},
			expected:    map[string]string{"TF_VAR_stuff": `{"foo":"test $${bar} test"}`},
		},
		{
			description: "declarations of other variables leave a map escaped",
			vars:        map[string]any{"stuff": map[string]any{"foo": "test ${bar} test"}},
			declared:    map[string]tf.ModuleVariable{"other": {ParsingMode: tf.VariableParseLiteral}},
			expected:    map[string]string{"TF_VAR_stuff": `{"foo":"test $${bar} test"}`},
		},
		{
			description: "string with interpolation pattern for a literally read variable",
			vars:        map[string]any{"mystr": "plain ${bar} string"},
			declared:    map[string]tf.ModuleVariable{"mystr": {ParsingMode: tf.VariableParseLiteral}},
			expected:    map[string]string{"TF_VAR_mystr": `plain ${bar} string`},
		},
		{
			description: "string with interpolation pattern for an undeclared variable",
			vars:        map[string]any{"mystr": "plain ${bar} string"},
			expected:    map[string]string{"TF_VAR_mystr": `plain ${bar} string`},
		},
		{
			description: "string with interpolation pattern for an HCL parsed variable",
			vars:        map[string]any{"mystr": "plain ${bar} string"},
			declared:    map[string]tf.ModuleVariable{"mystr": {ParsingMode: tf.VariableParseHCL}},
			expected:    map[string]string{"TF_VAR_mystr": `plain $${bar} string`},
		},
		{
			description: "already escaped string for an HCL parsed variable",
			vars:        map[string]any{"mystr": "plain $${bar} string"},
			declared:    map[string]tf.ModuleVariable{"mystr": {ParsingMode: tf.VariableParseHCL}},
			expected:    map[string]string{"TF_VAR_mystr": `plain $${bar} string`},
		},
		{
			description: "declarations of other variables leave a string alone",
			vars:        map[string]any{"mystr": "plain ${bar} string"},
			declared:    map[string]tf.ModuleVariable{"other": {ParsingMode: tf.VariableParseHCL}},
			expected:    map[string]string{"TF_VAR_mystr": `plain ${bar} string`},
		},
		{
			description: "map value with template directive for an HCL parsed variable",
			vars:        map[string]any{"stuff": map[string]any{"foo": "test %{bar} test"}},
			declared:    map[string]tf.ModuleVariable{"stuff": {ParsingMode: tf.VariableParseHCL}},
			expected:    map[string]string{"TF_VAR_stuff": `{"foo":"test %%{bar} test"}`},
		},
		{
			description: "map value with template directive for a literally read variable",
			vars:        map[string]any{"stuff": map[string]any{"foo": "test %{bar} test"}},
			declared:    map[string]tf.ModuleVariable{"stuff": {ParsingMode: tf.VariableParseLiteral}},
			expected:    map[string]string{"TF_VAR_stuff": `{"foo":"test %{bar} test"}`},
		},
		{
			description: "map value with template directive for an undeclared variable",
			vars:        map[string]any{"stuff": map[string]any{"foo": "test %{bar} test"}},
			expected:    map[string]string{"TF_VAR_stuff": `{"foo":"test %%{bar} test"}`},
		},
		{
			description: "string with template directive for a literally read variable",
			vars:        map[string]any{"mystr": "plain %{bar} string"},
			declared:    map[string]tf.ModuleVariable{"mystr": {ParsingMode: tf.VariableParseLiteral}},
			expected:    map[string]string{"TF_VAR_mystr": `plain %{bar} string`},
		},
		{
			description: "string with template directive for an undeclared variable",
			vars:        map[string]any{"mystr": "plain %{bar} string"},
			expected:    map[string]string{"TF_VAR_mystr": `plain %{bar} string`},
		},
		{
			description: "list value with template sequences for a literally read variable",
			vars:        map[string]any{"list": []any{"${a}", "%{b}"}},
			declared:    map[string]tf.ModuleVariable{"list": {ParsingMode: tf.VariableParseLiteral}},
			expected:    map[string]string{"TF_VAR_list": `["${a}","%{b}"]`},
		},
		{
			description: "typed slice with interpolation pattern for an undeclared variable",
			vars:        map[string]any{"list": []string{"${a}", "b"}},
			expected:    map[string]string{"TF_VAR_list": `["$${a}","b"]`},
		},
		{
			description: "string with template directive for an HCL parsed variable",
			vars:        map[string]any{"mystr": "plain %{bar} string"},
			declared:    map[string]tf.ModuleVariable{"mystr": {ParsingMode: tf.VariableParseHCL}},
			expected:    map[string]string{"TF_VAR_mystr": `plain %%{bar} string`},
		},
		{
			description: "typed slice with interpolation pattern for an HCL parsed variable",
			vars:        map[string]any{"list": []string{"${a}", "b"}},
			declared:    map[string]tf.ModuleVariable{"list": {ParsingMode: tf.VariableParseHCL}},
			expected:    map[string]string{"TF_VAR_list": `["$${a}","b"]`},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			actual, err := run.ToTerraformEnvVars(l, tc.vars, tc.declared)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestFilterTerraformExtraArgs(t *testing.T) {
	t.Parallel()

	workingDir := helpers.TmpDirWOSymlinks(t)

	temporaryFile := createTempFile(t)

	testCases := []struct {
		options      *options.TerragruntOptions
		extraArgs    runcfg.TerraformExtraArguments
		expectedArgs []string
	}{
		// Standard scenario
		{
			mockCmdOptions(t, workingDir, []string{"apply"}),
			mockExtraArgs(
				[]string{"--foo", "bar"},
				[]string{"apply", "plan", "destroy"},
				[]string{},
				[]string{},
			),
			[]string{"--foo", "bar"},
		},
		// optional existing var file
		{
			mockCmdOptions(t, workingDir, []string{"apply"}),
			mockExtraArgs(
				[]string{"--foo", "bar"},
				[]string{"apply", "plan"},
				[]string{},
				[]string{temporaryFile},
			),
			[]string{"--foo", "bar", "-var-file=" + temporaryFile},
		},
		// required var file + optional existing var file
		{
			mockCmdOptions(t, workingDir, []string{"apply"}),
			mockExtraArgs(
				[]string{"--foo", "bar"},
				[]string{"apply", "plan"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{"--foo", "bar", "-var-file=required.tfvars", "-var-file=" + temporaryFile},
		},
		// non existing required var file + non existing optional var file
		{
			mockCmdOptions(t, workingDir, []string{"apply"}),
			mockExtraArgs(
				[]string{"--foo", "bar"},
				[]string{"apply", "plan"},
				[]string{"required.tfvars"},
				[]string{"optional.tfvars"},
			),
			[]string{"--foo", "bar", "-var-file=required.tfvars"},
		},
		// plan providing a folder, var files should stay included
		{
			mockCmdOptions(t, workingDir, []string{"plan", workingDir}),
			mockExtraArgs(
				[]string{"--foo", "bar"},
				[]string{"plan", "apply"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{"--foo", "bar", "-var-file=required.tfvars", "-var-file=" + temporaryFile},
		},
		// apply providing a folder, var files should stay included
		{
			mockCmdOptions(t, workingDir, []string{"apply", workingDir}),
			mockExtraArgs(
				[]string{"--foo", "-var-file=test.tfvars", "-var='key=value'"},
				[]string{"plan", "apply"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{
				"--foo",
				"-var-file=test.tfvars",
				"-var='key=value'",
				"-var-file=required.tfvars",
				"-var-file=" + temporaryFile,
			},
		},
		// apply providing a file, no var files included
		{
			mockCmdOptions(t, workingDir, []string{"apply", temporaryFile}),
			mockExtraArgs(
				[]string{"--foo", "-var-file=test.tfvars", "bar", "-var='key=value'", "foo"},
				[]string{"plan", "apply"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{"--foo", "bar", "foo"},
		},

		// apply providing no params, var files should stay included
		{
			mockCmdOptions(t, workingDir, []string{"apply"}),
			mockExtraArgs(
				[]string{"--foo", "-var-file=test.tfvars", "bar", "-var='key=value'", "foo"},
				[]string{"plan", "apply"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{
				"--foo",
				"-var-file=test.tfvars",
				"bar",
				"-var='key=value'",
				"foo",
				"-var-file=required.tfvars",
				"-var-file=" + temporaryFile,
			},
		},
		// apply with some parameters, providing a file => no var files included
		{
			mockCmdOptions(t, workingDir, []string{"apply", "-no-color", "-foo", temporaryFile}),
			mockExtraArgs(
				[]string{"--foo", "-var-file=test.tfvars", "bar", "-var='key=value'", "foo"},
				[]string{"plan", "apply"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{"--foo", "bar", "foo"},
		},
		// destroy providing a folder, var files should stay included
		{
			mockCmdOptions(t, workingDir, []string{"destroy", workingDir}),
			mockExtraArgs(
				[]string{"--foo", "-var-file=test.tfvars", "-var='key=value'"},
				[]string{"plan", "destroy"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{
				"--foo",
				"-var-file=test.tfvars",
				"-var='key=value'",
				"-var-file=required.tfvars",
				"-var-file=" + temporaryFile,
			},
		},
		// destroy providing a file, no var files included
		{
			mockCmdOptions(t, workingDir, []string{"destroy", temporaryFile}),
			mockExtraArgs(
				[]string{"--foo", "-var-file=test.tfvars", "bar", "-var='key=value'", "foo"},
				[]string{"plan", "destroy"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{"--foo", "bar", "foo"},
		},

		// destroy providing no params, var files should stay included
		{
			mockCmdOptions(t, workingDir, []string{"destroy"}),
			mockExtraArgs(
				[]string{"--foo", "-var-file=test.tfvars", "bar", "-var='key=value'", "foo"},
				[]string{"plan", "destroy"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{
				"--foo",
				"-var-file=test.tfvars",
				"bar",
				"-var='key=value'",
				"foo",
				"-var-file=required.tfvars",
				"-var-file=" + temporaryFile,
			},
		},
		// destroy with some parameters, providing a file => no var files included
		{
			mockCmdOptions(t, workingDir, []string{"destroy", "-no-color", "-foo", temporaryFile}),
			mockExtraArgs(
				[]string{"--foo", "-var-file=test.tfvars", "bar", "-var='key=value'", "foo"},
				[]string{"plan", "destroy"},
				[]string{"required.tfvars"},
				[]string{temporaryFile},
			),
			[]string{"--foo", "bar", "foo"},
		},

		// Command not included in commands list
		{
			mockCmdOptions(t, workingDir, []string{"apply"}),
			mockExtraArgs(
				[]string{"--foo", "bar"},
				[]string{"plan", "destroy"},
				[]string{"required.tfvars"},
				[]string{"optional.tfvars"},
			),
			[]string{},
		},
	}
	for _, tc := range testCases {
		config := runcfg.RunConfig{
			Terraform: runcfg.TerraformConfig{
				ExtraArgs: []runcfg.TerraformExtraArguments{tc.extraArgs},
			},
		}
		l := logger.CreateLogger()
		out := run.FilterTerraformExtraArgs(l, vfs.NewOSFS(), configbridge.NewRunOptions(tc.options, tfimpl.Unknown), &config)
		assert.Equal(t, tc.expectedArgs, out)
	}
}

var defaultLogLevel = log.DebugLevel

func mockCmdOptions(
	t *testing.T,
	workingDir string,
	terraformCliArgs []string,
) *options.TerragruntOptions {
	t.Helper()

	o := mockOptions(
		t,
		filepath.Join(
			workingDir,
			"terragrunt.hcl",
		),
		workingDir,
		terraformCliArgs,
		true,
		"",
		false,
		false,
		defaultLogLevel,
		false,
	)

	return o
}

func mockExtraArgs(
	arguments, commands, requiredVarFiles, optionalVarFiles []string,
) runcfg.TerraformExtraArguments {
	// Compute VarFiles from RequiredVarFiles and OptionalVarFiles, matching what happens
	// during config translation in pkg/config/translate.go
	var varFiles []string

	// Include all specified RequiredVarFiles
	if len(requiredVarFiles) > 0 {
		varFiles = append(varFiles, util.RemoveDuplicatesKeepLast(requiredVarFiles)...)
	}

	// Include OptionalVarFiles only if they exist
	if len(optionalVarFiles) > 0 {
		for _, file := range util.RemoveDuplicatesKeepLast(optionalVarFiles) {
			if !vfs.Exists(vfs.NewOSFS(), file) {
				continue
			}

			varFiles = append(varFiles, file)
		}
	}

	a := runcfg.TerraformExtraArguments{
		Name:             "test",
		Arguments:        arguments,
		Commands:         commands,
		RequiredVarFiles: requiredVarFiles,
		OptionalVarFiles: optionalVarFiles,
		VarFiles:         varFiles,
	}

	return a
}

func mockOptions(
	t *testing.T,
	terragruntConfigPath string,
	workingDir string,
	terraformCliArgs []string,
	nonInteractive bool,
	terragruntSource string,
	ignoreDependencyErrors bool,
	includeExternalDependencies bool,
	_ log.Level,
	debug bool,
) *options.TerragruntOptions {
	t.Helper()

	opts, err := options.NewTerragruntOptionsForTest(terragruntConfigPath)
	require.NoError(t, err)

	opts.WorkingDir = workingDir
	opts.TerraformCliArgs = iacargs.New(terraformCliArgs...)
	opts.NonInteractive = nonInteractive
	opts.Source = terragruntSource
	opts.IgnoreDependencyErrors = ignoreDependencyErrors
	opts.Debug = debug

	return opts
}

func createTempFile(t *testing.T) string {
	t.Helper()

	tmpFile, err := os.CreateTemp(helpers.TmpDirWOSymlinks(t), "")
	require.NoError(t, err)
	require.NoError(t, tmpFile.Close())

	return tmpFile.Name()
}

func TestShouldCopyLockFile(t *testing.T) {
	t.Parallel()

	type args struct {
		terraformConfig *runcfg.TerraformConfig
		args            []string
	}

	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "init without terraform config",
			args: args{
				args: []string{"init"},
			},
			want: true,
		},
		{
			name: "providers lock without terraform config",
			args: args{
				args: []string{"providers", "lock"},
			},
			want: true,
		},
		{
			name: "providers schema without terraform config",
			args: args{
				args: []string{"providers", "schema"},
			},
			want: false,
		},
		{
			name: "plan without terraform config",
			args: args{
				args: []string{"plan"},
			},
			want: false,
		},
		{
			name: "init with empty terraform config",
			args: args{
				args:            []string{"init"},
				terraformConfig: &runcfg.TerraformConfig{},
			},
			want: true,
		},
		{
			name: "init with CopyTerraformLockFile enabled",
			args: args{
				args: []string{"init"},
				terraformConfig: &runcfg.TerraformConfig{
					NoCopyTerraformLockFile: false,
				},
			},
			want: true,
		},
		{
			name: "init with CopyTerraformLockFile disabled",
			args: args{
				args: []string{"init"},
				terraformConfig: &runcfg.TerraformConfig{
					NoCopyTerraformLockFile: true,
				},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equalf(
				t,
				tt.want,
				run.ShouldCopyLockFile(
					iacargs.New(tt.args.args...),
					tt.args.terraformConfig,
				),
				"shouldCopyLockFile(%v, %v)", tt.args.args, tt.args.terraformConfig)
		})
	}
}

func TestCheckProtectedModuleRunCfg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		args      []string
		extraArgs []string
		protected bool
	}{
		{
			name:      "destroy",
			args:      []string{"destroy"},
			protected: true,
		},
		{
			name:      "plan with -destroy",
			args:      []string{"plan", "-destroy"},
			protected: true,
		},
		{
			name:      "plan with -destroy=true",
			args:      []string{"plan", "-destroy=true"},
			protected: true,
		},
		{
			name:      "plan with -destroy=false",
			args:      []string{"plan", "-destroy=false"},
			protected: false,
		},
		{
			name:      "plan with -destroy=true then -destroy=false",
			args:      []string{"plan", "-destroy=true", "-destroy=false"},
			protected: false,
		},
		{
			name:      "plan with -destroy=true from extra_arguments",
			args:      []string{"plan"},
			extraArgs: []string{"-destroy=true"},
			protected: true,
		},
		{
			name:      "plan -destroy=false with -destroy from extra_arguments",
			args:      []string{"plan", "-destroy=false"},
			extraArgs: []string{"-destroy"},
			protected: false,
		},
		{
			name:      "apply with --destroy from extra_arguments",
			args:      []string{"apply"},
			extraArgs: []string{"--destroy"},
			protected: true,
		},
		{
			name:      "apply with --destroy=true from extra_arguments",
			args:      []string{"apply"},
			extraArgs: []string{"--destroy=true"},
			protected: true,
		},
		{
			name:      "apply with --destroy=false from extra_arguments",
			args:      []string{"apply"},
			extraArgs: []string{"--destroy=false"},
			protected: false,
		},
		{
			name:      "plan",
			args:      []string{"plan"},
			protected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := &run.Options{
				TerraformCliArgs:     iacargs.New(tt.args...),
				TerragruntConfigPath: "/work/terragrunt.hcl",
			}

			opts.InsertTerraformCliArgs(tt.extraArgs...)

			err := run.CheckProtectedModuleRunCfg(opts, &runcfg.RunConfig{PreventDestroy: true})

			if !tt.protected {
				require.NoError(t, err)

				return
			}

			var target run.ModuleIsProtected

			require.ErrorAs(t, err, &target)
			assert.Equal(t, opts.TerragruntConfigPath, target.ConfigPath)
		})
	}
}
