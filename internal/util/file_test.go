package util_test

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	tglog "github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testManifestName = ".terragrunt-test-manifest"

func TestCanonicalPath(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		path     string
		basePath string
		expected string
	}{
		{"", helpers.RootFolder + "foo", helpers.RootFolder + "foo"},
		{".", helpers.RootFolder + "foo", helpers.RootFolder + "foo"},
		{"bar", helpers.RootFolder + "foo", helpers.RootFolder + "foo/bar"},
		{"bar/baz/blah", helpers.RootFolder + "foo", helpers.RootFolder + "foo/bar/baz/blah"},
		{"bar/../blah", helpers.RootFolder + "foo", helpers.RootFolder + "foo/blah"},
		{"bar/../..", helpers.RootFolder + "foo", helpers.RootFolder},
		{"bar/.././../baz", helpers.RootFolder + "foo", helpers.RootFolder + "baz"},
		{"bar", helpers.RootFolder + "foo/../baz", helpers.RootFolder + "baz/bar"},
		{"a/b/../c/d/..", helpers.RootFolder + "foo/../baz/.", helpers.RootFolder + "baz/a/c"},
		{helpers.RootFolder + "other", helpers.RootFolder + "foo", helpers.RootFolder + "other"},
		{
			helpers.RootFolder + "other/bar/blah",
			helpers.RootFolder + "foo",
			helpers.RootFolder + "other/bar/blah",
		},
		{
			helpers.RootFolder + "other/../blah",
			helpers.RootFolder + "foo",
			helpers.RootFolder + "blah",
		},
	}

	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()

			actual, err := util.CanonicalPath(tc.path, tc.basePath)
			require.NoError(t, err)
			assert.Equal(
				t,
				filepath.FromSlash(tc.expected),
				actual,
				"For path %s and basePath %s",
				tc.path,
				tc.basePath,
			)
		})
	}
}

func TestPathContainsHiddenFileOrFolder(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		path     string
		expected bool
	}{
		{"", false},
		{".", false},
		{".foo", true},
		{".foo/", true},
		{"foo/bar", false},
		{"/foo/bar", false},
		{".foo/bar", true},
		{"foo/.bar", true},
		{"/foo/.bar", true},
		{"/foo/./bar", false},
		{"/foo/../bar", false},
		{"/foo/.././bar", false},
		{"/foo/.././.bar", true},
		{"/foo/.././.bar/", true},
	}

	for _, tc := range testCases {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()

			path := filepath.FromSlash(tc.path)
			actual := util.TerragruntExcludes(path)
			assert.Equal(t, tc.expected, actual, "For path %s", path)
		})
	}
}

func TestJoinTerraformModulePath(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		modulesFolder string
		path          string
		expected      string
	}{
		{"foo", "bar", "foo//bar"},
		{"foo/", "bar", "foo//bar"},
		{"foo", "/bar", "foo//bar"},
		{"foo/", "/bar", "foo//bar"},
		{"foo//", "/bar", "foo//bar"},
		{"foo//", "//bar", "foo//bar"},
		{"/foo/bar/baz", "/a/b/c", "/foo/bar/baz//a/b/c"},
		{"/foo/bar/baz/", "//a/b/c", "/foo/bar/baz//a/b/c"},
		{"/foo?ref=feature/1", "bar", "/foo//bar?ref=feature/1"},
		{"/foo?ref=feature/1", "/bar", "/foo//bar?ref=feature/1"},
		{"/foo//?ref=feature/1", "/bar", "/foo//bar?ref=feature/1"},
		{"/foo//?ref=feature/1", "//bar", "/foo//bar?ref=feature/1"},
		{"/foo/bar/baz?ref=feature/1", "/a/b/c", "/foo/bar/baz//a/b/c?ref=feature/1"},
		{"/foo/bar/baz/?ref=feature/1", "//a/b/c", "/foo/bar/baz//a/b/c?ref=feature/1"},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("%s-%s", tc.modulesFolder, tc.path), func(t *testing.T) {
			t.Parallel()

			actual := util.JoinTerraformModulePath(tc.modulesFolder, tc.path)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestFileManifest(t *testing.T) {
	t.Parallel()

	files := []string{"file1", "file2"}

	testfiles := make([]string, 0, len(files))

	// create temp dir
	dir := helpers.TmpDirWOSymlinks(t)

	for _, file := range files {
		// create temp files in the dir
		f, err := os.CreateTemp(dir, file)
		require.NoError(t, err)
		// Close the file handle immediately after creation
		require.NoError(t, f.Close())
		testfiles = append(testfiles, f.Name())
	}
	// will later test if the file already doesn't exist
	testfiles = append(testfiles, path.Join(dir, "ephemeral-file-that-doesnt-exist.txt"))

	// create a manifest
	l := logger.CreateLogger()
	manifest := util.NewFileManifest(vfs.NewOSFS(), dir, testManifestName)
	require.NoError(t, manifest.Create())
	// check the file manifest has been created
	assert.FileExists(t, filepath.Join(manifest.ManifestFolder, manifest.ManifestFile))

	for _, file := range testfiles {
		require.NoError(t, manifest.AddFile(file))
	}
	// check for a non-existent directory as well
	assert.NoError(
		t,
		manifest.AddDirectory(path.Join(dir, "ephemeral-directory-that-doesnt-exist")),
	)

	// Close the manifest file handle before cleaning
	require.NoError(t, manifest.Close())

	assert.NoError(t, manifest.Clean(l))
	// test if the files have been deleted
	for _, file := range testfiles {
		assert.NoFileExists(t, file)
	}
}

// TestFileManifestCleanRejectsOutOfRootEntry pins that manifests cannot drive out-of-root cleanup.
func TestFileManifestCleanRejectsOutOfRootEntry(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	outsideDir := helpers.TmpDirWOSymlinks(t)
	sentinel := filepath.Join(outsideDir, "sentinel.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("must survive"), 0o600))

	root := helpers.TmpDirWOSymlinks(t)
	manifestName := testManifestName
	manifestPath := filepath.Join(root, manifestName)

	writeManifest(t, manifestPath, sentinel)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, manifestName)
	require.NoError(t, manifest.Clean(l))

	assert.FileExists(t, sentinel, "out-of-root manifest entry must be ignored")
}

func TestFileManifestCleanRemovesInRootEntry(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	root := helpers.TmpDirWOSymlinks(t)
	staleFile := filepath.Join(root, "stale.tf")
	require.NoError(t, os.WriteFile(staleFile, []byte("stale"), 0o600))

	manifestName := testManifestName
	writeManifest(t, filepath.Join(root, manifestName), staleFile)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, manifestName)
	require.NoError(t, manifest.Clean(l))

	assert.NoFileExists(t, staleFile, "in-root manifest entry must still be cleaned")
}

func TestFileManifestCleanRemovesRelativeInRootEntry(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	root := helpers.TmpDirWOSymlinks(t)
	staleFile := filepath.Join(root, "stale.tf")
	require.NoError(t, os.WriteFile(staleFile, []byte("stale"), 0o600))

	manifestName := testManifestName
	writeManifest(t, filepath.Join(root, manifestName), "stale.tf")

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, manifestName)
	require.NoError(t, manifest.Clean(l))

	assert.NoFileExists(t, staleFile, "relative in-root manifest entry must still be cleaned")
}

