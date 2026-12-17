package tf_test

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/strict"
	"github.com/gruntwork-io/terragrunt/internal/strict/controls"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

func TestSplitSourceUrl(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name               string
		sourceURL          string
		expectedSo         string
		expectedModulePath string
	}{
		{
			name:       "root-path-only-no-double-slash",
			sourceURL:  "/foo",
			expectedSo: "/foo",
		},
		{
			name:       "parent-path-one-child-no-double-slash",
			sourceURL:  "/foo/bar",
			expectedSo: "/foo/bar",
		},
		{
			name:       "parent-path-multiple-children-no-double-slash",
			sourceURL:  "/foo/bar/baz/blah",
			expectedSo: "/foo/bar/baz/blah",
		},
		{
			name:       "relative-path-no-children-no-double-slash",
			sourceURL:  "../foo",
			expectedSo: "../foo",
		},
		{
			name:       "relative-path-one-child-no-double-slash",
			sourceURL:  "../foo/bar",
			expectedSo: "../foo/bar",
		},
		{
			name:       "relative-path-multiple-children-no-double-slash",
			sourceURL:  "../foo/bar/baz/blah",
			expectedSo: "../foo/bar/baz/blah",
		},
		{
			name:       "root-path-only-with-double-slash",
			sourceURL:  "/foo//",
			expectedSo: "/foo",
		},
		{
			name:               "parent-path-one-child-with-double-slash",
			sourceURL:          "/foo//bar",
			expectedSo:         "/foo",
			expectedModulePath: "bar",
		},
		{
			name:               "parent-path-multiple-children-with-double-slash",
			sourceURL:          "/foo/bar//baz/blah",
			expectedSo:         "/foo/bar",
			expectedModulePath: "baz/blah",
		},
		{
			name:               "relative-path-no-children-with-double-slash",
			sourceURL:          "..//foo",
			expectedSo:         "..",
			expectedModulePath: "foo",
		},
		{
			name:               "relative-path-one-child-with-double-slash",
			sourceURL:          "../foo//bar",
			expectedSo:         "../foo",
			expectedModulePath: "bar",
		},
		{
			name:               "relative-path-multiple-children-with-double-slash",
			sourceURL:          "../foo/bar//baz/blah",
			expectedSo:         "../foo/bar",
			expectedModulePath: "baz/blah",
		},
		{
			name:       "parent-url-one-child-no-double-slash",
			sourceURL:  "ssh://git@github.com/foo/modules.git/foo",
			expectedSo: "ssh://git@github.com/foo/modules.git/foo",
		},
		{
			name:       "parent-url-multiple-children-no-double-slash",
			sourceURL:  "ssh://git@github.com/foo/modules.git/foo/bar/baz/blah",
			expectedSo: "ssh://git@github.com/foo/modules.git/foo/bar/baz/blah",
		},
		{
			name:               "parent-url-one-child-with-double-slash",
			sourceURL:          "ssh://git@github.com/foo/modules.git//foo",
			expectedSo:         "ssh://git@github.com/foo/modules.git",
			expectedModulePath: "foo",
		},
		{
			name:               "parent-url-multiple-children-with-double-slash",
			sourceURL:          "ssh://git@github.com/foo/modules.git//foo/bar/baz/blah",
			expectedSo:         "ssh://git@github.com/foo/modules.git",
			expectedModulePath: "foo/bar/baz/blah",
		},
		{
			name:               "separate-ref-with-slash",
			sourceURL:          "ssh://git@github.com/foo/modules.git//foo?ref=feature/modules",
			expectedSo:         "ssh://git@github.com/foo/modules.git?ref=feature/modules",
			expectedModulePath: "foo",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sourceURL, err := url.Parse(tc.sourceURL)
			require.NoError(t, err)

			l := logger.CreateLogger()

			actualRootRepo, actualModulePath, err := tf.SplitSourceURL(l, vfs.NewOSFS(), sourceURL)
			require.NoError(t, err)

			assert.Equal(t, tc.expectedSo, actualRootRepo.String())
			assert.Equal(t, tc.expectedModulePath, actualModulePath)
		})
	}
}

