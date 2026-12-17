//go:build windows

package tf_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/tf"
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

	tests := []struct {
		name      string
		source    string
		wantPath  string
		wantQuery string
	}{
		{name: "hash", source: "C:/C#/app", wantPath: "C:/C#/app"},
		{name: "percent", source: "C:/100%/app", wantPath: "C:/100%/app"},
		{name: "literal escape", source: "D:/50%41/app", wantPath: "D:/50%41/app"},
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

			u, err := tf.ToSourceURL(tc.source, venvtest.Root("/work"))
			require.NoError(t, err)
			require.True(t, tf.IsLocalSource(u))
			require.Equal(t, tc.wantPath, u.Path)
			require.Equal(t, tc.wantQuery, u.RawQuery)
			require.Empty(t, u.Fragment)
		})
	}
}