// TestFileManifestCleanRejectsCreatedOutOfRootEntries pins that
// Terragrunt-created manifests cannot remove outside ManifestFolder.
func TestFileManifestCleanRejectsCreatedOutOfRootEntries(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	outsideDir := helpers.TmpDirWOSymlinks(t)
	sentinel := filepath.Join(outsideDir, "sentinel.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("must survive"), 0o600))

	root := helpers.TmpDirWOSymlinks(t)
	manifest := util.NewFileManifest(vfs.NewOSFS(), root, testManifestName)
	require.NoError(t, manifest.Create())
	require.NoError(t, manifest.AddFile(sentinel))
	require.NoError(t, manifest.Close())

	require.NoError(t, manifest.Clean(l))

	assert.FileExists(
		t,
		sentinel,
		"out-of-root entry must not be removed from a Terragrunt-created manifest",
	)
}

func TestFileManifestCleanRejectsSymlinkEscapes(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	outsideDir := helpers.TmpDirWOSymlinks(t)
	sentinel := filepath.Join(outsideDir, "sentinel.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("must survive"), 0o600))

	root := helpers.TmpDirWOSymlinks(t)
	if err := os.Symlink(outsideDir, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, testManifestName)
	require.NoError(t, manifest.Create())
	require.NoError(t, manifest.AddFile(filepath.Join(root, "link", "sentinel.txt")))
	require.NoError(t, manifest.Close())

	require.NoError(t, manifest.Clean(l))

	assert.FileExists(
		t,
		sentinel,
		"manifest cleanup must not follow symlink parents outside the root",
	)
}

func TestFileManifestCleanRejectsSymlinkedManifestRoot(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	physicalRoot := helpers.TmpDirWOSymlinks(t)
	sentinel := filepath.Join(physicalRoot, "sentinel.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("must survive"), 0o600))

	linkParent := helpers.TmpDirWOSymlinks(t)
	rootLink := filepath.Join(linkParent, "cache-link")

	if err := os.Symlink(physicalRoot, rootLink); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}

	writeManifest(
		t,
		filepath.Join(rootLink, testManifestName),
		filepath.Join(rootLink, "sentinel.txt"),
	)

	manifest := util.NewFileManifest(vfs.NewOSFS(), rootLink, testManifestName)
	require.ErrorContains(t, manifest.Clean(l), "must not contain symlinks")

	assert.FileExists(
		t,
		sentinel,
		"manifest cleanup must reject a symlinked manifest root before removing entries",
	)
}

func TestFileManifestCleanAllowsSymlinkedManifestRootAncestor(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	physicalParent := helpers.TmpDirWOSymlinks(t)
	linkParent := helpers.TmpDirWOSymlinks(t)
	rootParentLink := filepath.Join(linkParent, "cache-parent-link")

	if err := os.Symlink(physicalParent, rootParentLink); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}

	root := filepath.Join(rootParentLink, "cache-root")
	require.NoError(t, os.MkdirAll(root, 0o700))

	staleFile := filepath.Join(root, "stale.tf")
	require.NoError(t, os.WriteFile(staleFile, []byte("stale"), 0o600))

	writeManifest(t, filepath.Join(root, testManifestName), staleFile)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, testManifestName)
	require.NoError(t, manifest.Clean(l))

	assert.NoFileExists(
		t,
		staleFile,
		"manifest cleanup must allow symlinked ancestors such as macOS /tmp",
	)
}

func TestFileManifestCleanRejectsNonDirectoryManifestRoot(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	rootFile := filepath.Join(helpers.TmpDirWOSymlinks(t), "manifest-root-file")
	require.NoError(t, os.WriteFile(rootFile, []byte("not a directory"), 0o600))

	manifest := util.NewFileManifest(vfs.NewOSFS(), rootFile, testManifestName)
	require.ErrorContains(t, manifest.Clean(l), "must be a directory")
}

func TestFileManifestCleanRemovesManifestNamedDirectory(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	root := helpers.TmpDirWOSymlinks(t)
	manifestName := testManifestName
	manifestDir := filepath.Join(root, manifestName)
	require.NoError(t, os.MkdirAll(manifestDir, 0o700))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(manifestDir, "trapped.tf"), []byte("trap"), 0o600),
	)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, manifestName)
	require.NoError(t, manifest.Clean(l))
	require.NoDirExists(t, manifestDir)
}

func TestFileManifestCleanRemovesNestedManifestNamedDirectory(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	root := helpers.TmpDirWOSymlinks(t)
	manifestName := testManifestName
	nestedDir := filepath.Join(root, "sub")
	nestedManifestDir := filepath.Join(nestedDir, manifestName)
	require.NoError(t, os.MkdirAll(nestedManifestDir, 0o700))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(nestedManifestDir, "trapped.tf"), []byte("trap"), 0o600),
	)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, manifestName)
	require.NoError(t, manifest.Create())
	require.NoError(t, manifest.AddDirectory(nestedDir))
	require.NoError(t, manifest.Close())

	require.NoError(t, manifest.Clean(l))

	require.NoDirExists(t, nestedManifestDir)
}

func TestFileManifestCleanBreaksDirectoryCycle(t *testing.T) {
	t.Parallel()

	l, logs := createBufferedLogger()

	root := helpers.TmpDirWOSymlinks(t)
	manifestPath := filepath.Join(root, testManifestName)
	nestedDir := filepath.Join(root, "sub")
	nestedManifestPath := filepath.Join(nestedDir, testManifestName)
	require.NoError(t, os.MkdirAll(nestedDir, 0o700))

	writeDirectoryManifest(t, manifestPath, nestedDir)
	writeDirectoryManifest(t, nestedManifestPath, nestedDir)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, testManifestName)
	require.NoError(t, manifest.Clean(l))

	require.NoFileExists(t, manifestPath)
	require.NoFileExists(t, nestedManifestPath)
	assert.Contains(t, logs.String(), "already processed")
}

func TestFileManifestCleanRemovesInvalidManifest(t *testing.T) {
	t.Parallel()

	l, logs := createBufferedLogger()

	root := helpers.TmpDirWOSymlinks(t)
	manifestPath := filepath.Join(root, testManifestName)
	writeInvalidGobManifest(t, manifestPath)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, testManifestName)
	require.NoError(t, manifest.Clean(l))

	require.NoFileExists(t, manifestPath)
	assert.Contains(t, logs.String(), "Ignoring invalid manifest")
	assert.Contains(t, logs.String(), manifestPath)
}

func TestFileManifestCleanProcessesPartialManifest(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	root := helpers.TmpDirWOSymlinks(t)
	staleFile := filepath.Join(root, "stale.tf")
	manifestPath := filepath.Join(root, testManifestName)

	require.NoError(t, os.WriteFile(staleFile, []byte("stale"), 0o600))

	writePartialInvalidManifest(t, manifestPath, staleFile)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, testManifestName)
	require.NoError(t, manifest.Clean(l))

	require.NoFileExists(t, staleFile)
	require.NoFileExists(t, manifestPath)
}

func TestFileManifestCleanContinuesAfterEntryCleanupError(t *testing.T) {
	t.Parallel()

	l, logs := createBufferedLogger()

	root := helpers.TmpDirWOSymlinks(t)
	manifestPath := filepath.Join(root, testManifestName)
	lockedDir := filepath.Join(root, "locked")
	nestedDir := filepath.Join(root, "nested")
	nestedManifestPath := filepath.Join(nestedDir, testManifestName)
	nestedStaleFile := filepath.Join(nestedDir, "stale.tf")

	require.NoError(t, os.MkdirAll(lockedDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(lockedDir, "child.tf"), []byte("child"), 0o600))
	require.NoError(t, os.MkdirAll(nestedDir, 0o700))
	require.NoError(t, os.WriteFile(nestedStaleFile, []byte("stale"), 0o600))

	writeManifestEntryList(t, manifestPath, manifestFile(lockedDir), manifestDir(nestedDir))
	writeManifest(t, nestedManifestPath, nestedStaleFile)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, testManifestName)
	require.NoError(t, manifest.Clean(l))

	require.DirExists(t, lockedDir)
	require.NoFileExists(t, nestedStaleFile)
	require.NoFileExists(t, manifestPath)
	require.NoFileExists(t, nestedManifestPath)
	assert.Contains(t, logs.String(), "Error cleaning manifest entry")
	assert.Contains(t, logs.String(), lockedDir)
}