func TestToSourceUrl(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		sourceURL         string
		expectedSourceURL string
	}{
		{
			sourceURL:         "https://github.com/gruntwork-io/repo-name",
			expectedSourceURL: "git::https://github.com/gruntwork-io/repo-name.git",
		},
		{
			sourceURL:         "git::https://github.com/gruntwork-io/repo-name",
			expectedSourceURL: "git::https://github.com/gruntwork-io/repo-name",
		},
		{
			sourceURL:         "https://github.com/gruntwork-io/repo-name//modules/module-name",
			expectedSourceURL: "git::https://github.com/gruntwork-io/repo-name.git//modules/module-name",
		},
		{
			sourceURL:         "ssh://github.com/gruntwork-io/repo-name//modules/module-name",
			expectedSourceURL: "ssh://github.com/gruntwork-io/repo-name//modules/module-name",
		},
		{
			sourceURL:         "https://gitlab.com/catamphetamine/libphonenumber-js",
			expectedSourceURL: "git::https://gitlab.com/catamphetamine/libphonenumber-js.git",
		},
		{
			sourceURL:         "https://bitbucket.org/atlassian/aws-ecr-push-image",
			expectedSourceURL: "git::https://bitbucket.org/atlassian/aws-ecr-push-image.git",
		},
		{
			sourceURL:         "http://bitbucket.org/atlassian/aws-ecr-push-image",
			expectedSourceURL: "git::https://bitbucket.org/atlassian/aws-ecr-push-image.git",
		},
		{
			sourceURL:         "https://s3-eu-west-1.amazonaws.com/modules/vpc.zip",
			expectedSourceURL: "https://s3-eu-west-1.amazonaws.com/modules/vpc.zip",
		},
		// Public GCS URLs route through the http(s) getter (no GCP creds), matching
		// how public S3 URLs are handled. To force the credentialed gcs getter
		// callers must use the explicit `gcs::` forced-getter prefix.
		{
			sourceURL:         "https://www.googleapis.com/storage/v1/modules/foomodule.zip",
			expectedSourceURL: "https://www.googleapis.com/storage/v1/modules/foomodule.zip",
		},
		{
			sourceURL:         "gcs::https://www.googleapis.com/storage/v1/modules/foomodule.zip",
			expectedSourceURL: "gcs::https://www.googleapis.com/storage/v1/modules/foomodule.zip",
		},
		{
			sourceURL:         "git::https://name@dev.azure.com/name/project-name/_git/repo-name",
			expectedSourceURL: "git::https://name@dev.azure.com/name/project-name/_git/repo-name",
		},
		{
			sourceURL:         "https://repository.rnd.net/artifactory/generic-production-iac/tf-auto-azr-iam.2.6.0.zip",
			expectedSourceURL: "https://repository.rnd.net/artifactory/generic-production-iac/tf-auto-azr-iam.2.6.0.zip",
		},
	}

	for i, tc := range testCases {
		t.Run(fmt.Sprintf("testCase-%d", i), func(t *testing.T) {
			t.Parallel()

			actualSourceURL, err := tf.ToSourceURL(tc.sourceURL, os.TempDir())
			require.NoError(t, err)
			assert.Equal(t, tc.expectedSourceURL, actualSourceURL.String())
		})
	}
}

