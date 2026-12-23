package getter_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	gogetter "github.com/hashicorp/go-getter/v2"

	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"

	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetFileConvenience exercises [getter.GetFile], the top-level
// convenience wrapper used by callers like [internal/github].
func TestGetFileConvenience(t *testing.T) {
	t.Parallel()

	const body = "hello, downloader\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(body))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "out.txt")
	v := venvtest.NewWithOSFS().WithHTTP(vhttp.NewOSClient())

	res, err := getter.GetFile(t.Context(), logger.CreateLogger(), v, dst, server.URL+"/blob")
	require.NoError(t, err)
	assert.Equal(t, dst, res.Dst)

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, body, string(got))
}

// TestNewClientFetchesThroughVenvHTTP pins that an http source goes through
// the venv's client with no option passed, so a call site that forgets one
// cannot reach the network outside the venv.
func TestNewClientFetchesThroughVenvHTTP(t *testing.T) {
	t.Parallel()

	const body = "through the venv\n"

	var calls atomic.Int64

	v := venvtest.NewWithOSFS().WithHTTP(vhttp.NewMemClient(
		func(_ context.Context, _ *http.Request) (*http.Response, error) {
			calls.Add(1)

			return vhttp.Respond(http.StatusOK, []byte(body), nil), nil
		}))

	dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "out.txt")

	_, err := getter.GetFile(t.Context(), logger.CreateLogger(), v, dst, "http://getter.invalid/blob")
	require.NoError(t, err)

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, body, string(got))
	assert.Positive(t, calls.Load())
}

// TestGetAnyConvenience pins [getter.GetAny] against a directory source so the
// wrapper's ModeAny + Client.Get path is exercised end-to-end.
func TestGetAnyConvenience(t *testing.T) {
	t.Parallel()

	src := helpers.TmpDirWOSymlinks(t)
	require.NoError(t, os.WriteFile(filepath.Join(src, "main.tf"), []byte("# fixture\n"), 0644))

	dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "copy")
	_, err := getter.GetAny(
		t.Context(),
		logger.CreateLogger(),
		venvtest.NewWithOSFS(),
		dst,
		getter.FileURL(src).String(),
		getter.WithFileCopy(getter.NewFileCopyGetter(vfs.NewOSFS())),
	)
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dst, "main.tf"))
	require.NoError(t, err)
	assert.Equal(t, "# fixture\n", string(got))
}

// TestGetConvenience pins [getter.Get] (ModeDir) against a local directory.
func TestGetConvenience(t *testing.T) {
	t.Parallel()

	src := helpers.TmpDirWOSymlinks(t)
	require.NoError(t, os.WriteFile(filepath.Join(src, "main.tf"), []byte("# fixture\n"), 0644))

	dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "copy")
	_, err := getter.Get(
		t.Context(),
		logger.CreateLogger(),
		venvtest.NewWithOSFS(),
		dst,
		getter.FileURL(src).String(),
		getter.WithFileCopy(getter.NewFileCopyGetter(vfs.NewOSFS())),
	)
	require.NoError(t, err)

	assert.FileExists(t, filepath.Join(dst, "main.tf"))
}

// TestGetCopiesHiddenFilesByDefault pins that the default file getter copies
// hidden files and directories, so a local git repository keeps its .git.
func TestGetCopiesHiddenFilesByDefault(t *testing.T) {
	t.Parallel()

	v := venv.MemVenv()
	src := venvtest.Root("/src/repo")
	dst := venvtest.Root("/dst/repo")

	require.NoError(t, v.FS.MkdirAll(filepath.Join(src, ".git"), 0o755))
	require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(src, ".git", "config"), []byte("[core]\n"), 0o644))
	require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(src, ".tflint.hcl"), []byte("# lint\n"), 0o644))
	require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(src, "main.tf"), []byte("# main\n"), 0o644))

	_, err := getter.Get(t.Context(), logger.CreateLogger(), v, dst, getter.FileURL(src).String())
	require.NoError(t, err)

	for _, name := range []string{filepath.Join(".git", "config"), ".tflint.hcl", "main.tf"} {
		_, err := v.FS.Stat(filepath.Join(dst, name))
		require.NoError(t, err, name)
	}
}

// TestNewClientWithDecompressorsEmptyMap verifies that passing a non-nil empty
// map disables archive decompression while a nil map keeps the bounded defaults.
func TestNewClientWithDecompressorsEmptyMap(t *testing.T) {
	t.Parallel()

	disabled := getter.NewClient(logger.CreateLogger(), venvtest.NewWithOSFS(),
		getter.WithDecompressors(map[string]getter.Decompressor{}),
	)
	require.NotNil(t, disabled.Decompressors)
	assert.Empty(t, disabled.Decompressors)

	def := getter.NewClient(logger.CreateLogger(), venvtest.NewWithOSFS(),
		getter.WithDecompressors(nil))
	assert.ElementsMatch(t,
		slices.Collect(maps.Keys(gogetter.Decompressors)),
		slices.Collect(maps.Keys(def.Decompressors)),
		"nil map must leave the bounded default decompressors untouched",
	)
}

