package cas_test

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

// TestCAS_ColdIngestLeavesOnlyObjects pins the store layout after a cold
// ingest: every object partition holds nothing but the objects
// themselves, with no lock files or leftover temp files beside them.
func TestCAS_ColdIngestLeavesOnlyObjects(t *testing.T) {
	t.Parallel()

	const fileCount = 32

	files := make(map[string][]byte, fileCount)
	for i := range fileCount {
		name := fmt.Sprintf("dir%d/file%d.tf", i%4, i)
		files[name] = fmt.Appendf(nil, "# file %d\n", i)
	}

	srv := newEmptyTestServer(t)
	require.NoError(t, srv.CommitFiles(t.Context(), files, "add files"))

	repoURL, err := srv.Start(t.Context())
	require.NoError(t, err)

	l := logger.CreateLogger()
	v := venvtest.NewOSWithEmptyEnv()

	tempDir := helpers.TmpDirWOSymlinks(t)
	storePath := filepath.Join(tempDir, "store")

	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath))
	require.NoError(t, err)

	require.NoError(t, c.Clone(t.Context(), l, v, redact.NewURL(repoURL),
		cas.WithDir(filepath.Join(tempDir, "repo")),
		cas.WithDepth(-1),
		cas.WithIncludedGitFiles([]string{"HEAD", "config"})))

	blobs := 0

	for _, store := range []*cas.Store{c.BlobStore(), c.TreeStore(), c.SynthStore(), c.GitFileStore()} {
		err := filepath.WalkDir(store.Path(), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if d.IsDir() {
				return nil
			}

			name := d.Name()
			partition := filepath.Base(filepath.Dir(path))

			assert.Falsef(t, strings.HasSuffix(name, ".lock"), "lock file left in store: %s", path)
			assert.NotContainsf(t, name, ".tmp", "temp file left in store: %s", path)
			assert.Equalf(t, partition, name[:2], "object %s is filed under the wrong partition", path)

			if store == c.BlobStore() {
				blobs++
			}

			return nil
		})
		require.NoError(t, err)
	}

	assert.GreaterOrEqual(t, blobs, fileCount, "every distinct file must be stored as a blob")
}

func TestCAS_StoreDirectoriesAreOwnerOnly(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("Skipping on Windows: the filesystem does not carry POSIX mode bits")
	}

	testCases := []struct {
		store func(t *testing.T, c *cas.CAS, v *venv.Venv)
		name  string
	}{
		{
			name: "fetch source",
			store: func(t *testing.T, c *cas.CAS, v *venv.Venv) {
				t.Helper()

				fetchOwnerOnlyFixture(t, c, v)
			},
		},
		{
			name: "store local directory",
			store: func(t *testing.T, c *cas.CAS, v *venv.Venv) {
				t.Helper()

				src := writeLocalFixture(t, map[string]string{"main.tf": "# main"})
				dst := filepath.Join(t.TempDir(), "dst")

				require.NoError(t, c.StoreLocalDirectory(t.Context(), logger.CreateLogger(), v, src, dst))
			},
		},
		{
			name: "clone",
			store: func(t *testing.T, c *cas.CAS, v *venv.Venv) {
				t.Helper()

				require.NoError(t, c.Clone(t.Context(), logger.CreateLogger(), v, redact.NewURL(startTestServer(t)),
					cas.WithDir(filepath.Join(t.TempDir(), "repo"))))

				assert.DirExists(t, filepath.Join(c.StorePath(), "git"))
				assert.DirExists(t, filepath.Join(c.StorePath(), "probes"))
			},
		},
		{
			name: "record tags",
			store: func(t *testing.T, c *cas.CAS, v *venv.Venv) {
				t.Helper()

				c.RecordTags(logger.CreateLogger(), v, redact.NewURL("https://example.com/owner-only.git"),
					[]git.LsRemoteResult{{Hash: testTagHash(1), Ref: "refs/tags/v1.0.0"}})

				assert.DirExists(t, filepath.Join(c.StorePath(), "probes"))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, v := newCAS(t)

			tc.store(t, c, v)

			dirs, files := 0, 0

			err := filepath.WalkDir(c.StorePath(), func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}

				if !d.IsDir() {
					files++

					return nil
				}

				dirs++

				info, err := d.Info()
				if err != nil {
					return err
				}

				assert.Equalf(t, ownerOnlyDirPerms, info.Mode().Perm(), "store directory %s is open to other users", path)

				// Git creates the directories inside a bare repository.
				if d.Name() == "repo" {
					return filepath.SkipDir
				}

				return nil
			})
			require.NoError(t, err)

			assert.Greater(t, dirs, 1, "the store must hold its root and at least one partition")
			assert.Positive(t, files, "the store must hold the stored content")
		})
	}
}

