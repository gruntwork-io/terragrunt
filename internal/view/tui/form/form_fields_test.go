package form_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/gruntwork-io/terragrunt/internal/services/catalog/component"
	"github.com/gruntwork-io/terragrunt/internal/view/tui/form"
	"github.com/gruntwork-io/terragrunt/pkg/config"
)

// TestFormFieldsFromParsedVariables_NilSlices pins what a module missing one
// class of variable produces. The scaffold command builds these two slices by
// appending, so a module whose variables all carry defaults hands the form a
// nil required slice, and one where none do hands it a nil optional slice.
func TestFormFieldsFromParsedVariables_NilSlices(t *testing.T) {
	t.Parallel()

	assert.Empty(t, form.FieldsFromParsedVariables(nil, nil))

	fields := form.FieldsFromParsedVariables(
		[]*config.ParsedVariable{{Name: "name", Type: "string"}}, nil,
	)

	require.Len(t, fields, 1)
	assert.True(t, fields[0].Required)
}

// TestFormFieldsFromParsedVariables_BoolStringRawTypes exercises the per-type
// branches of field construction: bool defaults become checkboxes, string
// defaults are JSON-unwrapped into literal-mode initials (falling back to the
// raw value when not JSON), and every other type stays raw HCL.
func TestFormFieldsFromParsedVariables_BoolStringRawTypes(t *testing.T) {
	t.Parallel()

	optional := []*config.ParsedVariable{
		{Name: "enabled", Type: "bool", DefaultValue: "true"},
		{Name: "disabled", Type: "bool", DefaultValue: "false"},
		{Name: "unset_bool", Type: "bool", DefaultValue: ""},
		{Name: "tier", Type: "string", DefaultValue: `"prod"`},
		{Name: "raw_string", Type: "string", DefaultValue: "prod"},
		{Name: "empty_string", Type: "string", DefaultValue: ""},
		{Name: "count", Type: "number", DefaultValue: "5"},
	}

	fields := form.FieldsFromParsedVariables(nil, optional)
	require.Len(t, fields, len(optional))

	byName := map[string]form.Field{}
	for _, f := range fields {
		byName[f.Name] = f
	}

	assert.True(t, byName["enabled"].Checkbox)
	assert.True(t, byName["enabled"].Bool, `default "true" seeds the checkbox on`)
	assert.True(t, byName["enabled"].BoolInitial)

	assert.True(t, byName["disabled"].Checkbox)
	assert.False(t, byName["disabled"].Bool, `default "false" seeds the checkbox off`)

	assert.True(t, byName["unset_bool"].Checkbox)
	assert.False(t, byName["unset_bool"].Bool, "an unparsable bool default falls back to false")

	assert.True(t, byName["tier"].Literal)
	assert.Equal(t, "prod", byName["tier"].Initial, "JSON string default is unwrapped")

	assert.True(t, byName["raw_string"].Literal)
	assert.Equal(t, "prod", byName["raw_string"].Initial, "non-JSON string default passes through")

	assert.True(t, byName["empty_string"].Literal)
	assert.Empty(t, byName["empty_string"].Initial, "an empty string default stays empty")

	assert.False(t, byName["count"].Literal, "number stays raw HCL")
	assert.False(t, byName["count"].Checkbox)
	assert.Equal(t, "5", byName["count"].Initial)
}

// TestFormFieldsFromValuesReferences_StringAndComplexDefaults covers the
// non-bool branches of newValuesField: a known-string optional becomes
// literal-mode, while a complex value (here a tuple) stays raw HCL with the
// default pre-formatted.
func TestFormFieldsFromValuesReferences_StringAndComplexDefaults(t *testing.T) {
	t.Parallel()

	refs := component.ValuesReferences{
		Optional: []component.OptionalValue{
			{Name: "region", Default: cty.StringVal("us-east-1")},
			{
				Name:    "zones",
				Default: cty.TupleVal([]cty.Value{cty.StringVal("a"), cty.StringVal("b")}),
			},
		},
	}

	fields := form.FieldsFromValuesReferences(refs)
	require.Len(t, fields, 2)

	assert.Equal(t, "region", fields[0].Name)
	assert.True(t, fields[0].Literal, "string default is literal-mode")
	assert.Equal(t, "string", fields[0].TypeStr)
	assert.Equal(t, "us-east-1", fields[0].Initial)

	assert.Equal(t, "zones", fields[1].Name)
	assert.False(t, fields[1].Literal, "complex default stays raw HCL")
	assert.False(t, fields[1].Checkbox)
	assert.Equal(t, "any", fields[1].TypeStr)
	assert.Equal(t, `["a", "b"]`, fields[1].Initial, "complex default is pre-formatted as HCL")
}

// TestFormFieldsFromValuesReferences_DeclaredValues covers values a values
// block declares: each field shows the declared type and description, a
// declared required bool is a checkbox, and a null default stays raw HCL.
func TestFormFieldsFromValuesReferences_DeclaredValues(t *testing.T) {
	t.Parallel()

	refs := component.ValuesReferences{
		Origin: component.OriginDeclarations,
		Required: []component.RequiredValue{
			{Type: cty.Bool, Name: "enabled", Description: "Turns it on.\x1b[2J"},
			{Type: cty.List(cty.String), Name: "zones"},
		},
		Optional: []component.OptionalValue{
			{Type: cty.String, Name: "suffix", Default: cty.NullVal(cty.String)},
			{Type: cty.Map(cty.String), Name: "tags", Default: cty.MapValEmpty(cty.String)},
		},
	}

	fields := form.FieldsFromValuesReferences(refs)
	require.Len(t, fields, 4)

	assert.True(t, fields[0].Required)
	assert.True(t, fields[0].Checkbox, "a declared bool is a checkbox")
	assert.Equal(t, "bool", fields[0].TypeStr)
	assert.NotContains(t, fields[0].Description, "\x1b", "a description from a catalog cannot reach the terminal raw")

	assert.True(t, fields[1].Required)
	assert.False(t, fields[1].Literal)
	assert.Equal(t, "list(string)", fields[1].TypeStr)

	assert.False(t, fields[2].Literal, "a null default stays raw HCL")
	assert.Equal(t, "string", fields[2].TypeStr)
	assert.Equal(t, "null", fields[2].Initial)

	assert.Equal(t, "map(string)", fields[3].TypeStr)
	assert.Equal(t, "{}", fields[3].Initial)
}