func TestGetAnyRejectsArchiveOverLimits(t *testing.T) {
	t.Parallel()

	files := filesOverLimit()

	testCases := []struct {
		wantErr error
		name    string
		path    string
		archive []byte
	}{
		{
			name:    "zip over the files limit",
			path:    "/mod.zip",
			archive: moduleZipBytes(t, files),
			wantErr: getter.ArchiveEntriesLimitError{Limit: vfs.DefaultZipFilesLimit},
		},
		{
			name:    "tar.gz over the files limit",
			path:    "/mod.tar.gz",
			archive: makeTarGz(t, files),
			wantErr: getter.ArchiveEntriesLimitError{Limit: vfs.DefaultZipFilesLimit},
		},
		{
			name:    "zip with archive=true over the files limit",
			path:    "/mod.zip?archive=true",
			archive: moduleZipBytes(t, files),
			wantErr: getter.ArchiveEntriesLimitError{Limit: vfs.DefaultZipFilesLimit},
		},
		{
			name:    "zip with archive=true and a fragment over the files limit",
			path:    "/mod.zip?archive=true#v1",
			archive: moduleZipBytes(t, files),
			wantErr: getter.ArchiveEntriesLimitError{Limit: vfs.DefaultZipFilesLimit},
		},
		{
			name:    "zip with an escaped archive=true key over the files limit",
			path:    "/mod.zip?%61rchive=true",
			archive: moduleZipBytes(t, files),
			wantErr: getter.ArchiveEntriesLimitError{Limit: vfs.DefaultZipFilesLimit},
		},
		{
			name:    "zip over the size limit",
			path:    "/mod.zip",
			archive: oversizedZipBytes(t, uint64(vfs.DefaultZipFileSizeLimit)+1),
			wantErr: getter.ArchiveSizeLimitError{Limit: vfs.DefaultZipFileSizeLimit},
		},
		{
			name:    "zip with a size that overflows int64",
			path:    "/mod.zip",
			archive: oversizedZipBytes(t, math.MaxUint64),
			wantErr: getter.ArchiveSizeLimitError{Limit: vfs.DefaultZipFileSizeLimit},
		},
		{
			name:    "tar.gz with a size that overflows int64",
			path:    "/mod.tar.gz",
			archive: overflowTarGz(t),
			wantErr: getter.ArchiveSizeLimitError{Limit: vfs.DefaultZipFileSizeLimit},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "module")

			_, err := getter.GetAny(t.Context(), logger.CreateLogger(), archiveVenv(tc.archive), dst,
				"http://getter.invalid"+tc.path)
			require.ErrorIs(t, err, tc.wantErr)
			assert.Zero(t, countEntries(t, dst))
		})
	}
}

