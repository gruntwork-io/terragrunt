package getter_test

import (
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tggetter "github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	getter "github.com/hashicorp/go-getter/v2"
)

// fileSourceURL renders a filesystem path the way Terragrunt hands a local
// source to the getter client: tf.ToSourceURL parses the detector's
// `file://<path>` output into a *url.URL and the client is given its String(),
// so any space arrives percent-encoded. Building it through url.URL keeps the
// result a valid URI on Windows too, where the path is `C:/...` rather than
// `/...` and needs a slash ahead of the drive letter (RFC 8089) or the URL
// carries the drive as its host.
func fileSourceURL(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}

	u := url.URL{Scheme: "file", Path: p}

	return u.String()
}

// TestFileCopyGetterHandlesSpacesInLocalPaths pins that a local source whose
// path contains spaces still resolves. Recovering the filesystem path from the
// URL is the getter's job, and it has to arrive at the same answer go-getter's
// own FileGetter would — from the percent-encoded form Terragrunt produces and
// from the raw form a hand-written `file://` source carries, which url.Parse
// leaves in RawPath.
func TestFileCopyGetterHandlesSpacesInLocalPaths(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	srcDir := filepath.Join(base, "my local module")

	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "main.tf"), []byte("# hi\n"), 0o644))

	testCases := []struct {
		name          string
		src           string
		dst           string
		want          string
		skipOnWindows string
		mode          getter.Mode
	}{
		{
			name: "single file",
			src:  fileSourceURL(filepath.Join(srcDir, "main.tf")),
			dst:  filepath.Join(base, "out-file", "main.tf"),
			mode: getter.ModeFile,
			want: filepath.Join(base, "out-file", "main.tf"),
		},
		{
			name: "directory",
			src:  fileSourceURL(srcDir),
			dst:  filepath.Join(base, "out-dir"),
			mode: getter.ModeDir,
			want: filepath.Join(base, "out-dir", "main.tf"),
		},
		{
			name: "mode decided by the getter",
			src:  fileSourceURL(srcDir),
			dst:  filepath.Join(base, "out-any"),
			mode: getter.ModeAny,
			want: filepath.Join(base, "out-any", "main.tf"),
		},
		{
			name:          "unencoded spaces",
			src:           tggetter.FileURL(srcDir).String(),
			dst:           filepath.Join(base, "out-raw"),
			mode:          getter.ModeAny,
			want:          filepath.Join(base, "out-raw", "main.tf"),
			skipOnWindows: "Skipping on Windows: a drive path with an unencoded space loses its drive letter",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.skipOnWindows != "" && helpers.IsWindows() {
				t.Skip(tc.skipOnWindows)
			}

			client := &getter.Client{
				Getters: []getter.Getter{tggetter.NewFileCopyGetter(vfs.NewOSFS())},
			}

			_, err := client.Get(t.Context(), &getter.Request{
				Src:     tc.src,
				Dst:     tc.dst,
				GetMode: tc.mode,
			})
			require.NoError(t, err)

			contents, err := os.ReadFile(tc.want)
			require.NoError(t, err)
			assert.Equal(t, "# hi\n", string(contents))
		})
	}
}