func TestFileManifestCleanProcessesDecodedDirFromPartialManifest(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	root := helpers.TmpDirWOSymlinks(t)
	manifestPath := filepath.Join(root, testManifestName)
	nestedDir := filepath.Join(root, "nested")
	nestedManifestPath := filepath.Join(nestedDir, testManifestName)
	nestedStaleFile := filepath.Join(nestedDir, "stale.tf")

	require.NoError(t, os.MkdirAll(nestedDir, 0o700))
	require.NoError(t, os.WriteFile(nestedStaleFile, []byte("stale"), 0o600))

	writePartialInvalidManifestEntryList(t, manifestPath, manifestDir(nestedDir))
	writeManifest(t, nestedManifestPath, nestedStaleFile)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, testManifestName)
	require.NoError(t, manifest.Clean(l))

	require.NoFileExists(t, nestedStaleFile)
	require.NoFileExists(t, manifestPath)
	require.NoFileExists(t, nestedManifestPath)
}

func TestFileManifestCleanTreatsUnexpectedEOFAsEOF(t *testing.T) {
	t.Parallel()

	l, logs := createBufferedLogger()

	root := helpers.TmpDirWOSymlinks(t)
	manifestPath := filepath.Join(root, testManifestName)
	staleFile := filepath.Join(root, "stale.tf")

	require.NoError(t, os.WriteFile(staleFile, []byte("stale"), 0o600))
	writeUnexpectedEOFManifest(
		t,
		manifestPath,
		manifestFile(staleFile),
		manifestFile(filepath.Join(root, "partial.tf")),
	)

	manifest := util.NewFileManifest(vfs.NewOSFS(), root, testManifestName)
	require.NoError(t, manifest.Clean(l))

	require.NoFileExists(t, staleFile)
	require.NoFileExists(t, manifestPath)
	assert.NotContains(t, logs.String(), "Ignoring invalid manifest")
}

func TestFileManifestCleanRejectsTooManyReferencedManifests(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	const testMaxFileManifests = 100_000

	fsys := vfs.NewMemMapFS()
	root := venvtest.Root("/manifest-cap")
	manifestPath := filepath.Join(root, testManifestName)
	entries := make([]manifestTestEntry, 0, testMaxFileManifests)

	for idx := range testMaxFileManifests {
		entries = append(entries, manifestDir(filepath.Join(root, fmt.Sprintf("dir-%06d", idx))))
	}

	require.NoError(t, fsys.MkdirAll(root, 0o755))
	writeManifestEntryListTo(t, fsys, manifestPath, entries...)

	manifest := util.NewFileManifest(fsys, root, testManifestName)
	err := manifest.Clean(l)

	require.ErrorContains(t, err, "exceeded 100000 manifests")
	assert.Contains(t, err.Error(), strconv.Quote(root))
}

func TestFileManifestCleanRejectsTooManyEntries(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger().WithOptions(tglog.WithLevel(tglog.ErrorLevel))

	const testMaxFileManifestEntries = 10

	root := helpers.TmpDirWOSymlinks(t)
	manifestPath := filepath.Join(root, testManifestName)

	writeRepeatedManifestEntry(t, manifestPath, testMaxFileManifestEntries+1, manifestFile(""))

	manifest := util.NewFileManifest(
		vfs.NewOSFS(),
		root,
		testManifestName,
		util.WithMaxManifestEntries(testMaxFileManifestEntries),
	)
	err := manifest.Clean(l)

	require.ErrorContains(t, err, "entry cap")
	assert.Contains(t, err.Error(), strconv.Quote(manifestPath))
}

// TestCopyFolderContentsSkipsSourceManifest pins that a source carrying the
// manifest of an earlier copy does not have it copied over the manifest this
// copy writes.
func TestCopyFolderContentsSkipsSourceManifest(t *testing.T) {
	t.Parallel()

	acceptAll := func(string) bool { return true }

	testCases := []struct {
		copy func(l tglog.Logger, src, dst string) error
		name string
	}{
		{
			name: "filtered copy",
			copy: func(l tglog.Logger, src, dst string) error {
				return util.CopyFolderContentsWithFilter(
					l,
					vfs.NewOSFS(),
					src,
					dst,
					testManifestName,
					acceptAll,
				)
			},
		},
		{
			name: "fast copy with an include matching the manifest",
			copy: func(l tglog.Logger, src, dst string) error {
				return util.CopyFolderContents(
					l, vfs.NewOSFS(), src, dst, testManifestName,
					util.WithFastCopy(), util.WithIncludeInCopy(".*"),
				)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			src := t.TempDir()
			dst := t.TempDir()

			require.NoError(t, os.WriteFile(filepath.Join(src, "main.tf"), []byte("x"), 0o644))
			writeManifest(t, filepath.Join(src, testManifestName), filepath.Join(src, "stale.tf"))

			require.NoError(t, tc.copy(logger.CreateLogger(), src, dst))

			assert.Equal(
				t,
				[]manifestTestEntry{manifestFile(filepath.Join(dst, "main.tf"))},
				readManifest(t, filepath.Join(dst, testManifestName)),
			)
		})
	}
}

// readManifest decodes every entry of the manifest at path.
func readManifest(t *testing.T, path string) []manifestTestEntry {
	t.Helper()

	f, err := os.Open(path)
	require.NoError(t, err)

	defer func() {
		require.NoError(t, f.Close())
	}()

	decoder := gob.NewDecoder(f)
	entries := []manifestTestEntry{}

	for {
		var entry manifestTestEntry

		err := decoder.Decode(&entry)
		if errors.Is(err, io.EOF) {
			return entries
		}

		require.NoError(t, err)

		entries = append(entries, entry)
	}
}

func writeManifest(t *testing.T, path string, paths ...string) {
	t.Helper()

	writeManifestEntries(t, path, false, paths...)
}

func writeDirectoryManifest(t *testing.T, path string, paths ...string) {
	t.Helper()

	writeManifestEntries(t, path, true, paths...)
}

func writePartialInvalidManifest(t *testing.T, path string, manifestEntry string) {
	t.Helper()

	writeManifestEntries(t, path, false, manifestEntry)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)

	defer func() {
		require.NoError(t, f.Close())
	}()

	_, err = f.Write([]byte("not a gob entry"))
	require.NoError(t, err)
}

func writeInvalidGobManifest(t *testing.T, path string) {
	t.Helper()

	f, err := os.Create(path)
	require.NoError(t, err)

	defer func() {
		require.NoError(t, f.Close())
	}()

	require.NoError(t, gob.NewEncoder(f).Encode("not a manifest entry"))
}

// manifestTestEntry mirrors fileManifestEntry for manifest fixture generation.
type manifestTestEntry struct {
	Path  string
	IsDir bool
}

func manifestFile(path string) manifestTestEntry {
	return manifestTestEntry{Path: path}
}

func manifestDir(path string) manifestTestEntry {
	return manifestTestEntry{Path: path, IsDir: true}
}

func writeManifestEntries(t *testing.T, path string, isDir bool, paths ...string) {
	t.Helper()

	entries := make([]manifestTestEntry, 0, len(paths))
	for _, p := range paths {
		entries = append(entries, manifestTestEntry{Path: p, IsDir: isDir})
	}

	writeManifestEntryList(t, path, entries...)
}

