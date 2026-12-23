package hclparse_test

import (
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

var (
	testStackDir = venvtest.Root("/test/stack")
	testGenDir   = venvtest.Root("/test/stack/.terragrunt-stack/app")
)

// hclPath returns a relative path as the generated file quotes it: OS-native
// separators, escaped the way hclwrite escapes them.
func hclPath(elem ...string) string {
	return strconv.Quote(filepath.Join(elem...))
}

func TestParseStackFile_SimpleUnits(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "db" {
  source = "../catalog/units/db"
  path   = "db"
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)
	require.Len(t, result.Units, 2)
	assert.Equal(t, "vpc", result.Units[0].Name)

	assert.Equal(t, "vpc", result.Units[0].Path)
	assert.Equal(t, "db", result.Units[1].Name)
	assert.Equal(t, "db", result.Units[1].Path)
	assert.Empty(t, result.AutoIncludes)
}

func TestParseStackFile_UnitWithAutoInclude(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "db" {
  source = "../catalog/units/db"
  path   = "db"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
    }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)
	require.Len(t, result.Units, 2)

	assert.NotContains(t, result.AutoIncludes, "vpc")

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "db")]
	require.True(t, ok)
	require.Len(t, resolved.Dependencies, 1)
	assert.Equal(t, "vpc", resolved.Dependencies[0].Name)
	assert.Equal(
		t,
		hclparse.SingleConfigPath(filepath.Join(testStackDir, ".terragrunt-stack", "vpc")),
		resolved.Dependencies[0].ConfigPath,
	)
	assert.NotNil(t, resolved.RawBody)
}

func TestParseStackFile_MultipleDependencies(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "rds" {
  source = "../catalog/units/rds"
  path   = "rds"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
    }

    dependency "rds" {
      config_path = unit.rds.path
    }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok)
	require.Len(t, resolved.Dependencies, 2)
	assert.Equal(t, "vpc", resolved.Dependencies[0].Name)
	assert.Equal(t, "rds", resolved.Dependencies[1].Name)
}

func TestParseStackFile_StackRefInAutoInclude(t *testing.T) {
	t.Parallel()

	src := `
stack "networking" {
  source = "../stacks/networking"
  path   = "networking"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "networking" {
      config_path = stack.networking.path
    }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok)
	require.Len(t, resolved.Dependencies, 1)
	assert.Equal(t, "networking", resolved.Dependencies[0].Name)
	assert.Equal(
		t,
		hclparse.SingleConfigPath(filepath.Join(testStackDir, ".terragrunt-stack", "networking")),
		resolved.Dependencies[0].ConfigPath,
	)
}

// TestParseStackFile_ComponentRefInValuesWithSiblingAutoInclude reproduces the
// regression where a stack block's values referencing unit.<name>.path failed with
// "There is no variable named \"unit\"" whenever the same file contained an
// autoinclude block: the phase-4 decode evaluated values before the component refs
// were published.
func TestParseStackFile_ComponentRefInValuesWithSiblingAutoInclude(t *testing.T) {
	t.Parallel()

	src := `
unit "a" {
  source = "../catalog/units/a"
  path   = "a"
}

stack "b" {
  source = "../catalog/stacks/b"
  path   = "b"

  values = {
    a_path = unit.a.path
  }
}

unit "c" {
  source = "../catalog/units/c"
  path   = "c"

  autoinclude {
    dependency "a" {
      config_path = unit.a.path
    }

    inputs = {
      v = dependency.a.outputs.v
    }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)
	require.Len(t, result.Units, 2)
	require.Len(t, result.Stacks, 1)

	require.NotNil(t, result.Stacks[0].Values)
	aPath := result.Stacks[0].Values.GetAttr("a_path")
	assert.Equal(t, cty.StringVal(filepath.Join(testStackDir, ".terragrunt-stack", "a")), aPath,
		"stack values must resolve unit.a.path even when a sibling autoinclude block is present")

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "c")]
	require.True(t, ok)
	require.Len(t, resolved.Dependencies, 1)
	assert.Equal(
		t,
		hclparse.SingleConfigPath(filepath.Join(testStackDir, ".terragrunt-stack", "a")),
		resolved.Dependencies[0].ConfigPath,
	)
}

// TestParseStackFile_UnitValuesStackRefWithSiblingAutoInclude covers the mirrored
// shape: a unit block's values referencing stack.<name>.path alongside an
// autoinclude elsewhere in the file.
func TestParseStackFile_UnitValuesStackRefWithSiblingAutoInclude(t *testing.T) {
	t.Parallel()

	src := `
stack "networking" {
  source = "../stacks/networking"
  path   = "networking"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  values = {
    net_path = stack.networking.path
  }

  autoinclude {
    dependency "networking" {
      config_path = stack.networking.path
    }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)
	require.Len(t, result.Units, 1)

	require.NotNil(t, result.Units[0].Values)
	netPath := result.Units[0].Values.GetAttr("net_path")
	assert.Equal(
		t,
		cty.StringVal(filepath.Join(testStackDir, ".terragrunt-stack", "networking")),
		netPath,
		"unit values must resolve stack.networking.path even when an autoinclude block is present",
	)
}

func TestParseStackFile_NoAutoInclude(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
	assert.Empty(t, result.AutoIncludes)
}

func TestParseStackFile_InvalidEvaluatedLocalReferenceIsEvalError(t *testing.T) {
	t.Parallel()

	src := `
locals {
  base   = {}
  broken = local.base.missing
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"
}
`

	_, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.Error(t, err)

	var evalErr hclparse.LocalEvalError
	require.ErrorAs(t, err, &evalErr)
	assert.Equal(t, "broken", evalErr.Name)
	assert.Contains(t, err.Error(), "Unsupported attribute")

	var cycleErr hclparse.LocalsCycleError
	assert.NotErrorAs(t, err, &cycleErr)
}

func TestGenerateAutoIncludeFile_NilResolved(t *testing.T) {
	t.Parallel()

	err := hclparse.GenerateAutoIncludeFile(vfs.NewMemMapFS(), nil, testGenDir, nil, nil)
	assert.NoError(t, err)
}

func TestGenerateAutoIncludeFile_FullFlow(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path

      mock_outputs_allowed_terraform_commands = ["plan"]
      mock_outputs = {
        val = "fake-val"
      }
    }

    inputs = {
      val = dependency.vpc.outputs.val
    }
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      srcBytes,
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok)

	appDir := testGenDir

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, appDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(appDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(t, content, "Generated by Terragrunt")
	assert.Contains(t, content, `dependency "vpc"`)
	assert.Contains(t, content, hclPath("..", "vpc"))
	assert.Contains(t, content, "mock_outputs_allowed_terraform_commands")
	assert.Contains(t, content, `"fake-val"`)
	assert.Contains(t, content, "dependency.vpc.outputs.val")
}

// TestGenerateAutoIncludeFile_ResolvesFunctionsUnlessUnresolvable pins how the generator treats function calls in an
// autoinclude, across inputs, generate, remote_state, and mock_outputs: a resolvable call (upper) is evaluated to its
// literal, while a call that cannot be evaluated at generate time (get_unresolvable, unregistered here, so it errors)
// is kept verbatim with its stack-level local.* argument still rendered, so no stack-scoped reference leaks into the
// generated unit. A dependency.*.outputs.* reference is always kept verbatim.
func TestGenerateAutoIncludeFile_ResolvesFunctionsUnlessUnresolvable(t *testing.T) {
	t.Parallel()

	src := `
locals {
  tag = "t1"
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path

      mock_outputs = {
        rendered = upper(local.tag)
      }
    }

    inputs = {
      dep_ref  = dependency.vpc.outputs.id
      local_in = upper(local.tag)
      fn_in    = get_unresolvable(local.tag)
    }

    generate "backend" {
      path     = "backend.tf"
      contents = upper(local.tag)
    }

    remote_state {
      backend = "local"

      config = {
        path = get_unresolvable("here")
      }
    }
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(t.Context(), fs, &hclparse.ParseStackFileInput{
		Src:       srcBytes,
		Filename:  "terragrunt.stack.hcl",
		StackDir:  testStackDir,
		Functions: map[string]function.Function{"upper": stdlib.UpperFunc},
	})
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok)

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, testGenDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(testGenDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	// A resolvable function renders to its literal everywhere (mock_outputs, inputs, generate).
	assert.Contains(
		t,
		content,
		`"T1"`,
		"a resolvable function must render to its literal at generate time",
	)
	assert.NotContains(t, content, "upper(", "a resolvable function must not be left verbatim")
	assert.NotContains(t, content, "local.tag", "a stack local must not be left verbatim anywhere")
	// An unresolvable function stays verbatim, but its stack local argument still renders so the generated unit never sees local.*.
	assert.Contains(
		t,
		content,
		`get_unresolvable("t1")`,
		"an unresolvable function stays verbatim while its local argument renders",
	)
	assert.Contains(
		t,
		content,
		"dependency.vpc.outputs.id",
		"a dependency reference in inputs must stay verbatim",
	)
	// The remote_state config path is qualified by its attribute name so it pins that arm verbatim independently of the inputs occurrence.
	assert.Contains(
		t,
		content,
		`path = get_unresolvable("here")`,
		"an unresolvable function in remote_state stays verbatim for the unit",
	)
}

