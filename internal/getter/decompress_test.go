package getter_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	gogetter "github.com/hashicorp/go-getter/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

const (
	testArchiveFilesLimit       = 3
	testArchiveSizeLimit  int64 = 4096
	archiveSourceURL            = "http://getter.invalid/mod.zip"
)

func TestNewClientRejectsArchiveOverFilesLimit(t *testing.T) {
	t.Parallel()

	v := venvtest.NewWithOSFS().WithHTTP(archiveHTTPClient(makeZip(t, emptyFiles(getter.DefaultArchiveFilesLimit+1))))
	dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "out")

	_, err := getter.Get(t.Context(), logger.CreateLogger(), v, dst, archiveSourceURL)
	require.ErrorIs(t, err, getter.ArchiveFilesLimitError{Limit: getter.DefaultArchiveFilesLimit})
	assert.NoDirExists(t, dst)
}

func TestCASRejectsArchiveOverFilesLimit(t *testing.T) {
	t.Parallel()

	httpClient := archiveHTTPClient(makeZip(t, emptyFiles(getter.DefaultArchiveFilesLimit+1)))

	testCases := []struct {
		newClient func(l log.Logger, c *cas.CAS, v *venv.Venv) *getter.Client
		name      string
	}{
		{
			name: "client with cas",
			newClient: func(l log.Logger, c *cas.CAS, v *venv.Venv) *getter.Client {
				return getter.NewClient(l, v, getter.WithCAS(c, &cas.CloneOptions{}), getter.WithHTTP(httpClient))
			},
		},
		{
			name: "cas getter with default dispatch",
			newClient: func(l log.Logger, c *cas.CAS, v *venv.Venv) *getter.Client {
				g := getter.NewCASGetter(l, c, v, &cas.CloneOptions{},
					getter.WithDefaultGenericDispatch(getter.WithHTTPClient(httpClient)))

				return &getter.Client{Getters: []getter.Getter{g}}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
			require.NoError(t, err)

			client := tc.newClient(logger.CreateLogger(), c, venvtest.NewOSWithEmptyEnv())

			_, err = getter.Download(t.Context(), client, &getter.Request{
				Src:     archiveSourceURL,
				Dst:     filepath.Join(helpers.TmpDirWOSymlinks(t), "out"),
				GetMode: getter.ModeAny,
			})
			require.ErrorIs(t, err, getter.ArchiveFilesLimitError{Limit: getter.DefaultArchiveFilesLimit})
		})
	}
}

func TestLimitedDecompressorsCoverDefaultFormats(t *testing.T) {
	t.Parallel()

	limited := testDecompressors()

	assert.Len(t, limited, len(gogetter.Decompressors))

	for ext := range gogetter.Decompressors {
		assert.Contains(t, limited, ext)
	}
}

