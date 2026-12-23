package getter

import (
	"archive/tar"
	"archive/zip"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	getter "github.com/hashicorp/go-getter/v2"

	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// tarEntryOverhead is the header and padding allowance for one tar entry in a decoded tar stream.
const tarEntryOverhead int64 = 4 << 10

// ArchiveEntriesLimitError reports an archive source with more entries than the limit.
type ArchiveEntriesLimitError struct {
	Limit int
}

func (e ArchiveEntriesLimitError) Error() string {
	return fmt.Sprintf("archive contains more than %d entries; split the module into smaller archives", e.Limit)
}

// ArchiveSizeLimitError reports an archive source that decompresses to more bytes than the limit.
type ArchiveSizeLimitError struct {
	Limit int64
}

func (e ArchiveSizeLimitError) Error() string {
	return fmt.Sprintf("archive decompresses to more than %d bytes; split the module into smaller archives", e.Limit)
}

// ArchiveStreamLimitError reports a compressed tar source whose uncompressed tar stream is larger than the limit.
type ArchiveStreamLimitError struct {
	Limit int64
}

func (e ArchiveStreamLimitError) Error() string {
	return fmt.Sprintf("uncompressed tar stream is larger than %d bytes; split the module into smaller archives", e.Limit)
}

// NewClient returns a *go-getter/v2.Client configured for Terragrunt.
//
// Prefer using this over manually constructing a *go-getter/v2.Client
// directly, as it will consistently configure the client with the
// default protocol set (s3, gcs, git, hg, smb, http(s), file) plus
// the FileCopy and tfr customizations.
//
// Every http(s) fetch goes through v's client, so no source reaches the
// network outside the venv. A caller fetching through a different client
// passes [WithHTTP].
func NewClient(l log.Logger, v *venv.Venv, opts ...Option) *getter.Client {
	v.RequireHTTP()

	b := &builder{logger: l, v: v, httpClient: v.HTTP, decompressors: defaultDecompressors(v.FS)}
	for _, opt := range opts {
		opt(b)
	}

	getters := buildGetters(b)
	for _, g := range getters {
		if cg, ok := g.(*CASGetter); ok {
			cg.decompressors = b.decompressors
		}
	}

	return &getter.Client{
		Decompressors: b.decompressors,
		Getters:       getters,
	}
}

// Download runs c.Get for req. When it fails, the error has req's source
// address redacted, both as the caller wrote it and as go-getter rewrote it.
func Download(ctx context.Context, c *Client, req *Request) (*GetResult, error) {
	src := req.Src
	req.Src = dropArchiveTrue(req.Src)

	res, err := c.Get(ctx, req)
	if err != nil {
		return nil, redactSourceError(err, src, req.Src)
	}

	return res, nil
}

// Get is a convenience wrapper for downloading directories.
func Get(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	dst, src string,
	opts ...Option,
) (*GetResult, error) {
	return Download(ctx, NewClient(l, v, opts...), &Request{
		Src:     src,
		Dst:     dst,
		GetMode: ModeDir,
	})
}

// GetAny is a convenience wrapper for downloading either files or directories
// through a Terragrunt-configured client whose getter list includes s3 and gcs.
func GetAny(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	dst, src string,
	opts ...Option,
) (*GetResult, error) {
	return Download(ctx, NewClient(l, v, opts...), &Request{
		Src:     src,
		Dst:     dst,
		GetMode: ModeAny,
	})
}

// GetFile is a convenience wrapper for downloading a single file.
func GetFile(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	dst, src string,
	opts ...Option,
) (*GetResult, error) {
	return Download(ctx, NewClient(l, v, opts...), &Request{
		Src:     src,
		Dst:     dst,
		GetMode: ModeFile,
	})
}

// LimitedDecompressors returns decompressors that reject archives over filesLimit entries or sizeLimit bytes.
func LimitedDecompressors(fsys vfs.FS, filesLimit int, sizeLimit int64) map[string]Decompressor {
	tarD := &tarDecompressor{fs: fsys, filesLimit: filesLimit, sizeLimit: sizeLimit}
	tbzD := &tarDecompressor{fs: fsys, decode: bzip2Decoder, filesLimit: filesLimit, sizeLimit: sizeLimit}
	tgzD := &tarDecompressor{fs: fsys, decode: gzipDecoder, filesLimit: filesLimit, sizeLimit: sizeLimit}
	txzD := &tarDecompressor{fs: fsys, decode: xzDecoder, filesLimit: filesLimit, sizeLimit: sizeLimit}
	tzstD := &tarDecompressor{fs: fsys, decode: zstdDecoder, filesLimit: filesLimit, sizeLimit: sizeLimit}

	return map[string]Decompressor{
		"bz2":     &fileDecompressor{fs: fsys, decode: bzip2Decoder, sizeLimit: sizeLimit},
		"gz":      &fileDecompressor{fs: fsys, decode: gzipDecoder, sizeLimit: sizeLimit},
		"xz":      &fileDecompressor{fs: fsys, decode: xzDecoder, sizeLimit: sizeLimit},
		"tar":     tarD,
		"tar.bz2": tbzD,
		"tar.gz":  tgzD,
		"tar.xz":  txzD,
		"tar.zst": tzstD,
		"tbz2":    tbzD,
		"tgz":     tgzD,
		"txz":     txzD,
		"tzst":    tzstD,
		"zip":     &zipDecompressor{fs: fsys, filesLimit: filesLimit, sizeLimit: sizeLimit},
		"zst":     &fileDecompressor{fs: fsys, decode: zstdDecoder, sizeLimit: sizeLimit},
	}
}

// decoder returns a go-getter single-file decompressor that writes at most sizeLimit bytes.
type decoder func(sizeLimit int64) getter.Decompressor

// fileDecompressor decodes a single compressed file and rejects output over sizeLimit bytes.
type fileDecompressor struct {
	fs        vfs.FS
	decode    decoder
	sizeLimit int64
}

func (d *fileDecompressor) Decompress(dst, src string, dir bool, umask os.FileMode) error {
	over, err := decodeTemp(d.fs, d.decode, src+".decoded", src, dir, d.sizeLimit, umask)
	if err != nil {
		return err
	}

	if over {
		return ArchiveSizeLimitError{Limit: d.sizeLimit}
	}

	return d.decode(d.sizeLimit).Decompress(dst, src, dir, umask)
}

// tarDecompressor checks every tar header against the limits before go-getter extracts the archive.
type tarDecompressor struct {
	fs         vfs.FS
	decode     decoder
	filesLimit int
	sizeLimit  int64
}

func (d *tarDecompressor) Decompress(dst, src string, dir bool, umask os.FileMode) error {
	plain, err := d.plainTar(src, umask)
	if err != nil {
		return err
	}

	return new(getter.TarDecompressor).Decompress(dst, plain, dir, umask)
}

// plainTar returns the path of the uncompressed tar of src after the tar passes the limits.
func (d *tarDecompressor) plainTar(src string, umask os.FileMode) (string, error) {
	if d.decode == nil {
		return src, d.check(src, nil)
	}

	plain := src + ".tar"
	budget := d.sizeLimit + min(int64(d.filesLimit), (math.MaxInt64-d.sizeLimit)/tarEntryOverhead)*tarEntryOverhead

	over, decodeErr := decodeTemp(d.fs, d.decode, plain, src, false, budget, umask)

	err := d.check(plain, decodeErr)
	if isArchiveLimitError(err) {
		return "", err
	}

	if over {
		return "", ArchiveStreamLimitError{Limit: budget}
	}

	if err != nil {
		return "", cmp.Or(decodeErr, err)
	}

	return plain, nil
}

// check applies the limits to the tar at src; a non-nil decodeErr is the read error after its last byte.
func (d *tarDecompressor) check(src string, decodeErr error) error {
	return withArchive(d.fs, src, func(f vfs.File) error {
		if decodeErr == nil {
			return checkTar(f, d.filesLimit, d.sizeLimit)
		}

		return checkTar(io.MultiReader(f, errReader{err: decodeErr}), d.filesLimit, d.sizeLimit)
	})
}

// errReader fails every read with err.
type errReader struct {
	err error
}

func (r errReader) Read(_ []byte) (int, error) {
	return 0, r.err
}

// zipDecompressor checks the zip central directory against the limits before go-getter extracts the archive.
type zipDecompressor struct {
	fs         vfs.FS
	filesLimit int
	sizeLimit  int64
}

func (d *zipDecompressor) Decompress(dst, src string, dir bool, umask os.FileMode) error {
	if err := withArchive(d.fs, src, func(f vfs.File) error {
		return checkZip(f, d.filesLimit, d.sizeLimit)
	}); err != nil {
		return err
	}

	return new(getter.ZipDecompressor).Decompress(dst, src, dir, umask)
}

// defaultDecompressors returns the decompressors bounded by the vfs zip limits.
func defaultDecompressors(fsys vfs.FS) map[string]Decompressor {
	return LimitedDecompressors(fsys, vfs.DefaultZipFilesLimit, vfs.DefaultZipFileSizeLimit)
}

// decodeTemp decodes src into tmp, a path in the go-getter temporary directory, and reports output over limit bytes.
func decodeTemp(fsys vfs.FS, decode decoder, tmp, src string, dir bool, limit int64, umask os.FileMode) (bool, error) {
	if err := decode(min(limit, math.MaxInt64-1)+1).Decompress(tmp, src, dir, umask); err != nil {
		return false, err
	}

	info, err := fsys.Stat(tmp)
	if err != nil {
		return false, err
	}

	return info.Size() > limit, nil
}

func isArchiveLimitError(err error) bool {
	return errors.As(err, new(ArchiveEntriesLimitError)) || errors.As(err, new(ArchiveSizeLimitError))
}

// dropArchiveTrue removes a true archive query value from src, so go-getter picks the format from the file extension.
func dropArchiveTrue(src string) string {
	rest, fragment, hasFragment := strings.Cut(src, "#")

	base, query, ok := strings.Cut(rest, "?")
	if !ok {
		return src
	}

	pairs := strings.Split(query, "&")

	kept := slices.DeleteFunc(slices.Clone(pairs), isArchiveTrue)
	if len(kept) == len(pairs) {
		return src
	}

	out := base
	if len(kept) > 0 {
		out += "?" + strings.Join(kept, "&")
	}

	if hasFragment {
		out += "#" + fragment
	}

	return out
}

func isArchiveTrue(pair string) bool {
	rawKey, value, _ := strings.Cut(pair, "=")

	key, err := url.QueryUnescape(rawKey)
	if err != nil || key != archiveQueryKey {
		return false
	}

	unescaped, err := url.QueryUnescape(value)
	if err != nil {
		return false
	}

	enabled, err := strconv.ParseBool(unescaped)

	return err == nil && enabled
}

func withArchive(fsys vfs.FS, src string, check func(f vfs.File) error) error {
	f, err := fsys.Open(src)
	if err != nil {
		return err
	}

	return errors.Join(check(f), f.Close())
}

func checkTar(r io.Reader, filesLimit int, sizeLimit int64) error {
	tr := tar.NewReader(r)

	var (
		files int
		size  int64
	)

	for files <= filesLimit {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}

		files++

		n := tarDataSize(hdr)
		if n > sizeLimit-size {
			return ArchiveSizeLimitError{Limit: sizeLimit}
		}

		size += n
	}

	return ArchiveEntriesLimitError{Limit: filesLimit}
}