// TestRewriteLegacyGCSPublicSource pins the rewrite, the strict-control
// disable, and the no-op cases. Each row constructs its own control instance
// so the per-control sync.Once dedup starts fresh and warnings don't bleed
// between sub-tests.
func TestRewriteLegacyGCSPublicSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		source         string
		want           string
		controlEnabled bool
	}{
		{
			name:   "public storage URL is rewritten",
			source: "https://www.googleapis.com/storage/v1/modules/foo.zip",
			want:   "gcs::https://www.googleapis.com/storage/v1/modules/foo.zip",
		},
		{
			name:   "http storage URL is rewritten",
			source: "http://www.googleapis.com/storage/v1/modules/foo.zip",
			want:   "gcs::http://www.googleapis.com/storage/v1/modules/foo.zip",
		},
		{
			name:   "explicit gcs:: prefix passes through",
			source: "gcs::https://www.googleapis.com/storage/v1/modules/foo.zip",
			want:   "gcs::https://www.googleapis.com/storage/v1/modules/foo.zip",
		},
		{
			name:   "non-storage googleapis path passes through",
			source: "https://www.googleapis.com/auth/v1/token",
			want:   "https://www.googleapis.com/auth/v1/token",
		},
		{
			name:   "unrelated host passes through",
			source: "https://example.com/foo.zip",
			want:   "https://example.com/foo.zip",
		},
		{
			name:           "control enabled disables the rewrite",
			source:         "https://www.googleapis.com/storage/v1/modules/foo.zip",
			controlEnabled: true,
			want:           "https://www.googleapis.com/storage/v1/modules/foo.zip",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			ctrls := strict.Controls{
				&controls.Control{
					Name:    controls.LegacyGCSPublicPrefix,
					Warning: controls.LegacyGCSDeprecationWarning,
					Enabled: tc.controlEnabled,
				},
			}

			got := tf.RewriteLegacyGCSPublicSource(t.Context(), l, tc.source, ctrls)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestRewriteLegacyGCSPublicSourceMissingControl pins the fallback when ctrls
// has no LegacyGCSPublicPrefix entry: rewrite applied, no warning.
func TestRewriteLegacyGCSPublicSourceMissingControl(t *testing.T) {
	t.Parallel()

	got := tf.RewriteLegacyGCSPublicSource(
		t.Context(),
		logger.CreateLogger(),
		"https://www.googleapis.com/storage/v1/modules/foo.zip",
		nil,
	)
	assert.Equal(t, "gcs::https://www.googleapis.com/storage/v1/modules/foo.zip", got)
}

func TestRegressionSupportForGitRemoteCodecommit(t *testing.T) {
	t.Parallel()

	source := "git::codecommit::ap-northeast-1://my_app_modules//my-app/modules/main-module"
	sourceURL, err := tf.ToSourceURL(source, ".")
	require.NoError(t, err)
	require.Equal(t, "git::codecommit::ap-northeast-1", sourceURL.Scheme)

	l := logger.CreateLogger()

	actualRootRepo, actualModulePath, err := tf.SplitSourceURL(l, vfs.NewOSFS(), sourceURL)
	require.NoError(t, err)

	require.Equal(t, "git::codecommit::ap-northeast-1://my_app_modules", actualRootRepo.String())
	require.Equal(t, "my-app/modules/main-module", actualModulePath)
}

// TestRegressionCASRefPreservesSubdir checks that SplitSourceURL splits the
// "//" subdir out of a cas:: reference, whose subdir lives in the URL's opaque
// component rather than its path.
func TestRegressionCASRefPreservesSubdir(t *testing.T) {
	t.Parallel()

	const hash = "da39a3ee5e6b4b0d3255bfef95601890afd80709"

	sourceURL, err := tf.ToSourceURL("cas::sha1:"+hash+"//modules/vpc", ".")
	require.NoError(t, err)
	require.Equal(t, "cas::sha1", sourceURL.Scheme)

	l := logger.CreateLogger()

	actualRootRepo, actualModulePath, err := tf.SplitSourceURL(l, vfs.NewOSFS(), sourceURL)
	require.NoError(t, err)

	require.Equal(t, "cas::sha1:"+hash, actualRootRepo.String())
	require.Equal(t, "modules/vpc", actualModulePath)
}

// TestRegressionCASRefSubdirWorkingDir checks that NewSource points the working
// directory at the subdir of a cas:: reference while keeping the canonical
// source free of it, so the getter downloads the whole tree.
func TestRegressionCASRefSubdirWorkingDir(t *testing.T) {
	t.Parallel()

	const hash = "da39a3ee5e6b4b0d3255bfef95601890afd80709"

	l := logger.CreateLogger()
	downloadDir := t.TempDir()

	src, err := tf.NewSource(l, vfs.NewOSFS(), "cas::sha1:"+hash+"//modules/vpc", downloadDir, t.TempDir(), false)
	require.NoError(t, err)

	assert.Equal(t, "cas::sha1:"+hash, src.CanonicalSourceURL.String())
	assert.Equal(t, filepath.Join(src.DownloadDir, "modules", "vpc"), src.WorkingDir)
}

// TestRegressionCASRefNoSubdir checks that a cas:: reference without a "//"
// subdir yields an empty module path: SplitSourceURL preserves the whole ref as
// the root repo, and NewSource leaves the working directory at the download
// directory.
func TestRegressionCASRefNoSubdir(t *testing.T) {
	t.Parallel()

	const hash = "da39a3ee5e6b4b0d3255bfef95601890afd80709"

	sourceURL, err := tf.ToSourceURL("cas::sha1:"+hash, ".")
	require.NoError(t, err)
	require.Equal(t, "cas::sha1", sourceURL.Scheme)

	l := logger.CreateLogger()

	actualRootRepo, actualModulePath, err := tf.SplitSourceURL(l, vfs.NewOSFS(), sourceURL)
	require.NoError(t, err)

	require.Equal(t, "cas::sha1:"+hash, actualRootRepo.String())
	require.Empty(t, actualModulePath)

	downloadDir := t.TempDir()

	src, err := tf.NewSource(l, vfs.NewOSFS(), "cas::sha1:"+hash, downloadDir, t.TempDir(), false)
	require.NoError(t, err)

	assert.Equal(t, "cas::sha1:"+hash, src.CanonicalSourceURL.String())
	assert.Equal(t, src.DownloadDir, src.WorkingDir)
}

// TestEncodeSourceVersionTracksOnlyCopiedFiles pins the local-source version
// hash to the files a copy would deliver: changes to files the copy skips
// (hidden files, exclude_from_copy matches) must not flip the version, while
// changes to copied files (including include_in_copy resurrections) must.
func TestEncodeSourceVersionTracksOnlyCopiedFiles(t *testing.T) {
	t.Parallel()

	past := time.Now().Add(-24 * time.Hour)

	touch := func(name string) func(t *testing.T, sourceDir string) {
		return func(t *testing.T, sourceDir string) {
			t.Helper()

			now := time.Now()
			require.NoError(t, os.Chtimes(filepath.Join(sourceDir, name), now, now))
		}
	}

	create := func(name string) func(t *testing.T, sourceDir string) {
		return func(t *testing.T, sourceDir string) {
			t.Helper()

			path := filepath.Join(sourceDir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
			require.NoError(t, os.WriteFile(path, []byte(name), 0644))
		}
	}

	testCases := []struct {
		mutate   func(t *testing.T, sourceDir string)
		name     string
		copyOpts []util.CopyOption
		wantSame bool
	}{
		{
			name:     "hidden file creation ignored",
			mutate:   create(".this_file_does_not_matter"),
			wantSame: true,
		},
		{
			name:     "hidden file touch ignored",
			mutate:   touch(".hidden.txt"),
			wantSame: true,
		},
		{
			name:     "file in hidden dir ignored",
			mutate:   create(".cache/entry.txt"),
			wantSame: true,
		},
		{
			name:     "tracked file touch detected",
			mutate:   touch("main.tf"),
			wantSame: false,
		},
		{
			name:     "tracked file creation detected",
			mutate:   create("outputs.tf"),
			wantSame: false,
		},
		{
			name:     "exclude_from_copy touch ignored",
			copyOpts: []util.CopyOption{util.WithExcludeFromCopy("ignored.txt")},
			mutate:   touch("ignored.txt"),
			wantSame: true,
		},
		{
			name:     "include_in_copy hidden file touch detected",
			copyOpts: []util.CopyOption{util.WithIncludeInCopy(".hidden.txt")},
			mutate:   touch(".hidden.txt"),
			wantSame: false,
		},
	}

	for _, fastCopy := range []bool{false, true} {
		for _, tc := range testCases {
			name := tc.name
			if fastCopy {
				name += " with fast-copy"
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				l := logger.CreateLogger()
				sourceDir := t.TempDir()

				for _, name := range []string{"main.tf", "ignored.txt", ".hidden.txt"} {
					path := filepath.Join(sourceDir, name)
					require.NoError(t, os.WriteFile(path, []byte(name), 0644))
					require.NoError(t, os.Chtimes(path, past, past))
				}

				copyOpts := tc.copyOpts
				if fastCopy {
					copyOpts = slices.Concat(copyOpts, []util.CopyOption{util.WithFastCopy()})
				}

				src, err := tf.NewSource(l, vfs.NewOSFS(), sourceDir, t.TempDir(), sourceDir, false)
				require.NoError(t, err)

				before, err := src.EncodeSourceVersion(l, vfs.NewOSFS(), copyOpts...)
				require.NoError(t, err)

				tc.mutate(t, sourceDir)

				after, err := src.EncodeSourceVersion(l, vfs.NewOSFS(), copyOpts...)
				require.NoError(t, err)

				if tc.wantSame {
					assert.Equal(t, before, after)
					return
				}

				assert.NotEqual(t, before, after)
			})
		}
	}
}

// TestEncodeSourceVersionUsesSuppliedFilesystem pins that the version is derived from
// the filesystem the caller hands in, and that changes made there move it.
func TestEncodeSourceVersionUsesSuppliedFilesystem(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	src, fsys, sourceDir := memSource(t, l)

	before, err := src.EncodeSourceVersion(l, fsys)
	require.NoError(t, err)
	require.NotEmpty(t, before)

	require.NoError(
		t,
		vfs.WriteFile(fsys, filepath.Join(sourceDir, "extra.tf"), []byte("# extra\n"), 0644),
	)

	after, err := src.EncodeSourceVersion(l, fsys)
	require.NoError(t, err)
	assert.NotEqual(t, before, after)
}

// TestWriteVersionFileUsesSuppliedFilesystem pins that the version file is written to
// the filesystem the caller hands in.
func TestWriteVersionFileUsesSuppliedFilesystem(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()

	src, fsys, _ := memSource(t, l)

	require.NoError(t, src.WriteVersionFile(l, fsys))

	assert.NoFileExists(t, src.VersionFile)

	want, err := src.EncodeSourceVersion(l, fsys)
	require.NoError(t, err)

	got, err := vfs.ReadFile(fsys, src.VersionFile)
	require.NoError(t, err)
	// WriteVersionFile falls back to a random SHA when it cannot encode a version, so
	// only the encoded version proves the encoding walk reached the staged tree.
	assert.Equal(t, want, string(got))
}

// memSource stages a source tree that exists only in the returned filesystem, so a
// caller that reaches for the real disk instead finds nothing.
func memSource(t *testing.T, l log.Logger) (*tf.Source, vfs.FS, string) {
	t.Helper()

	fsys := vfs.NewMemMapFS()

	sourceDir := filepath.Join(t.TempDir(), "in-memory-only")
	require.NoError(t, fsys.MkdirAll(sourceDir, 0755))
	require.NoError(
		t,
		vfs.WriteFile(fsys, filepath.Join(sourceDir, "main.tf"), []byte("# main\n"), 0644),
	)
	require.NoDirExists(t, sourceDir)

	src, err := tf.NewSource(l, vfs.NewOSFS(), sourceDir, t.TempDir(), sourceDir, false)
	require.NoError(t, err)

	return src, fsys, sourceDir
}

func TestToSourceURLEscapesFilePath(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		parent    string
		source    string
		wantPath  string
		wantQuery string
	}{
		{name: "hash in the working directory", parent: "C#", source: ".", wantPath: "app"},
		{name: "percent sign in the working directory", parent: "100%", source: ".", wantPath: "app"},
		{name: "percent escape in the working directory", parent: "50%41", source: ".", wantPath: "app"},
		{name: "question mark in the working directory", parent: "q?", source: ".", wantPath: "app"},
		{name: "hash in the source", parent: "plain", source: "../C#/vpc", wantPath: "C#/vpc"},
		{
			name:     "S3 hostname in a relative path",
			parent:   "plain",
			source:   "../mirror.amazonaws.com/bucket/key#1",
			wantPath: "mirror.amazonaws.com/bucket/key#1",
		},
		{
			name:     "GCS hostname in a relative path",
			parent:   "plain",
			source:   "./googleapis.com/v1/bucket/obj%41",
			wantPath: "app/googleapis.com/v1/bucket/obj%41",
		},
		{
			name:     "cloud hostname below a module directory",
			parent:   "plain",
			source:   "vendor/mirror.amazonaws.com/mod#1",
			wantPath: "app/vendor/mirror.amazonaws.com/mod#1",
		},
		{
			name:     "hash in a directory with a GCS suffix",
			parent:   "plain",
			source:   "C#.googleapis.com/storage/v1/bucket/key",
			wantPath: "app/C#.googleapis.com/storage/v1/bucket/key",
		},
		{
			name:     "percent in a directory with an S3 suffix",
			parent:   "plain",
			source:   "100%.amazonaws.com/bucket/key",
			wantPath: "app/100%.amazonaws.com/bucket/key",
		},
		{
			name:     "invalid GCS label",
			parent:   "plain",
			source:   "foo-.googleapis.com/dir#1",
			wantPath: "app/foo-.googleapis.com/dir#1",
		},
		{
			name:     "invalid S3 label",
			parent:   "plain",
			source:   "-foo.amazonaws.com/bucket/key",
			wantPath: "app/-foo.amazonaws.com/bucket/key",
		},
		{name: "query without a path", parent: "plain", source: "?ref=v1", wantPath: "app", wantQuery: "ref=v1"},
		{name: "empty query", parent: "plain", source: "./vpc?", wantPath: "app/vpc"},
		{
			name:      "query after a plain source",
			parent:    "plain",
			source:    "../modules/vpc?archive=false",
			wantPath:  "modules/vpc",
			wantQuery: "archive=false",
		},
		{
			name:      "query after a source with a hash",
			parent:    "C#",
			source:    "../modules/vpc?archive=false",
			wantPath:  "modules/vpc",
			wantQuery: "archive=false",
		},
		{
			name:      "query after a subdir",
			parent:    "C#",
			source:    "../modules//vpc?ref=v1",
			wantPath:  "modules//vpc",
			wantQuery: "ref=v1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if runtime.GOOS == "windows" && strings.Contains(tc.parent, "?") {
				t.Skip("go-getter calls os.Lstat during URL conversion. Windows rejects ? in the directory name.")
			}

			root := venvtest.Root("/virtual/" + tc.parent)

			sourceURL, err := tf.ToSourceURL(tc.source, filepath.Join(root, "app"))
			require.NoError(t, err)

			require.True(t, tf.IsLocalSource(sourceURL))
			require.Equal(t, filepath.ToSlash(root)+"/"+tc.wantPath, sourceURL.Path)
			require.Equal(t, tc.wantQuery, sourceURL.RawQuery)
			require.Equal(t, strings.HasSuffix(tc.source, "?"), sourceURL.ForceQuery)
		})
	}
}