func writeManifestEntryList(t *testing.T, path string, entries ...manifestTestEntry) {
	t.Helper()

	writeManifestEntryListTo(t, vfs.NewOSFS(), path, entries...)
}

func writeManifestEntryListTo(t *testing.T, fsys vfs.FS, path string, entries ...manifestTestEntry) {
	t.Helper()

	var buf bytes.Buffer

	enc := gob.NewEncoder(&buf)
	for _, entry := range entries {
		require.NoError(t, enc.Encode(entry))
	}

	require.NoError(t, vfs.WriteFile(fsys, path, buf.Bytes(), 0o600))
}

func writeRepeatedManifestEntry(t *testing.T, path string, count int, entry manifestTestEntry) {
	t.Helper()

	f, err := os.Create(path)
	require.NoError(t, err)

	defer func() {
		require.NoError(t, f.Close())
	}()

	enc := gob.NewEncoder(f)
	for range count {
		require.NoError(t, enc.Encode(entry))
	}
}

func writePartialInvalidManifestEntryList(t *testing.T, path string, entries ...manifestTestEntry) {
	t.Helper()

	writeManifestEntryList(t, path, entries...)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)

	defer func() {
		require.NoError(t, f.Close())
	}()

	_, err = f.Write([]byte("not a gob entry"))
	require.NoError(t, err)
}

func writeUnexpectedEOFManifest(
	t *testing.T,
	path string,
	validEntry manifestTestEntry,
	partialEntry manifestTestEntry,
) {
	t.Helper()

	var buf bytes.Buffer

	enc := gob.NewEncoder(&buf)
	require.NoError(t, enc.Encode(validEntry))

	validLen := buf.Len()

	require.NoError(t, enc.Encode(partialEntry))

	data := buf.Bytes()

	partialLen := (len(data) - validLen) / 2
	if partialLen == 0 {
		partialLen = 1
	}

	require.NoError(t, os.WriteFile(path, data[:validLen+partialLen], 0o600))
}

func createBufferedLogger() (tglog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}

	return logger.CreateLogger().WithOptions(tglog.WithOutput(buf)), buf
}

func TestContainsPath(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		path     string
		subpath  string
		expected bool
	}{
		{"", "", true},
		{"/", "/", true},
		{"foo/bar/.tf/tg.hcl", "foo/bar", true},
		{"/foo/bar/.tf/tg.hcl", "foo/bar", true},
		{"foo/bar/.tf/tg.hcl", "bar", true},
		{"foo/bar/.tf/tg.hcl", ".tf/tg.hcl", true},
		{"foo/bar/.tf/tg.hcl", "tg.hcl", true},

		{"foo/bar/.tf/tg.hcl", "/bar", false},
		{"/foo/bar/.tf/tg.hcl", "/bar", false},
		{"foo/bar", "foo/bar/gee", false},
		{"foo/bar/.tf/tg.hcl", "foo/barf", false},
		{"foo/bar/.tf/tg.hcl", "foo/ba", false},
	}

	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()

			actual := util.ContainsPath(tc.path, tc.subpath)
			assert.Equal(t, tc.expected, actual, "For path %s and subpath %s", tc.path, tc.subpath)
		})
	}
}

func TestHasPathPrefix(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		path     string
		prefix   string
		expected bool
	}{
		{"", "", true},
		{"/", "/", true},
		{"foo/bar/.tf/tg.hcl", "foo", true},
		{"/foo/bar/.tf/tg.hcl", "/foo", true},
		{"foo/bar/.tf/tg.hcl", "foo/bar", true},
		{"/foo/bar/.tf/tg.hcl", "/foo/bar", true},

		{"/", "", false},
		{"foo", "foo/bar/.tf/tg.hcl", false},
		{"/foo/bar/.tf/tg.hcl", "foo", false},
		{"/foo/bar/.tf/tg.hcl", "bar/.tf", false},
		{"/foo/bar/.tf/tg.hcl", "/foo/barf", false},
		{"/foo/bar/.tf/tg.hcl", "/foo/ba", false},
	}

	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()

			actual := util.HasPathPrefix(tc.path, tc.prefix)
			assert.Equal(t, tc.expected, actual, "For path %s and prefix %s", tc.path, tc.prefix)
		})
	}
}

// copyCase is one expected include/exclude outcome for a relative path.
type copyCase struct {
	path         string
	copyExpected bool
}

// runCopyFolderContentsCase materializes the given test cases as files under
// a temp source dir, runs [util.CopyFolderContents] with the given include /
// exclude patterns, and asserts the destination matches `copyExpected`.
func runCopyFolderContentsCase(
	t *testing.T,
	includeInCopy, excludeFromCopy []string,
	fastCopy bool,
	cases []copyCase,
) {
	t.Helper()

	tempDir := helpers.TmpDirWOSymlinks(t)
	source := filepath.Join(tempDir, "source")
	destination := filepath.Join(tempDir, "destination")

	fileContent := []byte("source file")

	for _, tc := range cases {
		path := filepath.Join(source, tc.path)
		assert.NoError(t, os.MkdirAll(filepath.Dir(path), os.ModePerm))
		assert.NoError(t, os.WriteFile(path, fileContent, 0o644))
	}

	copyOpts := []util.CopyOption{
		util.WithIncludeInCopy(includeInCopy...),
		util.WithExcludeFromCopy(excludeFromCopy...),
	}
	if fastCopy {
		copyOpts = append(copyOpts, util.WithFastCopy())
	}

	require.NoError(
		t,
		util.CopyFolderContents(
			logger.CreateLogger(),
			vfs.NewOSFS(),
			source,
			destination,
			".terragrunt-test",
			copyOpts...),
	)

	for i, tc := range cases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()

			_, err := os.Stat(filepath.Join(destination, tc.path))
			assert.True(
				t,
				tc.copyExpected && err == nil ||
					!tc.copyExpected && errors.Is(err, os.ErrNotExist),
				"Unexpected copy result for file '%s' (should be copied: '%t') - got error: %s",
				tc.path,
				tc.copyExpected,
				err,
			)
		})
	}
}

func TestIncludeInCopy(t *testing.T) {
	t.Parallel()

	includeInCopy := []string{"_module/.region2", "**/app2", "**/.include-me-too"}

	cases := []copyCase{
		{path: "/app/terragrunt.hcl", copyExpected: true},
		{path: "/_module/main.tf", copyExpected: true},
		{path: "/_module/.region1/info.txt", copyExpected: false},
		{path: "/_module/.region3/project3-1/f1-2-levels.txt", copyExpected: false},
		{path: "/_module/.region3/project3-1/app1/.include-me-too/file.txt", copyExpected: true},
		{path: "/_module/.region3/project3-2/.f0/f0-3-levels.txt", copyExpected: false},
		{path: "/_module/.region2/.project2-1/app2/f2-dot-f2.txt", copyExpected: true},
		{path: "/_module/.region2/.project2-1/readme.txt", copyExpected: true},
		{path: "/_module/.region2/project2-2/f2-dot-f0.txt", copyExpected: true},
	}

	for _, mode := range []struct {
		name     string
		fastCopy bool
	}{{"slow", false}, {"fast", true}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			runCopyFolderContentsCase(t, includeInCopy, nil, mode.fastCopy, cases)
		})
	}
}

