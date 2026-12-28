package gcs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend"
	gcsbackend "github.com/gruntwork-io/terragrunt/internal/remotestate/backend/gcs"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/googleapi"
)

const (
	checkedBucket       = "checked-state-bucket"
	bucketsPath         = "/storage/v1/b"
	objectsPathSuffix   = "/o"
	createBucketRequest = http.MethodPost + " " + bucketsPath
	deleteBucketRequest = http.MethodDelete + " " + bucketsPath + "/" + checkedBucket
)

var errCredentialsRefused = errors.New("credentials: status code 400: token exchange refused")

func TestBootstrapReportsFailedBucketCheck(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config backend.Config
		name   string
	}{
		{name: "bucket creation allowed"},
		{name: "bucket creation skipped", config: backend.Config{"skip_bucket_creation": true}},
		{name: "versioning check skipped", config: backend.Config{"skip_bucket_versioning": true}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeGCS{refusal: errCredentialsRefused}

			err := gcsbackend.NewBackend().Bootstrap(
				t.Context(),
				logger.CreateLogger(),
				gcsVenv(fake),
				checkedBucketConfig(tc.config),
				&backend.Options{NonInteractive: true},
			)

			assert.Empty(t, fake.changes(), "no bucket may be created or changed")
			require.ErrorIs(t, err, errCredentialsRefused)
		})
	}
}

func TestBootstrapKeepsAnExistingBucket(t *testing.T) {
	t.Parallel()

	fake := &fakeGCS{buckets: []string{checkedBucket}}

	err := gcsbackend.NewBackend().Bootstrap(
		t.Context(),
		logger.CreateLogger(),
		gcsVenv(fake),
		checkedBucketConfig(nil),
		&backend.Options{NonInteractive: true},
	)

	assert.Empty(t, fake.changes())
	require.NoError(t, err)
}

func TestNeedsBootstrapReportsFailedBucketCheck(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config backend.Config
		name   string
	}{
		{name: "bucket creation allowed"},
		{name: "bucket creation skipped", config: backend.Config{"skip_bucket_creation": true}},
		{name: "versioning check skipped", config: backend.Config{"skip_bucket_versioning": true}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := gcsbackend.NewBackend().NeedsBootstrap(
				t.Context(),
				logger.CreateLogger(),
				gcsVenv(&fakeGCS{refusal: errCredentialsRefused}),
				checkedBucketConfig(tc.config),
				&backend.Options{NonInteractive: true},
			)

			require.ErrorIs(t, err, errCredentialsRefused)
		})
	}
}

func TestNeedsBootstrapReportsAMissingBucket(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config  backend.Config
		name    string
		buckets []string
		want    bool
	}{
		{name: "bucket exists", buckets: []string{checkedBucket}},
		{name: "bucket missing", want: true},
		{name: "missing, creation skipped", config: backend.Config{"skip_bucket_creation": true}, want: true},
		{name: "missing, versioning check skipped", config: backend.Config{"skip_bucket_versioning": true}, want: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			needsBootstrap, err := gcsbackend.NewBackend().NeedsBootstrap(
				t.Context(),
				logger.CreateLogger(),
				gcsVenv(&fakeGCS{buckets: tc.buckets}),
				checkedBucketConfig(tc.config),
				&backend.Options{NonInteractive: true},
			)

			require.NoError(t, err)
			assert.Equal(t, tc.want, needsBootstrap)
		})
	}
}

func TestBootstrapSendsNoRequestWhenBothBucketChecksAreSkipped(t *testing.T) {
	t.Parallel()

	var (
		gcs  = gcsbackend.NewBackend()
		l    = logger.CreateLogger()
		fake = &fakeGCS{refusal: errCredentialsRefused}
		v    = gcsVenv(fake)
		cfg  = checkedBucketConfig(backend.Config{"skip_bucket_creation": true, "skip_bucket_versioning": true})
		opts = &backend.Options{NonInteractive: true}
	)

	needsBootstrap, err := gcs.NeedsBootstrap(t.Context(), l, v, cfg, opts)
	require.NoError(t, err)
	assert.False(t, needsBootstrap)

	require.NoError(t, gcs.Bootstrap(t.Context(), l, v, cfg, opts))

	assert.Zero(t, fake.requestCount())
}

func TestDeleteReportsFailedBucketCheck(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		deleteState func(
			*gcsbackend.Backend, context.Context, log.Logger, *venv.Venv, backend.Config, *backend.Options,
		) error
		name string
	}{
		{name: "state objects", deleteState: (*gcsbackend.Backend).Delete},
		{name: "whole bucket", deleteState: (*gcsbackend.Backend).DeleteBucket},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeGCS{refusal: errCredentialsRefused}

			err := tc.deleteState(
				gcsbackend.NewBackend(),
				t.Context(),
				logger.CreateLogger(),
				gcsVenv(fake),
				checkedBucketConfig(nil),
				&backend.Options{NonInteractive: true},
			)

			assert.Empty(t, fake.changes(), "no bucket or object may be deleted")
			require.ErrorIs(t, err, errCredentialsRefused)
		})
	}
}

