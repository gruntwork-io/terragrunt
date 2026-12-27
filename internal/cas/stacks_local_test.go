package cas_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

// serviceUnitName is the unit block that buildLocalStackFixture wires up with
// update_source_with_cas, so it is the block whose source gets rewritten.
const serviceUnitName = "service"

func TestProcessStackComponent_LocalSource_RewritesStackSources(t *testing.T) {
	t.Parallel()

	root := buildLocalStackFixture(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := root + "//stacks/my-stack"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	stackFile := filepath.Join(result.ContentDir, "terragrunt.stack.hcl")
	require.FileExists(t, stackFile)

	content, err := os.ReadFile(stackFile)
	require.NoError(t, err)

	contentStr := string(content)

	assert.Contains(
		t,
		contentStr,
		"cas::sha256:",
		"service unit source should be rewritten to a SHA-256 CAS ref",
	)
	assert.Contains(t, contentStr, "update_source_with_cas", "flag should be preserved")
	assert.Contains(
		t,
		contentStr,
		`"../../units/plain-service"`,
		"plain unit source should be unchanged",
	)
}

func TestProcessStackComponent_LocalSource_RewritesUnitSources(t *testing.T) {
	t.Parallel()

	root := buildLocalStackFixture(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := root + "//stacks/my-stack"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	// contentDir = <tmp>/repo/stacks/my-stack, so repo root is two dirs up.
	repoCopy := filepath.Dir(filepath.Dir(result.ContentDir))
	unitFile := filepath.Join(repoCopy, "units", "my-service", "terragrunt.hcl")
	require.FileExists(t, unitFile)

	content, err := os.ReadFile(unitFile)
	require.NoError(t, err)

	contentStr := string(content)

	assert.Contains(
		t,
		contentStr,
		"cas::sha256:",
		"unit terraform source should be rewritten to a SHA-256 CAS ref",
	)
	// The terraform.source uses "//", so the rewritten CAS ref must preserve
	// the "//subdir" tail. The synthetic tree is rooted at the resolved base
	// directory so sibling files stay reachable from the materialized unit.
	assert.Contains(
		t,
		contentStr,
		"//modules/vpc",
		"rewritten CAS ref should preserve the //subdir tail",
	)
}

func TestProcessStackComponent_LocalSource_UpdateSourceWithCASExpressions(t *testing.T) {
	t.Parallel()

	const casRefPrefix = "cas::sha256:"

	testCases := []struct {
		expectedErr   error
		name          string
		stackExpr     string
		unitExpr      string
		stackContains string
		unitContains  string
	}{
		{
			name:          "negated false",
			stackExpr:     `!false`,
			unitExpr:      `!false`,
			stackContains: casRefPrefix,
			unitContains:  casRefPrefix,
		},
		{
			name:          "negated true on terraform block",
			stackExpr:     `true`,
			unitExpr:      `!true`,
			stackContains: casRefPrefix,
			unitContains:  `"../..//modules/vpc"`,
		},
		{
			name:          "negated true on unit block",
			stackExpr:     `!true`,
			unitExpr:      `true`,
			stackContains: `"../..//units/my-service"`,
			unitContains:  `"../..//modules/vpc"`,
		},
		{
			name:          "literal and local",
			stackExpr:     `true && local.use_cas`,
			unitExpr:      `true && local.use_cas`,
			stackContains: casRefPrefix,
			unitContains:  casRefPrefix,
		},
		{
			name:        "function call on terraform block",
			stackExpr:   `true`,
			unitExpr:    `tobool("true")`,
			expectedErr: cas.ErrUpdateSourceWithCASNotConstant,
		},
		{
			name:        "function call on unit block",
			stackExpr:   `tobool("true")`,
			unitExpr:    `true`,
			expectedErr: cas.ErrUpdateSourceWithCASNotConstant,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := buildLocalStackFixture(t)

			require.NoError(t, os.WriteFile(
				filepath.Join(root, "stacks", "my-stack", "terragrunt.stack.hcl"),
				[]byte(`locals {
  use_cas = true
}

unit "service" {
  source = "../..//units/my-service"

  update_source_with_cas = `+tc.stackExpr+`

  path = "service"
}
`),
				0o644,
			))
			require.NoError(t, os.WriteFile(
				filepath.Join(root, "units", "my-service", "terragrunt.hcl"),
				[]byte(`locals {
  use_cas = true
}

terraform {
  source = "../..//modules/vpc"

  update_source_with_cas = `+tc.unitExpr+`
}
`),
				0o644,
			))

			l := logger.CreateLogger()

			storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
			c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
			require.NoError(t, err)

			v := venvtest.NewOSWithEmptyEnv()

			result, err := c.ProcessStackComponent(t.Context(), l, v, root+"//stacks/my-stack", "stack")
			if tc.expectedErr != nil {
				require.ErrorIs(t, err, tc.expectedErr)

				return
			}

			require.NoError(t, err)

			defer result.Cleanup()

			stackContent, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
			require.NoError(t, err)

			// contentDir = <tmp>/repo/stacks/my-stack, so repo root is two dirs up.
			repoCopy := filepath.Dir(filepath.Dir(result.ContentDir))

			unitContent, err := os.ReadFile(filepath.Join(repoCopy, "units", "my-service", "terragrunt.hcl"))
			require.NoError(t, err)

			assert.Contains(t, string(stackContent), tc.stackContains)
			assert.Contains(t, string(unitContent), tc.unitContains)
		})
	}
}

func TestProcessStackComponent_LocalSource_DoesNotMutateInput(t *testing.T) {
	t.Parallel()

	root := buildLocalStackFixture(t)
	l := logger.CreateLogger()

	before := snapshotTree(t, root)

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := root + "//stacks/my-stack"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(t, err)

	result.Cleanup()

	after := snapshotTree(t, root)
	assert.Equal(t, before, after, "processing must not mutate the local source tree")
}

func TestProcessStackComponent_LocalSource_DeterministicOutput(t *testing.T) {
	t.Parallel()

	root := buildLocalStackFixture(t)
	l := logger.CreateLogger()

	v := venvtest.NewOSWithEmptyEnv()

	readStackFile := func() string {
		storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
		c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
		require.NoError(t, err)

		source := root + "//stacks/my-stack"

		result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
		require.NoError(t, err)

		defer result.Cleanup()

		content, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
		require.NoError(t, err)

		return string(content)
	}

	first := readStackFile()
	second := readStackFile()

	assert.Equal(
		t,
		first,
		second,
		"processing the same local source twice should produce identical output",
	)
}

func TestProcessStackComponent_LocalSource_ContentAddressedCacheKey(t *testing.T) {
	t.Parallel()

	// Two fixtures with the same relative layout but different module contents
	// must yield different synthetic tree hashes; otherwise one source would
	// poison the cache for the other.
	rootA := buildLocalStackFixture(t)
	rootB := buildLocalStackFixture(t)

	// Mutate B's module to make it materially different.
	require.NoError(t, os.WriteFile(
		filepath.Join(rootB, "modules", "vpc", "main.tf"),
		[]byte(`resource "aws_vpc" "different" {
  cidr_block = "192.168.0.0/16"
}
`), 0o644))

	refA := serviceUnitCASRef(t, rootA)
	refB := serviceUnitCASRef(t, rootB)

	require.True(t, strings.HasPrefix(refA, "cas::sha256:"))
	require.True(t, strings.HasPrefix(refB, "cas::sha256:"))
	assert.NotEqual(t, refA, refB, "different module contents must produce different CAS refs")

	// And identical content at a fresh path must re-hash to the same ref.
	rootC := buildLocalStackFixture(t)
	refC := serviceUnitCASRef(t, rootC)
	assert.Equal(
		t,
		refA,
		refC,
		"identical content at a different absolute path must hash identically",
	)
}

func TestProcessStackComponent_LocalSource_NonExistentPath(t *testing.T) {
	t.Parallel()

	c, v := newCAS(t)
	l := logger.CreateLogger()

	// Absolute path that does not exist must not be misinterpreted as a URL.
	source := filepath.Join(helpers.TmpDirWOSymlinks(t), "does-not-exist")

	_, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.Error(t, err, "non-existent local path must fail")
	require.ErrorIs(t, err, fs.ErrNotExist, "error must be a local file-not-found error")
}

func TestProcessStackComponent_LocalSource_RegularFileRejected(t *testing.T) {
	t.Parallel()

	c, v := newCAS(t)
	l := logger.CreateLogger()

	// A regular file is not a valid component source. The local flow rejects
	// non-directories with ErrNotADirectory; the remote flow would fail at URL
	// parsing / ls-remote. Either way, the call must return an error rather
	// than silently succeeding.
	tmp := helpers.TmpDirWOSymlinks(t)
	filePath := filepath.Join(tmp, "a-file")
	require.NoError(t, os.WriteFile(filePath, []byte("x"), 0o644))

	_, err := c.ProcessStackComponent(t.Context(), l, v, filePath, "stack")
	require.Error(t, err, "a regular file must not be accepted as a component source")
}

func TestProcessStackComponent_LocalSource_MissingSubdir(t *testing.T) {
	t.Parallel()

	c, v := newCAS(t)
	l := logger.CreateLogger()

	root := buildLocalStackFixture(t)
	source := root + "//stacks/does-not-exist"

	_, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.Error(t, err, "missing subdir inside a local source must fail")
	assert.Contains(t, err.Error(), "does-not-exist")
}

func TestProcessStackComponent_LocalSource_SymlinkEscapesRepo(t *testing.T) {
	t.Parallel()

	c, v := newCAS(t)
	l := logger.CreateLogger()

	tmp := helpers.TmpDirWOSymlinks(t)

	outside := filepath.Join(tmp, "outside")
	require.NoError(t, os.MkdirAll(outside, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("nope"), 0o644))

	root := filepath.Join(tmp, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "stacks", "my-stack"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "stacks", "my-stack", "terragrunt.stack.hcl"),
		[]byte(""),
		0o644,
	))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "escape")))

	_, err := c.ProcessStackComponent(t.Context(), l, v, root+"//stacks/my-stack", "stack")
	require.Error(t, err, "symlink pointing outside the source root must be rejected")
	require.ErrorIs(t, err, cas.ErrSourceEscapesRepo)
}