func TestExcludeFromCopy(t *testing.T) {
	t.Parallel()

	excludeFromCopy := []string{"module/region2", "**/exclude-me-here", "**/app1"}

	cases := []copyCase{
		{path: "/app/terragrunt.hcl", copyExpected: true},
		{path: "/module/main.tf", copyExpected: true},
		{path: "/module/region1/info.txt", copyExpected: true},
		{path: "/module/region1/project2-1/app1/f2-dot-f2.txt", copyExpected: false},
		{path: "/module/region3/project3-1/f1-2-levels.txt", copyExpected: true},
		{path: "/module/region3/project3-1/app1/exclude-me-here/file.txt", copyExpected: false},
		{path: "/module/region3/project3-2/f0/f0-3-levels.txt", copyExpected: true},
		{path: "/module/region2/project2-1/app2/f2-dot-f2.txt", copyExpected: false},
		{path: "/module/region2/project2-1/readme.txt", copyExpected: false},
		{path: "/module/region2/project2-2/f2-dot-f0.txt", copyExpected: false},
	}

	for _, mode := range []struct {
		name     string
		fastCopy bool
	}{{"slow", false}, {"fast", true}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			runCopyFolderContentsCase(t, nil, excludeFromCopy, mode.fastCopy, cases)
		})
	}
}

func TestExcludeFromCopyTrailingSlash(t *testing.T) {
	t.Parallel()

	excludeFromCopy := []string{"module/region2/", "**/app1/"}

	cases := []copyCase{
		{path: "/app/terragrunt.hcl", copyExpected: true},
		{path: "/module/region1/info.txt", copyExpected: true},
		{path: "/module/region1/project2-1/app1/f2-dot-f2.txt", copyExpected: false},
		{path: "/module/region2/project2-1/readme.txt", copyExpected: false},
		{path: "/module/region2/project2-2/f2-dot-f0.txt", copyExpected: false},
	}

	for _, mode := range []struct {
		name     string
		fastCopy bool
	}{{"slow", false}, {"fast", true}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			runCopyFolderContentsCase(t, nil, excludeFromCopy, mode.fastCopy, cases)
		})
	}
}

func TestExcludeFromCopyKeepsSiblingsSharingNamePrefix(t *testing.T) {
	t.Parallel()

	excludeFromCopy := []string{"tmp", "module/cache"}

	cases := []copyCase{
		{path: "/main.tf", copyExpected: true},
		{path: "/tmp/inner.tf", copyExpected: false},
		{path: "/tmp/nested/inner.tf", copyExpected: false},
		{path: "/tmp.txt", copyExpected: true},
		{path: "/tmpother.tf", copyExpected: true},
		{path: "/tmp2/a.tf", copyExpected: true},
		{path: "/tmpdir/a.tf", copyExpected: true},
		{path: "/module/cache/entry.txt", copyExpected: false},
		{path: "/module/cache.tf", copyExpected: true},
		{path: "/module/cached/entry.txt", copyExpected: true},
	}

	for _, mode := range []struct {
		name     string
		fastCopy bool
	}{{"slow", false}, {"fast", true}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			runCopyFolderContentsCase(t, nil, excludeFromCopy, mode.fastCopy, cases)
		})
	}
}

func TestIncludeInCopySkipsHiddenSiblingsSharingNamePrefix(t *testing.T) {
	t.Parallel()

	includeInCopy := []string{".xyz", ".envrc", "module/.config/keep"}

	cases := []copyCase{
		{path: "/main.tf", copyExpected: true},
		{path: "/.xyz", copyExpected: true},
		{path: "/.x", copyExpected: false},
		{path: "/.xy", copyExpected: false},
		{path: "/.envrc", copyExpected: true},
		{path: "/.env", copyExpected: false},
		{path: "/module/.config/keep/settings.txt", copyExpected: true},
		{path: "/module/.config/other.txt", copyExpected: false},
		{path: "/module/.conf", copyExpected: false},
		{path: "/module/.c/settings.txt", copyExpected: false},
	}

	for _, mode := range []struct {
		name     string
		fastCopy bool
	}{{"slow", false}, {"fast", true}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			runCopyFolderContentsCase(t, includeInCopy, nil, mode.fastCopy, cases)
		})
	}
}

func TestExcludeIncludeBehaviourPriority(t *testing.T) {
	t.Parallel()

	includeInCopy := []string{"_module/.region2", "_module/.region3"}
	excludeFromCopy := []string{"**/.project2-2", "_module/.region3"}

	cases := []copyCase{
		{path: "/_module/.region2/.project2-1/app2/f2-dot-f2.txt", copyExpected: true},
		{path: "/_module/.region2/.project2-1/readme.txt", copyExpected: true},
		{path: "/_module/.region2/.project2-2/f2-dot-f0.txt", copyExpected: false},
		{path: "/_module/.region3/.project2-1/readme.txt", copyExpected: false},
	}

	for _, mode := range []struct {
		name     string
		fastCopy bool
	}{{"slow", false}, {"fast", true}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			runCopyFolderContentsCase(t, includeInCopy, excludeFromCopy, mode.fastCopy, cases)
		})
	}
}

func TestFastCopyPreservesModeOfDirsHoldingIncludes(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("Skipping test on Windows since it does not carry POSIX permission bits")
	}

	tempDir := helpers.TmpDirWOSymlinks(t)
	source := filepath.Join(tempDir, "source")
	destination := filepath.Join(tempDir, "destination")

	// Dot-prefixed dirs are excluded by default, so the walk only descends
	// into them to reach the includes below. Modes are set after the tree
	// is written so the assertions hold under any umask.
	dirModes := map[string]os.FileMode{
		".hidden":            0o751,
		".hidden/.nested":    0o705,
		".hidden/.nested/in": 0o755,
		".hidden/.no-match":  0o711,
		".deep":              0o703,
		".deep/keep":         0o750,
	}

	for dir := range dirModes {
		require.NoError(t, os.MkdirAll(filepath.Join(source, dir), 0o755))
	}

	for _, file := range []string{
		".hidden/.nested/in/file.txt",
		".hidden/.no-match/other.txt",
		".deep/keep/file.txt",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(source, file), []byte("source file"), 0o644))
	}

	for dir, mode := range dirModes {
		require.NoError(t, os.Chmod(filepath.Join(source, dir), mode))
	}

	require.NoError(t, util.CopyFolderContents(
		logger.CreateLogger(),
		vfs.NewOSFS(),
		source,
		destination,
		testManifestName,
		// The second pattern makes every dir a candidate ancestor, so the
		// walk descends into dirs it ends up copying nothing from.
		util.WithIncludeInCopy(".hidden/.nested/in", "**/keep"),
		util.WithFastCopy(),
	))

	for _, dir := range []string{
		".hidden",
		".hidden/.nested",
		".hidden/.nested/in",
		".deep",
		".deep/keep",
	} {
		info, err := os.Lstat(filepath.Join(destination, dir))
		require.NoError(t, err)
		assert.Equal(t, dirModes[dir], info.Mode().Perm(), "Unexpected mode for %s", dir)
	}

	// A dot-prefixed dir with no include match below it stays out of the
	// destination entirely.
	_, err := os.Lstat(filepath.Join(destination, ".hidden/.no-match"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestEmptyDir(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		path        string
		expectEmpty bool
	}{
		{helpers.TmpDirWOSymlinks(t), true},
		{os.TempDir(), false},
	}
	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()

			emptyValue, err := vfs.IsDirectoryEmpty(vfs.NewOSFS(), tc.path)
			require.NoError(t, err)
			assert.Equal(t, tc.expectEmpty, emptyValue, "For path %s", tc.path)
		})
	}
}