func TestLimitedDecompressorsArchives(t *testing.T) {
	t.Parallel()

	small := map[string]string{"main.tf": "# fixture\n", "sub/vars.tf": "variable \"x\" {}\n"}
	atLimit := map[string]string{"main.tf": strings.Repeat("x", int(testArchiveSizeLimit))}
	tooMany := emptyFiles(testArchiveFilesLimit + 1)
	deep := map[string]string{"a/b/c/main.tf": ""}
	over := map[string]string{"main.tf": strings.Repeat("x", int(testArchiveSizeLimit)+1)}
	filesErr := getter.ArchiveFilesLimitError{Limit: testArchiveFilesLimit}
	sizeErr := getter.ArchiveSizeLimitError{Limit: testArchiveSizeLimit}

	testCases := []struct {
		wantErr error
		want    map[string]string
		name    string
		ext     string
		archive []byte
	}{
		{name: "zip within the limits", ext: "zip", archive: makeZip(t, small), want: small},
		{name: "zip over the files limit", ext: "zip", archive: makeZip(t, tooMany), wantErr: filesErr},
		{name: "zip parent directories over the files limit", ext: "zip", archive: makeZip(t, deep), wantErr: filesErr},
		{name: "zip over the size limit", ext: "zip", archive: makeZip(t, over), wantErr: sizeErr},
		{name: "zip size above the int64 range", ext: "zip", archive: makeZipWithSize(t, math.MaxUint64), wantErr: sizeErr},
		{name: "tar within the limits", ext: "tar", archive: makeTar(t, small), want: small},
		{name: "tar over the files limit", ext: "tar", archive: makeTar(t, tooMany), wantErr: filesErr},
		{name: "tar over the size limit", ext: "tar", archive: makeTar(t, over), wantErr: sizeErr},
		{
			name: "tar size sum above the int64 range",
			ext:  "tar",
			archive: makeTarHeaders(t,
				&tar.Header{Name: "a", Mode: 0o644, Size: 1},
				&tar.Header{Name: "b", Mode: 0o644, Size: math.MaxInt64},
			),
			wantErr: sizeErr,
		},
		{
			name: "tar link with a negative size",
			ext:  "tar",
			archive: makeTarHeaders(t,
				&tar.Header{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "a", Size: -1 << 40, Format: tar.FormatGNU},
				&tar.Header{Name: "a", Mode: 0o644, Size: testArchiveSizeLimit + 1},
			),
			wantErr: sizeErr,
		},
		{
			name: "tar with a global header and files at the files limit",
			ext:  "tar",
			archive: makeTarHeaders(t,
				globalHeader(),
				&tar.Header{Name: "a", Mode: 0o644, Size: 1},
				&tar.Header{Name: "b", Mode: 0o644, Size: 1},
				&tar.Header{Name: "c", Mode: 0o644, Size: 1},
			),
			want: map[string]string{"a": "x", "b": "x", "c": "x"},
		},
		{
			name:    "tar with global headers only",
			ext:     "tar",
			archive: makeTarHeaders(t, slices.Repeat([]*tar.Header{globalHeader()}, 2*(testArchiveFilesLimit+1))...),
			wantErr: filesErr,
		},
		{name: "tar.gz within the limits", ext: "tar.gz", archive: makeTarGz(t, small), want: small},
		{name: "tar.gz at the size limit", ext: "tar.gz", archive: makeTarGz(t, atLimit), want: atLimit},
		{name: "tar.gz over the files limit", ext: "tar.gz", archive: makeTarGz(t, tooMany), wantErr: filesErr},
		{
			name:    "tar.gz parent directories over the files limit",
			ext:     "tar.gz",
			archive: makeTarGz(t, deep),
			wantErr: filesErr,
		},
		{
			name: "tar with directory entries at the files limit",
			ext:  "tar",
			archive: makeTarHeaders(t,
				&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
				&tar.Header{Name: "./sub/a", Mode: 0o644, Size: 1},
				&tar.Header{Name: "./sub/", Typeflag: tar.TypeDir, Mode: 0o755},
				&tar.Header{Name: "./sub/b", Mode: 0o644, Size: 1},
			),
			want: map[string]string{"sub/a": "x", "sub/b": "x"},
		},
		{name: "tar.gz over the size limit", ext: "tar.gz", archive: makeTarGz(t, over), wantErr: sizeErr},
		{
			name:    "tar.gz stream over the decoded tar limit",
			ext:     "tar.gz",
			archive: gzipBytes(t, append(makeTar(t, small), make([]byte, 1<<20)...)),
			wantErr: sizeErr,
		},
		{
			name:    "tar.gz with zero padding",
			ext:     "tar.gz",
			archive: append(makeTarGz(t, small), make([]byte, 512)...),
			want:    small,
		},
		{
			name:    "tar.gz with trailing bytes",
			ext:     "tar.gz",
			archive: append(makeTarGz(t, small), "trailing"...),
			want:    small,
		},
		{
			name:    "tar.gz without the gzip trailer",
			ext:     "tar.gz",
			archive: withoutGzipTrailer(makeTarGz(t, small)),
			want:    small,
		},
		{
			name:    "tar.gz with zero padding over the files limit",
			ext:     "tar.gz",
			archive: append(makeTarGz(t, tooMany), make([]byte, 512)...),
			wantErr: filesErr,
		},
		{
			name:    "tar.gz cut at an entry boundary",
			ext:     "tar.gz",
			archive: withoutGzipTrailer(gzipBytes(t, makeTarHeaders(t, &tar.Header{Name: "a", Mode: 0o644}))),
			wantErr: io.ErrUnexpectedEOF,
		},
		{name: "tar.gz with an empty tar", ext: "tar.gz", archive: makeTarGz(t, nil), wantErr: getter.ErrArchiveEmpty},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := helpers.TmpDirWOSymlinks(t)
			src := filepath.Join(dir, "archive")
			dst := filepath.Join(dir, "out")

			require.NoError(t, os.WriteFile(src, tc.archive, 0o600))

			d := testDecompressors()

			err := d[tc.ext].Decompress(dst, src, true, 0)

			assertOnlyEntries(t, dir, "archive", "out")

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.NoDirExists(t, dst)

				return
			}

			require.NoError(t, err)

			for name, body := range tc.want {
				got, err := os.ReadFile(filepath.Join(dst, name))
				require.NoError(t, err)
				assert.Equal(t, body, string(got))
			}
		})
	}
}