// TestProcessStackComponent_LocalSource_NarrowsSelfContainedComponent pins that a
// component that reads nothing outside its own directory is copied alone, and
// that every other component still gets the whole source.
func TestProcessStackComponent_LocalSource_NarrowsSelfContainedComponent(t *testing.T) {
	t.Parallel()

	const (
		plain  = "terraform {\n  source = \"../../modules/vpc\"\n}\n"
		viaCAS = "terraform {\n  source = \"../../modules/vpc\"\n\n  update_source_with_cas = true\n}\n"
	)

	root := filepath.Join(helpers.TmpDirWOSymlinks(t), "repo")

	for name, content := range map[string]string{
		"modules/vpc/main.tf":               "# vpc",
		"units/plain/terragrunt.hcl":        plain,
		"units/plain/files/policy.json":     "{}",
		"units/plain-sibling/main.tf":       "# sibling",
		"units/via-cas/terragrunt.hcl":      viaCAS,
		"units/linked/terragrunt.hcl":       plain,
		"units/initialized/terragrunt.hcl":  plain,
		"stacks/plain/terragrunt.stack.hcl": "",

		"stacks/unit-dir/terragrunt.stack.hcl":   "",
		"stacks/unit-dir/terragrunt.hcl/main.tf": "# main",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	vpc := filepath.Join("..", "..", "modules", "vpc", "main.tf")
	require.NoError(t, os.Symlink(vpc, filepath.Join(root, "units", "linked", "main.tf")))
	require.NoError(t, os.Symlink("units", filepath.Join(root, "alias")))
	require.NoError(t, os.Mkdir(filepath.Join(root, "units", "initialized", ".terraform"), 0o755))
	require.NoError(t, os.Symlink(root, filepath.Join(root, "units", "initialized", ".terraform", "plugin")))

	tests := []struct {
		name      string
		dir       string
		wantFile  string
		wantWhole bool
	}{
		{name: "self-contained unit", dir: "units/plain", wantFile: "files/policy.json"},
		{name: "self-contained stack", dir: "stacks/plain", wantFile: "terragrunt.stack.hcl"},
		{name: "directory without a unit or stack", dir: "modules/vpc", wantFile: "main.tf"},
		{name: "directory named like a unit file", dir: "stacks/unit-dir", wantFile: "terragrunt.hcl/main.tf"},
		{name: "symlink in an ignored directory", dir: "units/initialized", wantFile: "terragrunt.hcl"},
		{name: "source rewritten through CAS", dir: "units/via-cas", wantFile: "terragrunt.hcl", wantWhole: true},
		{name: "symlink out of the directory", dir: "units/linked", wantFile: "main.tf", wantWhole: true},
		{name: "directory behind a symlink", dir: "alias/plain", wantFile: "files/policy.json", wantWhole: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, v := newCAS(t)

			result, err := c.ProcessStackComponent(t.Context(), logger.CreateLogger(), v, root+"//"+tt.dir, "unit")
			require.NoError(t, err)

			defer result.Cleanup()

			assert.FileExists(t, filepath.Join(result.ContentDir, filepath.FromSlash(tt.wantFile)))

			copied := filepath.Dir(filepath.Dir(result.ContentDir))
			sibling := filepath.Join(copied, "units", "plain-sibling", "main.tf")

			if tt.wantWhole {
				assert.FileExists(t, sibling)

				return
			}

			assert.NoFileExists(t, sibling)
			assert.NoFileExists(t, filepath.Join(copied, "alias"))
		})
	}
}