func Test_sanitizePath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		baseDir string
		file    string
		want    string
		wantErr bool
	}{
		{
			name:    "happy path",
			baseDir: "./testdata/fixture-sanitize-path/env/unit",
			file:    ".terraform-version",
			want:    "testdata/fixture-sanitize-path/env/unit/.terraform-version",
		},
		{
			name:    "nested file path is preserved",
			baseDir: "./testdata/fixture-sanitize-path",
			file:    "env/unit/.terraform-version",
			want:    "testdata/fixture-sanitize-path/env/unit/.terraform-version",
		},
		{
			name:    "base dir is empty",
			baseDir: "",
			file:    ".terraform-version",
			want:    "",
			wantErr: true,
		},
		{
			name:    "try to escape base dir",
			baseDir: "./testdata/fixture-sanitize-path/env/unit",
			file:    "../../../dev/random",
			want:    "",
			wantErr: true,
		},
		{
			name:    "file is empty",
			baseDir: "./testdata/fixture-sanitize-path/env/unit",
			file:    "",
			want:    "",
			wantErr: true,
		},
		{
			name:    "file is just a slash",
			baseDir: "./testdata/fixture-sanitize-path/env/unit",
			file:    helpers.RootFolder,
			want:    "",
			wantErr: true,
		},
		{
			name:    "file is just a dot",
			baseDir: "./testdata/fixture-sanitize-path/env/unit",
			file:    ".",
			want:    "testdata/fixture-sanitize-path/env/unit",
			wantErr: false,
		},
		{
			name:    "encoded characters",
			baseDir: "./testdata/fixture-sanitize-path/env/unit",
			file:    "..%2F..%2Foutside",
			want:    "",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := util.SanitizePath(vfs.NewOSFS(), tt.baseDir, tt.file)

			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)

			assert.Equalf(
				t,
				filepath.FromSlash(tt.want),
				got,
				"sanitizePath(%v, %v)",
				tt.baseDir,
				tt.file,
			)
		})
	}
}

// TestSanitizePathRejectsSymlinkOutOfBaseDir pins the containment check against
// a link, not just a "../" traversal. A relative path that stays inside baseDir
// on paper still reaches outside it when a component along the way is a symlink.
func TestSanitizePathRejectsSymlinkOutOfBaseDir(t *testing.T) {
	t.Parallel()

	base := helpers.TmpDirWOSymlinks(t)

	baseDir := filepath.Join(base, "unit")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))

	outside := filepath.Join(base, "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("secret"), 0o644))

	require.NoError(t, os.Symlink(outside, filepath.Join(baseDir, "escape.txt")))

	_, err := util.SanitizePath(vfs.NewOSFS(), baseDir, "escape.txt")
	require.ErrorIs(t, err, util.ErrPathEscapesBaseDir)
}

func TestMoveFile(t *testing.T) {
	t.Parallel()
	tempDir := helpers.TmpDirWOSymlinks(t)

	src := filepath.Join(tempDir, "src.txt")
	dst := filepath.Join(tempDir, "dst.txt")

	require.NoError(t, os.WriteFile(src, []byte("test"), 0o644))
	require.NoError(t, util.MoveFile(vfs.NewOSFS(), src, dst))

	// Verify the file was moved
	_, err := os.Stat(src)
	require.ErrorIs(t, err, fs.ErrNotExist)
	contents, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "test", string(contents))
}

func TestRelPathForLog(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		basePath    string
		targetPath  string
		expected    string
		showAbsPath bool
	}{
		{
			name:        "showAbsPath true returns targetPath unchanged",
			basePath:    helpers.RootFolder + "base",
			targetPath:  helpers.RootFolder + "base/child/file.txt",
			showAbsPath: true,
			expected:    helpers.RootFolder + "base/child/file.txt",
		},
		{
			name:        "same path returns targetPath",
			basePath:    helpers.RootFolder + "base",
			targetPath:  helpers.RootFolder + "base",
			showAbsPath: false,
			expected:    helpers.RootFolder + "base",
		},
		{
			name:        "child path gets ./ prefix",
			basePath:    helpers.RootFolder + "base",
			targetPath:  helpers.RootFolder + "base/child",
			showAbsPath: false,
			expected:    "." + string(filepath.Separator) + "child",
		},
		{
			name:        "nested child path gets ./ prefix",
			basePath:    helpers.RootFolder + "base",
			targetPath:  helpers.RootFolder + "base/child/subchild/file.txt",
			showAbsPath: false,
			expected: "." + string(
				filepath.Separator,
			) + filepath.Join(
				"child",
				"subchild",
				"file.txt",
			),
		},
		{
			name:        "parent path returns relative path with ..",
			basePath:    helpers.RootFolder + "base/child",
			targetPath:  helpers.RootFolder + "base",
			showAbsPath: false,
			expected:    "..",
		},
		{
			name:        "sibling path returns relative path with ..",
			basePath:    helpers.RootFolder + "base/child1",
			targetPath:  helpers.RootFolder + "base/child2",
			showAbsPath: false,
			expected:    ".." + string(filepath.Separator) + "child2",
		},
		{
			name:        "deeply nested sibling path",
			basePath:    helpers.RootFolder + "base/a/b/c",
			targetPath:  helpers.RootFolder + "base/x/y/z",
			showAbsPath: false,
			expected: ".." + string(
				filepath.Separator,
			) + ".." + string(
				filepath.Separator,
			) + ".." + string(
				filepath.Separator,
			) + filepath.Join(
				"x",
				"y",
				"z",
			),
		},
		{
			name:        "unrelated paths at different roots",
			basePath:    helpers.RootFolder + "foo",
			targetPath:  helpers.RootFolder + "bar/baz",
			showAbsPath: false,
			expected:    ".." + string(filepath.Separator) + filepath.Join("bar", "baz"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			actual := util.RelPathForLog(tc.basePath, tc.targetPath, tc.showAbsPath)
			assert.Equal(
				t,
				tc.expected,
				actual,
				"For basePath %s and targetPath %s",
				tc.basePath,
				tc.targetPath,
			)
		})
	}
}