func TestDeleteLeavesAMissingBucketAlone(t *testing.T) {
	t.Parallel()

	var (
		gcs  = gcsbackend.NewBackend()
		l    = logger.CreateLogger()
		fake = &fakeGCS{}
		v    = gcsVenv(fake)
		cfg  = checkedBucketConfig(nil)
		opts = &backend.Options{NonInteractive: true}
	)

	require.NoError(t, gcs.Delete(t.Context(), l, v, cfg, opts))
	require.NoError(t, gcs.DeleteBucket(t.Context(), l, v, cfg, opts))

	assert.Empty(t, fake.changes())
}

func TestDeleteBucketDeletesAnExistingBucket(t *testing.T) {
	t.Parallel()

	fake := &fakeGCS{buckets: []string{checkedBucket}}

	err := gcsbackend.NewBackend().DeleteBucket(
		t.Context(),
		logger.CreateLogger(),
		gcsVenv(fake),
		checkedBucketConfig(nil),
		&backend.Options{NonInteractive: true},
	)

	assert.Equal(t, []string{deleteBucketRequest}, fake.changes())
	require.NoError(t, err)
}

func TestDoesGCSBucketExist(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		wantErr    error
		fake       *fakeGCS
		name       string
		wantStatus int
		wantExists bool
	}{
		{name: "bucket exists", fake: &fakeGCS{buckets: []string{checkedBucket}}, wantExists: true},
		{name: "bucket reported missing", fake: &fakeGCS{}},
		{
			name:       "object list denied",
			fake:       &fakeGCS{buckets: []string{checkedBucket}, objectListStatus: http.StatusForbidden},
			wantExists: true,
		},
		{
			name: "bucket deleted before the object list",
			fake: &fakeGCS{buckets: []string{checkedBucket}, objectListStatus: http.StatusNotFound},
		},
		{
			name:       "object list rejected",
			fake:       &fakeGCS{buckets: []string{checkedBucket}, objectListStatus: http.StatusBadRequest},
			wantStatus: http.StatusBadRequest,
		},
		{name: "credentials refused", fake: &fakeGCS{refusal: errCredentialsRefused}, wantErr: errCredentialsRefused},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, err := gcsbackend.NewClient(
				t.Context(),
				gcsVenv(tc.fake),
				&gcsbackend.ExtendedRemoteStateConfigGCS{},
				&backend.Options{},
			)
			require.NoError(t, err)

			exists, err := client.DoesGCSBucketExist(t.Context(), checkedBucket)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)

				return
			}

			if tc.wantStatus != 0 {
				requireGCSStatus(t, err, tc.wantStatus)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.wantExists, exists)
		})
	}
}

func TestMissingBucketIsReportedAsGCSBucket(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		check func(context.Context, *venv.Venv) error
		name  string
	}{
		{
			name: "bootstrap without bucket creation",
			check: func(ctx context.Context, v *venv.Venv) error {
				return gcsbackend.NewBackend().Bootstrap(
					ctx,
					logger.CreateLogger(),
					v,
					checkedBucketConfig(backend.Config{"skip_bucket_creation": true}),
					&backend.Options{NonInteractive: true},
				)
			},
		},
		{
			name: "versioning check",
			check: func(ctx context.Context, v *venv.Venv) error {
				_, err := gcsbackend.NewBackend().IsVersionControlEnabled(
					ctx,
					logger.CreateLogger(),
					v,
					checkedBucketConfig(nil),
					&backend.Options{NonInteractive: true},
				)

				return err
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.check(t.Context(), gcsVenv(&fakeGCS{}))

			var missing *backend.BucketDoesNotExistError

			require.ErrorAs(t, err, &missing)
			require.EqualError(t, err, "GCS bucket "+checkedBucket+" does not exist")
		})
	}
}

func TestBootstrapCreatesMissingBucket(t *testing.T) {
	t.Parallel()

	fake := &fakeGCS{}

	err := gcsbackend.NewBackend().Bootstrap(
		t.Context(),
		logger.CreateLogger(),
		gcsVenv(fake),
		checkedBucketConfig(nil),
		&backend.Options{NonInteractive: true},
	)

	assert.Equal(t, []string{createBucketRequest}, fake.changes())
	require.NoError(t, err)
}

func TestBootstrapReportsFailedCheckAfterCreate(t *testing.T) {
	t.Parallel()

	fake := &fakeGCS{readsDeniedAfterChange: true}

	err := gcsbackend.NewBackend().Bootstrap(
		t.Context(),
		logger.CreateLogger(),
		gcsVenv(fake),
		checkedBucketConfig(nil),
		&backend.Options{NonInteractive: true},
	)

	assert.Equal(t, []string{createBucketRequest}, fake.changes())
	requireGCSStatus(t, err, http.StatusForbidden)
}