func TestLimitedDecompressorsSingleFile(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		wantErr error
		name    string
		body    string
	}{
		{name: "at the size limit", body: strings.Repeat("x", int(testArchiveSizeLimit))},
		{
			name:    "over the size limit",
			body:    strings.Repeat("x", int(testArchiveSizeLimit)+1),
			wantErr: getter.ArchiveSizeLimitError{Limit: testArchiveSizeLimit},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := helpers.TmpDirWOSymlinks(t)
			src := filepath.Join(dir, "file.gz")
			dst := filepath.Join(dir, "file")

			require.NoError(t, os.WriteFile(src, gzipBytes(t, []byte(tc.body)), 0o600))

			d := testDecompressors()

			err := d["gz"].Decompress(dst, src, false, 0)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.NoFileExists(t, dst)

				return
			}

			require.NoError(t, err)

			got, err := os.ReadFile(dst)
			require.NoError(t, err)
			assert.Equal(t, tc.body, string(got))
		})
	}
}

func TestLimitedDecompressorsSingleFileKeepsDestinationOverLimit(t *testing.T) {
	t.Parallel()

	dir := helpers.TmpDirWOSymlinks(t)
	src := filepath.Join(dir, "file.gz")
	dst := filepath.Join(dir, "file")

	require.NoError(t, os.WriteFile(src, gzipBytes(t, []byte(strings.Repeat("x", int(testArchiveSizeLimit)+1))), 0o600))
	require.NoError(t, os.WriteFile(dst, []byte("previous"), 0o600))

	err := testDecompressors()["gz"].Decompress(dst, src, false, 0)
	require.ErrorIs(t, err, getter.ArchiveSizeLimitError{Limit: testArchiveSizeLimit})

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "previous", string(got))
	assertOnlyEntries(t, dir, "file", "file.gz")
}

func TestLimitedDecompressorsCompressedTarKeepsSiblingFile(t *testing.T) {
	t.Parallel()

	dir := helpers.TmpDirWOSymlinks(t)
	src := filepath.Join(dir, "archive")
	sibling := src + ".tar"

	require.NoError(t, os.WriteFile(src, makeTarGz(t, map[string]string{"main.tf": "# fixture\n"}), 0o600))
	require.NoError(t, os.WriteFile(sibling, []byte("sibling"), 0o600))

	require.NoError(t, testDecompressors()["tar.gz"].Decompress(filepath.Join(dir, "out"), src, true, 0))

	got, err := os.ReadFile(sibling)
	require.NoError(t, err)
	assert.Equal(t, "sibling", string(got))
}

func TestCASRejectsArchiveOverFilesLimitWithArchiveQuery(t *testing.T) {
	t.Parallel()

	httpClient := archiveHTTPClient(makeZip(t, emptyFiles(getter.DefaultArchiveFilesLimit+1)))

	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
	require.NoError(t, err)

	client := getter.NewClient(logger.CreateLogger(), venvtest.NewOSWithEmptyEnv(),
		getter.WithCAS(c, &cas.CloneOptions{}), getter.WithHTTP(httpClient))

	_, err = getter.Download(t.Context(), client, &getter.Request{
		Src:     archiveSourceURL + "?archive=true",
		Dst:     filepath.Join(helpers.TmpDirWOSymlinks(t), "out"),
		GetMode: getter.ModeAny,
	})
	require.ErrorIs(t, err, getter.ArchiveFilesLimitError{Limit: getter.DefaultArchiveFilesLimit})
}

