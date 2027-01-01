package cas_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

func TestSplitSourceDoubleSlash(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		source     string
		wantBase   string
		wantSubdir string
	}{
		{
			name:       "with double slash",
			source:     "../..//modules/ec2-asg-service",
			wantBase:   "../..",
			wantSubdir: "modules/ec2-asg-service",
		},
		{
			name:       "without double slash",
			source:     "../../modules/ec2-asg-service",
			wantBase:   "../../modules/ec2-asg-service",
			wantSubdir: "",
		},
		{
			name:       "double slash at start",
			source:     "//modules/vpc",
			wantBase:   "",
			wantSubdir: "modules/vpc",
		},
		{
			name:       "only path",
			source:     "../units/service",
			wantBase:   "../units/service",
			wantSubdir: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			base, subdir := cas.SplitSourceDoubleSlash(tt.source)
			assert.Equal(t, tt.wantBase, base)
			assert.Equal(t, tt.wantSubdir, subdir)
		})
	}
}

func TestResolveInRepoSource(t *testing.T) {
	t.Parallel()

	repoRoot := venvtest.Root("/tmp/repo")
	dirPath := filepath.Join(repoRoot, "stacks", "app")

	tests := []struct {
		wantErr error
		name    string
		source  string
		want    string
	}{
		{
			name:   "sibling path within repo",
			source: "../../units/service",
			want:   filepath.Join(repoRoot, "units", "service"),
		},
		{
			name:   "double-slash subdir within repo",
			source: "../..//modules/ec2",
			want:   filepath.Join(repoRoot, "modules", "ec2"),
		},
		{
			name:   "nested path within dirPath",
			source: "child",
			want:   filepath.Join(dirPath, "child"),
		},
		{
			name:    "absolute source rejected",
			source:  venvtest.Root("/abs/path"),
			wantErr: cas.ErrAbsoluteSource,
		},
		{
			name:    "parent escape rejected",
			source:  "../../../../etc",
			wantErr: cas.ErrSourceEscapesRepo,
		},
		{
			name:    "escape via double-slash subdir",
			source:  "..//../../../etc",
			wantErr: cas.ErrSourceEscapesRepo,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := cas.ResolveInRepoSource(repoRoot, dirPath, tt.source)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDeterministicTreeHash(t *testing.T) {
	t.Parallel()

	// SHA-1 length refHash (40 chars) → produces SHA-1 output (40 chars)
	sha1Ref := "f39ea0ebf891c9954c89d07b73b487ff938ef08b"
	hash1 := cas.DeterministicTreeHash(sha1Ref, "stacks/ec2-asg-stateful-service")
	hash2 := cas.DeterministicTreeHash(sha1Ref, "stacks/ec2-asg-stateful-service")
	assert.Equal(t, hash1, hash2, "same inputs must produce the same hash")
	assert.Len(t, hash1, 40, "SHA-1 refHash should produce 40-char output")

	hash3 := cas.DeterministicTreeHash(sha1Ref, "stacks/different")
	assert.NotEqual(t, hash1, hash3)

	hash4 := cas.DeterministicTreeHash(
		"0000000000000000000000000000000000000000",
		"stacks/ec2-asg-stateful-service",
	)
	assert.NotEqual(t, hash1, hash4)

	// SHA-256 length refHash (64 chars) → produces SHA-256 output (64 chars)
	sha256Ref := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	hash5 := cas.DeterministicTreeHash(sha256Ref, "stacks/ec2-asg-stateful-service")
	assert.Len(t, hash5, 64, "SHA-256 refHash should produce 64-char output")
}

// TestProcessStackComponent_RemoteSourceRejectsNonOSFilesystem pins that a
// remote component from an in-memory venv returns an error before any git
// store lookup.
func TestProcessStackComponent_RemoteSourceRejectsNonOSFilesystem(t *testing.T) {
	t.Parallel()

	v := venv.MemVenv().WithExec(newStubGitExec(func(context.Context, vexec.Invocation) vexec.Result {
		return vexec.Result{}
	}))

	c, err := cas.New(v, cas.WithStorePath("/store"), cas.WithOffline())
	require.NoError(t, err)

	_, err = c.ProcessStackComponent(
		t.Context(),
		logger.CreateLogger(),
		v,
		"git::https://example.com/org/repo.git//stacks/app?ref=deadbeef",
		"stack",
	)
	require.ErrorIs(t, err, cas.ErrGitStoreFSNotOS)
}

func TestProcessStackComponent_RewritesStackSources(t *testing.T) {
	t.Parallel()

	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	// Source mimics what a stack generates: <repo-url>//<subdir>?ref=<branch>
	source := repoURL + "//stacks/my-stack?ref=main"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	// The content dir should contain the rewritten terragrunt.stack.hcl
	stackFile := filepath.Join(result.ContentDir, "terragrunt.stack.hcl")
	require.FileExists(t, stackFile)

	content, err := os.ReadFile(stackFile)
	require.NoError(t, err)

	contentStr := string(content)

	// The "service" unit had update_source_with_cas = true, so its source should
	// be rewritten to a cas:: reference.
	assert.Contains(t, contentStr, "cas::", "service unit source should be rewritten to CAS ref")
	assert.Contains(t, contentStr, "update_source_with_cas", "flag should be preserved")

	// The "plain" unit had no update_source_with_cas, so its source must remain unchanged.
	assert.Contains(
		t,
		contentStr,
		`"../../units/plain-service"`,
		"plain unit source should be unchanged",
	)
}

func TestProcessStackComponent_RewritesUnitSources(t *testing.T) {
	t.Parallel()

	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := repoURL + "//stacks/my-stack?ref=main"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	// The unit that was recursively processed should have its terraform.source rewritten.
	// ProcessStackComponent processes stacks/my-stack, which references units/my-service.
	// The processDirectory call should reach units/my-service/terragrunt.hcl and rewrite it.

	// First, resolve the path to the cloned unit file.
	// The contentDir is <tempDir>/repo/stacks/my-stack, and the unit is at
	// <tempDir>/repo/units/my-service/terragrunt.hcl relative to repo root.
	repoRoot := filepath.Dir(filepath.Dir(result.ContentDir))
	unitFile := filepath.Join(repoRoot, "units", "my-service", "terragrunt.hcl")
	require.FileExists(t, unitFile)

	content, err := os.ReadFile(unitFile)
	require.NoError(t, err)

	contentStr := string(content)

	assert.Contains(t, contentStr, "cas::", "unit terraform source should be rewritten to CAS ref")
	assert.Contains(t, contentStr, "sha1:", "CAS ref should name the hash algorithm")
	// When the original terraform.source uses "//", the rewritten CAS ref must
	// carry the same "//subdir" tail so the synthetic tree's surrounding files
	// (e.g. sibling modules referenced via "../sibling") stay reachable after
	// materialization.
	assert.Contains(
		t,
		contentStr,
		"//modules/vpc",
		"rewritten CAS ref should preserve the original //subdir tail",
	)
}

// TestProcessStackComponent_UnitSourceSyntheticTreeContainsSiblings verifies
// that a unit's terraform.source written with "//" produces a synthetic tree
// rooted at the resolved base directory, so sibling modules referenced via
// relative paths (e.g. `module "x" { source = "../sibling" }`) are present
// alongside the target module.
func TestProcessStackComponent_UnitSourceSyntheticTreeContainsSiblings(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := repoURL + "//stacks/my-stack?ref=main"

	result, err := c.ProcessStackComponent(ctx, l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	repoRoot := filepath.Dir(filepath.Dir(result.ContentDir))
	unitFile := filepath.Join(repoRoot, "units", "my-service", "terragrunt.hcl")

	content, err := os.ReadFile(unitFile)
	require.NoError(t, err)

	rewrittenSource, _, err := cas.ReadTerraformSourceInfo(content)
	require.NoError(t, err)
	require.True(
		t,
		strings.HasPrefix(rewrittenSource, "cas::"),
		"rewritten source should be a CAS ref",
	)

	withoutPrefix := strings.TrimPrefix(rewrittenSource, "cas::")
	baseRef, subdir, found := strings.Cut(withoutPrefix, "//")
	require.True(t, found, "rewritten source should carry a //subdir tail")
	assert.Equal(t, "modules/vpc", subdir)

	hash, err := cas.ParseCASRef(baseRef)
	require.NoError(t, err)

	synthStore := cas.NewStore(filepath.Join(storePath, "synth", "trees"))
	synthContent := cas.NewContent(synthStore)
	treeData, err := synthContent.Read(v, hash)
	require.NoError(t, err)

	tree := string(treeData)
	assert.Contains(t, tree, "modules/vpc/main.tf", "synthetic tree must include the target module")
	assert.Contains(
		t,
		tree,
		"modules/sibling/main.tf",
		"synthetic tree must include siblings reachable via relative refs",
	)
}

// TestProcessStackComponent_UnitSourceWithoutDoubleSlash pins the shallow-tree
// behavior for terraform.source values that omit "//". The synthetic tree
// should contain only the leaf module's files and the rewritten CAS ref must
// have no //subdir tail.
func TestProcessStackComponent_UnitSourceWithoutDoubleSlash(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := repoURL + "//stacks/my-stack?ref=main"

	result, err := c.ProcessStackComponent(ctx, l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	repoRoot := filepath.Dir(filepath.Dir(result.ContentDir))
	leafUnitFile := filepath.Join(repoRoot, "units", "leaf-service", "terragrunt.hcl")

	content, err := os.ReadFile(leafUnitFile)
	require.NoError(t, err)

	rewrittenSource, _, err := cas.ReadTerraformSourceInfo(content)
	require.NoError(t, err)
	require.True(
		t,
		strings.HasPrefix(rewrittenSource, "cas::"),
		"leaf unit source should be rewritten to CAS ref",
	)
	assert.NotContains(
		t,
		rewrittenSource,
		"//modules",
		"leaf rewrite must not synthesize a //subdir tail",
	)

	hash, err := cas.ParseCASRef(strings.TrimPrefix(rewrittenSource, "cas::"))
	require.NoError(t, err)

	synthStore := cas.NewStore(filepath.Join(storePath, "synth", "trees"))
	synthContent := cas.NewContent(synthStore)
	treeData, err := synthContent.Read(v, hash)
	require.NoError(t, err)

	tree := string(treeData)
	assert.Contains(t, tree, "main.tf", "leaf tree should include the module's own files")
	assert.NotContains(
		t,
		tree,
		"modules/vpc",
		"leaf tree should not include the surrounding repo structure",
	)
	assert.NotContains(t, tree, "modules/sibling", "leaf tree should not pull in siblings")
}

func TestProcessStackComponent_CreatesSyntheticTrees(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := repoURL + "//stacks/my-stack?ref=main"

	result, err := c.ProcessStackComponent(ctx, l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	// Read the rewritten stack file to extract the CAS ref for the "service" unit.
	stackFile := filepath.Join(result.ContentDir, "terragrunt.stack.hcl")
	content, err := os.ReadFile(stackFile)
	require.NoError(t, err)

	_, blocks, err := cas.ReadStackBlocks(content)
	require.NoError(t, err)

	var serviceSource string

	for _, b := range blocks {
		if b.Name == "service" {
			serviceSource = b.Source

			break
		}
	}

	require.NotEmpty(t, serviceSource, "should find service block in rewritten stack file")
	assert.True(
		t,
		strings.HasPrefix(serviceSource, "cas::"),
		"source should start with cas:: prefix",
	)

	// Parse the CAS ref to get the hash
	trimmed := strings.TrimPrefix(serviceSource, "cas::")
	hash, err := cas.ParseCASRef(trimmed)
	require.NoError(t, err)

	// The synthetic tree should be stored in the synth store
	synthStore := cas.NewStore(filepath.Join(storePath, "synth", "trees"))
	assert.False(t, synthStore.NeedsWrite(v, hash), "synthetic tree should exist in synth store")

	// Verify the tree can be read and contains entries
	synthContent := cas.NewContent(synthStore)
	treeData, err := synthContent.Read(v, hash)
	require.NoError(t, err)
	assert.NotEmpty(t, treeData, "synthetic tree data should not be empty")
}

func TestProcessStackComponent_DeterministicOutput(t *testing.T) {
	t.Parallel()

	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	v := venvtest.NewOSWithEmptyEnv()

	readStackFile := func() string {
		storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
		c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
		require.NoError(t, err)

		source := repoURL + "//stacks/my-stack?ref=main"

		result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
		require.NoError(t, err)

		defer result.Cleanup()

		content, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
		require.NoError(t, err)

		return string(content)
	}

	// Process the same source twice with separate CAS stores.
	first := readStackFile()
	second := readStackFile()

	// Both runs should produce identical output. The CAS hashes are
	// deterministic based on ref + path, so regeneration must not produce diffs.
	assert.Equal(
		t,
		first,
		second,
		"processing the same source twice should produce identical output",
	)
}

func TestProcessStackComponent_MaterializeSynthTree(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := repoURL + "//stacks/my-stack?ref=main"

	result, err := c.ProcessStackComponent(ctx, l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	// Extract the CAS hash from the rewritten stack file
	stackContent, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
	require.NoError(t, err)

	_, blocks, err := cas.ReadStackBlocks(stackContent)
	require.NoError(t, err)

	var serviceSource string

	for _, b := range blocks {
		if b.Name == "service" {
			serviceSource = b.Source

			break
		}
	}

	require.NotEmpty(t, serviceSource, "should find rewritten service source")

	trimmed := strings.TrimPrefix(serviceSource, "cas::")
	hash, err := cas.ParseCASRef(trimmed)
	require.NoError(t, err)

	// Materialize the synthetic tree to a new directory
	destDir := helpers.TmpDirWOSymlinks(t)
	err = c.MaterializeTree(ctx, l, v, hash, destDir)
	require.NoError(t, err)

	// The materialized tree should contain the unit's terragrunt.hcl
	assert.FileExists(t, filepath.Join(destDir, "terragrunt.hcl"))
}

func TestProcessStackComponent_InvalidRefFails(t *testing.T) {
	t.Parallel()

	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := repoURL + "//stacks/my-stack?ref=nonexistent-tag"

	_, err = c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.Error(t, err, "should fail when ref does not exist")
}

func TestProcessStackComponent_InvalidSubdirFails(t *testing.T) {
	t.Parallel()

	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := repoURL + "//nonexistent/path?ref=main"

	_, err = c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.Error(t, err, "should fail when subdir does not exist")
}

func TestProcessStackComponent_BlobsStoredInCAS(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := repoURL + "//stacks/my-stack?ref=main"

	result, err := c.ProcessStackComponent(ctx, l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	// Verify that the blob store has content after processing.
	// The CAS should have stored blobs for all files in the repo.
	blobStore := cas.NewStore(filepath.Join(storePath, "blobs"))

	entries, err := os.ReadDir(blobStore.Path())
	require.NoError(t, err)
	assert.NotEmpty(t, entries, "blob store should contain entries after processing")

	// Verify the tree store also has content (the root tree from the clone).
	treeStore := cas.NewStore(filepath.Join(storePath, "trees"))

	entries, err = os.ReadDir(treeStore.Path())
	require.NoError(t, err)
	assert.NotEmpty(t, entries, "tree store should contain entries after processing")
}

func TestProcessStackComponent_AcceptsExplicitGitPrefix(t *testing.T) {
	t.Parallel()

	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := "git::" + repoURL + "//stacks/my-stack?ref=main"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	assert.FileExists(t, filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
}

// TestProcessStackComponent_AcceptsDepthQueryParam covers the stack-source
// half of the go-getter depth parameter; the getter half is covered by
// TestCASClone_E2E_DepthQueryParamWithTag.
func TestProcessStackComponent_AcceptsDepthQueryParam(t *testing.T) {
	t.Parallel()

	repoURL := startStackTestServer(t)
	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	source := "git::" + repoURL + "//stacks/my-stack?depth=1&ref=main"

	result, err := c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	assert.FileExists(t, filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
}

func TestProcessStackComponent_ShorthandSourceReachesClone(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithCloneDepth(-1))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv().WithEnv(map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_CONFIG_COUNT":    "1",
		"GIT_CONFIG_KEY_0":    "credential.helper",
		"GIT_CONFIG_VALUE_0":  "",
	})

	// Bogus org so the network call fails fast. The error shape proves the
	// shorthand was rewritten and reached `git ls-remote`.
	source := "github.com/gruntwork-io-this-org-does-not-exist/repo?ref=main"

	_, err = c.ProcessStackComponent(t.Context(), l, v, source, "stack")
	require.Error(t, err)
	require.ErrorIs(t, err, git.ErrGitCommand, "failure must come from a spawned git command")

	var wrapped *git.WrappedError
	require.ErrorAs(t, err, &wrapped)
	assert.Equal(t, "git_ls_remote", wrapped.Op,
		"failure must originate from ls-remote, proving the URL was handed to git")
}

// TestProcessStackComponent_ReferencesFollowCommit checks the references of the SHA and revision forms of one commit.
func TestProcessStackComponent_ReferencesFollowCommit(t *testing.T) {
	testCases := []struct {
		alg      cas.HashAlgorithm
		otherAlg cas.HashAlgorithm
	}{
		{alg: cas.HashSHA1, otherAlg: cas.HashSHA256},
		{alg: cas.HashSHA256, otherAlg: cas.HashSHA1},
	}

	for _, tc := range testCases {
		t.Run(string(tc.alg), func(t *testing.T) {
			catalogURL, commit := newStackCatalog(t, tc.alg, "catalog")

			// The clone goes into a repository of the other algorithm.
			surrounding := helpers.TmpDirWOSymlinks(t)
			require.NoError(t, newFormatRunner(t, tc.otherAlg).WithWorkDir(surrounding).Init(t.Context()))
			t.Setenv("TMPDIR", surrounding)
			t.Setenv("TMP", surrounding)
			t.Setenv("TEMP", surrounding)

			storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")

			want := generateCatalogRefs(t, storePath, catalogURL, commit)
			assert.Equal(t, "catalog", want.marker)

			for _, ref := range []string{want.stack, want.unit, want.module} {
				assert.True(t, strings.HasPrefix(ref, cas.CASProtocolPrefix+string(tc.alg)+":"), ref)
			}

			for _, ref := range []string{commit[:12], "release~0"} {
				assert.Equal(t, want, generateCatalogRefs(t, storePath, catalogURL, ref), ref)
			}
		})
	}
}

// TestProcessStackComponent_SameRefTextInTwoCatalogs checks two catalogs that share a store and the text of a revision.
func TestProcessStackComponent_SameRefTextInTwoCatalogs(t *testing.T) {
	t.Parallel()

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")

	for _, marker := range []string{"first", "second"} {
		catalogURL, _ := newStackCatalog(t, cas.HashSHA1, marker)

		assert.Equal(t, marker, generateCatalogRefs(t, storePath, catalogURL, "release~0").marker)
	}
}

// TestProcessStackComponent_BranchAndTagReferences checks the references of a branch and both tag kinds.
func TestProcessStackComponent_BranchAndTagReferences(t *testing.T) {
	t.Parallel()

	catalogURL, commit := newStackCatalog(t, cas.HashSHA1, "catalog")
	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
	want := generateCatalogRefs(t, storePath, catalogURL, commit)

	for _, ref := range []string{"release", lightweightTag} {
		assert.Equal(t, want, generateCatalogRefs(t, storePath, catalogURL, ref), ref)
	}

	annotated := generateCatalogRefs(t, storePath, catalogURL, annotatedTag)
	assert.NotEqual(t, want.stack, annotated.stack)
	assert.Equal(t, want.marker, annotated.marker)
}

// TestProcessStackComponent_AnnotatedTagIgnoresLaterProbeFailure checks that only the first probe names the references.
func TestProcessStackComponent_AnnotatedTagIgnoresLaterProbeFailure(t *testing.T) {
	t.Parallel()

	catalogURL, _ := newStackCatalog(t, cas.HashSHA1, "catalog")
	source := catalogURL + "//stacks/outer?ref=" + annotatedTag

	generate := func(v *venv.Venv) string {
		c, err := cas.New(v, cas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
		require.NoError(t, err)

		result, err := c.ProcessStackComponent(t.Context(), logger.CreateLogger(), v, source, "stack")
		require.NoError(t, err)

		defer result.Cleanup()

		content, err := os.ReadFile(filepath.Join(result.ContentDir, "terragrunt.stack.hcl"))
		require.NoError(t, err)

		return string(content)
	}

	v := venvtest.NewOSWithEmptyEnv()

	assert.Equal(t, generate(v), generate(v.WithExec(&limitedLsRemoteExec{Exec: v.Exec, limit: 1})))
}

// TestProcessStackComponent_ProbeFailureFailsStack checks a probe error for a catalog that git can fetch.
func TestProcessStackComponent_ProbeFailureFailsStack(t *testing.T) {
	catalogURL, _ := newStackCatalog(t, cas.HashSHA1, "catalog")

	tempDir := helpers.TmpDirWOSymlinks(t)
	t.Setenv("TMPDIR", tempDir)
	t.Setenv("TMP", tempDir)
	t.Setenv("TEMP", tempDir)

	v := venvtest.NewOSWithEmptyEnv()

	c, err := cas.New(v, cas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
	require.NoError(t, err)

	_, err = c.ProcessStackComponent(t.Context(), logger.CreateLogger(), v.WithExec(&limitedLsRemoteExec{Exec: v.Exec}),
		catalogURL+"//stacks/outer?ref=release", "stack")

	var wrapped *git.WrappedError
	require.ErrorAs(t, err, &wrapped)
	assert.Equal(t, "git_ls_remote", wrapped.Op)

	leftovers, err := os.ReadDir(tempDir)
	require.NoError(t, err)
	assert.Empty(t, leftovers)
}

// limitedLsRemoteExec runs the first limit ls-remotes as asked and points every later one at a missing repository.
type limitedLsRemoteExec struct {
	vexec.Exec
	calls atomic.Int32
	limit int32
}

func (e *limitedLsRemoteExec) Command(ctx context.Context, name string, args ...string) vexec.Cmd {
	if gitSubcommand(args) == "ls-remote" && e.calls.Add(1) > e.limit {
		return e.Exec.Command(ctx, name, "ls-remote", "--", "file:///nonexistent/repo")
	}

	return e.Exec.Command(ctx, name, args...)
}

// catalogRefs holds the generated reference at each level of a [newStackCatalog] and the marker of its module.
type catalogRefs struct {
	stack  string
	unit   string
	module string
	marker string
}

// generateCatalogRefs processes stacks/outer at ref and follows each generated reference down to the module.
func generateCatalogRefs(t *testing.T, storePath, catalogURL, ref string) catalogRefs {
	t.Helper()

	l := logger.CreateLogger()
	v := venvtest.NewOSWithEmptyEnv()

	c, err := cas.New(v, cas.WithStorePath(storePath))
	require.NoError(t, err)

	result, err := c.ProcessStackComponent(t.Context(), l, v, catalogURL+"//stacks/outer?ref="+ref, "stack")
	require.NoError(t, err)

	defer result.Cleanup()

	blockSource := func(dir string) string {
		content, err := os.ReadFile(filepath.Join(dir, "terragrunt.stack.hcl"))
		require.NoError(t, err)

		_, blocks, err := cas.ReadStackBlocks(content)
		require.NoError(t, err)
		require.Len(t, blocks, 1)

		return blocks[0].Source
	}

	materialize := func(source string) string {
		tree, subdir := cas.SplitSourceDoubleSlash(strings.TrimPrefix(source, cas.CASProtocolPrefix))

		hash, err := cas.ParseCASRef(tree)
		require.NoError(t, err)

		dir := filepath.Join(helpers.TmpDirWOSymlinks(t), "tree")
		require.NoError(t, c.MaterializeTree(t.Context(), l, v, hash, dir))

		return filepath.Join(dir, subdir)
	}

	refs := catalogRefs{stack: blockSource(result.ContentDir)}
	refs.unit = blockSource(materialize(refs.stack))

	unit, err := os.ReadFile(filepath.Join(materialize(refs.unit), "terragrunt.hcl"))
	require.NoError(t, err)

	refs.module, _, err = cas.ReadTerraformSourceInfo(unit)
	require.NoError(t, err)

	marker, err := os.ReadFile(filepath.Join(materialize(refs.module), "marker.txt"))
	require.NoError(t, err)

	refs.marker = string(marker)

	return refs
}

const (
	lightweightTag = "lightweight"
	annotatedTag   = "annotated"
)

// newStackCatalog commits a catalog with marker in its module to the branch release and returns its URL and commit.
func newStackCatalog(t *testing.T, alg cas.HashAlgorithm, marker string) (catalogURL, commit string) {
	t.Helper()

	dir := helpers.TmpDirWOSymlinks(t)

	for name, content := range map[string]string{
		"stacks/outer/terragrunt.stack.hcl": `stack "inner" {
  source = "../..//stacks/inner"
  path   = "inner"

  update_source_with_cas = true
}
`,
		"stacks/inner/terragrunt.stack.hcl": `unit "app" {
  source = "../..//units/app"
  path   = "app"

  update_source_with_cas = true
}
`,
		"units/app/terragrunt.hcl": `terraform {
  source = "../..//modules/app"

  update_source_with_cas = true
}
`,
		"modules/app/marker.txt": marker,
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	// os.Symlink requires special permissions on Windows
	if runtime.GOOS != osWindows {
		require.NoError(t, os.Symlink("marker.txt", filepath.Join(dir, "modules", "app", "link.txt")))
	}

	ctx := t.Context()
	runner := newFormatRunner(t, alg).WithWorkDir(dir)

	require.NoError(t, runner.Init(ctx))
	require.NoError(t, runner.ConfigSet(ctx, "user.email", "test@example.com"))
	require.NoError(t, runner.ConfigSet(ctx, "user.name", "Terragrunt Test"))
	require.NoError(t, runner.Checkout(ctx, "release", true))
	require.NoError(t, runner.Add(ctx, "."))
	require.NoError(t, runner.Commit(ctx, "catalog"))

	for _, args := range [][]string{{"tag", lightweightTag}, {"tag", "-a", "-m", "catalog", annotatedTag}} {
		cmd := vexec.NewOSExec().Command(ctx, "git", args...)
		cmd.SetDir(dir)
		cmd.SetEnv(venv.Environ(map[string]string{}))
		require.NoError(t, cmd.Run())
	}

	commit, err := runner.RevParseCommit(ctx, "HEAD")
	require.NoError(t, err)

	return "git::" + getter.FileURL(dir).String(), commit
}

// newFormatRunner returns a runner whose Init creates repositories in the object format alg.
func newFormatRunner(t *testing.T, alg cas.HashAlgorithm) *git.GitRunner {
	t.Helper()

	runner, err := git.NewGitRunner(venvtest.NewOSWithEmptyEnv().WithEnv(map[string]string{
		"GIT_DEFAULT_HASH": string(alg),
	}))
	require.NoError(t, err)

	return runner
}