// buildCopyBenchTree lays out a synthetic module source: topDirs
// top-level directories, each a chain chainDepth levels deep with
// TestCopyFolderContentsRejectsDestinationInsideSource pins the guard
// that prevents CopyFolderContentsWithFilter from recursing forever when
// destination resolves to a path inside source. Without the guard,
// MkdirAll seeds the destination subtree under source, the next read of
// source's children surfaces the destination's first segment, and the
// loop descends into it indefinitely.
func TestCopyFolderContentsRejectsDestinationInsideSource(t *testing.T) {
	t.Parallel()

	source := t.TempDir()
	l := logger.CreateLogger()

	t.Run("destination inside source", func(t *testing.T) {
		t.Parallel()

		err := util.CopyFolderContents(
			l,
			vfs.NewOSFS(),
			source,
			filepath.Join(source, "nested"),
			".terragrunt-test",
		)

		var insideErr util.CopyDestinationInsideSourceError
		require.ErrorAs(t, err, &insideErr)
	})

	t.Run("destination equals source", func(t *testing.T) {
		t.Parallel()

		err := util.CopyFolderContents(l, vfs.NewOSFS(), source, source, ".terragrunt-test")

		var sameErr util.CopySourceEqualsDestinationError
		require.ErrorAs(t, err, &sameErr)
	})

	t.Run("sibling destination is allowed", func(t *testing.T) {
		t.Parallel()

		dest := filepath.Join(filepath.Dir(source), filepath.Base(source)+"-copy")

		t.Cleanup(func() { _ = os.RemoveAll(dest) })

		require.NoError(t, util.CopyFolderContents(l, vfs.NewOSFS(), source, dest, ".terragrunt-test"))
	})

	t.Run("destination sharing a prefix with source is allowed", func(t *testing.T) {
		t.Parallel()

		dest := source + "-suffix"

		t.Cleanup(func() { _ = os.RemoveAll(dest) })

		require.NoError(t, util.CopyFolderContents(l, vfs.NewOSFS(), source, dest, ".terragrunt-test"))
	})

	// filepath.Rel can produce pure-`..` relative paths when destination
	// is a strict ancestor of source (e.g. `..`, `../..`). The walker
	// globs source's children once at entry, so writes into the ancestor
	// don't re-enter source's tree and the copy is safe.
	t.Run("destination is parent of source is allowed", func(t *testing.T) {
		t.Parallel()

		nestedSource := filepath.Join(t.TempDir(), "child")
		require.NoError(t, os.MkdirAll(nestedSource, 0o700))

		dest := filepath.Dir(nestedSource)
		require.NoError(t, util.CopyFolderContents(l, vfs.NewOSFS(), nestedSource, dest, ".terragrunt-test"))
	})

	t.Run("destination is grandparent of source is allowed", func(t *testing.T) {
		t.Parallel()

		nestedSource := filepath.Join(t.TempDir(), "child", "grandchild")
		require.NoError(t, os.MkdirAll(nestedSource, 0o700))

		dest := filepath.Dir(filepath.Dir(nestedSource))
		require.NoError(t, util.CopyFolderContents(l, vfs.NewOSFS(), nestedSource, dest, ".terragrunt-test"))
	})

	// Dest inside source is the typical Terragrunt source-copy shape:
	// destination is the .terragrunt-cache subtree, which TerragruntExcludes
	// filters out on each read. The guard must accept this case; the
	// previously-failing regression test in pkg/config relies on it.
	t.Run("destination inside source is allowed when filter excludes it", func(t *testing.T) {
		t.Parallel()

		nested := filepath.Join(source, util.TerragruntCacheDir, "h1", "h2")
		require.NoError(t, util.CopyFolderContents(l, vfs.NewOSFS(), source, nested, ".terragrunt-test"))
	})

	// dest = source/<unit>/.terragrunt-cache/<h>/<h> is the integration
	// shape when a unit's `source` URL points to a parent of the unit
	// itself (`../..//modules/x`). The hidden segment that stops the
	// walker is not the first component of the relative path, so the
	// guard has to look at every segment, not just the first.
	t.Run(
		"destination inside source is allowed when a deeper segment is excluded",
		func(t *testing.T) {
			t.Parallel()

			nested := filepath.Join(source, "live", "child", util.TerragruntCacheDir, "h1", "h2")
			require.NoError(t, util.CopyFolderContents(l, vfs.NewOSFS(), source, nested, ".terragrunt-test"))
		},
	)

	t.Run(
		"destination inside source is allowed when a deeper segment is excluded on fast-copy path",
		func(t *testing.T) {
			t.Parallel()

			nested := filepath.Join(source, "live", "child", util.TerragruntCacheDir, "fast", "h2")
			require.NoError(
				t,
				util.CopyFolderContents(l, vfs.NewOSFS(), source, nested, ".terragrunt-test", util.WithFastCopy()),
			)
		},
	)

	// Fast copy routes through copyFolderContentsFast (vfs.WalkDirParallel)
	// instead of CopyFolderContentsWithFilter. The guard at the public
	// CopyFolderContents dispatch must cover both implementations, or this
	// case hangs the way the slow path used to.
	t.Run("destination inside source is rejected on fast-copy path", func(t *testing.T) {
		t.Parallel()

		err := util.CopyFolderContents(
			l,
			vfs.NewOSFS(),
			source,
			filepath.Join(source, "fastnested"),
			".terragrunt-test",
			util.WithFastCopy(),
		)

		var insideErr util.CopyDestinationInsideSourceError
		require.ErrorAs(t, err, &insideErr)
	})

	t.Run(
		"destination inside source is allowed on fast-copy path when filter excludes it",
		func(t *testing.T) {
			t.Parallel()

			nested := filepath.Join(source, util.TerragruntCacheDir, "fast", "h2")
			require.NoError(
				t,
				util.CopyFolderContents(l, vfs.NewOSFS(), source, nested, ".terragrunt-test", util.WithFastCopy()),
			)
		},
	)

	// include_in_copy can resurrect a hidden destination that does not exist
	// yet: legacy glob expansion finds nothing on disk and treats the segment
	// as excluded, while the fast walk matches the pattern itself. The guard
	// must probe the same filter the fast copy uses, or the copy recurses
	// into its own destination.
	t.Run(
		"destination resurrected by include_in_copy is rejected on fast-copy path",
		func(t *testing.T) {
			t.Parallel()

			err := util.CopyFolderContents(
				l,
				vfs.NewOSFS(),
				source,
				filepath.Join(source, ".generated", "dest"),
				".terragrunt-test",
				util.WithFastCopy(),
				util.WithIncludeInCopy(".generated/**"),
			)

			var insideErr util.CopyDestinationInsideSourceError
			require.ErrorAs(t, err, &insideErr)
		},
	)

	t.Run("relative source is rejected", func(t *testing.T) {
		t.Parallel()

		err := util.CopyFolderContents(l, vfs.NewOSFS(), "relative/source", t.TempDir(), ".terragrunt-test")

		var notAbsErr util.CopySourceNotAbsoluteError
		require.ErrorAs(t, err, &notAbsErr)
	})

	t.Run("relative destination is rejected", func(t *testing.T) {
		t.Parallel()

		err := util.CopyFolderContents(l, vfs.NewOSFS(), t.TempDir(), "relative/destination", ".terragrunt-test")

		var notAbsErr util.CopyDestinationNotAbsoluteError
		require.ErrorAs(t, err, &notAbsErr)
	})
}

// filesPerLevel files at every level. A bare-directory include pattern
// like the top-level name triggers the legacy expandGlobPath recursion
// once per nested directory.
//
// Returns the tree root and the top-level directory names, which the
// benchmark uses as include patterns.
func buildCopyBenchTree(b *testing.B, topDirs, chainDepth, filesPerLevel int) (string, []string) {
	b.Helper()

	root := b.TempDir()
	content := []byte("x")
	names := make([]string, 0, topDirs)

	for i := range topDirs {
		name := fmt.Sprintf("mod%03d", i)
		names = append(names, name)

		current := filepath.Join(root, name)

		for depth := range chainDepth {
			require.NoError(b, os.MkdirAll(current, 0o755))

			for f := range filesPerLevel {
				p := filepath.Join(current, fmt.Sprintf("f%02d.tf", f))
				require.NoError(b, os.WriteFile(p, content, 0o644))
			}

			current = filepath.Join(current, fmt.Sprintf("level%02d", depth))
		}
	}

	cache := filepath.Join(root, util.TerragruntCacheDir, "should-be-skipped")
	require.NoError(b, os.MkdirAll(cache, 0o755))
	require.NoError(b, os.WriteFile(filepath.Join(cache, "skip.tf"), content, 0o644))

	return root, names
}

func benchmarkCopyFolderContents(b *testing.B, fastCopy bool) {
	b.Helper()

	const (
		topDirs       = 20
		chainDepth    = 8
		filesPerLevel = 5
	)

	source, include := buildCopyBenchTree(b, topDirs, chainDepth, filesPerLevel)
	l := logger.CreateLogger()

	copyOpts := []util.CopyOption{
		util.WithIncludeInCopy(include...),
		util.WithExcludeFromCopy("**/f00.tf"),
	}
	if fastCopy {
		copyOpts = append(copyOpts, util.WithFastCopy())
	}

	for b.Loop() {
		require.NoError(
			b,
			util.CopyFolderContents(l, vfs.NewOSFS(), source, b.TempDir(), ".terragrunt-test", copyOpts...),
		)
	}
}

func BenchmarkCopyFolderContents_Slow(b *testing.B) { benchmarkCopyFolderContents(b, false) }
func BenchmarkCopyFolderContents_Fast(b *testing.B) { benchmarkCopyFolderContents(b, true) }