// TestParseStackFile_ConfigPathEvalErrorIsAnchoredAtConfigPath pins that a config_path that fails to evaluate
// yields one clear "Invalid config_path" diagnostic anchored at the config_path expression, not at an unrelated block.
func TestParseStackFile_ConfigPathEvalErrorIsAnchoredAtConfigPath(t *testing.T) {
	t.Parallel()

	src := `
locals {
  base = {}
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "dep" {
      config_path = local.base.missing
    }
  }
}
`
	_, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src: []byte(src), Filename: "terragrunt.stack.hcl", StackDir: testStackDir,
	})

	var diags hcl.Diagnostics

	require.ErrorAs(t, err, &diags)
	require.True(t, diags.HasErrors())
	assert.Equal(t, "Invalid config_path", diags[0].Summary)
	assert.Contains(t, diags[0].Detail, `dependency "dep" config_path could not be evaluated`)
	require.NotNil(
		t,
		diags[0].Subject,
		"the diagnostic must be anchored at the config_path expression",
	)

	srcLines := strings.Split(src, "\n")
	require.LessOrEqual(t, diags[0].Subject.Start.Line, len(srcLines))
	assert.Contains(t, srcLines[diags[0].Subject.Start.Line-1], "config_path",
		"the error must point at the config_path line, not an unrelated block")
}

// TestGenerateAutoIncludeFile_MockOutputsRendersFunction pins that a resolvable function call in mock_outputs is
// evaluated in the stack file context and rendered to a literal at generate time.
func TestGenerateAutoIncludeFile_MockOutputsRendersFunction(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path

      mock_outputs = {
        name = upper("vpc")
      }
    }
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(t.Context(), fs, &hclparse.ParseStackFileInput{
		Src:       srcBytes,
		Filename:  "terragrunt.stack.hcl",
		StackDir:  testStackDir,
		Functions: map[string]function.Function{"upper": stdlib.UpperFunc},
	})
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok)

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, testGenDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(testGenDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(
		t,
		content,
		`"VPC"`,
		"a function in mock_outputs must render to its literal at generate time",
	)
	assert.NotContains(t, content, "upper(", "a function in mock_outputs must not be left verbatim")
}

// TestGenerateAutoIncludeFile_MockOutputsDefersDependencyButRendersFunction pins that in mock_outputs a resolvable
// function renders to its literal while a dependency.* reference still stays verbatim through deferredRoots.
func TestGenerateAutoIncludeFile_MockOutputsDefersDependencyButRendersFunction(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path

      mock_outputs = {
        name    = upper("vpc")
        chained = dependency.other.outputs.id
      }
    }
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(t.Context(), fs, &hclparse.ParseStackFileInput{
		Src:       srcBytes,
		Filename:  "terragrunt.stack.hcl",
		StackDir:  testStackDir,
		Functions: map[string]function.Function{"upper": stdlib.UpperFunc},
	})
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok)

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, testGenDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(testGenDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(
		t,
		content,
		`"VPC"`,
		"a function in mock_outputs renders to its literal even though dependency.* in the same block defers",
	)
	assert.NotContains(t, content, "upper(", "a function in mock_outputs must not be left verbatim")
	assert.Contains(
		t,
		content,
		"dependency.other.outputs.id",
		"a dependency reference in mock_outputs stays verbatim through deferredRoots",
	)
}

func TestGenerateAutoIncludeFileResolvesPathOfTheStackFile(t *testing.T) {
	t.Parallel()

	fsys, root := venvtest.LoadFS(t, filepath.Join("..", "..", "test", "fixtures", "path-variable"))
	stackDir := filepath.Join(root, "autoinclude", "live")

	src, err := vfs.ReadFile(fsys, filepath.Join(stackDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	resolved := resolvePathAutoInclude(t, fsys, stackDir, src)

	err = hclparse.GenerateAutoIncludeFile(fsys, resolved, testGenDir, resolved.SourceBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fsys, filepath.Join(testGenDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(t, content, "consumer = "+strconv.Quote(stackDir))
	assert.Contains(t, content, "auto_stack  = "+strconv.Quote(stackDir))
	assert.Contains(t, content, `auto_unit   = "no-unit"`)
	assert.Contains(t, content, "auto_label  = "+strconv.Quote("live:"+stackDir))
	assert.Contains(t, content, "auto_loop   = [for path in ["+strconv.Quote(stackDir)+"] : ")
	assert.NotContains(t, content, "path.")
	assert.NotContains(t, content, "local.env")
}

func TestGenerateAutoIncludeFileRejectsPathUnit(t *testing.T) {
	t.Parallel()

	const src = `
unit "app" {
  source = "../units/app"
  path   = "app"

  autoinclude {
    inputs = {
      unit_dir = path.unit
    }
  }
}
`

	fsys := vfs.NewMemMapFS()
	resolved := resolvePathAutoInclude(t, fsys, testStackDir, []byte(src))

	err := hclparse.GenerateAutoIncludeFile(fsys, resolved, testGenDir, resolved.SourceBytes, resolved.EvalCtx)

	var unresolved hclparse.PartialEvalUnresolvedError

	require.ErrorAs(t, err, &unresolved)
}

func TestIncludeEvalContext(t *testing.T) {
	t.Parallel()

	t.Run("without path", func(t *testing.T) {
		t.Parallel()

		base := &hcl.EvalContext{Variables: map[string]cty.Value{"local": cty.EmptyObjectVal}}

		assert.Same(t, base, hclparse.IncludeEvalContext(base, "/catalog/components.hcl"))
	})

	t.Run("with path", func(t *testing.T) {
		t.Parallel()

		base := &hcl.EvalContext{Variables: pathVars("/live")}

		scoped := hclparse.IncludeEvalContext(base, filepath.FromSlash("/catalog/units/../components.hcl"))

		assert.Same(t, base, scoped.Parent())
		assert.Equal(t, map[string]cty.Value{
			"path": cty.ObjectVal(map[string]cty.Value{
				"stack":   cty.StringVal("/live"),
				"include": cty.StringVal(filepath.FromSlash("/catalog/components.hcl")),
			}),
		}, scoped.Variables)
		assert.Equal(t, pathVars("/live"), base.Variables)
	})
}

func TestParseStackFileKeepsPathStackBesideStackBlocks(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		want map[string]string
		name string
		src  string
	}{
		{
			name: "stack block with another name",
			src: `
stack "net" {
  source = "../catalog/stacks/net"
  path   = "net"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  values = {
    stack_dir = path.stack
    net_dir   = stack.net.path
  }
}
`,
			want: map[string]string{"stack_dir": "", "net_dir": filepath.Join(hclparse.StackDir, "net")},
		},
		{
			name: "stack block with the name path",
			src: `
locals {
  stack_dir = path.stack
}

stack "path" {
  source = "../catalog/stacks/path"
  path   = "named"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  values = {
    named_dir = stack.path.path
    stack_dir = local.stack_dir
  }
}
`,
			want: map[string]string{"named_dir": filepath.Join(hclparse.StackDir, "named"), "stack_dir": ""},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
				Src:       []byte(tc.src),
				Filename:  "terragrunt.stack.hcl",
				StackDir:  testStackDir,
				Variables: pathVars(testStackDir),
			})
			require.NoError(t, err)
			require.Len(t, result.Units, 1)
			require.NotNil(t, result.Units[0].Values)

			want := map[string]cty.Value{}
			for name, dir := range tc.want {
				want[name] = cty.StringVal(filepath.Join(testStackDir, dir))
			}

			assert.Equal(t, want, result.Units[0].Values.AsValueMap())
		})
	}
}