func TestCASRejectsArchiveOverFilesLimitBehindTerraformGetRedirect(t *testing.T) {
	t.Parallel()

	zipBody := makeZip(t, emptyFiles(getter.DefaultArchiveFilesLimit+1))
	httpClient := vhttp.NewMemClient(func(_ context.Context, req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, ".zip") {
			return vhttp.Respond(http.StatusOK, zipBody, nil), nil
		}

		return vhttp.Respond(http.StatusOK, nil, http.Header{"X-Terraform-Get": {archiveSourceURL}}), nil
	})

	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
	require.NoError(t, err)

	client := getter.NewClient(logger.CreateLogger(), venvtest.NewOSWithEmptyEnv(),
		getter.WithCAS(c, &cas.CloneOptions{}), getter.WithHTTP(httpClient))

	dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "out")

	_, err = getter.Download(t.Context(), client, &getter.Request{
		Src:     "http://getter.invalid/mod/",
		Dst:     dst,
		GetMode: getter.ModeAny,
	})
	require.Error(t, err)
	assert.NoDirExists(t, dst)
}

func TestLimitedDecompressorsMaxLimits(t *testing.T) {
	t.Parallel()

	small := map[string]string{"main.tf": "# fixture\n"}

	testCases := []struct {
		name    string
		ext     string
		archive []byte
	}{
		{name: "zip", ext: "zip", archive: makeZip(t, small)},
		{name: "tar", ext: "tar", archive: makeTar(t, small)},
		{name: "tar.gz", ext: "tar.gz", archive: makeTarGz(t, small)},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := helpers.TmpDirWOSymlinks(t)
			src := filepath.Join(dir, "archive")
			dst := filepath.Join(dir, "out")

			require.NoError(t, os.WriteFile(src, tc.archive, 0o600))

			d := getter.LimitedDecompressors(logger.CreateLogger(), vfs.NewOSFS(), math.MaxInt, math.MaxInt64)
			require.NoError(t, d[tc.ext].Decompress(dst, src, true, 0))

			got, err := os.ReadFile(filepath.Join(dst, "main.tf"))
			require.NoError(t, err)
			assert.Equal(t, small["main.tf"], string(got))
		})
	}
}

func TestLimitedDecompressorsCompressedTarFromReadOnlyDirectory(t *testing.T) {
	t.Parallel()

	srcDir := filepath.Join(helpers.TmpDirWOSymlinks(t), "src")
	src := filepath.Join(srcDir, "archive")
	dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "out")

	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	require.NoError(t, os.WriteFile(src, makeTarGz(t, map[string]string{"main.tf": "# fixture\n"}), 0o600))
	require.NoError(t, os.Chmod(srcDir, 0o500))
	t.Cleanup(func() { require.NoError(t, os.Chmod(srcDir, 0o700)) })

	require.NoError(t, testDecompressors()["tar.gz"].Decompress(dst, src, true, 0))
	assert.FileExists(t, filepath.Join(dst, "main.tf"))
	assertOnlyEntries(t, srcDir, "archive")
}

func TestLimitedDecompressorsCompressedTarDecodesPrivateFile(t *testing.T) {
	t.Parallel()

	if helpers.IsWindows() {
		t.Skip("Skipping on Windows: the filesystem does not carry POSIX mode bits")
	}

	dir := helpers.TmpDirWOSymlinks(t)
	src := filepath.Join(dir, "archive")

	require.NoError(t, os.WriteFile(src, makeTarGz(t, map[string]string{"main.tf": "# fixture\n"}), 0o600))

	fsys := &openModeFS{FS: vfs.NewOSFS()}
	d := getter.LimitedDecompressors(logger.CreateLogger(), fsys, testArchiveFilesLimit, testArchiveSizeLimit)
	require.NoError(t, d["tar.gz"].Decompress(filepath.Join(dir, "out"), src, true, 0))

	require.NotEmpty(t, fsys.modes)

	for _, mode := range fsys.modes {
		assert.Equal(t, os.FileMode(0o600), mode.Perm())
	}
}

