package getter

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"errors"

	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	getter "github.com/hashicorp/go-getter/v2"
)

// SourceManifestName is the manifest written when a local source directory is
// copied via FileCopyGetter. Tracks files that should be cleaned up by a
// later run.
const SourceManifestName = ".terragrunt-source-manifest"

// ErrSourceNotADirectory is returned by FileCopyGetter.Get when the source
// path resolves to a file rather than a directory. Exported so callers can
// match on it via errors.Is.
var ErrSourceNotADirectory = errors.New("source path must be a directory")

// ErrSourceNotAFile is returned by FileCopyGetter.GetFile when the source path
// resolves to a directory rather than a file. Exported so callers can match on
// it via errors.Is.
var ErrSourceNotAFile = errors.New("source path must be a file")

// SymlinkEscapesSourceError is returned for a source symlink that resolves outside the source.
type SymlinkEscapesSourceError struct {
	Path string
}

func (err SymlinkEscapesSourceError) Error() string {
	return err.Path + " links outside the source"
}

// SourceTooDeepError is returned for a source with directories nested deeper than the symlink check walks.
type SourceTooDeepError struct {
	Path  string
	Limit int
}

func (err SourceTooDeepError) Error() string {
	return fmt.Sprintf("%s is nested more than %d directories deep in the source", err.Path, err.Limit)
}

// SourceTooLargeError is returned for a source with more entries than the symlink check visits.
type SourceTooLargeError struct {
	Limit int
}

func (err SourceTooLargeError) Error() string {
	return fmt.Sprintf("the source has more than %d files and directories", err.Limit)
}

// dstDirPerms is the mode given to parent directories created on the way to a
// single-file destination.
const dstDirPerms = 0o700

// maxSourceDepth is the deepest directory nesting the symlink check walks in a source.
const maxSourceDepth = 128

// maxSourceEntries is the largest number of entries the symlink check visits, repeat visits through links included.
const maxSourceEntries = 50_000

// FileCopyGetter is the file-protocol Getter Terragrunt uses in place of
// go-getter's default FileGetter. The default FileGetter creates symlinks
// (faster, less disk), but symlinks misbehave on Windows and cause infinite
// loops when source dirs nest, so we copy instead.
//
// FileCopyGetter implements the v2 [getter.Getter] interface. Construct via
// newFileCopyGetter so FS is populated.
type FileCopyGetter struct {
	Logger log.Logger
	FS     vfs.FS
	// refusal is the error of the symlink check in the last Get.
	refusal                error
	SymlinkCheckSubdir     string
	IncludeInCopy          []string
	ExcludeFromCopy        []string
	FastCopy               bool
	SymlinkedGlobRoots     bool
	RefuseEscapingSymlinks bool
}

// Get copies the source directory referenced by req into req.Dst.
func (g *FileCopyGetter) Get(_ context.Context, req *getter.Request) error {
	u := req.URL()

	path := u.Path
	if u.RawPath != "" {
		path = u.RawPath
	}

	fi, err := g.FS.Stat(path)
	if err != nil {
		return fmt.Errorf("source path error: %w", err)
	}

	if !fi.IsDir() {
		return ErrSourceNotADirectory
	}

	copyOpts := []util.CopyOption{
		util.WithIncludeInCopy(g.IncludeInCopy...),
		util.WithExcludeFromCopy(g.ExcludeFromCopy...),
	}
	if g.FastCopy {
		copyOpts = append(copyOpts, util.WithFastCopy())
	}

	if g.SymlinkedGlobRoots {
		copyOpts = append(copyOpts, util.WithSymlinkedGlobRoots())
	}

	if !g.RefuseEscapingSymlinks {
		return util.CopyFolderContents(g.Logger, g.FS, path, req.Dst, SourceManifestName, copyOpts...)
	}

	dir, rel, err := refuseEscapingSymlinks(g.Logger, g.FS, path, g.SymlinkCheckSubdir, copyOpts...)
	g.refusal = err

	if err != nil {
		return err
	}

	return util.CopyFolderContents(
		g.Logger,
		g.FS,
		dir,
		filepath.Join(vfs.ResolveForCompare(g.FS, req.Dst), rel),
		SourceManifestName,
		copyOpts...,
	)
}

