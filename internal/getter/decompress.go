package getter

import (
	"archive/tar"
	"archive/zip"
	"errors"
	"hash/maphash"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"

	getter "github.com/hashicorp/go-getter/v2"

	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// Default bounds [NewClient] applies to every archive it extracts.
const (
	DefaultArchiveSizeLimit  int64 = 512 << 20
	DefaultArchiveFilesLimit       = 10000
)

// Bounds and modes for decoded archive data.
const (
	tarEntryOverhead   int64       = 4096
	tarTrailerOverhead int64       = 10240
	tarHeadersPerFile              = 2
	decodeDirMode      os.FileMode = 0o755
	privateUmask       os.FileMode = 0o077
)

// LimitedDecompressors returns decompressors that reject an archive over filesLimit or sizeLimit before extraction.
func LimitedDecompressors(l log.Logger, fsys vfs.FS, filesLimit int, sizeLimit int64) map[string]Decompressor {
	tarLimit := decodedTarLimit(filesLimit, sizeLimit)
	limits := archiveLimits{logger: l, fsys: fsys, filesLimit: filesLimit, sizeLimit: sizeLimit, tarLimit: tarLimit}
	plainTar := &tarDecompressor{limits: limits}

	fileDecode := decodeLimit(sizeLimit)
	bz2 := &singleFileDecompressor{limits: limits, decode: &getter.Bzip2Decompressor{FileSizeLimit: fileDecode}}
	gz := &singleFileDecompressor{limits: limits, decode: &getter.GzipDecompressor{FileSizeLimit: fileDecode}}
	xz := &singleFileDecompressor{limits: limits, decode: &getter.XzDecompressor{FileSizeLimit: fileDecode}}
	zst := &singleFileDecompressor{limits: limits, decode: &getter.ZstdDecompressor{FileSizeLimit: fileDecode}}

	tarDecode := decodeLimit(tarLimit)
	tbz2 := &compressedTarDecompressor{tar: plainTar, decode: &getter.Bzip2Decompressor{FileSizeLimit: tarDecode}}
	tgz := &compressedTarDecompressor{tar: plainTar, decode: &getter.GzipDecompressor{FileSizeLimit: tarDecode}}
	txz := &compressedTarDecompressor{tar: plainTar, decode: &getter.XzDecompressor{FileSizeLimit: tarDecode}}
	tzst := &compressedTarDecompressor{tar: plainTar, decode: &getter.ZstdDecompressor{FileSizeLimit: tarDecode}}

	return map[string]Decompressor{
		"bz2":     bz2,
		"gz":      gz,
		"xz":      xz,
		"tar":     plainTar,
		"tar.bz2": tbz2,
		"tar.gz":  tgz,
		"tar.xz":  txz,
		"tar.zst": tzst,
		"tbz2":    tbz2,
		"tgz":     tgz,
		"txz":     txz,
		"tzst":    tzst,
		"zip":     &zipDecompressor{limits: limits},
		"zst":     zst,
	}
}

type archiveLimits struct {
	logger     log.Logger
	fsys       vfs.FS
	filesLimit int
	sizeLimit  int64
	tarLimit   int64
}

type zipDecompressor struct {
	limits archiveLimits
}

func (d *zipDecompressor) Decompress(dst, src string, dir bool, umask os.FileMode) error {
	if err := d.limits.checkZip(src); err != nil {
		return err
	}

	return new(getter.ZipDecompressor).Decompress(dst, src, dir, umask)
}

type tarDecompressor struct {
	limits archiveLimits
}

func (d *tarDecompressor) Decompress(dst, src string, dir bool, umask os.FileMode) error {
	if err := d.limits.checkTar(src, nil); err != nil {
		return err
	}

	return new(getter.TarDecompressor).Decompress(dst, src, dir, umask)
}

type singleFileDecompressor struct {
	decode Decompressor
	limits archiveLimits
}

func (d *singleFileDecompressor) Decompress(dst, src string, dir bool, umask os.FileMode) error {
	if dir {
		return d.decode.Decompress(dst, src, dir, umask)
	}

	dstDir := filepath.Dir(dst)
	if err := d.limits.fsys.MkdirAll(dstDir, decodeDirMode&^umask); err != nil {
		return err
	}

	tmp, err := d.limits.createTemp(dstDir)
	if err != nil {
		return err
	}

	defer d.limits.remove(tmp)

	if err := d.decode.Decompress(tmp, src, false, umask); err != nil {
		return err
	}

	if err := d.limits.checkDecodedSize(tmp, d.limits.sizeLimit); err != nil {
		return err
	}

	return vfs.RenameOver(d.limits.fsys, tmp, dst)
}

type compressedTarDecompressor struct {
	decode Decompressor
	tar    *tarDecompressor
}

func (d *compressedTarDecompressor) Decompress(dst, src string, dir bool, umask os.FileMode) error {
	limits := d.tar.limits

	tarPath, err := limits.createTemp("")
	if err != nil {
		return err
	}

	defer limits.remove(tarPath)

	decodeErr := d.decode.Decompress(tarPath, src, false, privateUmask)

	if err := limits.checkDecodedSize(tarPath, limits.tarLimit); err != nil {
		return errors.Join(err, decodeErr)
	}

	if err := limits.checkTar(tarPath, decodeErr); err != nil {
		return err
	}

	if decodeErr != nil {
		limits.logger.Debugf("Ignoring decode error after the end of the tar in %s: %v", src, decodeErr)
	}

	return new(getter.TarDecompressor).Decompress(dst, tarPath, dir, umask)
}

func (a archiveLimits) checkZip(src string) error {
	f, err := a.fsys.Open(src)
	if err != nil {
		return err
	}

	defer a.close(f)

	info, err := f.Stat()
	if err != nil {
		return err
	}

	r, err := zip.NewReader(f, info.Size())
	if err != nil {
		return err
	}

	if len(r.File) > a.filesLimit {
		return ArchiveFilesLimitError{Limit: a.filesLimit}
	}

	var total uint64

	entries := newEntryCounter(a.filesLimit)

	for _, file := range r.File {
		if err := entries.add(file.Name, file.FileInfo().IsDir()); err != nil {
			return err
		}

		if file.UncompressedSize64 > uint64(a.sizeLimit)-total {
			return ArchiveSizeLimitError{Limit: a.sizeLimit}
		}

		total += file.UncompressedSize64
	}

	return nil
}

// checkTar applies the limits to the tar at src; returns decodeErr when the data ends before the tar does.
func (a archiveLimits) checkTar(src string, decodeErr error) error {
	f, err := a.fsys.Open(src)
	if err != nil {
		return err
	}

	defer a.close(f)

	r := tar.NewReader(f)
	if decodeErr != nil {
		r = tar.NewReader(io.MultiReader(f, errReader{err: decodeErr}))
	}

	var total int64

	entries := newEntryCounter(a.filesLimit)

	for range maxTarEntries(a.filesLimit) {
		hdr, err := r.Next()
		if errors.Is(err, io.EOF) && entries.count() == 0 {
			return ErrArchiveEmpty
		}

		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}

		isDir := hdr.FileInfo().IsDir()
		if err := entries.add(hdr.Name, isDir); err != nil {
			return err
		}

		if isDir {
			continue
		}

		size := max(hdr.Size, 0)
		if size > a.sizeLimit-total {
			return ArchiveSizeLimitError{Limit: a.sizeLimit}
		}

		total += size
	}

	return ArchiveFilesLimitError{Limit: a.filesLimit}
}