func TestParseStackFileScopesPathIncludeToIncludedFile(t *testing.T) {
	t.Parallel()

	fsys, root := venvtest.LoadFS(t, filepath.Join("..", "..", "test", "fixtures", "path-variable"))
	stackDir := filepath.Join(root, "stack-include", "live")
	catalogDir := filepath.Join(root, "stack-include", "catalog")
	includePath := filepath.Join(catalogDir, "components.hcl")

	src, err := vfs.ReadFile(fsys, filepath.Join(stackDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	result, err := hclparse.ParseStackFile(t.Context(), fsys, &hclparse.ParseStackFileInput{
		Src:       src,
		Filename:  "terragrunt.stack.hcl",
		StackDir:  stackDir,
		Variables: pathVars(stackDir),
		Functions: pathFuncs(),
	})
	require.NoError(t, err)
	require.Len(t, result.Units, 2)

	units := map[string]*hclparse.UnitBlockHCL{}
	for _, unit := range result.Units {
		units[unit.Name] = unit
	}

	require.Contains(t, units, "root")
	require.Contains(t, units, "app")
	require.NotNil(t, units["root"].Values)
	require.NotNil(t, units["app"].Values)

	assert.Equal(t, "no-include", units["root"].Values.GetAttr("include").AsString())
	assert.Equal(t, filepath.ToSlash(filepath.Join(catalogDir, "units", "app")), filepath.ToSlash(units["app"].Source))
	assert.Equal(t, "catalog-app", units["app"].Path)
	assert.Equal(t, includePath, units["app"].Values.GetAttr("include").AsString())
	assert.Equal(t, stackDir, units["app"].Values.GetAttr("stack_dir").AsString())

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey(hclparse.KindUnit, "app")]
	require.True(t, ok)

	err = hclparse.GenerateAutoIncludeFile(fsys, resolved, testGenDir, resolved.SourceBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fsys, filepath.Join(testGenDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(t, content, "auto_include = "+strconv.Quote(includePath))
	assert.Contains(t, content, "auto_index   = "+strconv.Quote(includePath))
	assert.Contains(t, content, `auto_guard   = "components.hcl"`)
	assert.Contains(t, content, `auto_label   = "components.hcl:live"`)
}

// TestGenerateAutoIncludeFile_MockOutputsResolvesLocal pins that a dependency's mock_outputs resolves
// stack-level references (local.*) to literals at generate time.
func TestGenerateAutoIncludeFile_MockOutputsResolvesLocal(t *testing.T) {
	t.Parallel()

	src := `
locals {
  account = {
    name   = "my-account"
    region = "eu-west-1"
  }
}

unit "account" {
  source = "../catalog/units/account"
  path   = "account"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "account" {
      config_path = unit.account.path

      mock_outputs = {
        name   = local.account.name
        region = local.account.region
      }
    }
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      srcBytes,
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok)

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, testGenDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(testGenDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	// Dependency path: config_path = unit.account.path resolves to the sibling unit at generate time.
	assert.Contains(
		t,
		content,
		hclPath("..", "account"),
		"the dependency config_path (unit.<name>.path) must resolve at generate time",
	)
	// Dependency mock outputs: stack-level locals resolve to literals at generate time.
	assert.Contains(
		t,
		content,
		`"my-account"`,
		"a local in mock_outputs must resolve at generate time",
	)
	assert.Contains(
		t,
		content,
		`"eu-west-1"`,
		"a local in mock_outputs must resolve at generate time",
	)
	assert.NotContains(
		t,
		content,
		"local.account.name",
		"the local reference must not be left literal",
	)
	assert.NotContains(
		t,
		content,
		"local.account.region",
		"the local reference must not be left literal",
	)
}

func TestGenerateAutoIncludeFile_MultipleDeps(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "rds" {
  source = "../catalog/units/rds"
  path   = "rds"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
    }

    dependency "rds" {
      config_path = unit.rds.path
    }

    inputs = {
      vpc_id = dependency.vpc.outputs.vpc_id
      db_url = dependency.rds.outputs.endpoint
    }
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      srcBytes,
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.NotNil(t, resolved)

	appDir := testGenDir

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, appDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(appDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(t, content, `dependency "vpc"`)
	assert.Contains(t, content, `dependency "rds"`)
	assert.Contains(t, content, "dependency.vpc.outputs.vpc_id")
	assert.Contains(t, content, "dependency.rds.outputs.endpoint")
}

func TestGenerateAutoIncludeFile_RelativePath(t *testing.T) {
	t.Parallel()

	fs := vfs.NewMemMapFS()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
    }

    inputs = {
      val = dependency.vpc.outputs.val
    }
  }
}
`
	srcBytes := []byte(src)

	result, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      srcBytes,
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.NotNil(t, resolved)

	appDir := filepath.Join(testStackDir, ".terragrunt-stack", "app")

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, appDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(appDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(t, content, `dependency "vpc"`)
	assert.Contains(t, content, hclPath("..", "vpc"))
	assert.NotContains(t, content, testStackDir)
}

func TestGenerateAutoIncludeFile_LocalsEvaluated(t *testing.T) {
	t.Parallel()

	src := `
locals {
  env = "production"
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
    }

    env_name = local.env

    inputs = {
      vpc_id = dependency.vpc.outputs.vpc_id
    }
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      srcBytes,
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.NotNil(t, resolved)

	appDir := testGenDir

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, appDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(appDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(t, content, "production")
	assert.NotContains(t, content, "local.env")
	assert.Contains(t, content, "dependency.vpc.outputs.vpc_id")
}

func TestGenerateAutoIncludeFile_PartialEval(t *testing.T) {
	t.Parallel()

	src := `
locals {
  env    = "production"
  region = "us-east-1"
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path

      mock_outputs_allowed_terraform_commands = ["plan"]
      mock_outputs = {
        vpc_id = "mock-vpc-id"
      }
    }

    inputs = {
      env    = local.env
      region = local.region
      vpc_id = dependency.vpc.outputs.vpc_id
    }

    env_label = local.env

    name_tag = "${local.env}-${dependency.vpc.outputs.vpc_id}-app"
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      srcBytes,
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok)

	appDir := testGenDir

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, appDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(appDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)

	// Stack-level locals resolve at generate time everywhere, including inside the inputs zone.
	assert.Contains(t, content, `"production"`, "local.env renders at generate time")
	assert.NotContains(t, content, "local.env", "a stack local must not be left verbatim")
	assert.Contains(
		t,
		content,
		`"us-east-1"`,
		"local.region renders at generate time, including inside inputs",
	)
	assert.NotContains(t, content, "local.region", "a stack local must not be left verbatim")

	// A dependency reference stays verbatim; a template renders its local part and defers the dependency part.
	assert.Contains(
		t,
		content,
		"dependency.vpc.outputs.vpc_id",
		"a dependency reference stays verbatim",
	)
	assert.Contains(
		t,
		content,
		"production-${dependency.vpc.outputs.vpc_id}-app",
		"a template renders locals and defers dependency.*",
	)
	assert.Contains(t, content, `dependency "vpc"`)
	assert.Contains(t, content, "mock_outputs")
}

func TestParseStackFile_LocalsCycle(t *testing.T) {
	t.Parallel()

	src := `
locals {
  a = local.b
  b = local.a
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`

	_, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.Error(t, err)

	var cycleErr hclparse.LocalsCycleError
	require.ErrorAs(t, err, &cycleErr)
	assert.Len(t, cycleErr.Names, 2)
}

func TestParseStackFile_EmptyLocalsBlock(t *testing.T) {
	t.Parallel()

	src := `
locals {}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
}

func TestParseStackFile_LocalsCannotReferenceUnit(t *testing.T) {
	t.Parallel()

	src := `
locals {
  vpc_path = unit.vpc.path
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`

	_, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src:      []byte(src),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
	})

	var localErr hclparse.LocalEvalError

	require.ErrorAs(t, err, &localErr)
	assert.Equal(t, "vpc_path", localErr.Name)
	assert.Contains(t, localErr.Error(), `There is no variable named "unit"`)
}

func TestParseStackFile_MultipleLocals(t *testing.T) {
	t.Parallel()

	src := `
locals {
  env    = "staging"
  region = "eu-west-1"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.app.path
    }

    env_tag    = local.env
    region_tag = local.region
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      srcBytes,
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.NotNil(t, resolved)

	appDir := testGenDir

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, appDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(appDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(t, content, "staging")
	assert.Contains(t, content, "eu-west-1")
	assert.NotContains(t, content, "local.env")
	assert.NotContains(t, content, "local.region")
}

func TestParseStackFile_StackAutoInclude(t *testing.T) {
	t.Parallel()

	// A stack autoinclude injects valid terragrunt.stack.hcl content (unit/stack blocks), since stacks do not have dependencies.
	src := `
stack "networking" {
  source = "../stacks/networking"
  path   = "networking"

  autoinclude {
    unit "extra" {
      source = "../catalog/units/extra"
      path   = "extra"
    }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("stack", "networking")]
	require.True(t, ok, "stack networking should have autoinclude")
	assert.Equal(
		t,
		hclparse.KindStack,
		resolved.Kind,
		"Kind must be KindStack so the generator picks terragrunt.autoinclude.stack.hcl",
	)
}

// A stack autoinclude must not carry a dependency block: stacks do not have dependencies, and the
// generated terragrunt.autoinclude.stack.hcl is strictly decoded as unit/stack blocks only, so the
// rejection is raised at parse/generate time with a clear message instead of a later discovery decode error.
func TestParseStackFile_StackAutoIncludeRejectsDependency(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

stack "networking" {
  source = "../stacks/networking"
  path   = "networking"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
    }
  }
}
`

	_, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:      []byte(src),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.Error(t, err, "a stack autoinclude carrying a dependency block must be rejected")
	assert.Contains(t, err.Error(), "dependency block is not allowed in a stack autoinclude")
}

// Pins the kind-to-filename mapping: unit autoincludes write terragrunt.autoinclude.hcl, stack autoincludes write terragrunt.autoinclude.stack.hcl.
func TestGenerateAutoIncludeFile_FilenameByKind(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

stack "networking" {
  source = "../stacks/networking"
  path   = "networking"

  autoinclude {
    unit "extra" {
      source = "../catalog/units/extra"
      path   = "extra"
    }
  }
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
    }
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      srcBytes,
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)

	unitResolved := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.NotNil(t, unitResolved)

	stackResolved := result.AutoIncludes[hclparse.AutoIncludeKey("stack", "networking")]
	require.NotNil(t, stackResolved)

	unitDir := filepath.Join(testStackDir, ".terragrunt-stack", "app")
	require.NoError(
		t,
		hclparse.GenerateAutoIncludeFile(fs, unitResolved, unitDir, srcBytes, unitResolved.EvalCtx),
	)

	unitExists, err := vfs.FileExists(fs, filepath.Join(unitDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)
	assert.True(t, unitExists, "unit autoinclude must be written as terragrunt.autoinclude.hcl")

	stackExists, err := vfs.FileExists(fs, filepath.Join(unitDir, hclparse.AutoIncludeStackFile))
	require.NoError(t, err)
	assert.False(
		t,
		stackExists,
		"unit autoinclude must NOT be written as terragrunt.autoinclude.stack.hcl",
	)

	stackDir := filepath.Join(testStackDir, ".terragrunt-stack", "networking")
	require.NoError(
		t,
		hclparse.GenerateAutoIncludeFile(
			fs,
			stackResolved,
			stackDir,
			srcBytes,
			stackResolved.EvalCtx,
		),
	)

	stackFileExists, err := vfs.FileExists(
		fs,
		filepath.Join(stackDir, hclparse.AutoIncludeStackFile),
	)
	require.NoError(t, err)
	assert.True(
		t,
		stackFileExists,
		"stack autoinclude must be written as terragrunt.autoinclude.stack.hcl",
	)

	stackUnitFileExists, err := vfs.FileExists(
		fs,
		filepath.Join(stackDir, hclparse.AutoIncludeFile),
	)
	require.NoError(t, err)
	assert.False(
		t,
		stackUnitFileExists,
		"stack autoinclude must NOT be written as terragrunt.autoinclude.hcl",
	)
}

func TestAutoIncludeFileNameForKind(t *testing.T) {
	t.Parallel()

	assert.Equal(
		t,
		"terragrunt.autoinclude.hcl",
		hclparse.AutoIncludeFileNameForKind(hclparse.KindUnit),
	)
	assert.Equal(
		t,
		"terragrunt.autoinclude.stack.hcl",
		hclparse.AutoIncludeFileNameForKind(hclparse.KindStack),
	)
}

func TestAutoIncludeFileNameForKind_PanicsOnUnknownKind(t *testing.T) {
	t.Parallel()

	assert.PanicsWithValue(
		t,
		`hclparse.AutoIncludeFileNameForKind: unknown kind "" (expected "unit" or "stack")`,
		func() {
			hclparse.AutoIncludeFileNameForKind("")
		},
	)
	assert.PanicsWithValue(
		t,
		`hclparse.AutoIncludeFileNameForKind: unknown kind "unknown" (expected "unit" or "stack")`,
		func() {
			hclparse.AutoIncludeFileNameForKind("unknown")
		},
	)
}

func TestParseStackFile_DuplicateUnits(t *testing.T) {
	t.Parallel()

	fs := vfs.NewMemMapFS()

	mainSrc := `
include "shared" {
  path = "shared.hcl"
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`
	includeSrc := `
unit "vpc" {
  source = "../catalog/units/vpc2"
  path   = "vpc2"
}
`

	require.NoError(t, fs.MkdirAll(testStackDir, 0755))
	require.NoError(
		t,
		vfs.WriteFile(fs, filepath.Join(testStackDir, "shared.hcl"), []byte(includeSrc), 0644),
	)

	_, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      []byte(mainSrc),
			Filename: filepath.Join(testStackDir, "terragrunt.stack.hcl"),
			StackDir: testStackDir,
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate unit name")
}

func TestParseStackFile_DuplicateStacks(t *testing.T) {
	t.Parallel()

	fs := vfs.NewMemMapFS()

	mainSrc := `
include "shared" {
  path = "shared.hcl"
}

stack "infra" {
  source = "../stacks/infra"
  path   = "infra"
}
`
	includeSrc := `
stack "infra" {
  source = "../stacks/infra2"
  path   = "infra2"
}
`

	require.NoError(t, fs.MkdirAll(testStackDir, 0755))
	require.NoError(
		t,
		vfs.WriteFile(fs, filepath.Join(testStackDir, "shared.hcl"), []byte(includeSrc), 0644),
	)

	_, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      []byte(mainSrc),
			Filename: filepath.Join(testStackDir, "terragrunt.stack.hcl"),
			StackDir: testStackDir,
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate stack name")
}

// A top-level unit named "path" must parse cleanly and `unit.path.path` must resolve via autoinclude.
func TestParseStackFile_UnitNamedPathResolvesViaAutoInclude(t *testing.T) {
	t.Parallel()

	src := `
unit "path" {
  source = "../catalog/units/foo"
  path   = "p"
}

unit "consumer" {
  source = "../catalog/units/c"
  path   = "c"

  autoinclude {
    dependency "p" {
      config_path = unit.path.path
    }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src: []byte(src), Filename: "terragrunt.stack.hcl", StackDir: testStackDir,
		},
	)
	require.NoError(t, err)
	require.Len(t, result.Units, 2)

	resolved := result.AutoIncludes[hclparse.AutoIncludeKey(hclparse.KindUnit, "consumer")]
	require.NotNil(t, resolved)
	require.Len(t, resolved.Dependencies, 1)
	assert.Equal(
		t,
		hclparse.SingleConfigPath(filepath.Join(testStackDir, hclparse.StackDir, "p")),
		resolved.Dependencies[0].ConfigPath,
	)
}

// A top-level stack named "path" must parse cleanly.
func TestParseStackFile_StackNamedPathIsAccepted(t *testing.T) {
	t.Parallel()

	src := `
stack "path" {
  source = "../catalog/stacks/path"
  path   = "p"
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src: []byte(src), Filename: "terragrunt.stack.hcl", StackDir: testStackDir,
		},
	)
	require.NoError(t, err)
	require.Len(t, result.Stacks, 1)
	assert.Equal(t, "path", result.Stacks[0].Name)
}

func TestParseStackFile_IncludeWithLocals(t *testing.T) {
	t.Parallel()

	fs := vfs.NewMemMapFS()

	mainSrc := `
include "bad" {
  path = "bad.hcl"
}
`
	includeSrc := `
locals {
  env = "prod"
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`

	require.NoError(t, fs.MkdirAll(testStackDir, 0755))
	require.NoError(
		t,
		vfs.WriteFile(fs, filepath.Join(testStackDir, "bad.hcl"), []byte(includeSrc), 0644),
	)

	_, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      []byte(mainSrc),
			Filename: filepath.Join(testStackDir, "terragrunt.stack.hcl"),
			StackDir: testStackDir,
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not define locals")
}

func TestParseStackFile_IncludeWithNestedIncludes(t *testing.T) {
	t.Parallel()

	fs := vfs.NewMemMapFS()

	mainSrc := `
include "nested" {
  path = "nested.hcl"
}
`
	includeSrc := `
include "deeper" {
  path = "deeper.hcl"
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`

	require.NoError(t, fs.MkdirAll(testStackDir, 0755))
	require.NoError(
		t,
		vfs.WriteFile(fs, filepath.Join(testStackDir, "nested.hcl"), []byte(includeSrc), 0644),
	)

	_, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      []byte(mainSrc),
			Filename: filepath.Join(testStackDir, "terragrunt.stack.hcl"),
			StackDir: testStackDir,
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not define nested includes")
}

// Locks the per-file SourceBytes invariant: when a unit's autoinclude block lives in an included stack file, GenerateAutoIncludeFile must use the included file's bytes (not the root's) to slice expression text.
func TestParseStackFile_AutoIncludeInsideIncludedFile(t *testing.T) {
	t.Parallel()

	fs := vfs.NewMemMapFS()

	rootSrc := `
include "shared" {
  path = "shared.hcl"
}
`
	includedSrc := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"

  autoinclude {
    dependency "db" {
      config_path = "../db"
    }
  }
}
`

	require.NoError(t, fs.MkdirAll(testStackDir, 0755))
	require.NoError(
		t,
		vfs.WriteFile(fs, filepath.Join(testStackDir, "shared.hcl"), []byte(includedSrc), 0644),
	)

	result, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      []byte(rootSrc),
			Filename: filepath.Join(testStackDir, "terragrunt.stack.hcl"),
			StackDir: testStackDir,
		},
	)
	require.NoError(t, err)
	require.Len(t, result.AutoIncludes, 1)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "vpc")]
	require.True(t, ok, "expected resolved autoinclude for unit 'vpc'")
	require.NotNil(t, resolved)

	// SourceBytes must point at the included file's bytes, not the root's, so the generator can slice expression byte ranges correctly.
	assert.Equal(
		t,
		[]byte(includedSrc),
		resolved.SourceBytes,
		"SourceBytes must equal the included file's bytes",
	)
	assert.NotEqual(
		t,
		[]byte(rootSrc),
		resolved.SourceBytes,
		"SourceBytes must not be the root file's bytes",
	)
}

func TestParseStackFile_OverrideReplacesUnitAutoInclude(t *testing.T) {
	t.Parallel()

	src := `
locals {
  region = "eu"
}

unit "queue" {
  source = "../catalog/units/queue"
  path   = "queue"
}

unit "function" {
  source = "../catalog/units/function"
  path   = "function-${each.key}"

  expansion {
    for_each = { a = "a", b = "b" }
  }

  autoinclude {
    inputs = {
      leaked = true
    }
  }
}

unit "logs" {
  source = "../catalog/units/logs"
  path   = "logs"

  autoinclude {
    dependency "function" {
      config_path = unit.function.path
    }
  }
}
`
	overrideSrc := `
unit "function" {
  source = "../catalog/units/function"
  path   = "handler-${local.region}"

  autoinclude {
    dependency "queue" {
      config_path = unit.queue.path
    }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:              []byte(src),
			Filename:         "terragrunt.stack.hcl",
			StackDir:         testStackDir,
			OverrideSrc:      []byte(overrideSrc),
			OverrideFilename: filepath.Join(testStackDir, hclparse.AutoIncludeStackFile),
		},
	)
	require.NoError(t, err)
	require.Len(t, result.AutoIncludes, 2, "the base autoinclude of every overridden instance must be dropped")

	function, ok := result.AutoIncludes[hclparse.AutoIncludeKey(hclparse.KindUnit, "function")]
	require.True(t, ok, "the override's own autoinclude must resolve")
	require.Len(t, function.Dependencies, 1)
	assert.Equal(
		t,
		hclparse.SingleConfigPath(filepath.Join(testStackDir, hclparse.StackDir, "queue")),
		function.Dependencies[0].ConfigPath,
	)
	assert.Equal(t, []byte(overrideSrc), function.SourceBytes)

	logs, ok := result.AutoIncludes[hclparse.AutoIncludeKey(hclparse.KindUnit, "logs")]
	require.True(t, ok, "a sibling that is not overridden must keep its autoinclude")
	require.Len(t, logs.Dependencies, 1)
	assert.Equal(
		t,
		hclparse.SingleConfigPath(filepath.Join(testStackDir, hclparse.StackDir, "handler-eu")),
		logs.Dependencies[0].ConfigPath,
		"a reference to an overridden unit must resolve to the override's path",
	)
	assert.Equal(t, []byte(src), logs.SourceBytes)
}

func TestParseStackFile_OverrideReplacesStackAutoInclude(t *testing.T) {
	t.Parallel()

	src := `
unit "app" {
  source = "../catalog/units/app"
  path   = "app"
}

stack "inner" {
  source = "../catalog/stacks/inner"
  path   = "inner"

  autoinclude {
    unit "base" {
      source = "../catalog/units/base"
      path   = "base"
    }
  }
}
`
	overrideSrc := `
stack "inner" {
  source = "../catalog/stacks/inner"
  path   = "inner"

  autoinclude {
    unit "injected" {
      source = "../catalog/units/injected"
      path   = "injected"
    }
  }
}

unit "worker" {
  source = "../catalog/units/worker"
  path   = "worker-${each.key}"

  expansion {
    for_each = { a = "a", b = "b" }
  }

  autoinclude {
    dependency "app" {
      config_path = unit.app.path
    }

    inputs = {
      name = each.key
    }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:              []byte(src),
			Filename:         "terragrunt.stack.hcl",
			StackDir:         testStackDir,
			OverrideSrc:      []byte(overrideSrc),
			OverrideFilename: filepath.Join(testStackDir, hclparse.AutoIncludeStackFile),
		},
	)
	require.NoError(t, err)
	require.Len(t, result.AutoIncludes, 3)

	inner, ok := result.AutoIncludes[hclparse.AutoIncludeKey(hclparse.KindStack, "inner")]
	require.True(t, ok)
	assert.Equal(t, hclparse.KindStack, inner.Kind)
	assert.Equal(t, []byte(overrideSrc), inner.SourceBytes)

	body, ok := inner.RawBody.(*hclsyntax.Body)
	require.True(t, ok)
	assert.NotNil(t, hclparse.FindBlock(body, "unit", "injected"))
	assert.Nil(t, hclparse.FindBlock(body, "unit", "base"), "the base stack autoinclude must be dropped")

	for _, address := range []string{"worker[a]", "worker[b]"} {
		worker, ok := result.AutoIncludes[hclparse.AutoIncludeKey(hclparse.KindUnit, address)]
		require.True(t, ok, address)
		require.Len(t, worker.Dependencies, 1)
		assert.Equal(
			t,
			hclparse.SingleConfigPath(filepath.Join(testStackDir, hclparse.StackDir, "app")),
			worker.Dependencies[0].ConfigPath,
		)
	}
}

func TestParseStackFile_OverrideSkipsOverriddenBaseAutoInclude(t *testing.T) {
	t.Parallel()

	src := `
unit "function" {
  source = "../catalog/units/function"
  path   = "function"

  autoinclude {
    dependency "missing" {
      config_path = unit.missing.path
    }
  }
}
`
	overrideSrc := `
unit "function" {
  source = "../catalog/units/function"
  path   = "function"
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:              []byte(src),
			Filename:         "terragrunt.stack.hcl",
			StackDir:         testStackDir,
			OverrideSrc:      []byte(overrideSrc),
			OverrideFilename: filepath.Join(testStackDir, hclparse.AutoIncludeStackFile),
		},
	)
	require.NoError(t, err, "the autoinclude of an overridden base block must not be resolved")
	assert.Empty(t, result.AutoIncludes)
}

func TestParseStackFile_OverrideDuplicateUnits(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`
	overrideSrc := `
unit "app" {
  source = "../catalog/units/app"
  path   = "app"
}

unit "app" {
  source = "../catalog/units/app2"
  path   = "app2"
}
`

	_, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:              []byte(src),
			Filename:         "terragrunt.stack.hcl",
			StackDir:         testStackDir,
			OverrideSrc:      []byte(overrideSrc),
			OverrideFilename: filepath.Join(testStackDir, hclparse.AutoIncludeStackFile),
		},
	)

	var dupErr hclparse.DuplicateUnitNameError

	require.ErrorAs(t, err, &dupErr)
	assert.Equal(t, "app", dupErr.Name)
}

// TestParseStackFile_OverrideExpandedUnitRefs pins that every element of an expanded override block
// publishes its own unit.<name>[key].path ref.
func TestParseStackFile_OverrideExpandedUnitRefs(t *testing.T) {
	t.Parallel()

	src := `
unit "worker" {
  source = "../catalog/units/worker"
  path   = "worker"
}

unit "logs" {
  source = "../catalog/units/logs"
  path   = "logs"

  autoinclude {
    dependency "first" {
      config_path = unit.worker["a"].path
    }

    dependency "second" {
      config_path = unit.worker["b"].path
    }
  }
}
`
	overrideSrc := `
unit "worker" {
  source = "../catalog/units/worker"
  path   = "worker-${each.key}"

  expansion {
    for_each = { a = "a", b = "b" }
  }
}
`

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src:              []byte(src),
			Filename:         "terragrunt.stack.hcl",
			StackDir:         testStackDir,
			OverrideSrc:      []byte(overrideSrc),
			OverrideFilename: filepath.Join(testStackDir, hclparse.AutoIncludeStackFile),
		},
	)
	require.NoError(t, err)

	logs, ok := result.AutoIncludes[hclparse.AutoIncludeKey(hclparse.KindUnit, "logs")]
	require.True(t, ok)
	require.Len(t, logs.Dependencies, 2)

	for i, key := range []string{"a", "b"} {
		assert.Equal(
			t,
			hclparse.SingleConfigPath(filepath.Join(testStackDir, hclparse.StackDir, "worker-"+key)),
			logs.Dependencies[i].ConfigPath,
		)
	}
}

// Benchmarks

func BenchmarkParseStackFile_Simple(b *testing.B) {
	src := []byte(`
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "db" {
  source = "../catalog/units/db"
  path   = "db"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"
}
`)
	fs := vfs.NewMemMapFS()

	for b.Loop() {
		_, err := hclparse.ParseStackFile(
			b.Context(),
			fs,
			&hclparse.ParseStackFileInput{
				Src:      src,
				Filename: "terragrunt.stack.hcl",
				StackDir: testStackDir,
			},
		)
		if err != nil {
			require.NoError(b, err)
		}
	}
}

func BenchmarkParseStackFile_WithAutoInclude(b *testing.B) {
	src := []byte(`
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "db" {
  source = "../catalog/units/db"
  path   = "db"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
      mock_outputs = { id = "mock" }
    }

    inputs = {
      vpc_id = dependency.vpc.outputs.id
    }
  }
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
    }

    dependency "db" {
      config_path = unit.db.path
    }

    inputs = {
      vpc_id = dependency.vpc.outputs.id
      db_url = dependency.db.outputs.endpoint
    }
  }
}
`)
	fs := vfs.NewMemMapFS()

	for b.Loop() {
		_, err := hclparse.ParseStackFile(
			b.Context(),
			fs,
			&hclparse.ParseStackFileInput{
				Src:      src,
				Filename: "terragrunt.stack.hcl",
				StackDir: testStackDir,
			},
		)
		if err != nil {
			require.NoError(b, err)
		}
	}
}

func BenchmarkGenerateAutoIncludeFile(b *testing.B) {
	src := []byte(`
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
      mock_outputs_allowed_terraform_commands = ["plan"]
      mock_outputs = { val = "fake-val" }
    }

    inputs = {
      val = dependency.vpc.outputs.val
    }
  }
}
`)
	fs := vfs.NewMemMapFS()

	result, err := hclparse.ParseStackFile(
		b.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      src,
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
		},
	)
	if err != nil {
		require.NoError(b, err)
	}

	resolved := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]

	for b.Loop() {
		err := hclparse.GenerateAutoIncludeFile(fs, resolved, testGenDir, src, resolved.EvalCtx)
		if err != nil {
			require.NoError(b, err)
		}
	}
}

// TestAutoIncludeResolve_ResolvesValuesInConfigPath pins that a values.* reference in a dependency config_path
// resolves against the stack file's values at generate time, producing a concrete dependency path.
func TestAutoIncludeResolve_ResolvesValuesInConfigPath(t *testing.T) {
	t.Parallel()

	src := `
