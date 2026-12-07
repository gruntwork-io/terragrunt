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

// TestBootstrapReportsFailedBucketCheck checks that bootstrap returns the error from a bucket check it could not
// complete, and sends no request that creates or changes a bucket.
func TestBootstrapReportsFailedBucketCheck(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config backend.Config
		name   string
	}{
		{name: "bucket creation allowed"},
		{name: "bucket creation skipped", config: backend.Config{"skip_bucket_creation": true}},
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

// TestNeedsBootstrapReportsFailedBucketCheck checks that a bucket check that could not be completed is an error, and
// not a report that the bucket needs bootstrapping.
func TestNeedsBootstrapReportsFailedBucketCheck(t *testing.T) {
	t.Parallel()

	_, err := gcsbackend.NewBackend().NeedsBootstrap(
		t.Context(),
		logger.CreateLogger(),
		gcsVenv(&fakeGCS{refusal: errCredentialsRefused}),
		checkedBucketConfig(nil),
		&backend.Options{NonInteractive: true},
	)

	require.ErrorIs(t, err, errCredentialsRefused)
}

// TestDeleteReportsFailedBucketCheck checks that deleting the state objects or the whole bucket returns the error from
// a bucket check it could not complete.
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

			err := tc.deleteState(
				gcsbackend.NewBackend(),
				t.Context(),
				logger.CreateLogger(),
				gcsVenv(&fakeGCS{refusal: errCredentialsRefused}),
				checkedBucketConfig(nil),
				&backend.Options{NonInteractive: true},
			)

			require.ErrorIs(t, err, errCredentialsRefused)
		})
	}
}

// TestDoesGCSBucketExist checks that a bucket counts as missing only when GCS reports it as missing.
func TestDoesGCSBucketExist(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		fake       *fakeGCS
		name       string
		wantExists bool
		wantErr    bool
	}{
		{name: "bucket exists", fake: &fakeGCS{buckets: []string{checkedBucket}}, wantExists: true},
		{name: "bucket reported missing", fake: &fakeGCS{}},
		{name: "credentials refused", fake: &fakeGCS{refusal: errCredentialsRefused}, wantErr: true},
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

			assert.Equal(t, tc.wantExists, exists)
			assert.Equal(t, tc.wantErr, err != nil, "error: %v", err)
		})
	}
}

// TestBootstrapCreatesMissingBucket checks that a bucket GCS reports as missing is created with a single request.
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

// TestBootstrapReportsFailedCheckAfterCreate checks that bootstrap returns the error from a bucket check that fails
// after the bucket was created, and does not send the create request again.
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
	requireForbidden(t, err)
}

// TestDeleteBucketReportsFailedCheckAfterDelete checks that deleting the bucket returns the error from a bucket check
// that fails after the bucket was deleted, and does not send the delete request again.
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
	requireForbidden(t, err)
}

func requireForbidden(t *testing.T, err error) {
	t.Helper()

	var denied *googleapi.Error

	require.ErrorAs(t, err, &denied)
	assert.Equal(t, http.StatusForbidden, denied.Code)
}

// gcsVenv returns a Venv that sends every request to fake. The access token keeps the client from looking up real
// credentials.
func gcsVenv(fake *fakeGCS) *venv.Venv {
	return venv.MemVenv().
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
	// refusal, when set, fails every request before GCS answers it, as rejected credentials do.
	refusal error
	buckets []string
	log     []string
	mu      sync.Mutex
	// readsDeniedAfterChange makes GCS answer 403 to every read once a request has created or deleted a bucket.
	readsDeniedAfterChange bool
}

// changes returns the requests that were not reads, in the order they arrived, as "METHOD path".
func (fake *fakeGCS) changes() []string {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return slices.Clone(fake.log)
}

func (fake *fakeGCS) handle(_ context.Context, req *http.Request) (*http.Response, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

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