func TestLimitedDecompressorsDirectoryLimits(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		wantErr error
		name    string
		path    string
		archive []byte
		entries int
	}{
		{
			name:    "tar.gz at the files limit",
			path:    "/mod.tar.gz",
			archive: makeTarGz(t, map[string]string{"a.tf": "", "b.tf": ""}),
			entries: 2,
		},
		{
			name:    "tar.gz over the files limit",
			path:    "/mod.tar.gz",
			archive: makeTarGz(t, map[string]string{"a.tf": "", "b.tf": "", "c.tf": ""}),
			wantErr: getter.ArchiveEntriesLimitError{Limit: 2},
		},
		{
			name:    "tar.gz at the size limit",
			path:    "/mod.tar.gz",
			archive: makeTarGz(t, map[string]string{"a.tf": strings.Repeat("a", 16)}),
			entries: 1,
		},
		{
			name:    "tar.gz over the size limit",
			path:    "/mod.tar.gz",
			archive: makeTarGz(t, map[string]string{"a.tf": strings.Repeat("a", 17)}),
			wantErr: getter.ArchiveSizeLimitError{Limit: 16},
		},
		{
			name: "tar.gz with a global header at the files limit",
			path: "/mod.tar.gz",
			archive: headersTarGz(t,
				&tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "commit"}},
				&tar.Header{Typeflag: tar.TypeReg, Name: "a.tf", Mode: 0o644},
				&tar.Header{Typeflag: tar.TypeReg, Name: "b.tf", Mode: 0o644},
			),
			entries: 2,
		},
		{
			name: "tar.gz with a negative directory size",
			path: "/mod.tar.gz",
			archive: headersTarGz(t,
				&tar.Header{Typeflag: tar.TypeDir, Name: "d/", Mode: 0o755, Size: -1, Format: tar.FormatGNU},
				&tar.Header{Typeflag: tar.TypeReg, Name: "d/a.tf", Mode: 0o644, Size: 17},
			),
			wantErr: getter.ArchiveSizeLimitError{Limit: 16},
		},
		{
			name: "tar.gz with a positive directory size at the size limit",
			path: "/mod.tar.gz",
			archive: headersTarGz(t,
				&tar.Header{Typeflag: tar.TypeDir, Name: "d/", Mode: 0o755, Size: 4096, Format: tar.FormatGNU},
				&tar.Header{Typeflag: tar.TypeReg, Name: "d/a.tf", Mode: 0o644, Size: 16},
			),
			entries: 1,
		},
		{
			name:    "tar.gz with one entry far over the size limit",
			path:    "/mod.tar.gz",
			archive: makeTarGz(t, map[string]string{"a.tf": strings.Repeat("a", 10000)}),
			wantErr: getter.ArchiveSizeLimitError{Limit: 16},
		},
		{
			name: "tar.gz with headers over the stream limit",
			path: "/mod.tar.gz",
			archive: headersTarGz(t, &tar.Header{
				Typeflag:   tar.TypeReg,
				Name:       "a.tf",
				Mode:       0o644,
				Size:       1,
				PAXRecords: map[string]string{"comment": strings.Repeat("x", 9<<10)},
			}),
			wantErr: getter.ArchiveStreamLimitError{Limit: 16 + 2*4096},
		},
		{
			name:    "zip at the files limit",
			path:    "/mod.zip",
			archive: moduleZipBytes(t, map[string]string{"a.tf": "", "b.tf": ""}),
			entries: 2,
		},
		{
			name:    "zip with archive=true at the files limit",
			path:    "/mod.zip?archive=true",
			archive: moduleZipBytes(t, map[string]string{"a.tf": "", "b.tf": ""}),
			entries: 2,
		},
		{
			name:    "zip with archive=false over the files limit",
			path:    "/mod.zip?archive=false",
			archive: moduleZipBytes(t, map[string]string{"a.tf": "", "b.tf": "", "c.tf": ""}),
			entries: 1,
		},
		{
			name:    "zip over the size limit",
			path:    "/mod.zip",
			archive: moduleZipBytes(t, map[string]string{"a.tf": strings.Repeat("a", 17)}),
			wantErr: getter.ArchiveSizeLimitError{Limit: 16},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := archiveVenv(tc.archive)
			dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "module")

			_, err := getter.GetAny(t.Context(), logger.CreateLogger(), v, dst, "http://getter.invalid"+tc.path,
				getter.WithDecompressors(getter.LimitedDecompressors(v.FS, 2, 16)))
			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.entries, countEntries(t, dst))
		})
	}
}

func TestGetAnyCompressedTarWithDecodeError(t *testing.T) {
	t.Parallel()

	const body = "output \"a\" {}\n"

	complete := makeTarGz(t, map[string]string{"main.tf": body})

	testCases := []struct {
		wantErr error
		name    string
		archive []byte
		entries int
	}{
		{name: "zero padding after the stream", archive: append(bytes.Clone(complete), make([]byte, 512)...), entries: 1},
		{name: "stream cut in the middle", archive: complete[:len(complete)/2], wantErr: io.ErrUnexpectedEOF},
		{name: "stream cut between two entries", archive: unfinishedTarGz(t, body), wantErr: io.ErrUnexpectedEOF},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "module")

			_, err := getter.GetAny(t.Context(), logger.CreateLogger(), archiveVenv(tc.archive), dst,
				"http://getter.invalid/mod.tar.gz")
			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.entries, countEntries(t, dst))
		})
	}
}

func TestLimitedDecompressorsFileLimit(t *testing.T) {
	t.Parallel()

	const original = "original"

	testCases := []struct {
		wantErr error
		name    string
		body    string
		want    string
	}{
		{name: "gz at the size limit", body: strings.Repeat("a", 16), want: strings.Repeat("a", 16)},
		{
			name:    "gz over the size limit",
			body:    strings.Repeat("a", 17),
			want:    original,
			wantErr: getter.ArchiveSizeLimitError{Limit: 16},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := archiveVenv(gzipBytes(t, tc.body))
			dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "out.txt")
			require.NoError(t, os.WriteFile(dst, []byte(original), 0o644))

			sibling := filepath.Join(dst+".partial", "keep")
			require.NoError(t, os.MkdirAll(filepath.Dir(sibling), 0o755))
			require.NoError(t, os.WriteFile(sibling, []byte(original), 0o644))

			_, err := getter.GetFile(t.Context(), logger.CreateLogger(), v, dst, "http://getter.invalid/out.txt.gz",
				getter.WithDecompressors(getter.LimitedDecompressors(v.FS, 2, 16)))
			require.ErrorIs(t, err, tc.wantErr)

			got, err := os.ReadFile(dst)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
			assert.FileExists(t, sibling)
		})
	}
}