unit "u" {
  source = "../catalog/units/u"
  path   = "u"

  autoinclude {
    dependency "dep" {
      config_path = values.producer_path
    }
  }
}
`
	values := cty.ObjectVal(map[string]cty.Value{"producer_path": cty.StringVal("../producer")})

	result, err := hclparse.ParseStackFile(
		t.Context(),
		vfs.NewMemMapFS(),
		&hclparse.ParseStackFileInput{
			Src: []byte(
				src,
			),
			Filename: "terragrunt.stack.hcl",
			StackDir: testStackDir,
			Values:   &values,
		},
	)
	require.NoError(
		t,
		err,
		"values.* in a dependency config_path resolves against the stack values at generate time",
	)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "u")]
	require.True(t, ok)
	require.Len(t, resolved.Dependencies, 1)
	assert.Equal(t, "dep", resolved.Dependencies[0].Name)
	assert.Contains(
		t,
		resolved.Dependencies[0].ConfigPath,
		"producer",
		"config_path resolves to the value's concrete path",
	)
}

// TestGenerateAutoIncludeFile_ResolvesValues pins that a values.* reference anywhere in an autoinclude (inputs,
// mock_outputs, config_path) resolves against the stack file's values at generate time, like local.*, while
// dependency.*.outputs.* stays verbatim for the generated unit.
func TestGenerateAutoIncludeFile_ResolvesValues(t *testing.T) {
	t.Parallel()

	src := `
