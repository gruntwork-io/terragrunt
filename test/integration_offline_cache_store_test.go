//go:build offlinecache && !windows

package test_test

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/test/helpers"
)

// storeCopyMode selects what a copy of the store keeps of each file.
type storeCopyMode int

const (
	// keepPermissions copies each file with its permission bits, as `cp -r`
	// and `tar -p` do.
	keepPermissions storeCopyMode = iota
	// resetPermissions writes every file 0644 and every directory 0755, as an
	// archive tool that drops permissions does.
	resetPermissions
)

// offlineCacheSMBSource is an SMB source on a share that does not exist. No
// test may reach it, so it needs no server.
const offlineCacheSMBSource = "smb::smb://127.0.0.1/share/modules/app"

// TestOfflineCacheSMBSourceFailsNamingSource checks that an offline run fails
// on an SMB source with an error naming it rather than fetching it.
func TestOfflineCacheSMBSourceFailsNamingSource(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)

	report, _ := env.runUnit(t, noNetwork, offlineCacheSMBSource, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
	require.True(t, report.CASOffline, "the error does not unwrap to cas.ErrCASOffline: %s", report.Error)
	require.Len(t, report.OfflineUnrecordable, 1, "got: %s", report.Error)
	assert.Contains(t, report.OfflineUnrecordable[0], "127.0.0.1/share/modules/app")
}

// TestOfflineCacheReportsSMBSourceInOnePass gives one unit a git source the
// store cannot answer and another an SMB source, and checks that one offline
// run names both, through `run --all` and through `stack generate`.
func TestOfflineCacheReportsSMBSourceInOnePass(t *testing.T) {
	t.Parallel()

	t.Run("run all", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		repo := newOfflineCacheRepo(t, "unfetched")

		root := helpers.TmpDirWOSymlinks(t)
		writeFixtureFile(
			t,
			filepath.Join(root, "git", "terragrunt.hcl"),
			terraformSourceConfig(repo.Source(offlineCacheModuleDir, offlineCacheTag)),
		)
		writeFixtureFile(t, filepath.Join(root, "smb", "terragrunt.hcl"), terraformSourceConfig(offlineCacheSMBSource))

		report := env.run(
			t, noNetwork, env.runCommand(root, "--all", offlineCacheExperimentFlag, offlineCacheOfflineFlag),
		)

		requireOfflineMiss(t, report, repo.server.Host(), offlineCacheTag)
		require.Len(t, report.OfflineUnrecordable, 1, "got: %s", report.Error)
		assert.Contains(t, report.OfflineUnrecordable[0], "127.0.0.1/share/modules/app")
	})

	t.Run("stack generate", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		repo := newOfflineCacheRepo(t, "unfetched")

		stackDir := helpers.TmpDirWOSymlinks(t)
		writeFixtureFile(t, filepath.Join(stackDir, "terragrunt.stack.hcl"), `unit "git" {
  source = "`+repo.Source(offlineCacheUnitDir, offlineCacheTag)+`"
  path   = "git"
}

unit "smb" {
  source = "`+offlineCacheSMBSource+`"
  path   = "smb"
}
`)

		report := env.run(
			t,
			noNetwork,
			"terragrunt stack generate --non-interactive "+offlineCacheExperimentFlag+" "+
				offlineCacheOfflineFlag+" --working-dir "+stackDir,
		)

		requireOfflineMiss(t, report, repo.server.Host(), offlineCacheTag)
		require.Len(t, report.OfflineUnrecordable, 1, "got: %s", report.Error)
		assert.Contains(t, report.OfflineUnrecordable[0], "127.0.0.1/share/modules/app")
	})
}