// TestProcessStackComponent_LocalSource_ProviderCacheDirIgnored covers a unit
// that has already been initialized with the provider cache enabled: the
// plugins under .terraform are links into a shared cache directory outside the
// unit, and the snapshot has to drop that directory instead of reading the
// links as an attempt to escape.
func TestProcessStackComponent_LocalSource_ProviderCacheDirIgnored(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == osWindows {
		t.Skip("os.Symlink on Windows requires special permissions; covered by Unix CI")
	}

	c, v := newCAS(t)
	l := logger.CreateLogger()

	tmp := helpers.TmpDirWOSymlinks(t)

	pluginCache := filepath.Join(
		tmp, "plugin-cache", "registry.opentofu.org", "hashicorp", "aws", "5.0.0", "darwin_arm64",
	)
	require.NoError(t, os.MkdirAll(pluginCache, 0o755))

	root := filepath.Join(tmp, "repo")
	unit := filepath.Join(root, "units", "my-service")
	require.NoError(t, os.MkdirAll(unit, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(unit, "terragrunt.hcl"), []byte(""), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(unit, ".terraform.lock.hcl"),
		[]byte(`provider "registry.opentofu.org/hashicorp/aws" {
  version = "5.0.0"
}
`),
		0o644,
	))

	providers := filepath.Join(
		unit, ".terraform", "providers", "registry.opentofu.org", "hashicorp", "aws", "5.0.0",
	)
	require.NoError(t, os.MkdirAll(providers, 0o755))
	require.NoError(t, os.Symlink(pluginCache, filepath.Join(providers, "darwin_arm64")))

	result, err := c.ProcessStackComponent(t.Context(), l, v, root+"//units/my-service", "unit")
	require.NoError(t, err)

	defer result.Cleanup()

	assert.FileExists(t, filepath.Join(result.ContentDir, "terragrunt.hcl"))
	assert.FileExists(
		t,
		filepath.Join(result.ContentDir, ".terraform.lock.hcl"),
		"the lock file is source and must survive the .terraform exclusion",
	)
	assert.NoDirExists(t, filepath.Join(result.ContentDir, ".terraform"))
}

// TestProcessStackComponent_LocalSource_TerragruntCacheDirIgnored covers a unit
// that has been run in place, leaving a .terragrunt-cache working copy that
// carries its own initialized .terraform directory.
func TestProcessStackComponent_LocalSource_TerragruntCacheDirIgnored(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == osWindows {
		t.Skip("os.Symlink on Windows requires special permissions; covered by Unix CI")
	}

	c, v := newCAS(t)
	l := logger.CreateLogger()

	tmp := helpers.TmpDirWOSymlinks(t)

	pluginCache := filepath.Join(tmp, "plugin-cache", "hashicorp", "aws", "5.0.0", "darwin_arm64")
	require.NoError(t, os.MkdirAll(pluginCache, 0o755))

	root := filepath.Join(tmp, "repo")
	unit := filepath.Join(root, "units", "my-service")
	require.NoError(t, os.MkdirAll(unit, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(unit, "terragrunt.hcl"), []byte(""), 0o644))

	workingCopy := filepath.Join(unit, ".terragrunt-cache", "aBc123", "dEf456")
	providers := filepath.Join(workingCopy, ".terraform", "providers", "hashicorp", "aws", "5.0.0")
	require.NoError(t, os.MkdirAll(providers, 0o755))
	require.NoError(t, os.Symlink(pluginCache, filepath.Join(providers, "darwin_arm64")))

	result, err := c.ProcessStackComponent(t.Context(), l, v, root+"//units/my-service", "unit")
	require.NoError(t, err)

	defer result.Cleanup()

	assert.FileExists(t, filepath.Join(result.ContentDir, "terragrunt.hcl"))
	assert.NoDirExists(t, filepath.Join(result.ContentDir, ".terragrunt-cache"))
}

