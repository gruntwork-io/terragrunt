package component_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/services/catalog/component"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// unitDir is the shared in-memory test directory the values_test fixtures
// stage their HCL files under. Hoisted out of the individual tests so
// goconst doesn't keep flagging the repeat literal.
const unitDir = "/unit"

// optionalNames returns the names from refs.Optional in their current order.
// Use in tests that want to assert on presence + ordering of optional entries
// without caring about the concrete defaults.
func optionalNames(refs component.ValuesReferences) []string {
	out := make([]string, 0, len(refs.Optional))
	for _, o := range refs.Optional {
		out = append(out, o.Name)
	}

	return out
}

// requiredNames returns the names from refs.Required in their current order.
func requiredNames(refs component.ValuesReferences) []string {
	out := make([]string, 0, len(refs.Required))
	for _, r := range refs.Required {
		out = append(out, r.Name)
	}

	return out
}

// valuesBlockEnabled returns experiments with the values block enabled.
func valuesBlockEnabled(t *testing.T) experiment.Experiments {
	t.Helper()

	exps := experiment.NewExperiments()
	require.NoError(t, exps.EnableExperiment(experiment.ValuesBlock))

	return exps
}

// declaringUnit is a unit that declares its values, and reads one of them
// directly although it has a default.
const declaringUnit = `
values {
  value "name" {
    type        = string
    description = "Name of the app."
  }

  value "tags" {
    type    = map(string)
    default = {}
  }

  value "region" {
    type        = string
    default     = "us-east-1"
    description = "Region to deploy to."
  }
}

inputs = {
  name   = values.name
  tags   = values.tags
  region = values.region
}
`

func TestValues_ReadsDeclaredValues(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	require.NoError(t, vfs.WriteFile(fsys, "/unit/terragrunt.hcl", []byte(declaringUnit), 0o644))

	refs, err := component.Values(fsys, valuesBlockEnabled(t), component.KindUnit, unitDir)
	require.NoError(t, err)

	assert.Equal(t, component.OriginDeclarations, refs.Origin)
	assert.Equal(t, []component.RequiredValue{
		{Type: cty.String, Name: "name", Description: "Name of the app."},
	}, refs.Required)
	assert.Equal(t, []string{"tags", "region"}, optionalNames(refs), "declarations keep their source order")
	assert.True(t, cty.MapValEmpty(cty.String).RawEquals(refs.Optional[0].Default))
	assert.Equal(t, cty.Map(cty.String), refs.Optional[0].Type)
	assert.True(t, cty.StringVal("us-east-1").RawEquals(refs.Optional[1].Default))
	assert.Equal(t, "Region to deploy to.", refs.Optional[1].Description)
}

func TestValues_ReadsDeclaredValuesOfStack(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	require.NoError(t, vfs.WriteFile(fsys, "/stack/terragrunt.stack.hcl", []byte(`
values {
  value "env" {
    type = string
  }
}

unit "app" {
  source = "./app"
  path   = "app"
  values = {
    env = values.env
  }
}
`), 0o644))

	refs, err := component.Values(fsys, valuesBlockEnabled(t), component.KindStack, "/stack")
	require.NoError(t, err)

	assert.Equal(t, component.OriginDeclarations, refs.Origin)
	assert.Equal(t, []string{"env"}, requiredNames(refs))
	assert.Empty(t, refs.Optional)
}

func TestValues_IgnoresValuesBlockWhenExperimentDisabled(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	require.NoError(t, vfs.WriteFile(fsys, "/unit/terragrunt.hcl", []byte(declaringUnit), 0o644))

	refs, err := component.Values(fsys, experiment.NewExperiments(), component.KindUnit, unitDir)
	require.NoError(t, err)

	assert.Equal(t, component.OriginReads, refs.Origin)
	assert.Equal(t, []string{"name", "region", "tags"}, requiredNames(refs))
	assert.Empty(t, refs.Optional)
}

func TestValues_ReportsInvalidValuesBlock(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	require.NoError(t, vfs.WriteFile(fsys, "/unit/terragrunt.hcl", []byte(`
values {
  value "name" {
    type    = number
    default = "not a number"
  }
}
`), 0o644))

	_, err := component.Values(fsys, valuesBlockEnabled(t), component.KindUnit, unitDir)

	var diags hcl.Diagnostics

	require.ErrorAs(t, err, &diags)
}

