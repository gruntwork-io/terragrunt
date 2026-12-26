package valuesblock_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/gruntwork-io/terragrunt/internal/valuesblock"
	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/patch"
	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/upstream/lang"
	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/upstream/lang/marks"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
)

const validatedDecls = `values {
  value "name" {
    type = string

    validation {
      condition     = length(values.name) <= 8
      error_message = "The name must be at most 8 characters, not ${length(values.name)}."
    }

    validation {
      condition     = can(regex("^[a-z-]+$", values["name"]))
      error_message = "The name must be lowercase letters and dashes."
    }
  }

  value "port" {
    type    = number
    default = 80

    validation {
      condition     = values.port > 0 && values.port < 65536
      error_message = "The port must be between 1 and 65535."
    }
  }

  value "owner" {
    type     = string
    nullable = true

    validation {
      condition     = length(values.owner) > 0
      error_message = "The owner must not be empty."
    }
  }
}`

func TestDecodeValidation(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		check func(t *testing.T, decls *valuesblock.Declarations)
		name  string
		src   string
		want  []wantDiag
	}{
		{
			name: "validation rules in source order",
			src:  validatedDecls,
			check: func(t *testing.T, decls *valuesblock.Declarations) {
				t.Helper()

				name := lookup(t, decls, "name")
				require.Len(t, name.Validations, 2)
				assert.Equal(t, 5, name.Validations[0].DefRange.Start.Line)
				assert.Equal(t, 10, name.Validations[1].DefRange.Start.Line)
				assert.Len(t, lookup(t, decls, "port").Validations, 1)
			},
		},
		{
			name: "missing condition and error message",
			src: `values {
  value "a" {
    validation {}
  }
}`,
			want: []wantDiag{
				{summary: "Missing required argument", line: 3},
				{summary: "Missing required argument", line: 3},
			},
			check: func(t *testing.T, decls *valuesblock.Declarations) {
				t.Helper()
				assert.Empty(t, lookup(t, decls, "a").Validations)
			},
		},
		{
			name: "condition that does not read the value",
			src: `values {
  value "a" {
    validation {
      condition     = true
      error_message = "Never."
    }
  }
}`,
			want: []wantDiag{{
				summary: "Invalid validation condition",
				detail:  `The condition of a validation rule of value "a" must read "values.a", the value it checks.`,
				line:    4,
			}},
		},
		{
			name: "references to anything but the value",
			src: `values {
  value "a" {
    validation {
      condition     = values.a != values.b && values.a != local.c
      error_message = "Not ${dependency.d.outputs.e}."
    }
  }
  value "b" {}
}`,
			want: []wantDiag{
				{
					summary: "Invalid reference in validation rule",
					detail:  `A validation rule of value "a" can read only "values.a".`,
					line:    4,
				},
				{summary: "Invalid reference in validation rule", line: 4},
				{summary: "Invalid reference in validation rule", line: 5},
			},
		},
		{
			name: "bare values",
			src: `values {
  value "a" {
    validation {
      condition     = length(values) > 0 && values.a != ""
      error_message = "Empty."
    }
  }
}`,
			want: []wantDiag{{summary: "Invalid reference in validation rule", line: 4}},
		},
		{
			name: "function that is not an OpenTofu function or reads files",
			src: `values {
  value "a" {
    validation {
      condition     = fileexists(values.a) || get_env(values.a) != ""
      error_message = "Missing."
    }
  }
}`,
			want: []wantDiag{
				{summary: "Call to unknown function", line: 4},
				{summary: "Call to unknown function", line: 4},
			},
		},
		{
			name: "attribute the type does not have",
			src: `values {
  value "a" {
    type = object({ b = string })

    validation {
      condition     = values.a.c != ""
      error_message = "Empty."
    }
  }
}`,
			want: []wantDiag{{summary: "Unsupported attribute", line: 6}},
		},
		{
			name: "condition that can't return a bool and error message that can't be a string",
			src: `values {
  value "a" {
    validation {
      condition     = [values.a]
      error_message = ["Wrong."]
    }
  }
}`,
			want: []wantDiag{
				{
					summary: "Invalid validation condition",
					detail:  "The condition must return true or false, not tuple.",
					line:    4,
				},
				{
					summary: "Invalid error message",
					detail:  "The error message must be a string, not tuple.",
					line:    5,
				},
			},
		},
		{
			name: "default that fails a validation rule",
			src: `values {
  value "size" {
    type    = string
    default = "huge"

    validation {
      condition     = contains(["small", "large"], values.size)
      error_message = "The size must be small or large, not ${values.size}."
    }
  }
}`,
			want: []wantDiag{{
				summary: `Invalid default for value "size"`,
				detail:  "The size must be small or large, not huge.\n\nThis was checked by the validation rule on line 6.",
				line:    4,
			}},
			check: func(t *testing.T, decls *valuesblock.Declarations) {
				t.Helper()

				size := lookup(t, decls, "size")
				require.NotNil(t, size.Default)
				assert.False(t, size.Default.IsKnown())
			},
		},
		{
			name: "null default that the condition can't read",
			src: `values {
  value "owner" {
    type     = string
    default  = null
    nullable = true

    validation {
      condition     = length(values.owner) > 0
      error_message = "Empty."
    }
  }
}`,
			want: []wantDiag{{
				summary: `Invalid default for value "owner"`,
				detail: "The condition failed to evaluate: Invalid function argument: Invalid value for \"value\" " +
					"parameter: argument must not be null.\n\nThis was checked by the validation rule on line 7.",
				line: 4,
			}},
		},
		{
			name: "default that passes",
			src: `values {
  value "size" {
    default = "small"

    validation {
      condition     = values.size == "small"
      error_message = "Not small."
    }
  }
}`,
			check: func(t *testing.T, decls *valuesblock.Declarations) {
				t.Helper()
				assertValue(t, cty.StringVal("small"), lookup(t, decls, "size").Default)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			decls, diags := valuesblock.Decode(parseHCL(t, tc.src))
			assertDiags(t, tc.want, diags)

			if tc.check != nil {
				tc.check(t, decls)
			}
		})
	}
}