// TestProcessStackComponent_LocalSource_SymlinkedCacheDirIgnored covers the
// cache directory itself being a link to storage elsewhere, which the walk sees
// as a symlink rather than a directory.
func TestProcessStackComponent_LocalSource_SymlinkedCacheDirIgnored(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == osWindows {
		t.Skip("os.Symlink on Windows requires special permissions; covered by Unix CI")
	}

	c, v := newCAS(t)
	l := logger.CreateLogger()

	tmp := helpers.TmpDirWOSymlinks(t)

	elsewhere := filepath.Join(tmp, "scratch", "terraform-dir")
	require.NoError(t, os.MkdirAll(elsewhere, 0o755))

	root := filepath.Join(tmp, "repo")
	unit := filepath.Join(root, "units", "my-service")
	require.NoError(t, os.MkdirAll(unit, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(unit, "terragrunt.hcl"), []byte(""), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(unit, "main.tf"), []byte(""), 0o644))
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(unit, ".terraform")))

	result, err := c.ProcessStackComponent(t.Context(), l, v, root+"//units/my-service", "unit")
	require.NoError(t, err)

	defer result.Cleanup()

	assert.FileExists(
		t,
		filepath.Join(result.ContentDir, "main.tf"),
		"skipping the link must not cut the walk short for its siblings",
	)
	assert.NoFileExists(t, filepath.Join(result.ContentDir, ".terraform"))
}

// TestProcessStackComponent_LocalSource_CacheDirNamedSourceCopied covers a
// source that carries a cache directory's name. Dropping it would leave the
// component with nothing at all, so the exclusion stops at the source itself.
func TestProcessStackComponent_LocalSource_CacheDirNamedSourceCopied(t *testing.T) {
	t.Parallel()

	c, v := newCAS(t)
	l := logger.CreateLogger()

	root := filepath.Join(helpers.TmpDirWOSymlinks(t), ".terragrunt-cache")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.tf"), []byte(""), 0o644))

	result, err := c.ProcessStackComponent(t.Context(), l, v, root, "unit")
	require.NoError(t, err)

	defer result.Cleanup()

	assert.FileExists(t, filepath.Join(result.ContentDir, "main.tf"))
}

// TestProcessStackComponent_LocalSource_CacheDirsDoNotAffectCASRefs pins the
// cache-key half of the exclusion: local working state changes on every init,
// so a snapshot that included it would hand out a different CAS ref for source
// that never changed.
func TestProcessStackComponent_LocalSource_CacheDirsDoNotAffectCASRefs(t *testing.T) {
	t.Parallel()

	clean := buildLocalStackFixture(t)
	initialized := buildLocalStackFixture(t)

	for _, dir := range []string{
		filepath.Join(initialized, "modules", "vpc", ".terraform", "modules"),
		filepath.Join(initialized, "units", "my-service", ".terragrunt-cache", "aBc123"),
	} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "state.json"), []byte("{}"), 0o644))
	}

	assert.Equal(
		t,
		serviceUnitCASRef(t, clean),
		serviceUnitCASRef(t, initialized),
		"local working state must not change the CAS ref of unchanged source",
	)
}

// TestProcessStackComponent_LocalSource_StackOutputDirIgnored exercises the
// same-repo consumer layout from issue #6663: a catalog repository that also
// contains a live stack (examples/live) consuming it through a local "../.."
// source, which makes the repository root the tree CAS copies and hashes.
// Running Terragrunt in the consumer generates .terragrunt-stack output
// inside that tree, and generated units embed the previous run's cas:: refs,
// so hashing it would change the CAS key of an unchanged source on every
// regeneration. Tool-managed links inside the generated tree can also point
// anywhere on the host, so the walk must not descend into it at all.
func TestProcessStackComponent_LocalSource_StackOutputDirIgnored(t *testing.T) {
	t.Parallel()

	clean := buildLocalStackFixture(t)
	consumed := buildLocalStackFixture(t)

	// Leftover output of a previous Terragrunt run in the same-repo consumer:
	// a generated unit embedding that run's cas:: ref, plus a link escaping
	// the source tree (e.g. a provider-cache or kubeconfig link).
	generated := filepath.Join(consumed, "examples", "live", ".terragrunt-stack", "service")
	require.NoError(t, os.MkdirAll(generated, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(generated, "terragrunt.hcl"),
		[]byte(`terraform {
  source = "cas::sha256:previous-generation//modules/vpc"
}
`),
		0o644,
	))

	// os.Symlink requires special permissions on Windows
	if runtime.GOOS != osWindows {
		require.NoError(t, os.Symlink(
			filepath.Join(t.TempDir(), "outside"),
			filepath.Join(generated, "kubeconfig.yml"),
		))
	}

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	result, err := c.ProcessStackComponent(
		t.Context(),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		consumed+"//stacks/my-stack",
		"stack",
	)
	require.NoError(t, err, "generated stack output must not break processing the source that contains it")

	defer result.Cleanup()

	// contentDir = <tmp>/repo/stacks/my-stack, so repo root is two dirs up.
	repoCopy := filepath.Dir(filepath.Dir(result.ContentDir))
	assert.NoDirExists(
		t,
		filepath.Join(repoCopy, "examples", "live", ".terragrunt-stack"),
		"generated stack output must not be copied into the snapshot",
	)

	assert.Equal(
		t,
		serviceUnitCASRef(t, clean),
		serviceUnitCASRef(t, consumed),
		"generated stack output must not change the CAS ref of unchanged source",
	)
}

// TestProcessStoredStackComponent_RewritesInPlaceFromTreeKey: the tree is rewritten in place, refs keyed by treeKey.
func TestProcessStoredStackComponent_RewritesInPlaceFromTreeKey(t *testing.T) {
	t.Parallel()

	keyA := strings.Repeat("a", sha256.Size*2)
	keyB := strings.Repeat("b", sha256.Size*2)

	refA := storedServiceUnitCASRef(t, keyA)

	assert.Regexp(t, `^cas::sha256:[0-9a-f]{64}`, refA)
	assert.Equal(t, refA, storedServiceUnitCASRef(t, keyA), "one tree key must give one ref")
	assert.NotEqual(t, refA, storedServiceUnitCASRef(t, keyB), "the ref must follow the tree key, not the content")
}