unit "producer" {
  source = "../catalog/units/producer"
  path   = "producer"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "producer" {
      config_path = unit.producer.path

      mock_outputs = {
        region = values.region
      }
    }

    inputs = {
      region   = values.region
      dep_addr = dependency.producer.outputs.address
    }
  }
}
`
	srcBytes := []byte(src)
	fs := vfs.NewMemMapFS()

	values := cty.ObjectVal(map[string]cty.Value{"region": cty.StringVal("us-east-1")})

	result, err := hclparse.ParseStackFile(t.Context(), fs, &hclparse.ParseStackFileInput{
		Src: srcBytes, Filename: "terragrunt.stack.hcl", StackDir: testStackDir, Values: &values,
	})
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok)

	err = hclparse.GenerateAutoIncludeFile(fs, resolved, testGenDir, srcBytes, resolved.EvalCtx)
	require.NoError(t, err)

	generated, err := vfs.ReadFile(fs, filepath.Join(testGenDir, hclparse.AutoIncludeFile))
	require.NoError(t, err)

	content := string(generated)
	assert.Contains(
		t,
		content,
		`"us-east-1"`,
		"a values.* reference resolves to its literal at generate time",
	)
	assert.NotContains(
		t,
		content,
		"values.region",
		"a values.* reference must not be left verbatim",
	)
	assert.Contains(
		t,
		content,
		"dependency.producer.outputs.address",
		"a dependency output reference stays verbatim for the generated unit",
	)
}

// TestAutoIncludeResolve_RejectsLocalsBlock verifies a locals block inside autoinclude is rejected for both kinds.
func TestAutoIncludeResolve_RejectsLocalsBlock(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		kind      string
		component string
		src       string
	}{
		{
			name:      "unit",
			kind:      "unit",
			component: "u",
			src: `