func TestFileCopyGetterRefusesSymlinksOutOfTheSource(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		links    map[string]string
		name     string
		subdir   string
		want     string
		include  []string
		fastCopy bool
	}{
		{
			name:  "absolute link to a file",
			links: map[string]string{"src/leak.txt": "/outside/secret.txt"},
			want:  "leak.txt",
		},
		{
			name:  "relative link to a file",
			links: map[string]string{"src/leak.txt": "../outside/secret.txt"},
			want:  "leak.txt",
		},
		{
			name:  "link to a directory",
			links: map[string]string{"src/sub/leak": "/outside"},
			want:  "sub/leak",
		},
		{
			name:  "chain through a link inside",
			links: map[string]string{"src/a": "b", "src/b": "/outside/secret.txt"},
			want:  "a",
		},
		{
			name:     "link in a directory with the manifest name",
			links:    map[string]string{"src/sub/.terragrunt-source-manifest/leak": "/outside/secret.txt"},
			want:     "sub/.terragrunt-source-manifest/leak",
			include:  []string{".*", "**/.*"},
			fastCopy: true,
		},
		{
			name: "link into a skipped directory",
			links: map[string]string{
				"src/mod":                      ".terragrunt-cache/x",
				"src/.terragrunt-cache/x/leak": "/outside/secret.txt",
			},
			want: "mod/leak",
		},
		{
			name: "link reached through a skipped link to the same directory",
			links: map[string]string{
				"src/.terragrunt-cache":            ".",
				"src/p":                            "sub/.terragrunt-cache/E",
				"src/sub/.terragrunt-cache/E/leak": "/outside/secret.txt",
			},
			want: "p/leak",
		},
		{
			name:   "subdirectory that links out of the source",
			links:  map[string]string{"src/units/lnk": "/outside"},
			subdir: "units/lnk",
			want:   "units/lnk",
		},
		{
			name:   "link out of the source in the subdirectory",
			links:  map[string]string{"src/units/app/leak.txt": "/outside/secret.txt"},
			subdir: "units/app",
			want:   "units/app/leak.txt",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fsys := vfs.NewOSFS()
			base := newSymlinkTree(t, tc.links)
			dst := filepath.Join(base, "dst")
			g := tggetter.NewFileCopyGetter(fsys).
				WithIncludeInCopy(tc.include...).
				WithFastCopy(tc.fastCopy).
				WithRefuseEscapingSymlinks(true).
				WithSymlinkCheckSubdir(tc.subdir)

			src := fileSourceURL(filepath.Join(base, "src"))
			if tc.subdir != "" {
				src += "//" + tc.subdir
			}

			err := download(t, g, src, dst, getter.ModeDir)

			var linkErr tggetter.SymlinkEscapesSourceError
			require.ErrorAs(t, err, &linkErr)
			assert.Equal(t, tc.want, linkErr.Path)
			assert.NoDirExists(t, dst)
		})
	}
}

func TestFileCopyGetterCopiesSymlinksItDoesNotRefuse(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		links   map[string]string
		name    string
		source  string
		file    string
		want    string
		subdir  string
		include []string
		refuse  bool
	}{
		{
			name:   "link inside the source",
			links:  map[string]string{"src/alias.tf": "main.tf"},
			source: "src",
			file:   "alias.tf",
			want:   "# main\n",
			refuse: true,
		},
		{
			name:   "source reached through a link",
			links:  map[string]string{"src-link": "src"},
			source: "src-link",
			file:   "main.tf",
			want:   "# main\n",
			refuse: true,
		},
		{
			name:    "link out of the source in a skipped directory",
			links:   map[string]string{"src/.terragrunt-cache/h1/h2/.terraform/providers/p": "/outside"},
			source:  "src",
			file:    "main.tf",
			want:    "# main\n",
			include: []string{".*", "**/.*"},
			refuse:  true,
		},
		{
			name:    "hidden file in a source reached through a link",
			links:   map[string]string{"src/.hidden.tf": "main.tf", "src-link": "src"},
			source:  "src-link",
			file:    ".hidden.tf",
			want:    "# main\n",
			include: []string{".*", "**/.*"},
			refuse:  true,
		},
		{
			name:    "hidden file in a subdirectory that is a link",
			links:   map[string]string{"src/v2/.hidden.tf": "../main.tf", "src/latest": "v2"},
			source:  "src",
			subdir:  "latest",
			file:    ".hidden.tf",
			want:    "# main\n",
			include: []string{".*", "**/.*"},
			refuse:  true,
		},
		{
			name: "subdirectory beside a link out of the source",
			links: map[string]string{
				"src/tools/python":       "/outside/secret.txt",
				"src/units/app/alias.tf": "../../main.tf",
			},
			source: "src",
			subdir: "units/app",
			file:   "alias.tf",
			want:   "# main\n",
			refuse: true,
		},
		{
			name: "subdirectory beside a broken link",
			links: map[string]string{
				"src/docs/broken":        "missing",
				"src/units/app/alias.tf": "../../main.tf",
			},
			source: "src",
			subdir: "units/app",
			file:   "alias.tf",
			want:   "# main\n",
			refuse: true,
		},
		{
			name:   "link out of the source without the option",
			links:  map[string]string{"src/leak.txt": "/outside/secret.txt"},
			source: "src",
			file:   "leak.txt",
			want:   "secret\n",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fsys := vfs.NewOSFS()
			base := newSymlinkTree(t, tc.links)
			dst := filepath.Join(base, "dst")
			g := tggetter.NewFileCopyGetter(fsys).
				WithIncludeInCopy(tc.include...).
				WithRefuseEscapingSymlinks(tc.refuse).
				WithSymlinkCheckSubdir(tc.subdir)

			src := fileSourceURL(filepath.Join(base, tc.source))
			if tc.subdir != "" {
				src += "//" + tc.subdir
			}

			require.NoError(t, download(t, g, src, dst, getter.ModeDir))

			assertFileContent(t, fsys, filepath.Join(dst, tc.file), tc.want)
		})
	}
}