func TestLimitedDecompressorsWithMaxSizeLimit(t *testing.T) {
	t.Parallel()

	const body = "output \"a\" {}\n"

	v := archiveVenv(makeTarGz(t, map[string]string{"main.tf": body}))
	dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "module")

	_, err := getter.GetAny(t.Context(), logger.CreateLogger(), v, dst, "http://getter.invalid/mod.tar.gz",
		getter.WithDecompressors(getter.LimitedDecompressors(v.FS, 1, math.MaxInt64)))
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dst, "main.tf"))
	require.NoError(t, err)
	assert.Equal(t, body, string(got))
}

func TestLimitedDecompressorsWithOverlayFS(t *testing.T) {
	t.Parallel()

	const body = "output \"a\" {}\n"

	t.Run("tar.gz directory", func(t *testing.T) {
		t.Parallel()

		v := archiveVenv(makeTarGz(t, map[string]string{"main.tf": body})).WithFS(venvtest.NewOSOverlayFS())
		dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "module")

		_, err := getter.GetAny(t.Context(), logger.CreateLogger(), v, dst, "http://getter.invalid/mod.tar.gz")
		require.NoError(t, err)

		got, err := os.ReadFile(filepath.Join(dst, "main.tf"))
		require.NoError(t, err)
		assert.Equal(t, body, string(got))
	})

	t.Run("gz file", func(t *testing.T) {
		t.Parallel()

		v := archiveVenv(gzipBytes(t, body)).WithFS(venvtest.NewOSOverlayFS())
		dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "main.tf")

		_, err := getter.GetFile(t.Context(), logger.CreateLogger(), v, dst, "http://getter.invalid/main.tf.gz")
		require.NoError(t, err)

		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		assert.Equal(t, body, string(got))
	})
}

func archiveVenv(archive []byte) *venv.Venv {
	return venvtest.NewWithOSFS().WithHTTP(vhttp.NewMemClient(
		func(_ context.Context, _ *http.Request) (*http.Response, error) {
			return vhttp.Respond(http.StatusOK, archive, nil), nil
		}))
}

func gzipBytes(t *testing.T, body string) []byte {
	t.Helper()

	var buf bytes.Buffer

	gzw := gzip.NewWriter(&buf)

	_, err := gzw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, gzw.Close())

	return buf.Bytes()
}

func headersTarGz(t *testing.T, hdrs ...*tar.Header) []byte {
	t.Helper()

	var buf bytes.Buffer

	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	for _, hdr := range hdrs {
		require.NoError(t, tw.WriteHeader(hdr))

		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		_, err := tw.Write(bytes.Repeat([]byte("a"), int(hdr.Size)))
		require.NoError(t, err)
	}

	require.NoError(t, tw.Close())
	require.NoError(t, gzw.Close())

	return buf.Bytes()
}

// unfinishedTarGz returns a gzip stream that stops after one complete tar entry.
func unfinishedTarGz(t *testing.T, body string) []byte {
	t.Helper()

	var buf bytes.Buffer

	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "main.tf", Mode: 0o644, Size: int64(len(body))}))

	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, tw.Flush())
	require.NoError(t, gzw.Flush())

	return buf.Bytes()
}

func overflowTarGz(t *testing.T) []byte {
	t.Helper()

	var buf bytes.Buffer

	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "a.tf", Mode: 0o644, Size: 1}))

	_, err := tw.Write([]byte("a"))
	require.NoError(t, err)

	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "b.tf", Mode: 0o644, Size: math.MaxInt64}))
	require.NoError(t, gzw.Close())

	return buf.Bytes()
}

func filesOverLimit() map[string]string {
	files := make(map[string]string, vfs.DefaultZipFilesLimit+1)
	for i := range vfs.DefaultZipFilesLimit + 1 {
		files[strconv.Itoa(i)+".tf"] = ""
	}

	return files
}

func oversizedZipBytes(t *testing.T, size uint64) []byte {
	t.Helper()

	var body bytes.Buffer

	fw, err := flate.NewWriter(&body, flate.BestSpeed)
	require.NoError(t, err)

	_, err = fw.Write([]byte("output \"big\" {}\n"))
	require.NoError(t, err)
	require.NoError(t, fw.Close())

	var buf bytes.Buffer

	zw := zip.NewWriter(&buf)

	w, err := zw.CreateRaw(&zip.FileHeader{
		Name:               "big.tf",
		Method:             zip.Deflate,
		CompressedSize64:   uint64(body.Len()),
		UncompressedSize64: size,
	})
	require.NoError(t, err)

	_, err = w.Write(body.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	return buf.Bytes()
}

func countEntries(t *testing.T, dir string) int {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}

	require.NoError(t, err)

	return len(entries)
}
