package codegen_test

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/codegen"
	"github.com/gruntwork-io/terragrunt/internal/ctyhelper"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

func TestRemoteStateConfigToTerraformCode(t *testing.T) {
	t.Parallel()

	expectedOrdered := []byte(`terraform {
  backend "ordered" {
    a = 1
    b = 2
    c = 3
  }
  encryption {
    key_provider "test" "default" {
      a = 1
      b = 2
      c = 3
    }
    method "aes_gcm" "default" {
      keys = key_provider.test.default
    }
    state {
      method = method.aes_gcm.default
    }
    plan {
      method = method.aes_gcm.default
    }
  }
}
`)
	expectedEmptyConfig := []byte(`terraform {
  backend "empty" {
  }
  encryption {
    key_provider "test" "default" {
    }
    method "aes_gcm" "default" {
      keys = key_provider.test.default
    }
    state {
      method = method.aes_gcm.default
    }
    plan {
      method = method.aes_gcm.default
    }
  }
}
`)
	expectedEmptyEncryption := []byte(`terraform {
  backend "empty" {
  }
}
`)
	expectedS3WithAssumeRole := []byte(`terraform {
  backend "s3" {
    assume_role = {
      duration        = "1h30m"
      external_id     = "123456789012"
      policy          = "{}"
      policy_arns     = ["arn:aws:iam::123456789012:policy/MyPolicy", "arn:aws:iam::123456789012:policy/MyOtherPolicy"]
      role_arn        = "arn:aws:iam::123456789012:role/MyRole"
      session_name    = "MySession"
      source_identity = "123456789012"
      tags = {
        key = "value"
      }
      transitive_tag_keys = ["key", "another-key"]
    }
    bucket = "mybucket"
  }
}
`)
	expectedS3WithAssumeRoleWithWebIdentity := []byte(`terraform {
  backend "s3" {
    assume_role_with_web_identity = {
      duration                = "1h30m"
      policy                  = "{}"
      policy_arns             = ["arn:aws:iam::123456789012:policy/MyPolicy"]
      role_arn                = "arn:aws:iam::123456789012:role/MyRole"
      session_name            = "MySession"
      web_identity_token      = "123456789012"
      web_identity_token_file = "/path/to/web_identity_token_file"
    }
    bucket = "mybucket"
  }
}
`)

	testCases := []struct {
		name       string
		backend    string
		config     map[string]any
		encryption map[string]any
		expected   []byte
		expectErr  bool
	}{
		{
			"remote-state-config-unsorted-keys",
			"ordered",
			map[string]any{
				"b": 2,
				"a": 1,
				"c": 3,
			},
			map[string]any{
				"key_provider": "test",
				"b":            2,
				"a":            1,
				"c":            3,
			},
			expectedOrdered,
			false,
		},
		{
			"remote-state-config-empty",
			"empty",
			map[string]any{},
			map[string]any{
				"key_provider": "test",
			},
			expectedEmptyConfig,
			false,
		},
		{
			"remote-state-encryption-empty",
			"empty",
			map[string]any{},
			map[string]any{},
			expectedEmptyEncryption,
			false,
		},
		{
			"remote-state-encryption-missing-key-provider",
			"empty",
			map[string]any{},
			map[string]any{
				"a": 1,
			},
			[]byte(""),
			true,
		},
		{
			"s3-backend-with-assume-role",
			"s3",
			map[string]any{
				"bucket": "mybucket",
				"assume_role": "{role_arn=\"arn:aws:iam::123456789012:role/MyRole\"," +
					"tags={key=\"value\"}, duration=\"1h30m\", " +
					"external_id=\"123456789012\", policy=\"{}\", " +
					"policy_arns=[\"arn:aws:iam::123456789012:policy/MyPolicy\"," +
					"\"arn:aws:iam::123456789012:policy/MyOtherPolicy\"], " +
					"session_name=\"MySession\", " +
					"source_identity=\"123456789012\", " +
					"transitive_tag_keys=[\"key\",\"another-key\"]}",
			},
			map[string]any{},
			expectedS3WithAssumeRole,
			false,
		},
		{
			"s3-backend-with-assume-role-with-web-identity",
			"s3",
			map[string]any{
				"bucket": "mybucket",
				"assume_role_with_web_identity": "{role_arn=" +
					"\"arn:aws:iam::123456789012:role/MyRole\"," +
					"duration=\"1h30m\", policy=\"{}\", " +
					"policy_arns=[\"arn:aws:iam::123456789012" +
					":policy/MyPolicy\"], " +
					"session_name=\"MySession\", " +
					"web_identity_token=\"123456789012\", " +
					"web_identity_token_file=" +
					"\"/path/to/web_identity_token_file\"}",
			},
			map[string]any{},
			expectedS3WithAssumeRoleWithWebIdentity,
			false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			output, err := codegen.RemoteStateConfigToTerraformCode(
				tc.backend,
				tc.config,
				tc.encryption,
			)
			// validates the first output.
			if tc.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.True(t, bytes.Contains(output, []byte(tc.backend)))
				// Comparing as string produces a nicer diff
				assert.Equal(t, string(tc.expected), string(output))
			}

			// runs the function a few of times again. All the outputs must be
			// equal to the first output.
			for range 20 {
				actual, _ := codegen.RemoteStateConfigToTerraformCode(
					tc.backend,
					tc.config,
					tc.encryption,
				)
				assert.Equal(t, output, actual)
			}
		})
	}
}

// TestRemoteStateConfigToTerraformCodeEncryptionFallback verifies that a fallback map produces
// the unencrypted fallback method OpenTofu needs to read pre-existing plaintext state.
func TestRemoteStateConfigToTerraformCodeEncryptionFallback(t *testing.T) {
	t.Parallel()

	expected := `terraform {
  backend "local" {
  }
  encryption {
    key_provider "pbkdf2" "default" {
      passphrase = "randompassphrase123456"
    }
    method "aes_gcm" "default" {
      keys = key_provider.pbkdf2.default
    }
    method "unencrypted" "fallback" {
    }
    state {
      method = method.aes_gcm.default
      fallback {
        method = method.unencrypted.fallback
      }
    }
    plan {
      method = method.aes_gcm.default
      fallback {
        method = method.unencrypted.fallback
      }
    }
  }
}
`

	output, err := codegen.RemoteStateConfigToTerraformCode(
		"local",
		map[string]any{},
		map[string]any{
			"key_provider": "pbkdf2",
			"passphrase":   "randompassphrase123456",
			"fallback": map[string]any{
				"method": "unencrypted",
			},
		},
	)
	require.NoError(t, err)
	assert.Equal(t, expected, string(output))
}