func TestFileCopyGetterRefusesASourceTooDeepToCheck(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewOSFS()
	base := newSymlinkTree(t, nil)
	rel := strings.TrimSuffix(strings.Repeat("d/", 128), "/")
	require.NoError(t, fsys.MkdirAll(filepath.Join(base, "src", filepath.FromSlash(rel)), 0o755))

	dst := filepath.Join(base, "dst")
	g := tggetter.NewFileCopyGetter(fsys).WithRefuseEscapingSymlinks(true)

	err := download(t, g, fileSourceURL(filepath.Join(base, "src")), dst, getter.ModeDir)

	var depthErr tggetter.SourceTooDeepError
	require.ErrorAs(t, err, &depthErr)
	assert.Equal(t, rel, depthErr.Path)
	assert.NoDirExists(t, dst)
}

func TestFileCopyGetterRefusesASourceWithTooManyEntriesToCheck(t *testing.T) {
	t.Parallel()

	const (
		links = 300
		files = 200
	)

	fsys := vfs.NewOSFS()
	base := newSymlinkTree(t, nil)
	src := filepath.Join(base, "src")
	require.NoError(t, fsys.MkdirAll(filepath.Join(src, "files"), 0o755))

	for i := range files {
		require.NoError(t, vfs.WriteFile(fsys, filepath.Join(src, "files", strconv.Itoa(i)), nil, 0o644))
	}

	for i := range links {
		require.NoError(t, vfs.Symlink(fsys, "files", filepath.Join(src, "link"+strconv.Itoa(i))))
	}

	dst := filepath.Join(base, "dst")
	g := tggetter.NewFileCopyGetter(fsys).WithRefuseEscapingSymlinks(true)

	err := download(t, g, fileSourceURL(src), dst, getter.ModeDir)

	var sizeErr tggetter.SourceTooLargeError
	require.ErrorAs(t, err, &sizeErr)
	assert.NoDirExists(t, dst)
}

func TestFileCopyGetterCountsDirectoriesTheCopyRepeats(t *testing.T) {
	t.Parallel()

	const (
		levels = 10
		files  = 100
	)

	fsys := vfs.NewOSFS()
	base := newSymlinkTree(t, nil)
	src := filepath.Join(base, "src")
	dirs := make([]string, 0, levels+1)
	dirs = append(dirs, src)

	for i := range levels {
		dirs = append(dirs, filepath.Join(dirs[i], "d"))
	}

	bottom := dirs[levels]
	require.NoError(t, fsys.MkdirAll(bottom, 0o755))
	require.NoError(t, vfs.Symlink(fsys, bottom, filepath.Join(src, "bottom")))

	for i := range files {
		require.NoError(t, vfs.WriteFile(fsys, filepath.Join(bottom, strconv.Itoa(i)), nil, 0o644))
	}

	for i := 1; i < levels; i++ {
		require.NoError(t, vfs.Symlink(fsys, dirs[i], filepath.Join(bottom, "up"+strconv.Itoa(i))))
	}

	dst := filepath.Join(base, "dst")
	g := tggetter.NewFileCopyGetter(fsys).WithFastCopy(true).WithRefuseEscapingSymlinks(true)

	err := download(t, g, fileSourceURL(src), dst, getter.ModeDir)

	var sizeErr tggetter.SourceTooLargeError
	require.ErrorAs(t, err, &sizeErr)
	assert.NoDirExists(t, dst)
}

func TestFileCopyGetterRefusesADestinationInsideASourceReachedThroughALink(t *testing.T) {
	t.Parallel()

	fsys := vfs.NewOSFS()
	base := newSymlinkTree(t, map[string]string{"src-link": "src"})
	link := filepath.Join(base, "src-link")
	g := tggetter.NewFileCopyGetter(fsys).WithFastCopy(true).WithRefuseEscapingSymlinks(true)

	err := download(t, g, fileSourceURL(link), filepath.Join(link, "tmp", "dst"), getter.ModeDir)

	var insideErr util.CopyDestinationInsideSourceError
	require.ErrorAs(t, err, &insideErr)
	assert.NoDirExists(t, filepath.Join(base, "src", "tmp"))
}