func TestDecodeValidationJSON(t *testing.T) {
	t.Parallel()

	decls, diags := valuesblock.Decode(parseJSON(t, `{
  "values": {
    "value": {
      "name": {
        "type": "string",
        "validation": [
          {"condition": "${values.name != \"\"}", "error_message": "Empty."},
          {"condition": "${length(values.name) < 4}", "error_message": "Too long."}
        ]
      }
    }
  }
}`))
	require.Empty(t, diags)

	supplied := cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("toolong")})

	_, diags = decls.Resolve(valuesblock.SuppliedByAttributes(supplied, nil, hcl.Range{}), reading)
	assertDiags(t, []wantDiag{{
		summary: `Invalid value "name"`,
		detail:  "Too long." + checkedBy("./test.hcl.json:6,23-24"),
	}}, diags)
}

func TestResolveValidation(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		want   cty.Value
		name   string
		supply string
		diags  []wantDiag
	}{
		{
			name:   "values that pass",
			supply: `{ name = "api", port = "8080", owner = "payments" }`,
			want: cty.ObjectVal(map[string]cty.Value{
				"name":  cty.StringVal("api"),
				"port":  cty.NumberIntVal(8080),
				"owner": cty.StringVal("payments"),
			}),
		},
		{
			name: "value that fails one rule",
			supply: `{
  name  = "api"
  port  = 0
  owner = "payments"
}`,
			diags: []wantDiag{{
				summary: `Invalid value "port" for unit "app"`,
				detail:  "The port must be between 1 and 65535." + checkedBy("./test.hcl:20,5-15"),
				line:    3,
			}},
			want: cty.ObjectVal(map[string]cty.Value{
				"name":  cty.StringVal("api"),
				"port":  cty.UnknownVal(cty.Number),
				"owner": cty.StringVal("payments"),
			}),
		},
		{
			name:   "value that fails every rule",
			supply: `{ name = "Payments_API", owner = "payments" }`,
			diags: []wantDiag{
				{
					summary: `Invalid value "name" for unit "app"`,
					detail:  "The name must be at most 8 characters, not 12." + checkedBy("./test.hcl:5,5-15"),
					line:    1,
				},
				{
					summary: `Invalid value "name" for unit "app"`,
					detail:  "The name must be lowercase letters and dashes." + checkedBy("./test.hcl:10,5-15"),
					line:    1,
				},
			},
			want: cty.ObjectVal(map[string]cty.Value{
				"name":  cty.UnknownVal(cty.String),
				"port":  cty.NumberIntVal(80),
				"owner": cty.StringVal("payments"),
			}),
		},
		{
			name:   "default is not checked again",
			supply: `{ name = "api", owner = "payments" }`,
			want: cty.ObjectVal(map[string]cty.Value{
				"name":  cty.StringVal("api"),
				"port":  cty.NumberIntVal(80),
				"owner": cty.StringVal("payments"),
			}),
		},
		{
			name:   "unknown value",
			supply: `{ name = unknown, owner = "payments" }`,
			want: cty.ObjectVal(map[string]cty.Value{
				"name":  cty.UnknownVal(cty.String),
				"port":  cty.NumberIntVal(80),
				"owner": cty.StringVal("payments"),
			}),
		},
		{
			name:   "value that does not convert is not checked",
			supply: `{ name = "api", port = "many", owner = "payments" }`,
			diags:  []wantDiag{{summary: `Invalid value "port" for unit "app"`, line: 1}},
			want: cty.ObjectVal(map[string]cty.Value{
				"name":  cty.StringVal("api"),
				"port":  cty.UnknownVal(cty.Number),
				"owner": cty.StringVal("payments"),
			}),
		},
		{
			name:   "missing value is not checked",
			supply: `{ owner = "payments" }`,
			diags:  []wantDiag{{summary: `Missing required value "name" for unit "app"`, line: 1}},
			want: cty.ObjectVal(map[string]cty.Value{
				"name":  cty.UnknownVal(cty.String),
				"port":  cty.NumberIntVal(80),
				"owner": cty.StringVal("payments"),
			}),
		},
		{
			name:   "null that the condition can't read",
			supply: `{ name = "api", owner = null }`,
			diags: []wantDiag{{
				summary: `Invalid value "owner" for unit "app"`,
				detail: "The condition failed to evaluate: Invalid function argument: Invalid value for \"value\" " +
					"parameter: argument must not be null." +
					checkedBy("./test.hcl:30,5-15"),
				line: 1,
			}},
			want: cty.ObjectVal(map[string]cty.Value{
				"name":  cty.StringVal("api"),
				"port":  cty.NumberIntVal(80),
				"owner": cty.UnknownVal(cty.String),
			}),
		},
	}

	decls := decode(t, validatedDecls)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, diags := decls.Resolve(supplyExpr(t, tc.supply), generating)
			assertDiags(t, tc.diags, diags)
			assertValue(t, tc.want, &got)
		})
	}
}