unit "u" {
  source = "../catalog/units/u"
  path   = "u"

  autoinclude {
    locals {
      x = 1
    }
  }
}
`,
		},
		{
			name:      "stack",
			kind:      "stack",
			component: "s",
			src: `
stack "s" {
  source = "../catalog/stacks/s"
  path   = "s"

  autoinclude {
    locals {
      x = 1
    }
  }
}
`,
		},
		{
			// A locals block nested inside a dependency block must also be rejected.
			name:      "nested inside dependency",
			kind:      "unit",
			component: "u",
			src: `
unit "u" {
  source = "../catalog/units/u"
  path   = "u"

  autoinclude {
    dependency "dep" {
      config_path = unit.u.path

      locals {
        x = 1
      }
    }
  }
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := hclparse.ParseStackFile(
				t.Context(),
				vfs.NewMemMapFS(),
				&hclparse.ParseStackFileInput{
					Src: []byte(tc.src), Filename: "terragrunt.stack.hcl", StackDir: testStackDir,
				},
			)

			var localsErr hclparse.AutoIncludeLocalsBlockError

			require.ErrorAs(t, err, &localsErr)
			assert.Equal(t, tc.kind, localsErr.Kind)
			assert.Equal(t, tc.component, localsErr.Component)
			assert.Contains(t, err.Error(), "declare locals at the stack level")
		})
	}
}