// TestRemoteStateConfigToTerraformCodeEncryptionEnforced verifies that enforced is set on the
// state and plan blocks rather than passed to the key provider.
func TestRemoteStateConfigToTerraformCodeEncryptionEnforced(t *testing.T) {
	t.Parallel()

	expected := `terraform {
  backend "local" {
  }
  encryption {
    key_provider "pbkdf2" "default" {
      passphrase = "randompassphrase123456"
    }
    method "aes_gcm" "default" {
      keys = key_provider.pbkdf2.default
    }
    state {
      method   = method.aes_gcm.default
      enforced = true
    }
    plan {
      method   = method.aes_gcm.default
      enforced = true
    }
  }
}
`

	output, err := codegen.RemoteStateConfigToTerraformCode(
		"local",
		map[string]any{},
		map[string]any{
			"key_provider": "pbkdf2",
			"passphrase":   "randompassphrase123456",
			"enforced":     true,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, expected, string(output))
}

func TestRemoteStateConfigToTerraformCodeEncryptionInvalidTarget(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		entries map[string]any
		wantErr error
		name    string
	}{
		{
			name:    "fallback-string",
			entries: map[string]any{"fallback": "unencrypted"},
			wantErr: codegen.ErrInvalidEncryptionFallback,
		},
		{
			name:    "fallback-other-method",
			entries: map[string]any{"fallback": map[string]any{"method": "aes_gcm"}},
			wantErr: codegen.ErrInvalidEncryptionFallback,
		},
		{
			name: "fallback-key-provider",
			entries: map[string]any{
				"fallback": map[string]any{"key_provider": "pbkdf2", "passphrase": "oldpassphrase123456"},
			},
			wantErr: codegen.ErrInvalidEncryptionFallback,
		},
		{
			name: "fallback-extra-key",
			entries: map[string]any{
				"fallback": map[string]any{"method": "unencrypted", "passphrase": "oldpassphrase123456"},
			},
			wantErr: codegen.ErrInvalidEncryptionFallback,
		},
		{
			name:    "enforced-string",
			entries: map[string]any{"enforced": "true"},
			wantErr: codegen.ErrInvalidEncryptionEnforced,
		},
		{
			name: "fallback-with-enforced",
			entries: map[string]any{
				"fallback": map[string]any{"method": "unencrypted"},
				"enforced": true,
			},
			wantErr: codegen.ErrEncryptionFallbackEnforced,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			encryption := map[string]any{
				"key_provider": "pbkdf2",
				"passphrase":   "randompassphrase123456",
			}
			maps.Copy(encryption, tc.entries)

			_, err := codegen.RemoteStateConfigToTerraformCode("local", map[string]any{}, encryption)
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

// TestRemoteStateConfigToTerraformCode_BoolValues verifies that native bool
// values in the config map produce unquoted true/false in the generated HCL.
// This is the expected output when string booleans from HCL ternary type
// unification are normalized back to Go bools before reaching codegen.
func TestRemoteStateConfigToTerraformCode_BoolValues(t *testing.T) {
	t.Parallel()

	expected := []byte(`terraform {
  backend "s3" {
    bucket       = "my-bucket"
    encrypt      = true
    key          = "terraform.tfstate"
    region       = "us-east-1"
    use_lockfile = true
  }
}
`)

	config := map[string]any{
		"bucket":       "my-bucket",
		"key":          "terraform.tfstate",
		"region":       "us-east-1",
		"encrypt":      true,
		"use_lockfile": true,
	}

	output, err := codegen.RemoteStateConfigToTerraformCode("s3", config, map[string]any{})
	require.NoError(t, err)
	assert.Equal(t, string(expected), string(output))
}

// TestRemoteStateConfigToTerraformCode_StringBoolProducesQuotedValue demonstrates
// that string "true"/"false" values produce quoted string literals in generated HCL.
// The fix for #5646 normalizes these in S3 GetTFInitArgs before they reach codegen.
func TestRemoteStateConfigToTerraformCode_StringBoolProducesQuotedValue(t *testing.T) {
	t.Parallel()

	config := map[string]any{
		"bucket":       "my-bucket",
		"key":          "terraform.tfstate",
		"region":       "us-east-1",
		"use_lockfile": "true",
	}

	output, err := codegen.RemoteStateConfigToTerraformCode("s3", config, map[string]any{})
	require.NoError(t, err)

	// String "true" produces a quoted string literal in HCL, which Terraform rejects
	assert.Contains(t, string(output), `use_lockfile = "true"`)
}

func TestRemoteStateConfigToTerraformCodeParsesBackForKeys(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config     map[string]any
		encryption map[string]any
		name       string
		backend    string
		attribute  string
		expected   string
		blocks     []string
	}{
		{
			name:      "s3 assume_role tags",
			backend:   "s3",
			config:    map[string]any{"assume_role": `{role_arn="arn:aws:iam::123456789012:role/MyRole",tags={"for"="x"}}`},
			blocks:    []string{"terraform", "backend"},
			attribute: "assume_role",
			expected:  `{"role_arn": "arn:aws:iam::123456789012:role/MyRole", "tags": {"for": "x"}}`,
		},
		{
			name:      "backend config",
			backend:   "local",
			config:    map[string]any{"workspaces": map[string]any{"for": "x"}},
			blocks:    []string{"terraform", "backend"},
			attribute: "workspaces",
			expected:  `{"for": "x"}`,
		},
		{
			name:    "encryption key provider",
			backend: "local",
			config:  map[string]any{},
			encryption: map[string]any{
				"key_provider": "test",
				"options":      map[string]any{"for": "x"},
			},
			blocks:    []string{"terraform", "encryption", "key_provider"},
			attribute: "options",
			expected:  `{"for": "x"}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			output, err := codegen.RemoteStateConfigToTerraformCode(tc.backend, tc.config, tc.encryption)
			require.NoError(t, err)

			file, diags := hclsyntax.ParseConfig(output, "backend.tf", hcl.InitialPos)
			require.False(t, diags.HasErrors(), "%s\n%s", diags, output)

			body, ok := file.Body.(*hclsyntax.Body)
			require.True(t, ok)

			for _, blockType := range tc.blocks {
				index := slices.IndexFunc(body.Blocks, func(block *hclsyntax.Block) bool {
					return block.Type == blockType
				})
				require.NotEqual(t, -1, index, "no %s block in\n%s", blockType, output)

				body = body.Blocks[index].Body
			}

			require.Contains(t, body.Attributes, tc.attribute)

			value, diags := body.Attributes[tc.attribute].Expr.Value(nil)
			require.False(t, diags.HasErrors(), "%s", diags)

			encoded, err := ctyjson.Marshal(value, value.Type())
			require.NoError(t, err)
			assert.JSONEq(t, tc.expected, string(encoded))
		})
	}
}

func TestFmtGeneratedFile(t *testing.T) {
	t.Parallel()

	testDir := helpers.TmpDirWOSymlinks(t)

	bTrue := true
	bFalse := false

	testCases := []struct {
		fmt      *bool
		name     string
		path     string
		contents string
		expected string
		ifExists codegen.GenerateConfigExists
		disabled bool
	}{
		{
			name:     "fmt-simple-hcl-file",
			fmt:      &bTrue,
			path:     fmt.Sprintf("%s/%s", testDir, "fmt_simple.hcl"),
			contents: "variable \"msg\"{\ntype=string\n  default=\"hello\"\n}\n",
			expected: "variable \"msg\" {\n  type    = string\n  default = \"hello\"\n}\n",
			ifExists: codegen.ExistsError,
		},
		{
			name:     "fmt-hcl-file-by-default",
			path:     fmt.Sprintf("%s/%s", testDir, "fmt_hcl_file_by_default.hcl"),
			contents: "variable \"msg\"{\ntype=string\n  default=\"hello\"\n}\n",
			expected: "variable \"msg\" {\n  type    = string\n  default = \"hello\"\n}\n",
			ifExists: codegen.ExistsError,
		},
		{
			name:     "ignore-hcl-fmt",
			fmt:      &bFalse,
			path:     fmt.Sprintf("%s/%s", testDir, "ignore_hcl_fmt.hcl"),
			contents: "variable \"msg\"{\ntype=string\n  default=\"hello\"\n}\n",
			expected: "variable \"msg\"{\ntype=string\n  default=\"hello\"\n}\n",
			ifExists: codegen.ExistsError,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			config := codegen.GenerateConfig{
				Path:             tc.path,
				IfExists:         tc.ifExists,
				CommentPrefix:    "",
				DisableSignature: true,
				Contents:         tc.contents,
				Disable:          tc.disabled,
				HclFmt:           tc.fmt,
			}

			l := logger.CreateLogger()
			err := codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config)
			require.NoError(t, err)

			assert.FileExists(t, tc.path)

			fileContent, err := os.ReadFile(tc.path)
			require.NoError(t, err)

			assert.Equal(t, tc.expected, string(fileContent))
		})
	}
}

func TestGenerateDisabling(t *testing.T) {
	t.Parallel()

	testDir := helpers.TmpDirWOSymlinks(t)

	testCases := []struct {
		name     string
		path     string
		contents string
		ifExists codegen.GenerateConfigExists
		disabled bool
	}{
		{
			name:     "generate-disabled-true",
			path:     fmt.Sprintf("%s/%s", testDir, "disabled_true"),
			contents: "this file should not be generated",
			ifExists: codegen.ExistsError,
			disabled: true,
		},
		{
			name:     "generate-disabled-false",
			path:     fmt.Sprintf("%s/%s", testDir, "disabled_false"),
			contents: "this file should be generated",
			ifExists: codegen.ExistsError,
			disabled: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			config := codegen.GenerateConfig{
				Path:             tc.path,
				IfExists:         tc.ifExists,
				CommentPrefix:    "",
				DisableSignature: false,
				Contents:         tc.contents,
				Disable:          tc.disabled,
			}

			l := logger.CreateLogger()
			err := codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config)
			require.NoError(t, err)

			if tc.disabled {
				assert.NoFileExists(t, tc.path)
			} else {
				assert.FileExists(t, tc.path)
			}
		})
	}
}

func TestReplaceAllCommasOutsideQuotesWithNewLines(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:  "happy-path-basic-replacement",
			input: `key=value,another=value,third=value`,
			expected: `key=value
another=value
third=value`,
		},
		{
			name:  "comma-inside-quotes",
			input: `key="value,with,commas",another=value`,
			expected: `key="value,with,commas"
another=value`,
		},
		{
			name:  "mixed-quotes-and-commas",
			input: `key="value,with,commas",simple=value,quoted="hello,world"`,
			expected: `key="value,with,commas"
simple=value
quoted="hello,world"`,
		},
		{
			name:     "empty-string",
			input:    ``,
			expected: ``,
		},
		{
			name:     "no-commas",
			input:    `key=value`,
			expected: `key=value`,
		},
		{
			name:  "comma-inside-list-expression",
			input: `transitive_tag_keys=["Project","Projects"],role_arn="test-role"`,
			expected: `transitive_tag_keys=["Project","Projects"]
role_arn="test-role"`,
		},
		{
			name:  "comma-inside-object-expression",
			input: `config={env="prod",team="platform"},enabled=true`,
			expected: `config={env="prod",team="platform"}
enabled=true`,
		},
		{
			name:  "comma-inside-nested-list-and-object",
			input: `config={tags=["a","b"],env="prod"},enabled=true`,
			expected: `config={tags=["a","b"],env="prod"}
enabled=true`,
		},
		{
			name:  "mixed-quotes-lists-and-top-level-commas",
			input: `message="hello,world",tags=["a","b"],enabled=true`,
			expected: `message="hello,world"
tags=["a","b"]
enabled=true`,
		},
		{
			name:  "nested-object-containing-list",
			input: `assume_role={policy_arns=["arn:1","arn:2"],session_name="test"},region="us-east-1"`,
			expected: `assume_role={policy_arns=["arn:1","arn:2"],session_name="test"}
region="us-east-1"`,
		},
		{
			name:  "comma-inside-function-call",
			input: `tags=merge({a="1"},{b="2"}),enabled=true`,
			expected: `tags=merge({a="1"},{b="2"})
enabled=true`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			actual := codegen.ReplaceAllCommasOutsideQuotesWithNewLines(tc.input)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

// TestWriteToFileOverwritesReadOnlyTarget verifies that overwrite modes replace
// an existing target even when CAS materialized it as a read-only file.
func TestWriteToFileOverwritesReadOnlyTarget(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("read-only permission bits are not meaningfully observable on Windows")
	}

	testDir := helpers.TmpDirWOSymlinks(t)

	existingBody := "terraform {\n  required_version = \">= 1.0.0\"\n}\n"
	generatedBody := "terraform {\n  required_version = \">= 1.3.0\"\n}\n"

	testCases := []struct {
		name             string
		existingContents string
		contents         string
		commentPrefix    string
		ifExists         codegen.GenerateConfigExists
		existingPerms    os.FileMode
		disableSignature bool
	}{
		{
			name:             "overwrite-read-only-existing-file",
			existingContents: existingBody,
			contents:         generatedBody,
			ifExists:         codegen.ExistsOverwrite,
			existingPerms:    0444,
			disableSignature: true,
		},
		{
			name:             "overwrite-writable-existing-file",
			existingContents: existingBody,
			contents:         generatedBody,
			ifExists:         codegen.ExistsOverwrite,
			existingPerms:    0644,
			disableSignature: true,
		},
		{
			name:             "overwrite-terragrunt-read-only-generated-file",
			existingContents: codegen.DefaultCommentPrefix + codegen.TerragruntGeneratedSignature + "\n" + existingBody,
			contents:         generatedBody,
			commentPrefix:    codegen.DefaultCommentPrefix,
			ifExists:         codegen.ExistsOverwriteTerragrunt,
			existingPerms:    0444,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(testDir, tc.name+".tf")
			writeFileWithPerms(t, path, tc.existingContents, tc.existingPerms)

			config := codegen.GenerateConfig{
				Path:             path,
				IfExists:         tc.ifExists,
				CommentPrefix:    tc.commentPrefix,
				DisableSignature: tc.disableSignature,
				Contents:         tc.contents,
			}

			l := logger.CreateLogger()
			require.NoError(
				t,
				codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config),
			)

			fileContent, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(fileContent), tc.contents)
			assert.NotContains(t, string(fileContent), ">= 1.0.0")

			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.NotZero(t, info.Mode().Perm()&0200, "regenerated file must be owner-writable")
		})
	}
}

// TestWriteToFileSkipAndErrorLeaveExistingFileIntact verifies that
// non-overwrite modes never remove or modify a pre-existing target.
func TestWriteToFileSkipAndErrorLeaveExistingFileIntact(t *testing.T) {
	t.Parallel()

	testDir := helpers.TmpDirWOSymlinks(t)

	existingBody := "terraform {\n  required_version = \">= 1.0.0\"\n}\n"

	testCases := []struct {
		name     string
		ifExists codegen.GenerateConfigExists
		wantErr  bool
	}{
		{
			name:     "skip-leaves-existing-file",
			ifExists: codegen.ExistsSkip,
		},
		{
			name:     "error-leaves-existing-file",
			ifExists: codegen.ExistsError,
			wantErr:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(testDir, tc.name+".tf")
			writeFileWithPerms(t, path, existingBody, 0444)

			config := codegen.GenerateConfig{
				Path:             path,
				IfExists:         tc.ifExists,
				DisableSignature: true,
				Contents:         "terraform {}\n",
			}

			l := logger.CreateLogger()
			writeErr := codegen.WriteToFile(
				t.Context(),
				l,
				venvtest.NewOSWithEmptyEnv(),
				"",
				&config,
			)

			if tc.wantErr {
				var existsErr codegen.GenerateFileExistsError

				require.ErrorAs(t, writeErr, &existsErr)
			}

			if !tc.wantErr {
				require.NoError(t, writeErr)
			}

			fileContent, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, existingBody, string(fileContent), "existing file must stay intact")
		})
	}
}

// TestWriteToFileOverwriteDoesNotMutateHardlinkedStore verifies that
// overwriting a target hard-linked into the CAS store breaks the link instead
// of mutating the shared blob.
func TestWriteToFileOverwriteDoesNotMutateHardlinkedStore(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("read-only permission bits are not meaningfully observable on Windows")
	}

	testDir := helpers.TmpDirWOSymlinks(t)

	storePath := filepath.Join(testDir, "store-blob")
	targetPath := filepath.Join(testDir, "versions.tf")
	storeContents := "terraform {\n  required_version = \">= 1.0.0\"\n}\n"

	writeFileWithPerms(t, storePath, storeContents, 0444)
	require.NoError(t, os.Link(storePath, targetPath))

	storeInfoBefore, err := os.Stat(storePath)
	require.NoError(t, err)

	config := codegen.GenerateConfig{
		Path:             targetPath,
		IfExists:         codegen.ExistsOverwrite,
		DisableSignature: true,
		Contents:         "terraform {\n  required_version = \">= 1.3.0\"\n}\n",
	}

	l := logger.CreateLogger()
	require.NoError(
		t,
		codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config),
	)

	storeContentAfter, err := os.ReadFile(storePath)
	require.NoError(t, err)
	assert.Equal(t, storeContents, string(storeContentAfter), "store blob content must stay intact")

	storeInfoAfter, err := os.Stat(storePath)
	require.NoError(t, err)
	assert.Equal(
		t,
		os.FileMode(0444),
		storeInfoAfter.Mode().Perm(),
		"store blob must stay read-only",
	)

	targetInfo, err := os.Stat(targetPath)
	require.NoError(t, err)
	assert.False(t, os.SameFile(storeInfoBefore, targetInfo),
		"target must get a fresh inode instead of sharing the store blob")

	targetContent, err := os.ReadFile(targetPath)
	require.NoError(t, err)
	assert.Contains(t, string(targetContent), ">= 1.3.0")
}

// createErrorFS refuses to create a file, standing in for a destination the
// process may read but cannot write into.
type createErrorFS struct {
	vfs.FS
	err error
}

func (f *createErrorFS) OpenFile(name string, flag int, perm os.FileMode) (vfs.File, error) {
	if flag&os.O_CREATE != 0 {
		return nil, f.err
	}

	return f.FS.OpenFile(name, flag, perm)
}

// TestWriteToFileKeepsGeneratedFilePrivate covers the mode a generate block's
// output lands with. A generate block is where backend and provider credentials
// get written, so no other user on the machine may read it, whatever umask the
// run happened to inherit.
func TestWriteToFileKeepsGeneratedFilePrivate(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("read-only permission bits are not meaningfully observable on Windows")
	}

	path := filepath.Join(helpers.TmpDirWOSymlinks(t), "backend.tf")

	config := codegen.GenerateConfig{
		Path:             path,
		IfExists:         codegen.ExistsOverwrite,
		DisableSignature: true,
		Contents:         "terraform {\n  required_version = \">= 1.0.0\"\n}\n",
	}

	l := logger.CreateLogger()
	require.NoError(
		t,
		codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config),
	)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
}

// TestWriteToFileFailedWriteLeavesExistingFile covers a generation that cannot
// get its contents onto disk. The file it was going to overwrite is the one the
// module is still configured with, so a run that gets nowhere has to leave it.
func TestWriteToFileFailedWriteLeavesExistingFile(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("read-only permission bits are not meaningfully observable on Windows")
	}

	existing := "terraform {\n  required_version = \">= 1.0.0\"\n}\n"

	path := filepath.Join(helpers.TmpDirWOSymlinks(t), "versions.tf")

	// Read-only is how a previous run leaves a file it materialized from the
	// content store, so the surviving file is one this run could not have
	// written over in place.
	writeFileWithPerms(t, path, existing, 0444)

	v := venvtest.NewOSWithEmptyEnv().
		WithFS(&createErrorFS{FS: vfs.NewOSFS(), err: os.ErrPermission})

	config := codegen.GenerateConfig{
		Path:             path,
		IfExists:         codegen.ExistsOverwrite,
		DisableSignature: true,
		Contents:         "terraform {\n  required_version = \">= 1.3.0\"\n}\n",
	}

	l := logger.CreateLogger()
	require.ErrorIs(
		t,
		codegen.WriteToFile(t.Context(), l, v, "", &config),
		os.ErrPermission,
	)

	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, existing, string(contents))
}

// TestWriteToFileCreatesParentDirs covers a generate block whose path names a
// subdirectory the module does not have, such as a "generated" directory that a
// prior run created and the user then deleted.
func TestWriteToFileCreatesParentDirs(t *testing.T) {
	t.Parallel()

	contents := "terraform {\n  required_version = \">= 1.0\"\n}\n"

	for _, tc := range []struct {
		name      string
		withStore bool
	}{
		{name: "without a content store"},
		{name: "with a content store", withStore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			testDir := helpers.TmpDirWOSymlinks(t)

			config := codegen.GenerateConfig{
				Path:             filepath.Join("generated", "provider.tf"),
				IfExists:         codegen.ExistsOverwrite,
				DisableSignature: true,
				Contents:         contents,
			}

			var opts []codegen.WriteOption
			if tc.withStore {
				opts = append(opts, codegen.WithContentStore(newTestContentStore(t, testDir)))
			}

			l := logger.CreateLogger()
			require.NoError(t, codegen.WriteToFile(
				t.Context(), l, venvtest.NewOSWithEmptyEnv(), testDir, &config, opts...,
			))

			written, err := os.ReadFile(filepath.Join(testDir, "generated", "provider.tf"))
			require.NoError(t, err)
			assert.Equal(t, contents, string(written))
		})
	}
}

// TestWriteToFileTargetIsDirectory verifies that a directory at the target
// path still produces an error instead of being removed.
func TestWriteToFileTargetIsDirectory(t *testing.T) {
	t.Parallel()

	testDir := helpers.TmpDirWOSymlinks(t)

	targetPath := filepath.Join(testDir, "versions.tf")
	require.NoError(t, os.Mkdir(targetPath, 0755))

	config := codegen.GenerateConfig{
		Path:             targetPath,
		IfExists:         codegen.ExistsOverwrite,
		DisableSignature: true,
		Contents:         "terraform {}\n",
	}

	l := logger.CreateLogger()
	require.Error(t, codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config))
	assert.DirExists(t, targetPath)
}

// TestWriteToFileDisabledRemovesReadOnlyFile verifies that the if_disabled
// remove path handles a read-only target.
func TestWriteToFileDisabledRemovesReadOnlyFile(t *testing.T) {
	t.Parallel()

	testDir := helpers.TmpDirWOSymlinks(t)

	targetPath := filepath.Join(testDir, "versions.tf")
	writeFileWithPerms(t, targetPath, "terraform {}\n", 0444)

	config := codegen.GenerateConfig{
		Path:       targetPath,
		IfExists:   codegen.ExistsOverwrite,
		Contents:   "terraform {}\n",
		Disable:    true,
		IfDisabled: codegen.DisabledRemove,
	}

	l := logger.CreateLogger()
	require.NoError(
		t,
		codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config),
	)
	assert.NoFileExists(t, targetPath)
}

// requiredVersionBody is a small valid HCL body reused by the if_exists test fixtures below.
const requiredVersionBody = "terraform {\n  required_version = \">= 1.0.0\"\n}\n"

// TestWriteToFileOverwriteTerragruntOrSkip verifies that overwrite_terragrunt_or_skip behaves
// exactly like overwrite_terragrunt, except that a file terragrunt did not generate is left
// alone instead of producing an error.
func TestWriteToFileOverwriteTerragruntOrSkip(t *testing.T) {
	t.Parallel()

	testDir := helpers.TmpDirWOSymlinks(t)

	generatedByTerragrunt := codegen.DefaultCommentPrefix + codegen.TerragruntGeneratedSignature +
		"\n" + requiredVersionBody
	handWritten := requiredVersionBody

	testCases := []struct {
		name string
		// existing is the file already at the target path. Empty means no file exists yet.
		existing string
		// wantRegenerated is true when the new contents are expected to replace the file.
		wantRegenerated bool
	}{
		{
			name:            "no-existing-file-is-generated",
			existing:        "",
			wantRegenerated: true,
		},
		{
			name:            "terragrunt-generated-file-is-overwritten",
			existing:        generatedByTerragrunt,
			wantRegenerated: true,
		},
		{
			name:            "hand-written-file-is-left-alone",
			existing:        handWritten,
			wantRegenerated: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(testDir, tc.name+".tf")
			if tc.existing != "" {
				writeFileWithPerms(t, path, tc.existing, 0644)
			}

			config := codegen.GenerateConfig{
				Path:          path,
				IfExists:      codegen.ExistsOverwriteTerragruntOrSkip,
				CommentPrefix: codegen.DefaultCommentPrefix,
				Contents:      "terraform {}\n",
			}

			l := logger.CreateLogger()
			require.NoError(t, codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config))

			fileContent, err := os.ReadFile(path)
			require.NoError(t, err)

			if tc.wantRegenerated {
				assert.Contains(t, string(fileContent), "terraform {}")
			} else {
				assert.Equal(
					t,
					tc.existing,
					string(fileContent),
					"a file terragrunt did not generate must stay intact",
				)
			}
		})
	}
}

// TestWriteToFileOverwriteTerragruntStillErrorsOnHandWrittenFile pins the behavior that
// overwrite_terragrunt_or_skip departs from, so the two values cannot silently converge.
func TestWriteToFileOverwriteTerragruntStillErrorsOnHandWrittenFile(t *testing.T) {
	t.Parallel()

	testDir := helpers.TmpDirWOSymlinks(t)
	handWritten := requiredVersionBody

	path := filepath.Join(testDir, "hand-written.tf")
	writeFileWithPerms(t, path, handWritten, 0644)

	config := codegen.GenerateConfig{
		Path:          path,
		IfExists:      codegen.ExistsOverwriteTerragrunt,
		CommentPrefix: codegen.DefaultCommentPrefix,
		Contents:      "terraform {}\n",
	}

	l := logger.CreateLogger()

	var existsErr codegen.GenerateFileExistsError

	require.ErrorAs(t, codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config), &existsErr)

	fileContent, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, handWritten, string(fileContent))
}

func TestGenerateConfigExistsFromString(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		input    string
		expected codegen.GenerateConfigExists
		wantErr  bool
	}{
		{name: "error", input: codegen.ExistsErrorStr, expected: codegen.ExistsError},
		{name: "skip", input: codegen.ExistsSkipStr, expected: codegen.ExistsSkip},
		{name: "overwrite", input: codegen.ExistsOverwriteStr, expected: codegen.ExistsOverwrite},
		{
			name:     "overwrite_terragrunt",
			input:    codegen.ExistsOverwriteTerragruntStr,
			expected: codegen.ExistsOverwriteTerragrunt,
		},
		{
			name:     "overwrite_terragrunt_or_skip",
			input:    codegen.ExistsOverwriteTerragruntOrSkipStr,
			expected: codegen.ExistsOverwriteTerragruntOrSkip,
		},
		{
			name:     "unknown",
			input:    "not_a_real_value",
			expected: codegen.ExistsUnknown,
			wantErr:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			actual, err := codegen.GenerateConfigExistsFromString(tc.input)

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tc.expected, actual)
		})
	}
}

// TestWriteToFileSignatureWithoutTrailingNewline verifies that a generated
// file consisting of nothing but the signature line, with no trailing newline,
// is still recognized as terragrunt-generated.
func TestWriteToFileSignatureWithoutTrailingNewline(t *testing.T) {
	t.Parallel()

	testDir := helpers.TmpDirWOSymlinks(t)

	signatureOnly := codegen.DefaultCommentPrefix + codegen.TerragruntGeneratedSignature

	testCases := []struct {
		name    string
		disable bool
	}{
		{
			name:    "overwrite-terragrunt-regenerates",
			disable: false,
		},
		{
			name:    "remove-terragrunt-removes",
			disable: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(testDir, tc.name+".tf")
			require.NoError(t, os.WriteFile(path, []byte(signatureOnly), 0644))

			config := codegen.GenerateConfig{
				Path:          path,
				IfExists:      codegen.ExistsOverwriteTerragrunt,
				IfDisabled:    codegen.DisabledRemoveTerragrunt,
				CommentPrefix: codegen.DefaultCommentPrefix,
				Contents:      "terraform {}\n",
				Disable:       tc.disable,
			}

			l := logger.CreateLogger()
			require.NoError(
				t,
				codegen.WriteToFile(t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config),
			)

			if tc.disable {
				assert.NoFileExists(t, path)

				return
			}

			fileContent, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(fileContent), "terraform {}")
		})
	}
}

// TestWriteToFileUnsignedFileWithoutTrailingNewline verifies that files
// without the signature are still refused by the terragrunt-only modes, even
// when they lack a trailing newline for the first line read to terminate on.
func TestWriteToFileUnsignedFileWithoutTrailingNewline(t *testing.T) {
	t.Parallel()

	testDir := helpers.TmpDirWOSymlinks(t)

	testCases := []struct {
		name     string
		contents string
		disable  bool
	}{
		{
			name:     "overwrite-terragrunt-rejects-empty-file",
			contents: "",
			disable:  false,
		},
		{
			name:     "overwrite-terragrunt-rejects-foreign-file",
			contents: "terraform {}",
			disable:  false,
		},
		{
			name:     "remove-terragrunt-rejects-empty-file",
			contents: "",
			disable:  true,
		},
		{
			name:     "remove-terragrunt-rejects-foreign-file",
			contents: "terraform {}",
			disable:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(testDir, tc.name+".tf")
			require.NoError(t, os.WriteFile(path, []byte(tc.contents), 0644))

			config := codegen.GenerateConfig{
				Path:          path,
				IfExists:      codegen.ExistsOverwriteTerragrunt,
				IfDisabled:    codegen.DisabledRemoveTerragrunt,
				CommentPrefix: codegen.DefaultCommentPrefix,
				Contents:      "terraform {\n  required_version = \">= 1.0.0\"\n}\n",
				Disable:       tc.disable,
			}

			l := logger.CreateLogger()
			writeErr := codegen.WriteToFile(
				t.Context(),
				l,
				venvtest.NewOSWithEmptyEnv(),
				"",
				&config,
			)

			if tc.disable {
				var removeErr codegen.GenerateFileRemoveError

				require.ErrorAs(t, writeErr, &removeErr)
			}

			if !tc.disable {
				var existsErr codegen.GenerateFileExistsError

				require.ErrorAs(t, writeErr, &existsErr)
			}

			fileContent, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.contents, string(fileContent), "existing file must stay intact")
		})
	}
}

// TestWriteToFileWithContentStoreDeduplicates verifies that two targets
// generated from the same contents end up sharing one read-only inode.
func TestWriteToFileWithContentStoreDeduplicates(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("read-only permission bits are not meaningfully observable on Windows")
	}

	testDir := helpers.TmpDirWOSymlinks(t)
	store := newTestContentStore(t, testDir)
	contents := "terraform {\n  required_version = \">= 1.3.0\"\n}\n"

	first := filepath.Join(testDir, "unit-a", "versions.tf")
	second := filepath.Join(testDir, "unit-b", "versions.tf")

	for _, path := range []string{first, second} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))

		config := codegen.GenerateConfig{
			Path:             path,
			IfExists:         codegen.ExistsOverwrite,
			DisableSignature: true,
			Contents:         contents,
		}

		l := logger.CreateLogger()
		require.NoError(t, codegen.WriteToFile(
			t.Context(),
			l,
			venvtest.NewOSWithEmptyEnv(),
			"",
			&config,
			codegen.WithContentStore(store),
		))
	}

	firstInfo, err := os.Stat(first)
	require.NoError(t, err)

	secondInfo, err := os.Stat(second)
	require.NoError(t, err)

	assert.True(t, os.SameFile(firstInfo, secondInfo),
		"identical generated contents must share one inode")
	assert.Equal(t, os.FileMode(0400), firstInfo.Mode().Perm(),
		"deduplicated files must be read-only so an edit cannot reach the store")

	firstContents, err := os.ReadFile(first)
	require.NoError(t, err)
	assert.Equal(t, contents, string(firstContents))
}

// TestWriteToFileWithContentStoreMutableOptsOut verifies that a generate block
// asking for mutability gets a private, writable file even when a store is
// available.
func TestWriteToFileWithContentStoreMutableOptsOut(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("read-only permission bits are not meaningfully observable on Windows")
	}

	testDir := helpers.TmpDirWOSymlinks(t)
	store := newTestContentStore(t, testDir)
	contents := "terraform {\n  required_version = \">= 1.3.0\"\n}\n"

	shared := filepath.Join(testDir, "unit-a", "versions.tf")
	private := filepath.Join(testDir, "unit-b", "versions.tf")

	for _, tc := range []struct {
		mutable *bool
		path    string
	}{
		{path: shared},
		{path: private, mutable: new(true)},
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(tc.path), 0755))

		config := codegen.GenerateConfig{
			Path:             tc.path,
			IfExists:         codegen.ExistsOverwrite,
			DisableSignature: true,
			Contents:         contents,
			Mutable:          tc.mutable,
		}

		l := logger.CreateLogger()
		require.NoError(t, codegen.WriteToFile(
			t.Context(),
			l,
			venvtest.NewOSWithEmptyEnv(),
			"",
			&config,
			codegen.WithContentStore(store),
		))
	}

	sharedInfo, err := os.Stat(shared)
	require.NoError(t, err)

	privateInfo, err := os.Stat(private)
	require.NoError(t, err)

	assert.False(t, os.SameFile(sharedInfo, privateInfo),
		"a mutable generate block must not share an inode with the store")
	assert.NotZero(t, privateInfo.Mode().Perm()&0200, "a mutable generate block must stay writable")
}

// TestWriteToFileWithContentStoreRegeneratesChangedContents verifies that
// changing the contents replaces the link rather than writing through it into
// the shared store, which every other unit on the old blob still reads.
func TestWriteToFileWithContentStoreRegeneratesChangedContents(t *testing.T) {
	t.Parallel()

	v := venvtest.NewOSWithEmptyEnv()
	testDir := helpers.TmpDirWOSymlinks(t)
	store := newTestContentStore(t, testDir)
	targetPath := filepath.Join(testDir, "versions.tf")

	var firstGenerated []byte

	for _, version := range []string{">= 1.0.0", ">= 1.3.0"} {
		config := codegen.GenerateConfig{
			Path:             targetPath,
			IfExists:         codegen.ExistsOverwrite,
			DisableSignature: true,
			Contents:         fmt.Sprintf("terraform {\n  required_version = %q\n}\n", version),
		}

		l := logger.CreateLogger()
		require.NoError(t, codegen.WriteToFile(
			t.Context(), l, v, "", &config, codegen.WithContentStore(store),
		))

		if firstGenerated == nil {
			generated, err := os.ReadFile(targetPath)
			require.NoError(t, err)

			firstGenerated = generated
		}
	}

	targetContents, err := os.ReadFile(targetPath)
	require.NoError(t, err)
	assert.Contains(t, string(targetContents), ">= 1.3.0")

	storedFirst, err := store.Read(v, cas.HashSHA256.Sum(firstGenerated))
	require.NoError(t, err)
	assert.Equal(t, firstGenerated, storedFirst, "the superseded blob must survive intact")
}

// TestWriteToFileOverwritesDanglingSymlink verifies that a target occupied by a
// symlink pointing nowhere is replaced rather than followed, which would try to
// create the symlink's missing destination instead of the generated file.
func TestWriteToFileOverwritesDanglingSymlink(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("creating symlinks requires elevated privileges on Windows")
	}

	testDir := helpers.TmpDirWOSymlinks(t)
	contents := "provider \"null\" {\n}\n"

	for _, tc := range []struct {
		mutable  *bool
		name     string
		useStore bool
	}{
		{name: "mutable", mutable: new(true), useStore: true},
		{name: "immutable", useStore: true},
		{name: "no-store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			targetDir := filepath.Join(testDir, tc.name)
			require.NoError(t, os.MkdirAll(targetDir, 0755))

			targetPath := filepath.Join(targetDir, "provider.tf")
			require.NoError(t, os.Symlink(filepath.Join(targetDir, "nonexistent.tf"), targetPath))

			config := codegen.GenerateConfig{
				Path:             targetPath,
				IfExists:         codegen.ExistsOverwrite,
				DisableSignature: true,
				Contents:         contents,
				Mutable:          tc.mutable,
			}

			opts := []codegen.WriteOption{}
			if tc.useStore {
				opts = append(opts, codegen.WithContentStore(newTestContentStore(t, targetDir)))
			}

			l := logger.CreateLogger()
			require.NoError(t, codegen.WriteToFile(
				t.Context(), l, venvtest.NewOSWithEmptyEnv(), "", &config, opts...,
			))

			info, err := os.Lstat(targetPath)
			require.NoError(t, err)
			assert.Zero(t, info.Mode()&os.ModeSymlink, "the dangling symlink must be replaced")

			generated, err := os.ReadFile(targetPath)
			require.NoError(t, err)
			assert.Equal(t, contents, string(generated))
		})
	}
}

// TestWriteToFileSymlinkIsNotTerragruntGenerated verifies that the
// terragrunt-only modes refuse a symlinked target. Terragrunt never generates a
// symlink, and reading through one would check the destination's signature
// while the write replaces the link.
func TestWriteToFileSymlinkIsNotTerragruntGenerated(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("creating symlinks requires elevated privileges on Windows")
	}

	testDir := helpers.TmpDirWOSymlinks(t)
	signature := codegen.DefaultCommentPrefix + codegen.TerragruntGeneratedSignature + "\n"

	for _, tc := range []struct {
		name        string
		destination string
		disable     bool
	}{
		{name: "overwrite-terragrunt-refuses-dangling"},
		{name: "remove-terragrunt-refuses-dangling", disable: true},
		{name: "overwrite-terragrunt-refuses-generated-destination", destination: signature},
		{name: "remove-terragrunt-refuses-generated-destination", destination: signature, disable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			targetDir := filepath.Join(testDir, tc.name)
			require.NoError(t, os.MkdirAll(targetDir, 0755))

			destinationPath := filepath.Join(targetDir, "destination.tf")
			if tc.destination != "" {
				require.NoError(t, os.WriteFile(destinationPath, []byte(tc.destination), 0644))
			}

			targetPath := filepath.Join(targetDir, "provider.tf")
			require.NoError(t, os.Symlink(destinationPath, targetPath))

			config := codegen.GenerateConfig{
				Path:          targetPath,
				IfExists:      codegen.ExistsOverwriteTerragrunt,
				IfDisabled:    codegen.DisabledRemoveTerragrunt,
				CommentPrefix: codegen.DefaultCommentPrefix,
				Contents:      "provider \"null\" {\n}\n",
				Disable:       tc.disable,
			}

			l := logger.CreateLogger()
			writeErr := codegen.WriteToFile(
				t.Context(),
				l,
				venvtest.NewOSWithEmptyEnv(),
				"",
				&config,
			)

			if tc.disable {
				var removeErr codegen.GenerateFileRemoveError

				require.ErrorAs(t, writeErr, &removeErr)
			}

			if !tc.disable {
				var existsErr codegen.GenerateFileExistsError

				require.ErrorAs(t, writeErr, &existsErr)
			}

			info, err := os.Lstat(targetPath)
			require.NoError(t, err)
			assert.NotZero(t, info.Mode()&os.ModeSymlink, "the symlink must be left alone")

			if tc.destination != "" {
				destination, err := os.ReadFile(destinationPath)
				require.NoError(t, err)
				assert.Equal(
					t,
					tc.destination,
					string(destination),
					"the destination must stay intact",
				)
			}
		})
	}
}

// newTestContentStore returns a store rooted under dir so tests never touch the
// user's real CAS.
func newTestContentStore(t *testing.T, dir string) *cas.Content {
	t.Helper()

	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(filepath.Join(dir, "cas")))
	require.NoError(t, err)

	return cas.NewContent(c.BlobStore())
}

// writeFileWithPerms writes contents first and tightens permissions afterwards
// so read-only fixtures still receive their contents.
func writeFileWithPerms(t *testing.T, path, contents string, perms os.FileMode) {
	t.Helper()

	require.NoError(t, os.WriteFile(path, []byte(contents), 0644))
	require.NoError(t, os.Chmod(path, perms))
}

func TestGenerateConfigDisabledFromString(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		input    string
		expected codegen.GenerateConfigDisabled
		wantErr  bool
	}{
		{name: "skip", input: "skip", expected: codegen.DisabledSkip},
		{name: "remove", input: "remove", expected: codegen.DisabledRemove},
		{
			name:     "remove_terragrunt",
			input:    "remove_terragrunt",
			expected: codegen.DisabledRemoveTerragrunt,
		},
		{name: "invalid", input: "invalid", expected: codegen.DisabledUnknown, wantErr: true},
		{name: "true", input: "true", expected: codegen.DisabledUnknown, wantErr: true},
		{name: "empty", input: "", expected: codegen.DisabledUnknown, wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := codegen.GenerateConfigDisabledFromString(tc.input)
			assert.Equal(t, tc.expected, got)

			if tc.wantErr {
				var target codegen.UnknownGenerateIfDisabledVal
				require.ErrorAs(t, err, &target)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRemoteStateConfigToTerraformCodeRejectsKeysThatNormalizeToTheSameString(t *testing.T) {
	t.Parallel()

	_, err := codegen.RemoteStateConfigToTerraformCode(
		"s3",
		map[string]any{"tags": map[string]any{"\u00e9": "a", "e\u0301": "b"}},
		map[string]any{},
	)
	require.ErrorAs(t, err, new(ctyhelper.JSONKeyCollisionError))
}