func TestResolveValidationSanitizesErrorMessage(t *testing.T) {
	t.Parallel()

	decls := decode(t, `values {
  value "name" {
    validation {
      condition     = values.name == "api"
      error_message = "  Use \"api\",\u001b]0;title\u0007 not ${values.name}.\n"
    }
  }
}`)

	_, diags := decls.Resolve(supplyExpr(t, `{ name = "web\u001b[2J" }`), generating)
	assertDiags(t, []wantDiag{{
		summary: `Invalid value "name" for unit "app"`,
		detail: "Use \"api\",�]0;title� not web�[2J." +
			checkedBy("./test.hcl:3,5-15"),
		line: 1,
	}}, diags)
}

func TestResolveValidationReadsMarkedValues(t *testing.T) {
	t.Parallel()

	decls := decode(t, `values {
  value "name" {
    validation {
      condition     = values.name != "web"
      error_message = "Not ${values.name}."
    }
  }
}`)

	supplied := cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("web").Mark("mark")})

	_, diags := decls.Resolve(valuesblock.SuppliedByAttributes(supplied, nil, hcl.Range{}), reading)
	assertDiags(t, []wantDiag{{
		summary: `Invalid value "name"`,
		detail:  "Not web." + checkedBy("./test.hcl:3,5-15"),
	}}, diags)
}