// GetFile copies the single file referenced by req into req.Dst. v2's
// FileGetter would do the same, but it reaches for os directly, so a
// virtual filesystem would never see the write.
func (g *FileCopyGetter) GetFile(_ context.Context, req *getter.Request) error {
	u := req.URL()

	path := u.Path
	if u.RawPath != "" {
		path = u.RawPath
	}

	fi, err := g.FS.Stat(path)
	if err != nil {
		return fmt.Errorf("source path error: %w", err)
	}

	if fi.IsDir() {
		return ErrSourceNotAFile
	}

	if err := g.FS.MkdirAll(filepath.Dir(req.Dst), dstDirPerms); err != nil {
		return err
	}

	if err := vfs.CopyFile(g.FS, path, req.Dst); err != nil {
		return fmt.Errorf("failed to copy file to %s: %w", req.Dst, err)
	}

	return nil
}

// Mode reports whether the source path is a directory or a single file. v2's
// FileGetter probes the same way, but through os rather than the filesystem
// this getter was built with.
func (g *FileCopyGetter) Mode(_ context.Context, u *url.URL) (getter.Mode, error) {
	path := u.Path
	if u.RawPath != "" {
		path = u.RawPath
	}

	fi, err := g.FS.Stat(path)
	if err != nil {
		return 0, err
	}

	if fi.IsDir() {
		return getter.ModeDir, nil
	}

	return getter.ModeFile, nil
}

// Detect delegates to v2's FileGetter so the URL canonicalization matches the
// stock implementation exactly.
func (g *FileCopyGetter) Detect(req *getter.Request) (bool, error) {
	return (&getter.FileGetter{}).Detect(req)
}

// NewFileCopyGetter returns a FileCopyGetter backed by the supplied
// filesystem. Use the With* methods to customize other behavior.
func NewFileCopyGetter(fsys vfs.FS) *FileCopyGetter {
	return &FileCopyGetter{FS: fsys}
}

// WithLogger sets the logger used by [util.CopyFolderContents] during a copy.
func (g *FileCopyGetter) WithLogger(l log.Logger) *FileCopyGetter {
	g.Logger = l
	return g
}

// WithFS sets the filesystem every read and write of the copy runs through.
func (g *FileCopyGetter) WithFS(fsys vfs.FS) *FileCopyGetter {
	g.FS = fsys
	return g
}

// WithIncludeInCopy sets the glob patterns that should be included in the
// copy even when [util.CopyFolderContents] would skip them by default
// (e.g. hidden folders).
func (g *FileCopyGetter) WithIncludeInCopy(patterns ...string) *FileCopyGetter {
	g.IncludeInCopy = patterns
	return g
}

// WithExcludeFromCopy sets the glob patterns to exclude from the copy.
func (g *FileCopyGetter) WithExcludeFromCopy(patterns ...string) *FileCopyGetter {
	g.ExcludeFromCopy = patterns
	return g
}

// WithFastCopy routes [util.CopyFolderContents] through its fast-copy path,
// driven by the `fast-copy` strict control.
func (g *FileCopyGetter) WithFastCopy(enabled bool) *FileCopyGetter {
	g.FastCopy = enabled
	return g
}

// WithSymlinkedGlobRoots makes include/exclude globs expand through symlinked
// directories, driven by the `symlinks` experiment.
func (g *FileCopyGetter) WithSymlinkedGlobRoots(enabled bool) *FileCopyGetter {
	g.SymlinkedGlobRoots = enabled
	return g
}

// WithRefuseEscapingSymlinks makes [FileCopyGetter.Get] refuse a source with a symlink that resolves outside it.
func (g *FileCopyGetter) WithRefuseEscapingSymlinks(enabled bool) *FileCopyGetter {
	g.RefuseEscapingSymlinks = enabled
	return g
}

// WithSymlinkCheckSubdir sets the `//` subdirectory of the source, the only directory the symlink check walks.
func (g *FileCopyGetter) WithSymlinkCheckSubdir(subdir string) *FileCopyGetter {
	g.SymlinkCheckSubdir = subdir
	return g
}

// refuseEscapingSymlinks returns the resolved directory it checked and its unresolved path in source.
func refuseEscapingSymlinks(
	l log.Logger,
	fsys vfs.FS,
	source, subdir string,
	opts ...util.CopyOption,
) (dir, rel string, err error) {
	root, err := vfs.EvalSymlinks(fsys, source)
	if err != nil {
		return "", "", err
	}

	dir = root

	if subdir != "" {
		rel, err = matchSubdir(fsys, source, subdir)
		if err != nil {
			return "", "", err
		}

		start := filepath.Join(source, rel)

		err = vfs.ValidateResolvedSymlinkTarget(fsys, root, start)
		if errors.Is(err, vfs.ErrSymlinkEscapes) {
			return "", "", SymlinkEscapesSourceError{Path: filepath.ToSlash(rel)}
		}

		if err != nil {
			return "", "", err
		}

		dir, err = vfs.EvalSymlinks(fsys, start)
		if err != nil {
			return "", "", err
		}
	}

	filter, err := util.NewCopyFilter(l, fsys, dir, opts...)
	if err != nil {
		return "", "", err
	}

	if err := refuseEscapingSymlinksIn(fsys, filter, root, dir, rel, []string{dir}, new(int)); err != nil {
		return "", "", err
	}

	return dir, rel, nil
}