// tarDataSize returns the bytes the tar reader yields for hdr, zero for the header-only types.
func tarDataSize(hdr *tar.Header) int64 {
	switch hdr.Typeflag {
	case tar.TypeLink, tar.TypeSymlink, tar.TypeChar, tar.TypeBlock, tar.TypeDir, tar.TypeFifo:
		return 0
	}

	return hdr.Size
}

func checkZip(f vfs.File, filesLimit int, sizeLimit int64) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}

	zr, err := zip.NewReader(f, info.Size())
	if err != nil {
		return err
	}

	if len(zr.File) > filesLimit {
		return ArchiveEntriesLimitError{Limit: filesLimit}
	}

	var size uint64

	for _, zf := range zr.File {
		if zf.UncompressedSize64 > uint64(sizeLimit)-size {
			return ArchiveSizeLimitError{Limit: sizeLimit}
		}

		size += zf.UncompressedSize64
	}

	return nil
}

func bzip2Decoder(sizeLimit int64) getter.Decompressor {
	return &getter.Bzip2Decompressor{FileSizeLimit: sizeLimit}
}

func gzipDecoder(sizeLimit int64) getter.Decompressor {
	return &getter.GzipDecompressor{FileSizeLimit: sizeLimit}
}

func xzDecoder(sizeLimit int64) getter.Decompressor {
	return &getter.XzDecompressor{FileSizeLimit: sizeLimit}
}

func zstdDecoder(sizeLimit int64) getter.Decompressor {
	return &getter.ZstdDecompressor{FileSizeLimit: sizeLimit}
}