func TestCAS_FetchSourceRestrictsExistingStore(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("Skipping on Windows: the filesystem does not carry POSIX mode bits")
	}

	c, v := newCAS(t)

	require.NoError(t, os.MkdirAll(c.BlobStore().Path(), 0o755))
	require.NoError(t, os.Chmod(c.StorePath(), 0o755))

	fetchOwnerOnlyFixture(t, c, v)

	info, err := os.Stat(c.StorePath())
	require.NoError(t, err)
	assert.Equal(t, ownerOnlyDirPerms, info.Mode().Perm(), "an existing store root must lose group and other access")
}

func TestCAS_StoreLocalDirectoryRestrictsExistingStore(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("Skipping on Windows: the filesystem does not carry POSIX mode bits")
	}

	c, v := newCAS(t)

	require.NoError(t, os.MkdirAll(c.BlobStore().Path(), 0o755))
	require.NoError(t, os.Chmod(c.StorePath(), 0o755))

	src := writeLocalFixture(t, map[string]string{"main.tf": "# main"})
	dst := filepath.Join(t.TempDir(), "dst")

	require.NoError(t, c.StoreLocalDirectory(t.Context(), logger.CreateLogger(), v, src, dst))

	info, err := os.Stat(c.StorePath())
	require.NoError(t, err)
	assert.Equal(t, ownerOnlyDirPerms, info.Mode().Perm(), "an existing store root must lose group and other access")
}

func TestCAS_RestrictsExistingStore(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("Skipping on Windows: the filesystem does not carry POSIX mode bits")
	}

	testCases := []struct {
		store func(t *testing.T, c *cas.CAS, v *venv.Venv)
		name  string
	}{
		{
			name: "process local stack component",
			store: func(t *testing.T, c *cas.CAS, v *venv.Venv) {
				t.Helper()

				result, err := c.ProcessStackComponent(t.Context(), logger.CreateLogger(), v,
					buildLocalStackFixture(t)+"//stacks/my-stack", "stack")
				require.NoError(t, err)

				result.Cleanup()
			},
		},
		{
			name: "record tags",
			store: func(t *testing.T, c *cas.CAS, v *venv.Venv) {
				t.Helper()

				c.RecordTags(logger.CreateLogger(), v, redact.NewURL("https://example.com/legacy.git"),
					[]git.LsRemoteResult{{Hash: testTagHash(1), Ref: "refs/tags/v1.0.0"}})

				assert.DirExists(t, filepath.Join(c.StorePath(), "probes"))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, v := newCAS(t)

			require.NoError(t, os.MkdirAll(c.BlobStore().Path(), 0o755))
			require.NoError(t, os.Chmod(c.StorePath(), 0o755))

			tc.store(t, c, v)

			info, err := os.Stat(c.StorePath())
			require.NoError(t, err)
			assert.Equal(t, ownerOnlyDirPerms, info.Mode().Perm(), "an existing store root must lose group and other access")
		})
	}
}

func TestCAS_StoreLocalDirectoryKeepsOwnerModeBits(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		mode os.FileMode
		want os.FileMode
	}{
		{name: "readable by others", mode: 0o755, want: 0o700},
		{name: "writable by others", mode: 0o777, want: 0o700},
		{name: "read-only for the owner", mode: 0o555, want: 0o500},
		{name: "owner only", mode: 0o500, want: 0o500},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, err := cas.New(venv.MemVenv(), cas.WithStorePath("/store"))
			require.NoError(t, err)

			memFS := vfs.NewMemMapFS()
			require.NoError(t, memFS.MkdirAll(c.StorePath(), tc.mode))
			require.NoError(t, vfs.WriteFile(memFS, "/src/main.tf", []byte("# main"), 0o644))

			v := venv.MemVenv().WithGOOS("linux").WithFS(memFS)

			require.NoError(t, c.StoreLocalDirectory(t.Context(), logger.CreateLogger(), v, "/src", "/dst"))

			info, err := memFS.Stat(c.StorePath())
			require.NoError(t, err)
			assert.Equal(t, tc.want, info.Mode().Perm())
		})
	}
}