func TestLimitedDecompressorsCompressedTarWithHiddenDecodedData(t *testing.T) {
	t.Parallel()

	dir := helpers.TmpDirWOSymlinks(t)
	src := filepath.Join(dir, "archive")
	dst := filepath.Join(dir, "out")

	require.NoError(t, os.WriteFile(src, makeTarGz(t, emptyFiles(testArchiveFilesLimit+1)), 0o600))

	fsys := &hiddenDecodedFS{FS: vfs.NewOSFS()}
	d := getter.LimitedDecompressors(logger.CreateLogger(), fsys, testArchiveFilesLimit, testArchiveSizeLimit)

	require.ErrorIs(t, d["tar.gz"].Decompress(dst, src, true, 0), getter.ErrArchiveEmpty)
	assert.NoDirExists(t, dst)
}

func testDecompressors() map[string]getter.Decompressor {
	return getter.LimitedDecompressors(logger.CreateLogger(), vfs.NewOSFS(), testArchiveFilesLimit, testArchiveSizeLimit)
}

func archiveHTTPClient(body []byte) vhttp.Client {
	return vhttp.NewMemClient(func(_ context.Context, _ *http.Request) (*http.Response, error) {
		return vhttp.Respond(http.StatusOK, body, nil), nil
	})
}

func emptyFiles(n int) map[string]string {
	files := make(map[string]string, n)
	for i := range n {
		files[fmt.Sprintf("f%05d.tf", i)] = ""
	}

	return files
}

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := zip.NewWriter(&buf)

	for name, body := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		require.NoError(t, err)

		_, err = w.Write([]byte(body))
		require.NoError(t, err)
	}

	require.NoError(t, zw.Close())

	return buf.Bytes()
}

func makeZipWithSize(t *testing.T, size uint64) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := zip.NewWriter(&buf)

	w, err := zw.CreateRaw(&zip.FileHeader{
		Name:               "main.tf",
		Method:             zip.Store,
		CRC32:              crc32.ChecksumIEEE([]byte("x")),
		CompressedSize64:   1,
		UncompressedSize64: size,
	})
	require.NoError(t, err)

	_, err = w.Write([]byte("x"))
	require.NoError(t, err)

	require.NoError(t, zw.Close())

	return buf.Bytes()
}

func makeTar(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer

	tw := tar.NewWriter(&buf)

	for name, body := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}))

		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}

	require.NoError(t, tw.Close())

	return buf.Bytes()
}

func makeTarHeaders(t *testing.T, hdrs ...*tar.Header) []byte {
	t.Helper()

	var buf bytes.Buffer

	tw := tar.NewWriter(&buf)

	for _, hdr := range hdrs {
		require.NoError(t, tw.WriteHeader(hdr))

		if hdr.Size > 0 && hdr.Size < math.MaxInt64 {
			_, err := tw.Write(bytes.Repeat([]byte("x"), int(hdr.Size)))
			require.NoError(t, err)
		}
	}

	return buf.Bytes()
}

func globalHeader() *tar.Header {
	return &tar.Header{
		Name:       "pax_global_header",
		Typeflag:   tar.TypeXGlobalHeader,
		PAXRecords: map[string]string{"comment": "fixture"},
	}
}

func assertOnlyEntries(t *testing.T, dir string, allowed ...string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.NotEmpty(t, entries)

	for _, entry := range entries {
		assert.Contains(t, allowed, entry.Name())
	}
}

func gzipBytes(t *testing.T, body []byte) []byte {
	t.Helper()

	var buf bytes.Buffer

	gzw := gzip.NewWriter(&buf)

	_, err := gzw.Write(body)
	require.NoError(t, err)
	require.NoError(t, gzw.Close())

	return buf.Bytes()
}

func withoutGzipTrailer(archive []byte) []byte {
	const trailerSize = 8

	return archive[:len(archive)-trailerSize]
}

// openModeFS records the mode of every file it opens.
type openModeFS struct {
	vfs.FS
	modes []os.FileMode
}

func (fsys *openModeFS) Open(name string) (vfs.File, error) {
	info, err := fsys.FS.Stat(name)
	if err != nil {
		return nil, err
	}

	fsys.modes = append(fsys.modes, info.Mode())

	return fsys.FS.Open(name)
}

// hiddenDecodedFS opens every decoded temporary file as an empty file.
type hiddenDecodedFS struct {
	vfs.FS
}

func (fsys *hiddenDecodedFS) Open(name string) (vfs.File, error) {
	if strings.HasPrefix(filepath.Base(name), ".decoded-") {
		return vfs.NewMemMapFS().Create(name)
	}

	return fsys.FS.Open(name)
}
