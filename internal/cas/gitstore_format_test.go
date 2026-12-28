package cas_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

const (
	// formatAbbrevLen is the length these tests abbreviate commits to.
	formatAbbrevLen = 12
	// sha1HexLen is the length of a full SHA-1 object name in hex.
	sha1HexLen = 40
)

// TestGitStoreEnsureCommit_FollowsRemoteObjectFormat pins that a commit is fetched into a repository in the
// object format of its remote, not in the one git gives new repositories by default.
func TestGitStoreEnsureCommit_FollowsRemoteObjectFormat(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ format, gitDefault cas.HashAlgorithm }{
		{format: cas.HashSHA1, gitDefault: cas.HashSHA256},
		{format: cas.HashSHA256, gitDefault: cas.HashSHA1},
	} {
		srv, url, commit := startFormatServer(t, tc.format)

		// A remote whose HEAD names a missing branch advertises no HEAD either.
		require.NoError(t, srv.SetConfig(t.Context(), "transfer.hideRefs", "HEAD"))

		for _, ref := range []struct{ name, raw, known string }{
			{name: "full commit", raw: commit},
			{name: "known commit", raw: commit, known: commit},
			{name: "abbreviated commit", raw: commit[:formatAbbrevLen]},
			{name: "commit abbreviated to the length of a SHA-1", raw: commit[:sha1HexLen]},
		} {
			t.Run(string(tc.format)+"/"+ref.name, func(t *testing.T) {
				t.Parallel()

				store, v, _ := newTestGitStore(t)
				gv := newTestGitStoreVenv(t, v.WithEnv(map[string]string{"GIT_DEFAULT_HASH": string(tc.gitDefault)}))

				repo, err := store.EnsureCommit(t.Context(), logger.CreateLogger(), gv, url, ref.raw, ref.known)
				require.NoError(t, err)
				require.NoError(t, repo.Unlock())

				assert.Equal(t, commit, repo.Hash)
				assert.Equal(t, "repo", filepath.Base(repo.Path), "the first repository for a URL needs no format suffix")

				entries, err := os.ReadDir(filepath.Dir(repo.Path))
				require.NoError(t, err)
				assert.Len(t, entries, 2, "the entry must hold only the lock and the repository")

				format, err := newGitRunner(t).WithWorkDir(repo.Path).ObjectFormat(t.Context())
				require.NoError(t, err)
				assert.Equal(t, string(tc.format), format)
			})
		}
	}
}

// TestGitStore_KeepsRepositoryInOtherObjectFormat pins that a remote whose per-URL repository has the other object
// format is fetched into a second one, and that the store serves what both hold.
func TestGitStore_KeepsRepositoryInOtherObjectFormat(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		before, after cas.HashAlgorithm
		abbrevLen     int
	}{
		{name: "sha1 to sha256", before: cas.HashSHA1, after: cas.HashSHA256, abbrevLen: formatAbbrevLen},
		{name: "sha256 to sha1", before: cas.HashSHA256, after: cas.HashSHA1, abbrevLen: formatAbbrevLen},
		{
			name:   "sha1 to sha256 by a commit abbreviated to the length of a SHA-1",
			before: cas.HashSHA1, after: cas.HashSHA256, abbrevLen: sha1HexLen,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			l := logger.CreateLogger()
			store, v, root := newTestGitStore(t)
			gv := newTestGitStoreVenv(t, v)

			_, oldURL, oldCommit := startFormatServer(t, tc.before)
			srv, url, commit := startFormatServer(t, tc.after)

			// Leave what fetching from url stored before its remote was recreated.
			oldPath := filepath.Join(cas.EntryPathForURL(root, url.Reveal(), cas.HashSHA256), "repo")
			require.NoError(t, os.MkdirAll(oldPath, 0o755))

			oldRepo := newGitRunner(t).WithWorkDir(oldPath)
			require.NoError(t, oldRepo.InitBare(ctx, string(tc.before)))
			require.NoError(t, oldRepo.Fetch(ctx, oldURL.Reveal(), "+refs/*:refs/*", 0))

			fetched, err := store.EnsureCommit(ctx, l, gv, url, commit[:tc.abbrevLen], "")
			require.NoError(t, err)
			require.NoError(t, fetched.Unlock())
			assert.Equal(t, commit, fetched.Hash)

			// Without the remote, all of what follows must come from the store.
			require.NoError(t, srv.Close())

			for _, want := range []string{oldCommit, commit} {
				hash, ok := store.ProbeCachedCommit(ctx, gv, url, want[:formatAbbrevLen])
				assert.True(t, ok)
				assert.Equal(t, want, hash)
			}

			tags, err := store.StoredTags(ctx, gv, url)
			require.NoError(t, err)
			assert.ElementsMatch(t, []git.LsRemoteResult{
				{Hash: oldCommit, Ref: "refs/tags/v1.0.0"},
				{Hash: commit, Ref: "refs/tags/v1.0.0"},
			}, tags)

			byRef, err := store.EnsureRef(ctx, l, gv, url, "refs/heads/main", commit, 1)
			require.NoError(t, err)
			require.NoError(t, byRef.Unlock())
			assert.Equal(t, fetched.Path, byRef.Path)

			byCommit, err := store.EnsureCommit(ctx, l, gv, url, commit[:formatAbbrevLen], "")
			require.NoError(t, err)
			require.NoError(t, byCommit.Unlock())
			assert.Equal(t, fetched.Path, byCommit.Path)
		})
	}
}

// TestCAS_FallbackCloneFollowsRemoteObjectFormat pins that the temporary repository a branch is fetched into when the
// git store is unavailable has the object format of the remote.
func TestCAS_FallbackCloneFollowsRemoteObjectFormat(t *testing.T) {
	t.Parallel()

	for _, format := range []cas.HashAlgorithm{cas.HashSHA1, cas.HashSHA256} {
		t.Run(string(format), func(t *testing.T) {
			t.Parallel()

			_, url, _ := startFormatServer(t, format)

			tempDir := helpers.TmpDirWOSymlinks(t)
			storePath := filepath.Join(tempDir, "store")
			targetPath := filepath.Join(tempDir, "repo")

			// Occupy the git store's directory with a regular file so the store cannot create it.
			require.NoError(t, os.MkdirAll(storePath, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(storePath, "git"), []byte("not a directory"), 0o644))

			c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
			require.NoError(t, err)

			require.NoError(t, c.Clone(
				t.Context(), logger.CreateLogger(), venvtest.NewOSWithEmptyEnv(), url,
				cas.WithDir(targetPath), cas.WithBranch("main"),
			))
			assert.FileExists(t, filepath.Join(targetPath, "main.tf"))
		})
	}
}

// startFormatServer starts a Git server whose repository is in the given object format, and returns it with its URL
// and its only commit, which is tagged v1.0.0.
func startFormatServer(t *testing.T, format cas.HashAlgorithm) (srv *git.Server, url redact.URL, commit string) {
	t.Helper()

	ctx := t.Context()
	srv = newEmptyTestServer(t, git.WithObjectFormat(string(format)))

	require.NoError(t, srv.CommitFile(ctx, "main.tf", []byte("# "+format), "init"))
	require.NoError(t, srv.Tag(ctx, "v1.0.0"))

	commit, err := srv.Head(ctx)
	require.NoError(t, err)

	rawURL, err := srv.Start(ctx)
	require.NoError(t, err)

	return srv, redact.NewURL(rawURL), commit
}