// TestAutoIncludeResolve_RejectsNestedAutoInclude verifies an autoinclude block nested directly inside an
// autoinclude block is rejected for both kinds.
func TestAutoIncludeResolve_RejectsNestedAutoInclude(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "unit",
			src: `
unit "u" {
  source = "../catalog/units/u"
  path   = "u"

  autoinclude {
    autoinclude {
      inputs = {
        x = "y"
      }
    }
  }
}
`,
		},
		{
			name: "stack",
			src: `
stack "s" {
  source = "../catalog/stacks/s"
  path   = "s"

  autoinclude {
    autoinclude {
      inputs = {
        x = "y"
      }
    }
  }
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := hclparse.ParseStackFile(
				t.Context(),
				vfs.NewMemMapFS(),
				&hclparse.ParseStackFileInput{
					Src: []byte(tc.src), Filename: "terragrunt.stack.hcl", StackDir: testStackDir,
				},
			)

			var nestedErr hclparse.AutoIncludeNestedError

			require.ErrorAs(t, err, &nestedErr)
			assert.Contains(t, err.Error(), "must not contain another autoinclude block")
		})
	}
}

// TestAutoIncludeResolve_RejectsDeeplyNestedBlocks verifies the nested-block recursion guard returns a typed error
// instead of overflowing the stack on a pathologically deep autoinclude body.
func TestAutoIncludeResolve_RejectsDeeplyNestedBlocks(t *testing.T) {
	t.Parallel()

	const depth = 1100 // exceeds maxBlockDepth

	nested := strings.Repeat("nested {\n", depth) + strings.Repeat("}\n", depth)
	src := `
unit "u" {
  source = "../catalog/units/u"
  path   = "u"

  autoinclude {
` + nested + `  }
}
`

	_, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src: []byte(src), Filename: "terragrunt.stack.hcl", StackDir: testStackDir,
	})
	require.Error(t, err)
	assert.Contains(
		t,
		err.Error(),
		"nesting too deep",
		"deep nesting must fail loud, not overflow the stack",
	)
}

// TestParseStackFile_AutoIncludeReferencesUnitMergedFromInclude verifies a unit declared in an included file is reachable as unit.<name>.path during autoinclude resolution.
func TestParseStackFile_AutoIncludeReferencesUnitMergedFromInclude(t *testing.T) {
	t.Parallel()

	fs := vfs.NewMemMapFS()

	mainSrc := `
include "shared" {
  path = "shared.hcl"
}
`

	includeSrc := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"

  autoinclude {
    dependency "vpc" {
      config_path = unit.vpc.path
    }
  }
}
`

	require.NoError(t, fs.MkdirAll(testStackDir, 0755))
	require.NoError(
		t,
		vfs.WriteFile(fs, filepath.Join(testStackDir, "shared.hcl"), []byte(includeSrc), 0644),
	)

	result, err := hclparse.ParseStackFile(t.Context(), fs, &hclparse.ParseStackFileInput{
		Src:      []byte(mainSrc),
		Filename: filepath.Join(testStackDir, "terragrunt.stack.hcl"),
		StackDir: testStackDir,
	})
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey("unit", "app")]
	require.True(t, ok, "autoinclude for unit 'app' (from included file) must be resolved")
	require.Len(t, resolved.Dependencies, 1)
	assert.Equal(t, "vpc", resolved.Dependencies[0].Name)
	assert.Equal(
		t,
		hclparse.SingleConfigPath(filepath.Join(testStackDir, ".terragrunt-stack", "vpc")),
		resolved.Dependencies[0].ConfigPath,
		"unit.vpc.path must resolve to vpc's generated path after include merge, not be undefined",
	)
}

func TestParseStackFile_IncludePathReferencesRootLocal(t *testing.T) {
	t.Parallel()

	fs := vfs.NewMemMapFS()

	mainSrc := `
locals {
  shared_file = "shared.hcl"
}

include "shared" {
  path = local.shared_file
}
`

	includeSrc := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`

	require.NoError(t, fs.MkdirAll(testStackDir, 0755))
	require.NoError(
		t,
		vfs.WriteFile(fs, filepath.Join(testStackDir, "shared.hcl"), []byte(includeSrc), 0644),
	)

	result, err := hclparse.ParseStackFile(t.Context(), fs, &hclparse.ParseStackFileInput{
		Src:      []byte(mainSrc),
		Filename: filepath.Join(testStackDir, "terragrunt.stack.hcl"),
		StackDir: testStackDir,
	})
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
	assert.Equal(t, "vpc", result.Units[0].Name)
}

// TestParseStackFile_BootstrapUnitPathEvalErrorSurfaces verifies the bootstrap path returns an error when a unit's path expression cannot be evaluated.
func TestParseStackFile_BootstrapUnitPathEvalErrorSurfaces(t *testing.T) {
	t.Parallel()

	src := `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = get_repo_root()
}
`

	_, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src: []byte(src), Filename: "terragrunt.stack.hcl", StackDir: testStackDir,
	})
	require.Error(
		t,
		err,
		"bootstrap parse must surface unsupported-function eval errors instead of silently skipping the unit",
	)
	assert.Contains(
		t,
		err.Error(),
		"get_repo_root",
		"error must name the offending function so users can locate it",
	)
}

// TestParseStackFile_BootstrapStackSourceEvalErrorSurfaces pins the same hardening for stack-block source expressions.
func TestParseStackFile_BootstrapStackSourceEvalErrorSurfaces(t *testing.T) {
	t.Parallel()

	src := `
stack "networking" {
  source = get_repo_root()
  path   = "networking"
}
`

	_, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src: []byte(src), Filename: "terragrunt.stack.hcl", StackDir: testStackDir,
	})
	require.Error(
		t,
		err,
		"bootstrap parse must surface unsupported-function eval errors in stack source instead of silently skipping the stack",
	)
	assert.Contains(
		t,
		err.Error(),
		"get_repo_root",
		"error must name the offending function so users can locate it",
	)
}
func TestParseStackFile_LocalEvaluatedOnce(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	includePath := venvtest.Root("/includes/extra.stack.hcl")

	onceFn := function.New(&function.Spec{
		Type: function.StaticReturnType(cty.String),
		Impl: func([]cty.Value, cty.Type) (cty.Value, error) {
			calls.Add(1)
			return cty.StringVal(includePath), nil
		},
	})

	fs := vfs.NewMemMapFS()
	require.NoError(t, vfs.WriteFile(fs, includePath, []byte(`
unit "extra" {
  source = "../catalog/units/extra"
  path   = "extra"
}
`), 0644))

	src := []byte(`
locals {
  include_file = once()
}

include "extra" {
  path = local.include_file
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"
}
`)

	_, err := hclparse.ParseStackFile(t.Context(), fs, &hclparse.ParseStackFileInput{
		Src:      src,
		Filename: "terragrunt.stack.hcl",
		StackDir: venvtest.Root("/test"),
		Functions: map[string]function.Function{
			"once": onceFn,
		},
	})

	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())
}

func TestParseStackFile_DefaultComponentPaths(t *testing.T) {
	t.Parallel()

	result, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src: []byte(`
unit "vpc" {
  source = "../catalog/units/network"
}
stack "dev" {
  source = "../catalog/stacks/environment"
}
`),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
	})
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
	require.Len(t, result.Stacks, 1)
	assert.Equal(t, "vpc", result.Units[0].Path)
	assert.Equal(t, "dev", result.Stacks[0].Path)
}

func TestParseStackFile_MissingRequiredSourceReturnsError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "unit missing source",
			src: `
unit "vpc" {
  path = "vpc"
}
`,
		},
		{
			name: "stack missing source",
			src: `
stack "networking" {
  path = "networking"
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := hclparse.ParseStackFile(
				t.Context(),
				vfs.NewMemMapFS(),
				&hclparse.ParseStackFileInput{
					Src:      []byte(tc.src),
					Filename: "terragrunt.stack.hcl",
					StackDir: testStackDir,
				},
			)

			require.Error(t, err)
		})
	}
}

func TestParseStackFile_LocalsCycleIsDeterministic(t *testing.T) {
	t.Parallel()

	src := []byte(`
locals {
  a = local.b
  b = local.c
  c = local.a
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`)

	var first []string

	for i := range 5 {
		_, err := hclparse.ParseStackFile(
			t.Context(),
			vfs.NewMemMapFS(),
			&hclparse.ParseStackFileInput{
				Src:      src,
				Filename: "terragrunt.stack.hcl",
				StackDir: testStackDir,
			},
		)
		require.Error(t, err)

		var cycleErr hclparse.LocalsCycleError
		require.ErrorAs(t, err, &cycleErr)

		if i == 0 {
			first = cycleErr.Names
			continue
		}

		assert.Equal(
			t,
			first,
			cycleErr.Names,
			"cycle path must be deterministic across runs (run %d)",
			i,
		)
	}
}