func (a archiveLimits) createTemp(dir string) (string, error) {
	f, err := vfs.CreateTemp(a.fsys, dir, ".decoded-*")
	if err != nil {
		return "", err
	}

	if err := f.Close(); err != nil {
		return "", errors.Join(err, a.fsys.Remove(f.Name()))
	}

	return f.Name(), nil
}

func (a archiveLimits) checkDecodedSize(name string, limit int64) error {
	info, err := a.fsys.Stat(name)
	if err != nil {
		return err
	}

	if info.Size() > limit {
		return ArchiveSizeLimitError{Limit: a.sizeLimit}
	}

	return nil
}

func (a archiveLimits) close(f vfs.File) {
	if err := f.Close(); err != nil {
		a.logger.Warnf("Error closing archive %s: %v", f.Name(), err)
	}
}

func (a archiveLimits) remove(name string) {
	if err := a.fsys.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		a.logger.Warnf("Error removing decoded archive %s: %v", name, err)
	}
}

// entryCounter counts the files and distinct directories that an extraction creates, parent directories included.
type entryCounter struct {
	dirs  map[uint64]struct{}
	seed  maphash.Seed
	files int
	limit int
}

func newEntryCounter(limit int) *entryCounter {
	return &entryCounter{dirs: map[uint64]struct{}{}, seed: maphash.MakeSeed(), limit: limit}
}

func (c *entryCounter) count() int {
	return c.files + len(c.dirs)
}

// add counts the entry name; returns [ArchiveFilesLimitError] when the count exceeds the limit.
func (c *entryCounter) add(name string, isDir bool) error {
	dir := path.Clean("/" + filepath.ToSlash(name))

	if !isDir {
		c.files++
		dir = path.Dir(dir)
	}

	dir = strings.TrimSuffix(dir, "/")

	for end := len(dir); end > 0 && c.count() <= c.limit; end = strings.LastIndexByte(dir[:end], '/') {
		key := maphash.String(c.seed, dir[:end])
		if _, ok := c.dirs[key]; ok {
			break
		}

		c.dirs[key] = struct{}{}
	}

	if c.count() > c.limit {
		return ArchiveFilesLimitError{Limit: c.limit}
	}

	return nil
}

// errReader fails every read with err.
type errReader struct {
	err error
}

func (r errReader) Read([]byte) (int, error) {
	return 0, r.err
}

// maxTarEntries bounds the tar headers checkTar reads, global PAX headers included.
func maxTarEntries(filesLimit int) int {
	return tarHeadersPerFile * (min(filesLimit, math.MaxInt/tarHeadersPerFile-1) + 1)
}

// decodedTarLimit bounds a decoded tar stream at sizeLimit plus the framing of maxTarEntries entries.
func decodedTarLimit(filesLimit int, sizeLimit int64) int64 {
	entries := min(int64(maxTarEntries(filesLimit)), (math.MaxInt64-tarTrailerOverhead)/tarEntryOverhead)
	overhead := entries*tarEntryOverhead + tarTrailerOverhead

	return sizeLimit + min(overhead, math.MaxInt64-sizeLimit)
}

// decodeLimit returns the go-getter FileSizeLimit that lets a decoder write one byte over limit.
func decodeLimit(limit int64) int64 {
	return min(limit, math.MaxInt64-1) + 1
}
