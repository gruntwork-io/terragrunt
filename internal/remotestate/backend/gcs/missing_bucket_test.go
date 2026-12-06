package gcs_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend"
	gcsbackend "github.com/gruntwork-io/terragrunt/internal/remotestate/backend/gcs"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const missingBucket = "missing-state-bucket"

// TestMissingBucketIsReportedAsGCS checks that a bucket GCS reports as missing is named as a GCS bucket.
func TestMissingBucketIsReportedAsGCS(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		check func(context.Context, *venv.Venv, backend.Config) error
		name  string
	}{
		{
			name: "bootstrap without bucket creation",
			check: func(ctx context.Context, v *venv.Venv, cfg backend.Config) error {
				cfg["skip_bucket_creation"] = true

				return gcsbackend.NewBackend().Bootstrap(
					ctx, logger.CreateLogger(), v, cfg, &backend.Options{NonInteractive: true},
				)
			},
		},
		{
			name: "versioning check",
			check: func(ctx context.Context, v *venv.Venv, cfg backend.Config) error {
				_, err := gcsbackend.NewBackend().IsVersionControlEnabled(
					ctx, logger.CreateLogger(), v, cfg, &backend.Options{NonInteractive: true},
				)

				return err
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Every request gets the 404 that GCS sends for a bucket that does not exist.
			v := venv.MemVenv().
				WithEnv(map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": "fake-access-token"}).
				WithHTTP(vhttp.NewMemClient(func(context.Context, *http.Request) (*http.Response, error) {
					return vhttp.Respond(
						http.StatusNotFound,
						[]byte(`{"error":{"code":404,"message":"The specified bucket does not exist."}}`),
						http.Header{"Content-Type": []string{"application/json"}},
					), nil
				}))

			err := tc.check(t.Context(), v, backend.Config{"bucket": missingBucket, "prefix": "unit"})

			var missingErr *backend.BucketDoesNotExistError
			require.ErrorAs(t, err, &missingErr)
			assert.EqualError(t, err, "GCS bucket "+missingBucket+" does not exist")
		})
	}
}