func TestParseStackFile_LocalsEvaluateInDependencyOrder(t *testing.T) {
	t.Parallel()

	src := `
locals {
  joined = "${local.left}+${local.right}"
  left   = "${local.root}/left"
  right  = "${local.root}/right"
  root   = "root"
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
  values = {
    joined = local.joined
  }
}
`

	result, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src:      []byte(src),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
	})
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
	require.NotNil(t, result.Units[0].Values)
	assert.Equal(t, cty.StringVal("root/left+root/right"), result.Units[0].Values.GetAttr("joined"))
}

func TestParseStackFile_LocalWaitingOnSiblingEvaluatedOnce(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	onceFn := function.New(&function.Spec{
		Type: function.StaticReturnType(cty.String),
		Impl: func([]cty.Value, cty.Type) (cty.Value, error) {
			calls.Add(1)
			return cty.StringVal("once"), nil
		},
	})

	src := `
locals {
  a = [once(), local.z]
  z = "z"
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`

	_, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src:      []byte(src),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
		Functions: map[string]function.Function{
			"once": onceFn,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())
}

func TestParseStackFile_BareLocalSeesEverySibling(t *testing.T) {
	t.Parallel()

	src := `
locals {
  all = local
  z   = "z"
}

unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
  values = {
    all = local.all
  }
}
`

	result, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src:      []byte(src),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
	})
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
	require.NotNil(t, result.Units[0].Values)

	all := result.Units[0].Values.GetAttr("all")
	require.True(t, all.Type().IsObjectType())
	require.True(t, all.Type().HasAttribute("z"))
	assert.Equal(t, cty.StringVal("z"), all.GetAttr("z"))
}

func TestParseStackFile_LiteralIndexWaitsOnlyOnNamedLocal(t *testing.T) {
	t.Parallel()

	src := `
locals {
  name   = "demo"
  prefix = local["name"]
  label  = "${local.prefix}-app"
}

unit "app" {
  source = "../catalog/units/app"
  path   = local.label
}
`

	result, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src:      []byte(src),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
	})
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
	assert.Equal(t, "demo-app", result.Units[0].Path)
}

func TestParseStackFile_DynamicIndexSeesEverySibling(t *testing.T) {
	t.Parallel()

	src := `
locals {
  key    = "z"
  picked = local[local.key]
  z      = "z"
}

unit "app" {
  source = "../catalog/units/app"
  path   = local.picked
}
`

	result, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src:      []byte(src),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
	})
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
	assert.Equal(t, "z", result.Units[0].Path)
}

func TestParseStackFile_DynamicIndexWithDependent(t *testing.T) {
	t.Parallel()

	src := `
locals {
  key    = "a"
  a      = "ok"
  picked = local[local.key]
  use    = "${local.picked}-app"
}

unit "app" {
  source = "../catalog/units/app"
  path   = local.use
}
`

	result, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src:      []byte(src),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
	})
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
	assert.Equal(t, "ok-app", result.Units[0].Path)
}

func TestParseStackFile_DynamicIndexOfDynamicIndex(t *testing.T) {
	t.Parallel()

	src := `
locals {
  first_key  = "second"
  second_key = "a"
  a          = "ok"
  first      = local[local.first_key]
  second     = local[local.second_key]
  use        = "${local.first}-app"
}

unit "app" {
  source = "../catalog/units/app"
  path   = local.use
}
`

	result, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src:      []byte(src),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
	})
	require.NoError(t, err)
	require.Len(t, result.Units, 1)
	assert.Equal(t, "ok-app", result.Units[0].Path)
}

func TestParseStackFile_LiteralIndexCycleIsReported(t *testing.T) {
	t.Parallel()

	src := `
locals {
  a = local["b"]
  b = local.a
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"
}
`

	_, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
		Src:      []byte(src),
		Filename: "terragrunt.stack.hcl",
		StackDir: testStackDir,
	})

	var cycleErr hclparse.LocalsCycleError
	require.ErrorAs(t, err, &cycleErr)
	assert.Equal(t, []string{"a", "b"}, cycleErr.Names)
}

func TestParseStackFile_LocalEvalErrorNamesFailingLocal(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		src    string
		failed string
	}{
		{
			name: "undefined local",
			src: `
locals {
  a = local.missing
}
`,
			failed: "a",
		},
		{
			name: "dependent of failing local",
			src: `
locals {
  a = local.b
  b = unit.vpc.path
}
`,
			failed: "b",
		},
		{
			name: "failure alongside cycle",
			src: `
locals {
  a = local.b
  b = local.a
  c = unit.vpc.path
}
`,
			failed: "c",
		},
		{
			name: "first failure by name",
			src: `
locals {
  root = "root"
  y    = "${local.root}${unit.vpc.path}"
  x    = unit.vpc.path
}
`,
			failed: "x",
		},
		{
			name: "dynamic index of undefined local",
			src: `
locals {
  key    = "missing"
  picked = local[local.key]
  use    = local.picked
}
`,
			failed: "picked",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			src := tc.src + `
unit "vpc" {
  source = "../catalog/units/vpc"
  path   = "vpc"
}
`

			_, err := hclparse.ParseStackFile(t.Context(), vfs.NewMemMapFS(), &hclparse.ParseStackFileInput{
				Src:      []byte(src),
				Filename: "terragrunt.stack.hcl",
				StackDir: testStackDir,
			})

			var localErr hclparse.LocalEvalError

			require.ErrorAs(t, err, &localErr)
			assert.Equal(t, tc.failed, localErr.Name)
		})
	}
}

func TestParseStackFile_IncludePathNullCarriesSourcePosition(t *testing.T) {
	t.Parallel()

	fs := vfs.NewMemMapFS()
	require.NoError(t, vfs.WriteFile(fs, "/test/dummy.stack.hcl", []byte(`
unit "extra" {
  source = "../catalog/units/extra"
  path   = "extra"
}
`), 0644))

	src := []byte(`
locals {
  bad = null
}

include "extra" {
  path = local.bad
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"
}
`)

	_, err := hclparse.ParseStackFile(
		t.Context(),
		fs,
		&hclparse.ParseStackFileInput{
			Src:      src,
			Filename: "terragrunt.stack.hcl",
			StackDir: "/test",
		},
	)
	require.Error(t, err)

	var validationErr hclparse.IncludeValidationError
	require.ErrorAs(t, err, &validationErr)

	var diags hcl.Diagnostics
	require.ErrorAs(t, err, &diags)
	require.NotEmpty(t, diags)
	require.NotNil(
		t,
		diags[0].Subject,
		"include validation diag must carry a source position for editor underlining",
	)
	assert.Equal(t, "terragrunt.stack.hcl", diags[0].Subject.Filename)
}

func TestParseStackFile_IncludeDefaultsUnitPath(t *testing.T) {
	t.Parallel()

	// The include path is resolved relative to the parent stack file's StackDir
	// (here: `/test`), so the included file must live alongside the parent.
	fs := vfs.NewMemMapFS()
	require.NoError(t, vfs.WriteFile(fs, "/test/extra.stack.hcl", []byte(`
unit "extra" {
  source = "../catalog/units/extra"
}
`), 0644))

	src := []byte(`
include "extra" {
  path = "extra.stack.hcl"
}

unit "app" {
  source = "../catalog/units/app"
  path   = "app"
}
`)

	result, err := hclparse.ParseStackFile(t.Context(), fs, &hclparse.ParseStackFileInput{
		Src:      src,
		Filename: "terragrunt.stack.hcl",
		StackDir: "/test",
	})

	require.NoError(t, err)
	require.Len(t, result.Units, 2)
	assert.Equal(t, "extra", result.Units[1].Path)
}

// resolvePathAutoInclude resolves the autoinclude of the unit app in the stack file src of stackDir.
func resolvePathAutoInclude(t *testing.T, fsys vfs.FS, stackDir string, src []byte) *hclparse.AutoIncludeResolved {
	t.Helper()

	result, err := hclparse.ParseStackFile(t.Context(), fsys, &hclparse.ParseStackFileInput{
		Src:       src,
		Filename:  "terragrunt.stack.hcl",
		StackDir:  stackDir,
		Variables: pathVars(stackDir),
		Functions: pathFuncs(),
	})
	require.NoError(t, err)

	resolved, ok := result.AutoIncludes[hclparse.AutoIncludeKey(hclparse.KindUnit, "app")]
	require.True(t, ok)

	return resolved
}