// TestOfflineCacheCopiedStoreServesSources fills a store online, copies the
// store directory into another user cache directory, deletes the original,
// and resolves every source offline from the copy. A copy that keeps
// permissions is hard linked into the unit as usual; one that drops them is
// copied into it instead.
func TestOfflineCacheCopiedStoreServesSources(t *testing.T) {
	t.Parallel()

	filled := newOfflineCacheEnv(t)

	tagRepo := newOfflineCacheRepo(t, "tagged")
	commitRepo := newOfflineCacheRepo(t, "unused")
	head := commitRepo.Commit(t, "pinned commit")
	etagArchive := newOfflineCacheArchive(t, "etag archive", "v1")
	checksumArchive := newOfflineCacheArchive(t, "checksum archive", "")

	sources := []struct {
		server *countingServer
		source string
		marker string
		want   string
	}{
		{
			server: tagRepo.server,
			source: tagRepo.Source(offlineCacheModuleDir, offlineCacheTag),
			marker: offlineCacheModuleMarker,
			want:   "tagged",
		},
		{
			server: commitRepo.server,
			source: commitRepo.Source(offlineCacheModuleDir, head),
			marker: offlineCacheModuleMarker,
			want:   "pinned commit",
		},
		{
			server: etagArchive.server,
			source: etagArchive.Source(""),
			marker: offlineCacheMarkerFile,
			want:   "etag archive",
		},
		{
			server: checksumArchive.server,
			source: checksumArchive.Source("checksum=sha256:" + checksumArchive.SHA256()),
			marker: offlineCacheMarkerFile,
			want:   "checksum archive",
		},
	}

	for _, src := range sources {
		report, _ := filled.runUnit(t, unsandboxed, src.source, offlineCacheExperimentFlag)
		requireOfflineCacheSuccess(t, report)
	}

	testCases := []struct {
		name       string
		mode       storeCopyMode
		hardLinked bool
	}{
		{name: "permissions kept", mode: keepPermissions, hardLinked: true},
		{name: "permissions reset", mode: resetPermissions},
	}

	envs := make([]*offlineCacheEnv, len(testCases))

	for i, tc := range testCases {
		envs[i] = newOfflineCacheEnv(t)
		copyStore(t, filled.storePath(), envs[i].storePath(), tc.mode)
	}

	require.NoError(t, os.RemoveAll(filled.storePath()))

	for i, tc := range testCases {
		env := envs[i]

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			for _, src := range sources {
				requireNoHitsDuring(t, src.server, func() {
					report, unitDir := env.runUnit(
						t, noNetwork, src.source, offlineCacheExperimentFlag, offlineCacheOfflineFlag,
					)
					requireOfflineCacheSuccess(t, report)
					assert.Equal(t, src.want, readDownloadedFile(t, unitDir, src.marker))
					assert.Equal(t, tc.hardLinked, downloadedFileHardLinked(t, unitDir, src.marker))
				})
			}
		})
	}
}

// copyStore copies the store at src to dst the way `cp -r` would, as files
// and directories with no hard link between source and copy, keeping or
// resetting permissions as mode says.
func copyStore(t *testing.T, src, dst string, mode storeCopyMode) {
	t.Helper()

	require.NoError(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}

		target := filepath.Join(dst, rel)

		info, err := d.Info()
		if err != nil {
			return err
		}

		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}

		require.True(t, info.Mode().IsRegular(), "the store holds %s, which is not a regular file", path)

		perm := info.Mode().Perm()
		if mode == resetPermissions {
			perm = 0o644
		}

		return copyStoreFile(path, target, perm)
	}))
}

// copyStoreFile writes the content of src to a new file at dst with perm.
func copyStoreFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return errors.Join(err, in.Close())
	}

	_, err = io.Copy(out, in)

	return errors.Join(err, out.Close(), in.Close())
}

// downloadedFileHardLinked reports whether the one file under dir whose path
// ends in rel has another name, which a file hard linked from the store has.
func downloadedFileHardLinked(t *testing.T, dir, rel string) bool {
	t.Helper()

	var found []string

	suffix := string(filepath.Separator) + filepath.FromSlash(rel)

	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.IsDir() && strings.HasSuffix(path, suffix) {
			found = append(found, path)
		}

		return nil
	}))
	require.Len(t, found, 1, "want exactly one %s under %s", rel, dir)

	info, err := os.Stat(found[0])
	require.NoError(t, err)

	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok, "no link count for %s", found[0])

	return stat.Nlink > 1
}