func TestResolveValidationHidesSensitiveValues(t *testing.T) {
	t.Parallel()

	secret := cty.StringVal("fake-secret").Mark(marks.Sensitive)
	hiddenMessage := "The value fails the condition. " +
		"The error message is not shown because it includes a sensitive value."

	testCases := []struct {
		supplied     cty.Value
		name         string
		condition    string
		errorMessage string
		want         string
	}{
		{
			name:         "error message that reads the value",
			condition:    `values.db == "fake-other"`,
			errorMessage: `"Not ${values.db}."`,
			supplied:     cty.ObjectVal(map[string]cty.Value{"db": secret}),
			want:         hiddenMessage,
		},
		{
			name:         "error message that does not read the value",
			condition:    `values.db == "fake-other"`,
			errorMessage: `"Not the expected password."`,
			supplied:     cty.ObjectVal(map[string]cty.Value{"db": secret}),
			want:         "Not the expected password.",
		},
		{
			name:         "condition that fails to evaluate",
			condition:    `parseint(values.db, 10) > 0`,
			errorMessage: `"Not a number."`,
			supplied:     cty.ObjectVal(map[string]cty.Value{"db": secret}),
			want:         "The condition failed to evaluate. The error is not shown because the value is sensitive.",
		},
		{
			name:         "error message that fails to evaluate",
			condition:    `values.db == "fake-other"`,
			errorMessage: `"Not ${parseint(values.db, 10)}."`,
			supplied:     cty.ObjectVal(map[string]cty.Value{"db": secret}),
			want: "The value fails the condition, and the error message failed to evaluate. " +
				"The error is not shown because the value is sensitive.",
		},
		{
			name:         "values that are sensitive as a whole",
			condition:    `values.db == "fake-other"`,
			errorMessage: `"Not ${values.db}."`,
			supplied:     cty.ObjectVal(map[string]cty.Value{"db": cty.StringVal("fake-secret")}).Mark(marks.Sensitive),
			want:         hiddenMessage,
		},
		{
			name:         "error message that reads a part that is not sensitive",
			condition:    `values.db.user == "fake-admin"`,
			errorMessage: `"Not ${values.db.user}."`,
			supplied: cty.ObjectVal(map[string]cty.Value{"db": cty.ObjectVal(map[string]cty.Value{
				"user":     cty.StringVal("fake-user"),
				"password": secret,
			})}),
			want: "Not fake-user.",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			decls := decode(t, fmt.Sprintf(`values {
  value "db" {
    validation {
      condition     = %s
      error_message = %s
    }
  }
}`, tc.condition, tc.errorMessage))

			_, diags := decls.Resolve(valuesblock.SuppliedByAttributes(tc.supplied, nil, hcl.Range{}), reading)
			assertDiags(t, []wantDiag{{
				summary: `Invalid value "db"`,
				detail:  tc.want + checkedBy("./test.hcl:3,5-15"),
			}}, diags)
		})
	}
}