func TestFileCopyGetterDoesNotListADirectoryOutsideTheSource(t *testing.T) {
	t.Parallel()

	base := newSymlinkTree(t, map[string]string{"src/lnk": "/outside"})
	g := tggetter.NewFileCopyGetter(vfs.NewOSFS()).
		WithRefuseEscapingSymlinks(true).
		WithSymlinkCheckSubdir("lnk/secret*")

	err := download(t, g, fileSourceURL(filepath.Join(base, "src")), filepath.Join(base, "dst"), getter.ModeDir)
	require.ErrorIs(t, err, tggetter.ErrSubdirNotResolved)
	assert.NotContains(t, err.Error(), "secret.txt")
}

func TestFileCopyGetterStopsTheReadOfAnEndlessDirectory(t *testing.T) {
	t.Parallel()

	for _, subdir := range []string{"", "a*"} {
		t.Run("subdir "+subdir, func(t *testing.T) {
			t.Parallel()

			base := newSymlinkTree(t, nil)
			src := filepath.Join(base, "src")
			g := tggetter.NewFileCopyGetter(endlessDirFS{FS: vfs.NewOSFS(), dir: src}).
				WithRefuseEscapingSymlinks(true).
				WithSymlinkCheckSubdir(subdir)

			err := download(t, g, fileSourceURL(src), filepath.Join(base, "dst"), getter.ModeDir)

			var sizeErr tggetter.SourceTooLargeError
			require.ErrorAs(t, err, &sizeErr)
		})
	}
}

func TestFileCopyGetterMatchesTheSubdirectoryInASourceWithBrackets(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		wantErr error
		name    string
		subdir  string
	}{
		{name: "name", subdir: "units/app"},
		{name: "pattern", subdir: "units/a*"},
		{name: "no match", subdir: "units/x*", wantErr: tggetter.ErrSubdirNotResolved},
		{name: "many matches", subdir: "units/*", wantErr: tggetter.ErrSubdirNotResolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fsys := vfs.NewOSFS()
			base := newSymlinkTree(t, nil)
			src := filepath.Join(base, "my[repo]")

			for _, unit := range []string{"app", "other"} {
				dir := filepath.Join(src, "units", unit)
				require.NoError(t, fsys.MkdirAll(dir, 0o755))
				require.NoError(t, vfs.WriteFile(fsys, filepath.Join(dir, "main.tf"), []byte("# "+unit+"\n"), 0o644))
			}

			dst := filepath.Join(base, "dst")
			g := tggetter.NewFileCopyGetter(fsys).WithRefuseEscapingSymlinks(true).WithSymlinkCheckSubdir(tc.subdir)

			err := download(t, g, fileSourceURL(src)+"//"+tc.subdir, dst, getter.ModeDir)
			require.ErrorIs(t, err, tc.wantErr)

			if tc.wantErr == nil {
				assertFileContent(t, fsys, filepath.Join(dst, "main.tf"), "# app\n")
			}
		})
	}
}

// newSymlinkTree writes src/main.tf, outside/secret.txt and the links; a target with a leading slash is under the tree.
func newSymlinkTree(t *testing.T, links map[string]string) string {
	t.Helper()

	fsys := vfs.NewOSFS()

	base, err := vfs.EvalSymlinks(fsys, t.TempDir())
	require.NoError(t, err)

	for path, contents := range map[string]string{"src/main.tf": "# main\n", "outside/secret.txt": "secret\n"} {
		path = filepath.Join(base, filepath.FromSlash(path))
		require.NoError(t, fsys.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, vfs.WriteFile(fsys, path, []byte(contents), 0o644))
	}

	for link := range links {
		require.NoError(t, fsys.MkdirAll(filepath.Dir(filepath.Join(base, filepath.FromSlash(link))), 0o755))
	}

	for link, target := range links {
		link = filepath.Join(base, filepath.FromSlash(link))
		target = filepath.FromSlash(target)

		if strings.HasPrefix(target, string(filepath.Separator)) {
			target = filepath.Join(base, target)
		}

		require.NoError(t, vfs.Symlink(fsys, target, link))
	}

	return base
}

// endlessDirFS has one directory with no last entry.
type endlessDirFS struct {
	vfs.FS
	dir string
}

func (f endlessDirFS) Open(name string) (vfs.File, error) {
	file, err := f.FS.Open(name)
	if err != nil || name != f.dir {
		return file, err
	}

	return endlessDir{File: file}, nil
}

type endlessDir struct {
	vfs.File
}

func (d endlessDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		return nil, errors.New("the read has no limit")
	}

	info, err := d.Stat()
	if err != nil {
		return nil, err
	}

	return slices.Repeat([]fs.DirEntry{fs.FileInfoToDirEntry(info)}, n), nil
}
