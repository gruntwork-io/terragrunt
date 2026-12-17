//go:build windows

package tf_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

// TestToSourceURLKeepsDriveOfLocalPath pins that a forward-slash drive path
// becomes a local source that still names its drive.
func TestToSourceURLKeepsDriveOfLocalPath(t *testing.T) {
	t.Parallel()

	modulePath := filepath.ToSlash(venvtest.Root("/abs/path/to/module"))

	sourceURL, err := tf.ToSourceURL(modulePath, venvtest.Root("/work"))
	require.NoError(t, err)

	assert.True(t, tf.IsLocalSource(sourceURL))
	assert.Equal(t, modulePath, sourceURL.Path)
}

func TestToSourceURLEscapesDrivePath(t *testing.T) {
	t.Parallel()

	otherDriveDir, err := filepath.Abs("D:.")
	require.NoError(t, err)

	tests := []struct {
		name      string
		source    string
		wantPath  string
		wantQuery string
	}{
		{name: "hash", source: "C:/C#/app", wantPath: "C:/C#/app"},
		{name: "percent", source: "C:/100%/app", wantPath: "C:/100%/app"},
		{name: "literal escape", source: "D:/50%41/app", wantPath: "D:/50%41/app"},
		{name: "leading hash", source: "C:#code/app", wantPath: "C:/work/#code/app"},
		{name: "numeric directory", source: "C:123/50%41", wantPath: "C:/work/123/50%41"},
		{
			name:     "relative path on another drive",
			source:   "D:mods/app#1",
			wantPath: filepath.ToSlash(filepath.Join(otherDriveDir, "mods", "app#1")),
		},
		{
			name:     "S3 hostname in a local path",
			source:   "C:/mirror.amazonaws.com/mod#1",
			wantPath: "C:/mirror.amazonaws.com/mod#1",
		},
		{
			name:     "GCS hostname in a local path",
			source:   "C:/googleapis.com/v1/bucket/obj#1",
			wantPath: "C:/googleapis.com/v1/bucket/obj#1",
		},
		{
			name:     "S3 hostname in a drive-relative path",
			source:   "C:mirror.amazonaws.com/mod#1",
			wantPath: "C:/work/mirror.amazonaws.com/mod#1",
		},
		{
			name:      "GCS hostname in a drive-relative path",
			source:    "c:storage.googleapis.com/v1/bucket/obj%41?ref=v%2F1",
			wantPath:  "C:/work/storage.googleapis.com/v1/bucket/obj%41",
			wantQuery: "ref=v%2F1",
		},
		{
			name:      "subdirectory and query",
			source:    "C:/modules//C#/50%41?ref=v%2F1",
			wantPath:  "C:/modules//C#/50%41",
			wantQuery: "ref=v%2F1",
		},
		{name: "explicit file URL", source: "file:///C:/C%23/app", wantPath: "C:/C#/app"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			u, err := tf.ToSourceURL(tc.source, "C:/work")
			require.NoError(t, err)
			require.True(t, tf.IsLocalSource(u))
			require.Equal(t, tc.wantPath, u.Path)
			require.Equal(t, tc.wantQuery, u.RawQuery)
			require.Empty(t, u.Fragment)
		})
	}
}

func TestNewSourceKeepsUNCShare(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		source string
		root   string
		subdir string
	}{
		{source: `\\server\share\a#\x`, root: "//server/share/a#/x"},
		{source: "//server/share/100%/x", root: "//server/share/100%/x"},
		{source: "//server/share/50%41//app?ref=v1", root: "//server/share/50%41", subdir: "app"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			fsys := vfs.NewMemMapFS()
			src, err := tf.NewSource(l, fsys, tc.source, "C:/cache", "C:/work", false)
			require.NoError(t, err)
			require.True(t, tf.IsLocalSource(src.CanonicalSourceURL))
			require.Equal(t, tc.root, src.CanonicalSourceURL.Path)
			require.Equal(t, filepath.Join(src.DownloadDir, tc.subdir), src.WorkingDir)

			sourceURL, err := tf.ToSourceURL(tc.source, "C:/work")
			require.NoError(t, err)

			base, subdir, err := tf.SplitSourceURL(l, fsys, sourceURL)
			require.NoError(t, err)
			require.Equal(t, tc.subdir, subdir)

			for _, raw := range []string{base.String(), src.CanonicalSourceURL.String()} {
				root, selector := getter.SourceDirSubdir(raw)
				require.Empty(t, selector)

				u, err := getter.URLParse(root)
				require.NoError(t, err)
				require.Equal(t, tc.root, u.Path)
			}
		})
	}
}