func TestResolveValidationShowsRulePath(t *testing.T) {
	t.Parallel()

	file, diags := hclsyntax.ParseConfig([]byte(`values {
  value "name" {
    validation {
      condition     = values.name != "web"
      error_message = "Not web."
    }
  }
}`), "/repo/units/app/terragrunt.hcl", hcl.InitialPos)
	require.Empty(t, diags)

	decls, diags := valuesblock.Decode(file.Body)
	require.Empty(t, diags)

	testCases := []struct {
		name      string
		want      string
		component valuesblock.Component
	}{
		{
			name:      "inside the base directory",
			component: valuesblock.Component{Kind: valuesblock.KindUnit, BaseDir: "/repo"},
			want:      filepath.FromSlash("./units/app/terragrunt.hcl") + ":3,5-15",
		},
		{
			name:      "outside the base directory",
			component: valuesblock.Component{Kind: valuesblock.KindUnit, BaseDir: "/repo/live"},
			want:      filepath.FromSlash("../units/app/terragrunt.hcl") + ":3,5-15",
		},
		{
			name:      "absolute paths shown",
			component: valuesblock.Component{Kind: valuesblock.KindUnit, BaseDir: "/repo", ShowAbsPaths: true},
			want:      "/repo/units/app/terragrunt.hcl:3,5-15",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, diags := decls.Resolve(supplyExpr(t, `{ name = "web" }`), tc.component)
			assertDiags(t, []wantDiag{{
				summary: `Invalid value "name"`,
				detail:  "Not web.\n\nThis was checked by the validation rule at " + tc.want + ".",
				line:    1,
			}}, diags)
		})
	}
}

func TestResolveValidationCallsBase64Decode(t *testing.T) {
	t.Parallel()

	decls := decode(t, `values {
  value "token" {
    validation {
      condition     = base64decode(values.token) == "ok"
      error_message = "The token must encode ok."
    }
  }
}`)

	testCases := []struct {
		name   string
		supply string
		want   []wantDiag
	}{
		{name: "decodes to a passing value", supply: `{ token = "b2s=" }`},
		{
			name:   "decodes to a failing value",
			supply: `{ token = "bm8=" }`,
			want: []wantDiag{{
				summary: `Invalid value "token" for unit "app"`,
				detail:  "The token must encode ok." + checkedBy("./test.hcl:3,5-15"),
				line:    1,
			}},
		},
		{
			name:   "decodes to bytes that are not UTF-8",
			supply: `{ token = "//4=" }`,
			want: []wantDiag{{
				summary: `Invalid value "token" for unit "app"`,
				detail: "The condition failed to evaluate: Error in function call: Call to function \"base64decode\" " +
					"failed: the result of decoding the provided string is not valid UTF-8." +
					checkedBy("./test.hcl:3,5-15"),
				line: 1,
			}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, diags := decls.Resolve(supplyExpr(t, tc.supply), generating)
			assertDiags(t, tc.want, diags)
		})
	}
}

func TestValidationExcludedFunctionsMatchDocs(t *testing.T) {
	t.Parallel()

	data, err := vfs.ReadFile(
		vfs.NewOSFS(),
		filepath.Join("..", "..", "docs", "src", "data", "hcl", "validation-excluded-functions.json"),
	)
	require.NoError(t, err)

	var documented []string
	require.NoError(t, json.Unmarshal(data, &documented))

	all := lang.MakeBaseFunctionTable("")
	maps.Copy(all, patch.Functions(
		venv.MemVenv(),
		logger.CreateLogger(),
		"",
		func() map[string]function.Function { return all },
		func(string) {},
	))

	var excluded []string

	for _, name := range slices.Sorted(maps.Keys(all)) {
		if unknownInValidation(t, name) {
			excluded = append(excluded, name)
		}
	}

	assert.Equal(t, excluded, documented)
}

// unknownInValidation reports whether a validation rule that calls the function name fails to decode because the
// function does not exist.
func unknownInValidation(t *testing.T, name string) bool {
	t.Helper()

	_, diags := valuesblock.Decode(parseHCL(t, fmt.Sprintf(`values {
  value "a" {
    validation {
      condition     = values.a == %s()
      error_message = "Invalid."
    }
  }
}`, name)))

	return slices.ContainsFunc(diags, func(diag *hcl.Diagnostic) bool {
		return diag.Summary == "Call to unknown function"
	})
}

// checkedBy returns the sentence that ends the detail of a failed validation, naming the rule at pos. The path in
// pos is relative and slash-separated, as in ./test.hcl:3,5-15.
func checkedBy(pos string) string {
	return "\n\nThis was checked by the validation rule at " + filepath.FromSlash(pos) + "."
}