// matchSubdir returns the one path that subdir matches in source, relative to source.
func matchSubdir(fsys vfs.FS, source, subdir string) (string, error) {
	pattern := path.Clean(strings.TrimLeft(filepath.ToSlash(subdir), "/"))

	var limitErr error

	matches, err := fs.Glob(sourceFS{fsys: fsys, limitErr: &limitErr, root: source}, pattern)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrSubdirNotResolved, err)
	}

	if limitErr != nil {
		return "", limitErr
	}

	if len(matches) != 1 {
		return "", fmt.Errorf("%w: %q matches %d paths", ErrSubdirNotResolved, subdir, len(matches))
	}

	return filepath.FromSlash(matches[0]), nil
}

// sourceFS is the [fs.ReadDirFS] view of the directory root in fsys.
type sourceFS struct {
	fsys vfs.FS
	// limitErr receives the error for a directory over the entry limit, which [fs.Glob] ignores.
	limitErr *error
	root     string
}

func (s sourceFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}

	return s.fsys.Open(filepath.Join(s.root, filepath.FromSlash(name)))
}

func (s sourceFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}

	dir := filepath.Join(s.root, filepath.FromSlash(name))
	if err := vfs.ValidateResolvedSymlinkTarget(s.fsys, s.root, dir); err != nil {
		return nil, err
	}

	entries, err := readDirAtMost(s.fsys, dir, maxSourceEntries)
	if errors.Is(err, SourceTooLargeError{Limit: maxSourceEntries}) {
		*s.limitErr = err
	}

	return entries, err
}

// readDirAtMost returns the sorted entries of dir; returns [SourceTooLargeError] when dir has more than limit.
func readDirAtMost(fsys vfs.FS, dir string, limit int) (_ []fs.DirEntry, retErr error) {
	f, err := fsys.Open(dir)
	if err != nil {
		return nil, err
	}

	defer func() {
		if err := f.Close(); err != nil && retErr == nil {
			retErr = err
		}
	}()

	reader, ok := f.(fs.ReadDirFile)
	if !ok {
		return vfs.ReadDir(fsys, dir)
	}

	var entries []fs.DirEntry

	for len(entries) <= limit {
		batch, err := reader.ReadDir(limit + 1 - len(entries))
		entries = append(entries, batch...)

		if errors.Is(err, io.EOF) || err == nil && len(batch) == 0 {
			slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })

			return entries, nil
		}

		if err != nil {
			return nil, err
		}
	}

	return nil, SourceTooLargeError{Limit: maxSourceEntries}
}

func refuseEscapingSymlinksIn(
	fsys vfs.FS,
	filter util.CopyFilter,
	root, dir, rel string,
	chain []string,
	seen *int,
) error {
	if len(chain) > maxSourceDepth {
		return SourceTooDeepError{Path: filepath.ToSlash(rel), Limit: maxSourceDepth}
	}

	entries, err := readDirAtMost(fsys, chain[len(chain)-1], maxSourceEntries-*seen)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		*seen++
		if *seen > maxSourceEntries {
			return SourceTooLargeError{Limit: maxSourceEntries}
		}

		path := filepath.Join(dir, entry.Name())
		entryRel := filepath.Join(rel, entry.Name())
		resolved := filepath.Join(chain[len(chain)-1], entry.Name())
		isDir := vfs.IsDir(fsys, resolved)
		isLink := entry.Type()&fs.ModeSymlink != 0

		if !isDir && entry.Name() == SourceManifestName || !filter(path, isDir) {
			continue
		}

		if isLink {
			err := vfs.ValidateResolvedSymlinkTarget(fsys, root, resolved)
			if errors.Is(err, vfs.ErrSymlinkEscapes) {
				return SymlinkEscapesSourceError{Path: filepath.ToSlash(entryRel)}
			}

			if err != nil {
				return err
			}
		}

		if !isDir {
			continue
		}

		if isLink {
			resolved, err = vfs.EvalSymlinks(fsys, resolved)
			if err != nil {
				return err
			}

			if slices.Contains(chain, resolved) {
				continue
			}
		}

		err = refuseEscapingSymlinksIn(fsys, filter, root, path, entryRel, append(slices.Clip(chain), resolved), seen)
		if err != nil {
			return err
		}
	}

	return nil
}