// TestProcessStoredStackComponent_WriteFailureIsRewriteIncomplete: a failed write after a rewrite is final.
func TestProcessStoredStackComponent_WriteFailureIsRewriteIncomplete(t *testing.T) {
	t.Parallel()

	root := buildLocalStackFixture(t)
	contentDir := filepath.Join(root, "stacks", "my-stack")

	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()
	v.FS = &unwritableFS{FS: v.FS, path: filepath.Join(contentDir, "terragrunt.stack.hcl")}

	_, err = c.ProcessStoredStackComponent(
		t.Context(),
		logger.CreateLogger(),
		v,
		root,
		contentDir,
		strings.Repeat("a", sha256.Size*2),
	)
	require.ErrorIs(t, err, cas.ErrRewriteIncomplete)
	require.ErrorIs(t, err, errUnwritable)
}

// storedServiceUnitCASRef rewrites a fresh fixture tree in place under treeKey and returns the service unit source.
func storedServiceUnitCASRef(t *testing.T, treeKey string) string {
	t.Helper()

	root := buildLocalStackFixture(t)

	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
	require.NoError(t, err)

	contentDir := filepath.Join(root, "stacks", "my-stack")

	_, err = c.ProcessStoredStackComponent(
		t.Context(),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		root,
		contentDir,
		treeKey,
	)
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(contentDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	_, blocks, err := cas.ReadStackBlocks(content)
	require.NoError(t, err)

	for _, b := range blocks {
		if b.Name == serviceUnitName {
			return b.Source
		}
	}

	require.Failf(t, "unit not found", "no %q unit in the rewritten stack file", serviceUnitName)

	return ""
}

// serviceUnitCASRef processes the stack in a fixture built by
// buildLocalStackFixture and returns the rewritten source of its "service"
// unit, using a store of its own so nothing is read from an earlier run.
func serviceUnitCASRef(t *testing.T, root string) string {
	t.Helper()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	result, err := c.ProcessStackComponent(
		t.Context(),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		root+"//stacks/my-stack",
		"stack",
	)
	require.NoError(t, err)

	defer result.Cleanup()

	content, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	_, blocks, err := cas.ReadStackBlocks(content)
	require.NoError(t, err)

	for _, b := range blocks {
		if b.Name == serviceUnitName {
			return b.Source
		}
	}

	require.Failf(t, "unit not found", "no %q unit in the processed stack file", serviceUnitName)

	return ""
}

// TestProcessStackComponent_EmptySourceFails exercises the empty-string
// short-circuit in the local/remote dispatcher. An empty source cannot be a
// valid local directory or a clonable URL, so it must be rejected.
func TestProcessStackComponent_EmptySourceFails(t *testing.T) {
	t.Parallel()

	c, v := newCAS(t)
	l := logger.CreateLogger()

	_, err := c.ProcessStackComponent(t.Context(), l, v, "", "stack")
	require.Error(t, err, "empty source must be rejected")
}

// TestProcessStackComponent_LocalSource_NonLiteralSourceFails pins the
// end-to-end behavior for a unit block whose source is a bare reference. The
// raw-token reader used to extract an empty string from such an expression,
// which resolved to the block's own directory and silently packaged it.
// Processing must fail with ErrSourceNotLiteral instead.
func TestProcessStackComponent_LocalSource_NonLiteralSourceFails(t *testing.T) {
	t.Parallel()

	c, v := newCAS(t)
	l := logger.CreateLogger()

	root := helpers.TmpDirWOSymlinks(t)
	stackDir := filepath.Join(root, "stacks", "my-stack")
	require.NoError(t, os.MkdirAll(stackDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(stackDir, "terragrunt.stack.hcl"),
		[]byte(`unit "service" {
  source = local.foo

  update_source_with_cas = true

  path = "service"
}
`),
		0o644,
	))

	_, err := c.ProcessStackComponent(t.Context(), l, v, root+"//stacks/my-stack", "stack")
	require.ErrorIs(t, err, cas.ErrSourceNotLiteral)
}

// TestProcessStackComponent_GitForcerRoutesRemote confirms that a source with
// a "git::" forcer is treated as remote even though the rest of the string
// could parse as a path. The in-process test server stands in for a real
// remote, so the full remote flow runs end-to-end and must succeed.
func TestProcessStackComponent_GitForcerRoutesRemote(t *testing.T) {
	t.Parallel()

	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := "git::" + repoURL + "//stacks/my-stack?ref=main"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(
		t,
		err,
		"git:: forcer must route through the remote flow and succeed against the test server",
	)

	defer result.Cleanup()

	assert.DirExists(t, result.ContentDir)
}

// TestProcessStackComponent_SSHShorthandRoutesRemote confirms that SSH
// shorthand (git@host:path) is treated as remote, not local. The test runs
// inside a synctest bubble so the context deadline fires on the synthetic
// clock the moment every bubbled goroutine is idle, with no real-time wait and no
// dependency on DNS or network behavior. All we care about here is which
// branch of the dispatcher the source was routed through; we assert the
// error originated in the remote pipeline, not the local one.
func TestProcessStackComponent_SSHShorthandRoutesRemote(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c, v := newCAS(t)
		l := logger.CreateLogger()

		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()

		_, err := c.ProcessStackComponent(
			ctx,
			l,
			v,
			"git@unreachable.invalid:owner/repo.git",
			"stack",
		)
		require.Error(t, err, "SSH shorthand must route through the remote flow and fail there")
		assert.NotContains(
			t,
			err.Error(),
			"local source",
			"error must come from the remote pipeline",
		)
	})
}