func TestCAS_StoreLocalDirectoryToleratesFixedStoreMode(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		chmodErrs    []error
		wantWarnings int32
		newStore     bool
	}{
		{name: "chmod refused", chmodErrs: []error{fs.ErrPermission, fs.ErrPermission}, wantWarnings: 1},
		{name: "chmod ignored", chmodErrs: []error{nil, nil}, wantWarnings: 1},
		{name: "chmod ignored on a new store", chmodErrs: []error{nil}, wantWarnings: 1, newStore: true},
		{name: "chmod refused then ignored", chmodErrs: []error{fs.ErrPermission, nil}, wantWarnings: 2},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			storePath := filepath.Join(t.TempDir(), "store")

			memFS := vfs.NewMemMapFS()
			require.NoError(t, vfs.WriteFile(memFS, "/src/main.tf", []byte("# main"), 0o644))

			if !tc.newStore {
				require.NoError(t, memFS.MkdirAll(storePath, 0o755))
			}

			fixedFS := &fixedModeFS{FS: memFS, path: storePath}
			v := venv.MemVenv().WithGOOS("linux").WithFS(fixedFS)

			warnings := &warningCounter{}
			l := logger.CreateLogger().WithOptions(log.WithOutput(io.Discard), log.WithHooks(warnings))

			for i, chmodErr := range tc.chmodErrs {
				fixedFS.err = chmodErr

				c, err := cas.New(venv.MemVenv(), cas.WithStorePath(storePath))
				require.NoError(t, err)

				dst := fmt.Sprintf("/dst%d", i)
				require.NoError(t, c.StoreLocalDirectory(t.Context(), l, v, "/src", dst))

				got, err := vfs.ReadFile(memFS, filepath.Join(dst, "main.tf"))
				require.NoError(t, err)
				assert.Equal(t, "# main", string(got))
			}

			assert.Positive(t, fixedFS.calls.Load(), "the store root must get a chmod")
			assert.Equal(t, tc.wantWarnings, warnings.count.Load(), "each cause must be reported once per process")
		})
	}
}

func TestCAS_FetchSourceKeepsStoreModeOnWindows(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("Skipping on Windows: the filesystem does not carry POSIX mode bits")
	}

	c, v := newCAS(t)

	require.NoError(t, os.MkdirAll(c.BlobStore().Path(), 0o755))
	require.NoError(t, os.Chmod(c.StorePath(), 0o755))

	fetchOwnerOnlyFixture(t, c, v.WithGOOS(cas.WindowsOS))

	info, err := os.Stat(c.StorePath())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "a Windows venv must not change the store root mode")
}

const ownerOnlyDirPerms = os.FileMode(0o700)

// fixedModeFS keeps the mode of path and answers a chmod of it with err.
type fixedModeFS struct {
	vfs.FS
	err   error
	path  string
	calls atomic.Int32
}

func (f *fixedModeFS) MkdirAll(name string, perm os.FileMode) error {
	if name != f.path {
		return f.FS.MkdirAll(name, perm)
	}

	return f.FS.MkdirAll(name, 0o755)
}

func (f *fixedModeFS) Chmod(name string, mode os.FileMode) error {
	if name != f.path {
		return f.FS.Chmod(name, mode)
	}

	f.calls.Add(1)

	return f.err
}

// warningCounter counts the warnings of a logger.
type warningCounter struct {
	count atomic.Int32
}

func (c *warningCounter) Levels() []logrus.Level {
	return []logrus.Level{log.WarnLevel.ToLogrusLevel()}
}

func (c *warningCounter) Fire(*logrus.Entry) error {
	c.count.Add(1)

	return nil
}

func fetchOwnerOnlyFixture(t *testing.T, c *cas.CAS, v *venv.Venv) {
	t.Helper()

	var calls atomic.Int32

	_, err := c.FetchSource(t.Context(), logger.CreateLogger(), v,
		&cas.CloneOptions{Dir: filepath.Join(t.TempDir(), "dst")},
		cas.SourceRequest{
			Scheme: "s3",
			URL:    redact.NewURL("s3://bucket/key.tgz"),
			Fetch:  fakeFetcher(c, map[string]string{"main.tf": "# main"}, &calls),
		})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
}
