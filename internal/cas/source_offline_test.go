package cas_test

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

// TestFetchSource_OfflineWithoutResolver checks that a source with no
// resolver is fetched online and refused offline, whether or not an online
// run stored it first.
func TestFetchSource_OfflineWithoutResolver(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		warmStore bool
	}{
		{name: "empty store"},
		{name: "store filled by an online run", warmStore: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")
			v := venvtest.NewOSWithEmptyEnv()
			l := logger.CreateLogger()
			source := redact.NewURL("smb://user:fake-password@host/share/mod")

			var fetchCalls atomic.Int32

			if tc.warmStore {
				online, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithProbeCache())
				require.NoError(t, err)

				dst := filepath.Join(t.TempDir(), "online")
				_, err = online.FetchSource(t.Context(), l, v, &cas.CloneOptions{Dir: dst}, cas.SourceRequest{
					Scheme: "smb",
					URL:    source,
					Fetch:  fakeFetcher(online, map[string]string{"main.tf": "# hello"}, &fetchCalls),
				})
				require.NoError(t, err)
				require.FileExists(t, filepath.Join(dst, "main.tf"))
			}

			fetchesBefore := fetchCalls.Load()

			offline, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(storePath), cas.WithOffline())
			require.NoError(t, err)

			dst := filepath.Join(t.TempDir(), "offline")
			_, err = offline.FetchSource(t.Context(), l, v, &cas.CloneOptions{Dir: dst}, cas.SourceRequest{
				Scheme: "smb",
				URL:    source,
				Fetch:  fakeFetcher(offline, map[string]string{"main.tf": "# hello"}, &fetchCalls),
			})

			var unrecordable *cas.OfflineUnrecordableError

			require.ErrorAs(t, err, &unrecordable)
			require.ErrorIs(t, err, cas.ErrCASOffline)
			assert.Equal(t, source, unrecordable.Source)
			assert.NotContains(t, err.Error(), "fake-password")
			assert.Equal(t, fetchesBefore, fetchCalls.Load(), "the offline run must not run the fetcher")
			assert.NoFileExists(t, filepath.Join(dst, "main.tf"))
		})
	}
}