func TestWriteValuesStub_DeclaredValues(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	require.NoError(t, vfs.WriteFile(fsys, "/unit/terragrunt.hcl", []byte(declaringUnit), 0o644))

	refs, err := component.Values(fsys, valuesBlockEnabled(t), component.KindUnit, unitDir)
	require.NoError(t, err)

	dst := "/dst"
	require.NoError(t, fsys.MkdirAll(dst, 0o755))

	written, err := component.WriteValuesStub(fsys, dst, refs)
	require.NoError(t, err)
	assert.True(t, written)

	raw, err := vfs.ReadFile(fsys, filepath.Join(dst, "terragrunt.values.hcl"))
	require.NoError(t, err)

	_, body, ok := strings.Cut(string(raw), "# === Required ===\n")
	require.True(t, ok, "%s", raw)

	assert.Equal(t, `
# Name of the app.
# Type: string
name = "TODO"

# === Optional (declared defaults) ===

# Type: map(string)
# tags = {}

# Region to deploy to.
# Type: string
# region = "us-east-1"
`, body)
}

func TestWriteValuesFile_DeclaredValuesSetWhatIsSupplied(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	require.NoError(t, fsys.MkdirAll(unitDir, 0o755))

	refs := component.ValuesReferences{
		Origin:   component.OriginDeclarations,
		Required: []component.RequiredValue{{Name: "name"}},
		Optional: []component.OptionalValue{
			{Name: "region", Default: cty.StringVal("us-east-1")},
			{
				Name:        "tags",
				Default:     cty.MapVal(map[string]cty.Value{"team": cty.StringVal("core")}),
				Description: "Tags.\r\nApplied to every resource.",
			},
		},
	}

	_, err := component.WriteValuesFile(fsys, unitDir, refs, map[string]string{
		"name":   `"app"`,
		"region": `"eu-west-1"`,
	})
	require.NoError(t, err)

	content, err := vfs.ReadFile(fsys, filepath.Join(unitDir, "terragrunt.values.hcl"))
	require.NoError(t, err)

	file, diags := hclsyntax.ParseConfig(content, "terragrunt.values.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), "%s\n%s", diags, content)

	attrs, diags := file.Body.JustAttributes()
	require.False(t, diags.HasErrors(), "%s", diags)

	got := make(map[string]cty.Value, len(attrs))

	for name, attr := range attrs {
		value, valueDiags := attr.Expr.Value(nil)
		require.False(t, valueDiags.HasErrors(), "%s", valueDiags)

		got[name] = value
	}

	assert.Equal(t, map[string]cty.Value{
		"name":   cty.StringVal("app"),
		"region": cty.StringVal("eu-west-1"),
	}, got, "an optional value nothing supplies stays commented out\n%s", content)
	assert.Contains(t, string(content), "# Tags.\n# Applied to every resource.\n")
}

func TestValues_Unit(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	path := "/unit/terragrunt.hcl"

	body := `
locals {
  region = values.region
  app    = values.app
}

inputs = {
  region = values.region
  extra  = "${values.env}-literal"
}
`
	require.NoError(t, vfs.WriteFile(fsys, path, []byte(body), 0o644))

	refs, err := component.Values(fsys, experiment.NewExperiments(), component.KindUnit, filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, []string{"app", "env", "region"}, requiredNames(refs))
	assert.Empty(t, refs.Optional)
}

func TestValues_SplitsRequiredAndOptional(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	path := "/unit/terragrunt.hcl"

	// Required: region, app (app also appears in a try but the required
	// usage wins).
	// optional (literal default): aws_partition, deploy_branch, tags, aud.
	// optional (non-literal default, skipped): issuer (local ref).
	body := `
locals {
  region         = values.region
  app_required   = values.app
  app_fallback   = try(values.app, "default")
  aws_partition  = try(values.aws_partition, "aws")
  deploy_branch  = try(values.deploy_branch, "main")
  aud            = try(values.aud, "sts.amazonaws.com")
  tags           = try(values.tags, {})
  issuer         = try(values.issuer, local.default_issuer)
  interpolated   = try(values.interp, "${local.x}-suffix")
}
`
	require.NoError(t, vfs.WriteFile(fsys, path, []byte(body), 0o644))

	refs, err := component.Values(fsys, experiment.NewExperiments(), component.KindUnit, filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, []string{"app", "region"}, requiredNames(refs))
	assert.Equal(t, []string{"aud", "aws_partition", "deploy_branch", "tags"}, optionalNames(refs))
}

func TestValues_NoReferences(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	path := "/unit/terragrunt.hcl"

	require.NoError(t, vfs.WriteFile(fsys, path, []byte(`
locals {
  region = "us-east-1"
}
`), 0o644))

	refs, err := component.Values(fsys, experiment.NewExperiments(), component.KindUnit, filepath.Dir(path))
	require.NoError(t, err)
	assert.True(t, refs.IsEmpty())
}

func TestValues_StackAssignmentOnlyReturnsEmpty(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	path := "/stack/terragrunt.stack.hcl"

	// Only assignments; no `values.*` reads. Should return empty.
	body := `
unit "app" {
  source = "./app"
  path   = "app"
  values = {
    foo = "bar"
    baz = "qux"
  }
}
`
	require.NoError(t, vfs.WriteFile(fsys, path, []byte(body), 0o644))

	refs, err := component.Values(fsys, experiment.NewExperiments(), component.KindStack, filepath.Dir(path))
	require.NoError(t, err)
	assert.True(t, refs.IsEmpty())
}

func TestValues_MissingFile(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()

	refs, err := component.Values(fsys, experiment.NewExperiments(), component.KindUnit, "/missing")
	require.NoError(t, err)
	assert.True(t, refs.IsEmpty())
}

func TestWriteValuesStub_HappyPath(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	dir := unitDir
	require.NoError(t, fsys.MkdirAll(dir, 0o755))

	refs := component.ValuesReferences{
		Required: []component.RequiredValue{{Name: "region"}, {Name: "app"}},
		Optional: []component.OptionalValue{
			{Name: "aws_partition", Default: cty.StringVal("aws")},
			{Name: "deploy_branch", Default: cty.StringVal("main")},
		},
	}

	written, err := component.WriteValuesStub(fsys, dir, refs)
	require.NoError(t, err)
	assert.True(t, written)

	raw, err := vfs.ReadFile(fsys, filepath.Join(dir, "terragrunt.values.hcl"))
	require.NoError(t, err)

	out := string(raw)

	assert.Contains(t, out, "# Auto-generated by Terragrunt")
	assert.Contains(t, out, "# === Required ===")
	assert.Contains(t, out, "# === Optional (defaults from try() fallbacks) ===")

	// Required block comes before optional block.
	requiredIdx := strings.Index(out, "# === Required ===")

	optionalIdx := strings.Index(out, "# === Optional")

	assert.Less(t, requiredIdx, optionalIdx)

	// Within Required: app < region.
	appIdx := strings.Index(out, "\napp")

	regionIdx := strings.Index(out, "\nregion")

	require.NotEqual(t, -1, appIdx)
	require.NotEqual(t, -1, regionIdx)
	assert.Less(t, appIdx, regionIdx)

	// Required entries are TODO placeholders.
	assert.Regexp(t, `app\s*=\s*"TODO"`, out)
	assert.Regexp(t, `region\s*=\s*"TODO"`, out)

	// Optional entries use the evaluated defaults.
	assert.Regexp(t, `aws_partition\s*=\s*"aws"`, out)
	assert.Regexp(t, `deploy_branch\s*=\s*"main"`, out)
}

func TestWriteValuesStub_EmptyIsNoOp(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	dir := unitDir
	require.NoError(t, fsys.MkdirAll(dir, 0o755))

	written, err := component.WriteValuesStub(fsys, dir, component.ValuesReferences{})
	require.NoError(t, err)
	assert.False(t, written)

	exists, err := vfs.FileExists(fsys, filepath.Join(dir, "terragrunt.values.hcl"))
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestWriteValuesStub_SkipsWhenExists(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	dir := unitDir
	path := filepath.Join(dir, "terragrunt.values.hcl")

	original := []byte("# user-authored content\nfoo = \"existing\"\n")
	require.NoError(t, vfs.WriteFile(fsys, path, original, 0o644))

	refs := component.ValuesReferences{Required: []component.RequiredValue{{Name: "foo"}, {Name: "bar"}}}

	written, err := component.WriteValuesStub(fsys, dir, refs)
	require.NoError(t, err)
	assert.False(t, written)

	got, err := vfs.ReadFile(fsys, path)
	require.NoError(t, err)
	assert.Equal(t, original, got, "existing values file should be untouched")
}

func TestWriteValuesFile_AppliesUserValues(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	dir := unitDir
	require.NoError(t, fsys.MkdirAll(dir, 0o755))

	refs := component.ValuesReferences{
		Required: []component.RequiredValue{{Name: "region"}, {Name: "app"}, {Name: "ports"}},
		Optional: []component.OptionalValue{
			{Name: "aws_partition", Default: cty.StringVal("aws")},
			{Name: "tags", Default: cty.StringVal("default")},
		},
	}

	values := map[string]string{
		"region":        `"us-east-1"`,
		"ports":         `[80, 443]`,
		"aws_partition": `"aws-cn"`,
	}

	written, err := component.WriteValuesFile(fsys, dir, refs, values)
	require.NoError(t, err)
	assert.True(t, written)

	raw, err := vfs.ReadFile(fsys, filepath.Join(dir, "terragrunt.values.hcl"))
	require.NoError(t, err)

	out := string(raw)

	// Required entries that were supplied use the raw HCL fragments.
	assert.Regexp(t, `region\s*=\s*"us-east-1"`, out)
	assert.Regexp(t, `ports\s*=\s*\[80,\s*443\]`, out)

	// Required entries that weren't supplied fall back to TODO.
	assert.Regexp(t, `app\s*=\s*"TODO"`, out)

	// Optional entries that were supplied use the user value; ones that
	// weren't fall back to the try() default.
	assert.Regexp(t, `aws_partition\s*=\s*"aws-cn"`, out)
	assert.Regexp(t, `tags\s*=\s*"default"`, out)
}

func TestWriteValuesFile_InvalidHCLFailsLoud(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	dir := unitDir
	require.NoError(t, fsys.MkdirAll(dir, 0o755))

	refs := component.ValuesReferences{Required: []component.RequiredValue{{Name: "broken"}}}

	_, err := component.WriteValuesFile(fsys, dir, refs, map[string]string{
		"broken": `[1, 2`, // unterminated list
	})

	var invalidErr *component.InvalidHCLValueError

	require.ErrorAs(t, err, &invalidErr)
	assert.Equal(t, "broken", invalidErr.Name)

	exists, err := vfs.FileExists(fsys, filepath.Join(dir, "terragrunt.values.hcl"))
	require.NoError(t, err)
	assert.False(t, exists, "no file should be written on parse failure")
}

func TestWriteValuesFile_EmptyValuesIsEquivalentToStub(t *testing.T) {
	t.Parallel()

	stubFS := vfs.NewMemMapFS()
	fileFS := vfs.NewMemMapFS()
	dir := unitDir
	require.NoError(t, stubFS.MkdirAll(dir, 0o755))
	require.NoError(t, fileFS.MkdirAll(dir, 0o755))

	refs := component.ValuesReferences{
		Required: []component.RequiredValue{{Name: "region"}},
		Optional: []component.OptionalValue{{Name: "env", Default: cty.StringVal("prod")}},
	}

	_, err := component.WriteValuesStub(stubFS, dir, refs)
	require.NoError(t, err)

	_, err = component.WriteValuesFile(fileFS, dir, refs, nil)
	require.NoError(t, err)

	stubBytes, err := vfs.ReadFile(stubFS, filepath.Join(dir, "terragrunt.values.hcl"))
	require.NoError(t, err)

	fileBytes, err := vfs.ReadFile(fileFS, filepath.Join(dir, "terragrunt.values.hcl"))
	require.NoError(t, err)

	assert.Equal(t, string(stubBytes), string(fileBytes))
}

func TestWriteValuesFile_DefaultWithForKeyParsesBack(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewMemMapFS()
	require.NoError(t, fsys.MkdirAll(unitDir, 0o755))

	tags := cty.ObjectVal(map[string]cty.Value{"for": cty.StringVal("x"), "zone": cty.StringVal("y")})

	_, err := component.WriteValuesFile(fsys, unitDir, component.ValuesReferences{
		Optional: []component.OptionalValue{{Name: "tags", Default: tags}},
	}, nil)
	require.NoError(t, err)

	content, err := vfs.ReadFile(fsys, filepath.Join(unitDir, "terragrunt.values.hcl"))
	require.NoError(t, err)

	file, diags := hclsyntax.ParseConfig(content, "terragrunt.values.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), "%s\n%s", diags, content)

	attrs, diags := file.Body.JustAttributes()
	require.False(t, diags.HasErrors(), "%s", diags)
	require.Contains(t, attrs, "tags")

	value, diags := attrs["tags"].Expr.Value(nil)
	require.False(t, diags.HasErrors(), "%s", diags)
	assert.True(t, tags.RawEquals(value), "%s", content)
}