func TestProcessStackComponent_LocalSource_MaterializeSynthTree(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	root := buildLocalStackFixture(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := root + "//stacks/my-stack"

	result, err := c.ProcessStackComponent(ctx, l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	stackContent, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	_, blocks, err := cas.ReadStackBlocks(stackContent)
	require.NoError(t, err)

	var serviceSource string

	for _, b := range blocks {
		if b.Name == serviceUnitName {
			serviceSource = b.Source

			break
		}
	}

	require.NotEmpty(t, serviceSource)

	trimmed := strings.TrimPrefix(serviceSource, "cas::")
	hash, err := cas.ParseCASRef(trimmed)
	require.NoError(t, err)

	destDir := helpers.TmpDirWOSymlinks(t)
	require.NoError(t, c.MaterializeTree(ctx, l, v, hash, destDir))

	assert.FileExists(t, filepath.Join(destDir, "terragrunt.hcl"))
}

// buildLocalStackFixture lays out a directory tree on disk that mirrors the
// structure used by the remote stack tests so we can exercise the same
// processing pipeline against a local source. The returned path is the
// repo-root; callers append "//stacks/my-stack" to target the stack.
func buildLocalStackFixture(t *testing.T) string {
	t.Helper()

	root := helpers.TmpDirWOSymlinks(t)

	write := func(rel, body string) {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}

	write("stacks/my-stack/terragrunt.stack.hcl", `unit "service" {
  source = "../..//units/my-service"

  update_source_with_cas = true

  path = "service"
}

unit "plain" {
  source = "../../units/plain-service"
  path   = "plain"
}
`)
	write("units/my-service/terragrunt.hcl", `terraform {
  source = "../..//modules/vpc"

  update_source_with_cas = true
}
`)
	write("units/plain-service/terragrunt.hcl", `terraform {
  source = "../../modules/vpc"
}
`)
	write("modules/vpc/main.tf", `resource "aws_vpc" "main" {
  cidr_block = "10.0.0.0/16"
}
`)
	write("modules/vpc/variables.tf", `variable "name" {
  type = string
}
`)

	return root
}

// buildSharedTemplateFixture lays out a stack with two unit blocks that point
// at the same unit-template directory. Reproduces issue #6141: the first
// block's pass over the shared terragrunt.hcl rewrites terraform.source to a
// cas:: ref, and the second block's pass over the same file used to treat
// that ref as a relative path and abort CAS processing.
func buildSharedTemplateFixture(t *testing.T) string {
	t.Helper()

	root := helpers.TmpDirWOSymlinks(t)

	write := func(rel, body string) {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}

	write("stacks/my-stack/terragrunt.stack.hcl", `unit "first" {
  source = "../..//units/shared"

  update_source_with_cas = true

  path = "first"
}

unit "second" {
  source = "../..//units/shared"

  update_source_with_cas = true

  path = "second"
}
`)
	write("units/shared/terragrunt.hcl", `terraform {
  source = "../..//modules/vpc"

  update_source_with_cas = true
}
`)
	write("modules/vpc/main.tf", `resource "aws_vpc" "main" {
  cidr_block = "10.0.0.0/16"
}
`)

	return root
}

// buildSharedNestedStackFixture lays out a top-level stack with two stack
// blocks that point at the same nested-stack directory. The same shared-
// template failure mode applies through the recursive processStackFile path:
// the second block's recursive call re-reads the nested stack file the
// first block's pass already rewrote.
func buildSharedNestedStackFixture(t *testing.T) string {
	t.Helper()

	root := helpers.TmpDirWOSymlinks(t)

	write := func(rel, body string) {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}

	write("stacks/parent/terragrunt.stack.hcl", `stack "alpha" {
  source = "../..//stacks/nested"

  update_source_with_cas = true

  path = "alpha"
}

stack "beta" {
  source = "../..//stacks/nested"

  update_source_with_cas = true

  path = "beta"
}
`)
	write("stacks/nested/terragrunt.stack.hcl", `unit "service" {
  source = "../..//units/shared"

  update_source_with_cas = true

  path = "service"
}
`)
	write("units/shared/terragrunt.hcl", `terraform {
  source = "../..//modules/vpc"

  update_source_with_cas = true
}
`)
	write("modules/vpc/main.tf", `resource "aws_vpc" "main" {
  cidr_block = "10.0.0.0/16"
}
`)

	return root
}

// snapshotTree reads every regular file under root and returns a sha256 of the
// (relpath, mode, contents) triples in walk order. Used to prove a run didn't
// mutate the source tree, including file permissions.
func snapshotTree(t *testing.T, root string) string {
	t.Helper()

	h := sha256.New()

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}

		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write([]byte(info.Mode().String()))
		h.Write([]byte{0})
		h.Write(body)
		h.Write([]byte{0})

		return nil
	})
	require.NoError(t, err)

	return hex.EncodeToString(h.Sum(nil))
}

