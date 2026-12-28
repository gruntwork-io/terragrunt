package s3_test

import (
	"context"
	"slices"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend"
	s3backend "github.com/gruntwork-io/terragrunt/internal/remotestate/backend/s3"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeleteRemovesOnlyTheConfiguredStateKey(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		key         string
		stateKeys   []string
		wantLive    []string
		wantChanges []string
	}{
		{
			name:        "configured key has two versions",
			key:         "b/terraform.tfstate",
			stateKeys:   []string{"a/terraform.tfstate", "b/terraform.tfstate", "b/terraform.tfstate", "c/terraform.tfstate"},
			wantLive:    []string{"a/terraform.tfstate", "c/terraform.tfstate"},
			wantChanges: []string{"DeleteObject " + testBucketName},
		},
		{
			name:      "configured key is missing",
			key:       "b/terraform.tfstate",
			stateKeys: []string{"a/terraform.tfstate", "c/terraform.tfstate"},
			wantLive:  []string{"a/terraform.tfstate", "c/terraform.tfstate"},
		},
		{
			name:        "configured key ends with a slash",
			key:         "b/",
			stateKeys:   []string{"b", "b/"},
			wantLive:    []string{"b"},
			wantChanges: []string{"DeleteObject " + testBucketName},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				fake   = newFakeS3()
				config = bootstrapConfig(backend.Config{"key": tc.key})
				opts   = &backend.Options{NonInteractive: true}
			)

			require.NoError(t, bootstrap(t, fake, config, opts))

			for _, key := range tc.stateKeys {
				fake.seed(testBucketName, objectVersion{key: key})
			}

			changesBefore := fake.changes()

			err := s3backend.NewBackend().Delete(t.Context(), logger.CreateLogger(), fakeS3Venv(fake), config, opts)
			require.NoError(t, err)

			assert.Equal(t, tc.wantLive, fake.liveKeys(testBucketName))
			assert.Equal(t, append(changesBefore, tc.wantChanges...), fake.changes())
		})
	}
}

func TestDeleteBucketEmptiesEveryPageOfObjectsAndVersions(t *testing.T) {
	t.Parallel()

	var (
		fake   = newFakeS3()
		config = bootstrapConfig(nil)
		opts   = &backend.Options{NonInteractive: true}
	)

	require.NoError(t, bootstrap(t, fake, config, opts))

	changesBefore := fake.changes()

	fake.seed(
		testBucketName,
		objectVersion{key: "a/terraform.tfstate"},
		objectVersion{key: "a/terraform.tfstate"},
		objectVersion{key: "b/terraform.tfstate"},
		objectVersion{key: "c/terraform.tfstate"},
		objectVersion{key: "d/terraform.tfstate"},
		objectVersion{key: "d/terraform.tfstate"},
		objectVersion{key: "e/terraform.tfstate"},
		objectVersion{key: "f/terraform.tfstate"},
		objectVersion{key: "f/terraform.tfstate", deleteMarker: true},
	)

	err := s3backend.NewBackend().DeleteBucket(t.Context(), logger.CreateLogger(), fakeS3Venv(fake), config, opts)
	require.NoError(t, err)

	var (
		liveKeyDeletes = slices.Repeat([]string{"DeleteObject " + testBucketName}, 5)
		// The 9 seeded versions and the 5 delete markers of liveKeyDeletes.
		versionDeletes = slices.Repeat([]string{"DeleteObject " + testBucketName}, 9+5)
	)

	assert.Equal(
		t,
		slices.Concat(changesBefore, liveKeyDeletes, versionDeletes, []string{"DeleteBucket " + testBucketName}),
		fake.changes(),
	)

	var (
		next  = map[string]listMarkers{}
		pages = map[string]int{}
	)

	for i, page := range fake.listPages() {
		assert.Equal(t, next[page.operation], page.sent, "list request %d sends the next markers of its previous page", i)

		next[page.operation] = page.next
		pages[page.operation]++
	}

	assert.Equal(t, map[string]int{"ListObjectsV2": 3, "ListObjectVersions": 7}, pages)
}

func TestDeleteIsNoOpWhenBucketIsMissing(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		run  func(*s3backend.Backend, context.Context, log.Logger, *venv.Venv, backend.Config, *backend.Options) error
		name string
	}{
		{
			name: "delete",
			run:  (*s3backend.Backend).Delete,
		},
		{
			name: "delete bucket",
			run:  (*s3backend.Backend).DeleteBucket,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeS3()

			err := tc.run(
				s3backend.NewBackend(),
				t.Context(),
				logger.CreateLogger(),
				fakeS3Venv(fake),
				bootstrapConfig(nil),
				&backend.Options{NonInteractive: true},
			)
			require.NoError(t, err)

			assert.Empty(t, fake.changes())
		})
	}
}