func TestDeleteBucketReportsFailedCheckAfterDelete(t *testing.T) {
	t.Parallel()

	fake := &fakeGCS{buckets: []string{checkedBucket}, readsDeniedAfterChange: true}

	err := gcsbackend.NewBackend().DeleteBucket(
		t.Context(),
		logger.CreateLogger(),
		gcsVenv(fake),
		checkedBucketConfig(nil),
		&backend.Options{NonInteractive: true},
	)

	assert.Equal(t, []string{deleteBucketRequest}, fake.changes())
	requireGCSStatus(t, err, http.StatusForbidden)
}

func requireGCSStatus(t *testing.T, err error, status int) {
	t.Helper()

	var apiErr *googleapi.Error

	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, status, apiErr.Code)
}

// gcsVenv returns a Venv that sends every request to fake.
func gcsVenv(fake *fakeGCS) *venv.Venv {
	return venv.MemVenv().
		// The access token stops the client from a lookup of real credentials.
		WithEnv(map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": "fake-access-token"}).
		WithHTTP(vhttp.NewMemClient(fake.handle))
}

// checkedBucketConfig returns a remote_state config for checkedBucket, with the attributes in overrides added.
func checkedBucketConfig(overrides backend.Config) backend.Config {
	config := backend.Config{
		"bucket":   checkedBucket,
		"prefix":   "unit",
		"project":  "example-project",
		"location": "us",
	}

	maps.Copy(config, overrides)

	return config
}

// fakeGCS is an in-memory GCS that keeps the buckets created through it and records each request that is not a read.
type fakeGCS struct {
	refusal                error
	buckets                []string
	log                    []string
	mu                     sync.Mutex
	requests               int
	objectListStatus       int
	readsDeniedAfterChange bool
}

// changes returns the requests that were not reads, in the order they arrived, as "METHOD path".
func (fake *fakeGCS) changes() []string {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return slices.Clone(fake.log)
}

func (fake *fakeGCS) requestCount() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return fake.requests
}

func (fake *fakeGCS) handle(_ context.Context, req *http.Request) (*http.Response, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	fake.requests++

	if req.Method != http.MethodGet {
		fake.log = append(fake.log, req.Method+" "+req.URL.Path)
	}

	if fake.refusal != nil {
		return nil, fake.refusal
	}

	return fake.answer(req)
}

func (fake *fakeGCS) answer(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && req.URL.Path == bucketsPath {
		return fake.createBucket(req)
	}

	if req.Method == http.MethodDelete {
		return fake.deleteBucket(req), nil
	}

	return fake.readBucket(req), nil
}

func (fake *fakeGCS) deleteBucket(req *http.Request) *http.Response {
	bucket := strings.TrimPrefix(req.URL.Path, bucketsPath+"/")
	fake.buckets = slices.DeleteFunc(fake.buckets, func(held string) bool { return held == bucket })

	return gcsJSON(http.StatusNoContent, "")
}

func (fake *fakeGCS) createBucket(req *http.Request) (*http.Response, error) {
	var bucket struct {
		Name string `json:"name"`
	}

	if err := json.NewDecoder(req.Body).Decode(&bucket); err != nil {
		return nil, err
	}

	if slices.Contains(fake.buckets, bucket.Name) {
		return gcsError(http.StatusConflict), nil
	}

	fake.buckets = append(fake.buckets, bucket.Name)

	return gcsJSON(http.StatusOK, bucketJSON(bucket.Name)), nil
}

func (fake *fakeGCS) readBucket(req *http.Request) *http.Response {
	if fake.readsDeniedAfterChange && len(fake.log) > 0 {
		return gcsError(http.StatusForbidden)
	}

	bucketPath := strings.TrimPrefix(req.URL.Path, bucketsPath+"/")

	bucket, listsObjects := strings.CutSuffix(bucketPath, objectsPathSuffix)
	if !slices.Contains(fake.buckets, bucket) {
		return gcsError(http.StatusNotFound)
	}

	if listsObjects && fake.objectListStatus != 0 {
		return gcsError(fake.objectListStatus)
	}

	if listsObjects {
		return gcsJSON(http.StatusOK, `{"kind":"storage#objects"}`)
	}

	return gcsJSON(http.StatusOK, bucketJSON(bucket))
}

func bucketJSON(name string) string {
	return fmt.Sprintf(`{"name":%q,"versioning":{"enabled":true}}`, name)
}

func gcsError(status int) *http.Response {
	return gcsJSON(status, fmt.Sprintf(`{"error":{"code":%d,"message":%q}}`, status, http.StatusText(status)))
}

func gcsJSON(status int, body string) *http.Response {
	return vhttp.Respond(status, []byte(body), http.Header{"Content-Type": []string{"application/json"}})
}