// TestIncludeInCopySymlinkedDirectory reproduces issue #6791: with the
// symlinks experiment on, the contents of a symlinked directory named in
// include_in_copy must land in the destination; without it, the slow path
// keeps the pre-experiment behavior.
func TestIncludeInCopySymlinkedDirectory(t *testing.T) {
	t.Parallel()

	for _, mode := range []struct {
		name            string
		copyOpts        []util.CopyOption
		contentExpected bool
	}{
		{name: "slow-default", contentExpected: false},
		{
			name:            "slow-symlinks-experiment",
			copyOpts:        []util.CopyOption{util.WithSymlinkedGlobRoots()},
			contentExpected: true,
		},
		// The fast-copy walk always follows symlinks, so the experiment is moot there.
		{
			name:            "fast",
			copyOpts:        []util.CopyOption{util.WithFastCopy()},
			contentExpected: true,
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			tempDir := helpers.TmpDirWOSymlinks(t)

			// The link target lives outside the copied source, like the issue's /tmp dir.
			target := filepath.Join(tempDir, "important-target")
			require.NoError(t, os.MkdirAll(filepath.Join(target, "sub"), os.ModePerm))
			require.NoError(t, os.WriteFile(filepath.Join(target, "stuff1"), []byte("yay"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(target, "sub", "stuff2"), []byte("yay"), 0o644))

			source := filepath.Join(tempDir, "source")
			require.NoError(t, os.MkdirAll(source, os.ModePerm))
			require.NoError(t, os.WriteFile(filepath.Join(source, "main.tf"), []byte("# main"), 0o644))

			require.NoError(t, os.Symlink(target, filepath.Join(source, ".important_stuff")))

			destination := filepath.Join(tempDir, "destination")

			copyOpts := append(
				[]util.CopyOption{util.WithIncludeInCopy(".important_stuff")},
				mode.copyOpts...,
			)

			require.NoError(
				t,
				util.CopyFolderContents(
					logger.CreateLogger(),
					vfs.NewOSFS(),
					source,
					destination,
					".terragrunt-test",
					copyOpts...,
				),
			)

			assert.FileExists(t, filepath.Join(destination, "main.tf"))

			if !mode.contentExpected {
				assert.NoFileExists(t, filepath.Join(destination, ".important_stuff", "stuff1"))
				assert.NoFileExists(t, filepath.Join(destination, ".important_stuff", "sub", "stuff2"))

				return
			}

			assert.FileExists(t, filepath.Join(destination, ".important_stuff", "stuff1"))
			assert.FileExists(t, filepath.Join(destination, ".important_stuff", "sub", "stuff2"))
		})
	}
}

// TestExcludeFromCopySymlinkedDirectory pins the exclude_from_copy half of
// issue #6791: with the symlinks experiment on, a glob rooted at a symlinked
// directory must exclude its matches; without it, the slow path keeps the
// pre-experiment behavior of excluding nothing.
func TestExcludeFromCopySymlinkedDirectory(t *testing.T) {
	t.Parallel()

	for _, mode := range []struct {
		name            string
		copyOpts        []util.CopyOption
		excludeExpected bool
	}{
		{name: "slow-default", excludeExpected: false},
		{
			name:            "slow-symlinks-experiment",
			copyOpts:        []util.CopyOption{util.WithSymlinkedGlobRoots()},
			excludeExpected: true,
		},
		{
			name:            "fast",
			copyOpts:        []util.CopyOption{util.WithFastCopy()},
			excludeExpected: true,
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			tempDir := helpers.TmpDirWOSymlinks(t)

			target := filepath.Join(tempDir, "linked-target")
			require.NoError(t, os.MkdirAll(target, os.ModePerm))
			require.NoError(t, os.WriteFile(filepath.Join(target, "a.txt"), []byte("skip"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(target, "b.md"), []byte("keep"), 0o644))

			source := filepath.Join(tempDir, "source")
			require.NoError(t, os.MkdirAll(source, os.ModePerm))
			require.NoError(t, os.WriteFile(filepath.Join(source, "main.tf"), []byte("# main"), 0o644))

			// A visible symlinked directory is copied by default, so only the exclusion is under test.
			require.NoError(t, os.Symlink(target, filepath.Join(source, "linked_stuff")))

			destination := filepath.Join(tempDir, "destination")

			copyOpts := append(
				[]util.CopyOption{util.WithExcludeFromCopy("linked_stuff/*.txt")},
				mode.copyOpts...,
			)

			require.NoError(
				t,
				util.CopyFolderContents(
					logger.CreateLogger(),
					vfs.NewOSFS(),
					source,
					destination,
					".terragrunt-test",
					copyOpts...,
				),
			)

			assert.FileExists(t, filepath.Join(destination, "main.tf"))
			assert.FileExists(t, filepath.Join(destination, "linked_stuff", "b.md"))

			if mode.excludeExpected {
				assert.NoFileExists(t, filepath.Join(destination, "linked_stuff", "a.txt"))

				return
			}

			assert.FileExists(t, filepath.Join(destination, "linked_stuff", "a.txt"))
		})
	}
}

// TestIncludeInCopySymlinkLoop pins that, with the symlinks experiment on, an
// include_in_copy entry that links back at a directory already being copied
// is skipped with a warning instead of being followed again (issue #6791).
func TestIncludeInCopySymlinkLoop(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		pattern string
		// link creates the loop under source, using outside for a hop outside source.
		link func(t *testing.T, source, outside string)
		// wantWarning is the warning the copy must log for the skipped link.
		wantWarning string
		// absent is the destination path, relative to it, that the skipped link must not produce.
		absent string
	}{
		{
			name:    "link to the source itself",
			pattern: ".loop",
			link: func(t *testing.T, source, _ string) {
				t.Helper()
				require.NoError(t, os.Symlink(source, filepath.Join(source, ".loop")))
			},
			wantWarning: "links back to",
			absent:      ".loop",
		},
		{
			name:    "pattern rooted at a link to the source itself",
			pattern: ".loop/*",
			link: func(t *testing.T, source, _ string) {
				t.Helper()
				require.NoError(t, os.Symlink(source, filepath.Join(source, ".loop")))
			},
			wantWarning: "Skipping copy pattern",
			absent:      ".loop",
		},
		{
			name:    "link back through a directory outside the source",
			pattern: ".loop",
			link: func(t *testing.T, source, outside string) {
				t.Helper()
				require.NoError(t, os.Symlink(source, filepath.Join(outside, "back")))
				require.NoError(t, os.Symlink(outside, filepath.Join(source, ".loop")))
			},
			wantWarning: "links back to",
			absent:      filepath.Join(".loop", "back"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tempDir := helpers.TmpDirWOSymlinks(t)

			source := filepath.Join(tempDir, "source")
			require.NoError(t, os.MkdirAll(source, os.ModePerm))
			require.NoError(t, os.WriteFile(filepath.Join(source, "main.tf"), []byte("# main"), 0o644))

			outside := filepath.Join(tempDir, "outside")
			require.NoError(t, os.MkdirAll(outside, os.ModePerm))

			tc.link(t, source, outside)

			destination := filepath.Join(tempDir, "destination")
			l, logs := createBufferedLogger()

			require.NoError(
				t,
				util.CopyFolderContents(
					l,
					vfs.NewOSFS(),
					source,
					destination,
					".terragrunt-test",
					util.WithIncludeInCopy(tc.pattern),
					util.WithSymlinkedGlobRoots(),
				),
			)

			assert.FileExists(t, filepath.Join(destination, "main.tf"))
			assert.NoDirExists(t, filepath.Join(destination, tc.absent))
			assert.Contains(t, logs.String(), tc.wantWarning)
		})
	}
}