// TestProcessStackComponent_LocalSource_SharedUnitTemplate covers issue
// #6141: two unit blocks pointing at the same unit-template directory must
// both rewrite cleanly to identical cas:: refs. Before the fix the second
// block's pass over the shared terragrunt.hcl re-read the already-rewritten
// file and treated "cas::sha256:..." as a relative path, failing the whole
// stack.
func TestProcessStackComponent_LocalSource_SharedUnitTemplate(t *testing.T) {
	t.Parallel()

	root := buildSharedTemplateFixture(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := root + "//stacks/my-stack"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(t, err, "shared unit template across two blocks must not fail CAS processing")

	defer result.Cleanup()

	content, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	_, blocks, err := cas.ReadStackBlocks(content)
	require.NoError(t, err)

	sources := map[string]string{}
	for _, b := range blocks {
		sources[b.Name] = b.Source
	}

	require.Contains(t, sources, "first")
	require.Contains(t, sources, "second")
	assert.True(
		t,
		strings.HasPrefix(sources["first"], "cas::sha256:"),
		"first unit must be rewritten to cas:: ref",
	)
	assert.True(
		t,
		strings.HasPrefix(sources["second"], "cas::sha256:"),
		"second unit must be rewritten to cas:: ref",
	)
	assert.Equal(t, sources["first"], sources["second"],
		"two blocks sharing one template must resolve to the same synthetic tree")
}

// TestProcessStackComponent_LocalSource_SharedNestedStack is the stack-block
// analogue of TestProcessStackComponent_LocalSource_SharedUnitTemplate. Two
// stack blocks pointing at the same nested-stack directory must both rewrite
// to the same cas:: ref. Before the fix, the second block's recursive pass
// over the nested stack file re-read the already-rewritten file and tried to
// resolve its cas:: block sources as relative paths.
func TestProcessStackComponent_LocalSource_SharedNestedStack(t *testing.T) {
	t.Parallel()

	root := buildSharedNestedStackFixture(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := root + "//stacks/parent"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(t, err, "shared nested stack across two blocks must not fail CAS processing")

	defer result.Cleanup()

	content, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	_, blocks, err := cas.ReadStackBlocks(content)
	require.NoError(t, err)

	sources := map[string]string{}
	for _, b := range blocks {
		sources[b.Name] = b.Source
	}

	require.Contains(t, sources, "alpha")
	require.Contains(t, sources, "beta")
	assert.True(
		t,
		strings.HasPrefix(sources["alpha"], "cas::sha256:"),
		"alpha stack must be rewritten to cas:: ref",
	)
	assert.True(
		t,
		strings.HasPrefix(sources["beta"], "cas::sha256:"),
		"beta stack must be rewritten to cas:: ref",
	)
	assert.Equal(
		t,
		sources["alpha"],
		sources["beta"],
		"two stack blocks sharing one nested-stack template must resolve to the same synthetic tree",
	)
}

// TestProcessStackComponent_LocalSource_RewritesInjectedSources pins that CAS rewrites the source of
// a flagged block in a stack-level autoinclude and leaves a same-named unflagged top-level block alone.
func TestProcessStackComponent_LocalSource_RewritesInjectedSources(t *testing.T) {
	t.Parallel()

	root := helpers.TmpDirWOSymlinks(t)

	for rel, body := range map[string]string{
		"units/function/terragrunt.hcl":  "",
		"units/override/terragrunt.hcl":  "",
		"stacks/fn/terragrunt.stack.hcl": "",
		"stacks/wrap/terragrunt.stack.hcl": `unit "function" {
  source = "../..//units/function"
  path   = "function"
}

stack "fn" {
  source                 = "../..//stacks/fn"
  update_source_with_cas = true
  path                   = "fn"

  autoinclude {
    unit "function" {
      source                 = "../..//units/override"
      update_source_with_cas = true
      path                   = "function"
    }
  }
}
`,
	} {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}

	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	result, err := c.ProcessStackComponent(t.Context(), l, v, root+"//stacks/wrap", "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	content, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	_, blocks, err := cas.ReadStackBlocks(content)
	require.NoError(t, err)
	require.Len(t, blocks, 3)

	assert.Equal(t, "../..//units/function", blocks[0].Source, "the unflagged top-level unit must stay unchanged")
	assert.True(t, strings.HasPrefix(blocks[1].Source, cas.CASProtocolPrefix), "the stack must be rewritten")
	assert.True(t, strings.HasPrefix(blocks[2].Source, cas.CASProtocolPrefix), "the injected unit must be rewritten")
	assert.NotEqual(t, blocks[1].Source, blocks[2].Source)
}

// errUnwritable is returned by unwritableFS for a write to its path.
var errUnwritable = errors.New("unwritable")

// unwritableFS refuses to open its path for writing.
type unwritableFS struct {
	vfs.FS
	path string
}

func (f *unwritableFS) OpenFile(name string, flag int, perm os.FileMode) (vfs.File, error) {
	if name == f.path && flag&(os.O_WRONLY|os.O_RDWR) != 0 {
		return nil, errUnwritable
	}

	return f.FS.OpenFile(name, flag, perm)
}

func TestProcessStackComponent_LocalSource_DisabledUnitNotRewritten(t *testing.T) {
	t.Parallel()

	root := buildLocalStackFixture(t)
	stackFile := filepath.Join(root, "stacks", "my-stack", "terragrunt.stack.hcl")

	content, err := os.ReadFile(stackFile)
	require.NoError(t, err)

	content = append(content, []byte(`
unit "retired" {
  source = "../..//units/retired"

  update_source_with_cas = true

  enabled = false

  path = "retired"
}
`)...)
	require.NoError(t, os.WriteFile(stackFile, content, 0o644))

	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
	require.NoError(t, err)

	result, err := c.ProcessStackComponent(
		t.Context(),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		root+"//stacks/my-stack",
		"stack",
	)
	require.NoError(t, err)

	defer result.Cleanup()

	rewritten, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	assert.Contains(t, string(rewritten), "cas::sha256:")
	assert.Contains(t, string(rewritten), `"../..//units/retired"`)
}

func TestProcessStackComponent_LocalSource_SelfReferencingSourceFails(t *testing.T) {
	t.Parallel()

	root := helpers.TmpDirWOSymlinks(t)
	stackDir := filepath.Join(root, "stacks", "loop")
	require.NoError(t, os.MkdirAll(stackDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stackDir, "terragrunt.stack.hcl"), []byte(`unit "self" {
  source = "."

  update_source_with_cas = true

  path = "self"
}
`), 0o644))

	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
	require.NoError(t, err)

	_, err = c.ProcessStackComponent(
		t.Context(),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		root+"//stacks/loop",
		"stack",
	)
	require.ErrorIs(t, err, cas.ErrRewriteTooDeep)
	require.ErrorIs(t, err, cas.ErrRewriteIncomplete)
}

func TestProcessStackComponent_LocalSource_ReportsSourcesInsideStack(t *testing.T) {
	t.Parallel()

	const unitConfig = "inputs = {}\n"

	testCases := []struct {
		files  map[string]string
		name   string
		subdir string
		want   []cas.SourceInsideStack
	}{
		{
			name: "stack at the root of its source",
			files: map[string]string{
				"terragrunt.stack.hcl": `unit "foo" {
  source                 = "./units/foo"
  update_source_with_cas = true
  path                   = "foo"
}
`,
				"units/foo/terragrunt.hcl": unitConfig,
			},
			want: []cas.SourceInsideStack{{
				StackFile: "terragrunt.stack.hcl",
				BlockType: "unit",
				Name:      "foo",
				Source:    "./units/foo",
			}},
		},
		{
			name: "unit inside a stack selected with a subdirectory",
			files: map[string]string{
				"stacks/bar/terragrunt.stack.hcl": `unit "foo" {
  source                 = "./units/foo"
  update_source_with_cas = true
  path                   = "foo"
}
`,
				"stacks/bar/units/foo/terragrunt.hcl": unitConfig,
			},
			subdir: "stacks/bar",
			want: []cas.SourceInsideStack{{
				StackFile: "stacks/bar/terragrunt.stack.hcl",
				BlockType: "unit",
				Name:      "foo",
				Source:    "./units/foo",
			}},
		},
		{
			name: "unit inside a nested stack",
			files: map[string]string{
				"stacks/bar/terragrunt.stack.hcl": `stack "baz" {
  source                 = "../baz"
  update_source_with_cas = true
  path                   = "baz"
}
`,
				"stacks/baz/terragrunt.stack.hcl": `unit "foo" {
  source                 = "./units/foo"
  update_source_with_cas = true
  path                   = "foo"
}
`,
				"stacks/baz/units/foo/terragrunt.hcl": unitConfig,
			},
			subdir: "stacks/bar",
			want: []cas.SourceInsideStack{{
				StackFile: "stacks/baz/terragrunt.stack.hcl",
				BlockType: "unit",
				Name:      "foo",
				Source:    "./units/foo",
			}},
		},
		{
			name: "stack inside a stack",
			files: map[string]string{
				"stacks/bar/terragrunt.stack.hcl": `stack "baz" {
  source                 = "./baz"
  update_source_with_cas = true
  path                   = "baz"
}
`,
				"stacks/bar/baz/terragrunt.stack.hcl": `unit "foo" {
  source                 = "../../../units/foo"
  update_source_with_cas = true
  path                   = "foo"
}
`,
				"units/foo/terragrunt.hcl": unitConfig,
			},
			subdir: "stacks/bar",
			want: []cas.SourceInsideStack{{
				StackFile: "stacks/bar/terragrunt.stack.hcl",
				BlockType: "stack",
				Name:      "baz",
				Source:    "./baz",
			}},
		},
		{
			name: "unit inside the stack directory declared in an autoinclude",
			files: map[string]string{
				"stacks/bar/terragrunt.stack.hcl": `unit "foo" {
  source = "../../units/foo"
  path   = "foo"
}

stack "baz" {
  source                 = "../baz"
  update_source_with_cas = true
  path                   = "baz"

  autoinclude {
    unit "foo" {
      source                 = "./units/foo"
      update_source_with_cas = true
      path                   = "foo"
    }
  }
}
`,
				"stacks/bar/units/foo/terragrunt.hcl": unitConfig,
				"stacks/baz/terragrunt.stack.hcl":     "",
				"units/foo/terragrunt.hcl":            unitConfig,
			},
			subdir: "stacks/bar",
			want: []cas.SourceInsideStack{{
				StackFile: "stacks/bar/terragrunt.stack.hcl",
				BlockType: "unit",
				Name:      "foo",
				Source:    "./units/foo",
			}},
		},
		{
			name: "unit outside the stack directory",
			files: map[string]string{
				"stacks/bar/terragrunt.stack.hcl": `unit "foo" {
  source                 = "../../units/foo"
  update_source_with_cas = true
  path                   = "foo"
}
`,
				"units/foo/terragrunt.hcl": unitConfig,
			},
			subdir: "stacks/bar",
		},
		{
			name: "unit inside the stack directory without update_source_with_cas",
			files: map[string]string{
				"terragrunt.stack.hcl": `unit "foo" {
  source = "./units/foo"
  path   = "foo"
}
`,
				"units/foo/terragrunt.hcl": unitConfig,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := writeLocalFixture(t, tc.files)

			source := root
			if tc.subdir != "" {
				source = root + "//" + tc.subdir
			}

			c, v := newCAS(t)

			result, err := c.ProcessStackComponent(t.Context(), logger.CreateLogger(), v, source, "stack")
			require.NoError(t, err)

			defer result.Cleanup()

			assertSourcesInsideStack(t, tc.files, tc.want, result.SourcesInsideStack)
		})
	}
}

func TestProcessStoredStackComponent_ReportsSourcesInsideStack(t *testing.T) {
	t.Parallel()

	files := map[string]string{
		"terragrunt.stack.hcl": `unit "foo" {
  source                 = "./units/foo"
  update_source_with_cas = true
  path                   = "foo"
}
`,
		"units/foo/terragrunt.hcl": "inputs = {}\n",
	}

	root := writeLocalFixture(t, files)

	c, v := newCAS(t)

	inside, err := c.ProcessStoredStackComponent(
		t.Context(),
		logger.CreateLogger(),
		v,
		root,
		root,
		strings.Repeat("a", sha256.Size*2),
	)
	require.NoError(t, err)

	assertSourcesInsideStack(t, files, []cas.SourceInsideStack{{
		StackFile: "terragrunt.stack.hcl",
		BlockType: "unit",
		Name:      "foo",
		Source:    "./units/foo",
	}}, inside)
}

// assertSourcesInsideStack asserts that got matches want, apart from Content, which must be the stack
// file in files, and Range, which must cover the quoted source in Content.
func assertSourcesInsideStack(t *testing.T, files map[string]string, want, got []cas.SourceInsideStack) {
	t.Helper()

	if len(want) == 0 {
		assert.Empty(t, got)

		return
	}

	stripped := make([]cas.SourceInsideStack, 0, len(got))

	for i := range got {
		inside := got[i]

		assert.Equal(t, files[inside.StackFile], string(inside.Content))
		assert.Equal(t, inside.StackFile, inside.Range.Filename)
		require.LessOrEqual(t, inside.Range.End.Byte, len(inside.Content))
		assert.Equal(
			t,
			strconv.Quote(inside.Source),
			string(inside.Content[inside.Range.Start.Byte:inside.Range.End.Byte]),
		)

		inside.Content = nil
		inside.Range = hcl.Range{}
		stripped = append(stripped, inside)
	}

	assert.Equal(t, want, stripped)
}
