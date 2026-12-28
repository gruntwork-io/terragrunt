package s3_test

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend"
	s3backend "github.com/gruntwork-io/terragrunt/internal/remotestate/backend/s3"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testLogsBucketName = "test-logs-bucket"

// TestBootstrapCreatesAndConfiguresMissingBucket checks that a missing state bucket is created and then given enforced
// TLS, public access blocking, versioning, and encryption.
func TestBootstrapCreatesAndConfiguresMissingBucket(t *testing.T) {
	t.Parallel()

	fake := newFakeS3()

	err := bootstrap(t, fake, bootstrapConfig(nil), &backend.Options{NonInteractive: true})
	require.NoError(t, err)

	assert.Equal(
		t,
		[]string{
			"CreateBucket " + testBucketName,
			"PutBucketPolicy " + testBucketName,
			"PutPublicAccessBlock " + testBucketName,
			"PutBucketVersioning " + testBucketName,
			"PutBucketEncryption " + testBucketName,
		},
		fake.changes(),
	)
}

// TestBootstrapSkipsCreateBucketParameters checks that each skip option leaves its own parameter out of the requests
// that create the state bucket and the access logging bucket, and leaves the other parameters in.
func TestBootstrapSkipsCreateBucketParameters(t *testing.T) {
	t.Parallel()

	const (
		region    = "auto"
		ownership = "BucketOwnerEnforced"
	)

	stateTags := map[string]string{"team": "state"}
	logsTags := map[string]string{"team": "logs"}
	putTagging := []string{"PutBucketTagging " + testBucketName, "PutBucketTagging " + testLogsBucketName}

	testCases := []struct {
		name        string
		skip        backend.Config
		wantTagging []string
		wantCreates []createBucketRequest
	}{
		{
			name: "no skip options",
			wantCreates: []createBucketRequest{
				{bucket: testBucketName, ownership: ownership, location: region, tags: stateTags},
				{bucket: testLogsBucketName, ownership: ownership, location: region, tags: logsTags},
			},
			wantTagging: putTagging,
		},
		{
			name: "skip_object_ownership",
			skip: backend.Config{"skip_object_ownership": true},
			wantCreates: []createBucketRequest{
				{bucket: testBucketName, location: region, tags: stateTags},
				{bucket: testLogsBucketName, location: region, tags: logsTags},
			},
			wantTagging: putTagging,
		},
		{
			name: "skip_location_constraint",
			skip: backend.Config{"skip_location_constraint": true},
			wantCreates: []createBucketRequest{
				{bucket: testBucketName, ownership: ownership, tags: stateTags},
				{bucket: testLogsBucketName, ownership: ownership, tags: logsTags},
			},
			wantTagging: putTagging,
		},
		{
			name: "skip_bucket_tagging",
			skip: backend.Config{"skip_bucket_tagging": true},
			wantCreates: []createBucketRequest{
				{bucket: testBucketName, ownership: ownership, location: region},
				{bucket: testLogsBucketName, ownership: ownership, location: region},
			},
		},
		{
			name: "all skip options",
			skip: backend.Config{
				"skip_object_ownership":    true,
				"skip_location_constraint": true,
				"skip_bucket_tagging":      true,
			},
			wantCreates: []createBucketRequest{
				{bucket: testBucketName},
				{bucket: testLogsBucketName},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeS3()

			config := bootstrapConfig(backend.Config{
				"region":                    region,
				"s3_bucket_tags":            stateTags,
				"accesslogging_bucket_name": testLogsBucketName,
				"accesslogging_bucket_tags": logsTags,
			})
			maps.Copy(config, tc.skip)

			require.NoError(t, bootstrap(t, fake, config, &backend.Options{NonInteractive: true}))

			assert.Equal(t, tc.wantCreates, fake.createRequests())

			var tagging []string

			for _, change := range fake.changes() {
				if strings.HasPrefix(change, "PutBucketTagging ") {
					tagging = append(tagging, change)
				}
			}

			assert.Equal(t, tc.wantTagging, tagging)
		})
	}
}

// TestBootstrapFailIfBucketCreationRequired checks that --backend-require-bootstrap stops bootstrap before it
// sends any request that creates or changes a bucket.
func TestBootstrapFailIfBucketCreationRequired(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config            backend.Config
		name              string
		wantRefusedBucket string
		bucketExists      bool
	}{
		{
			name:              "missing state bucket",
			config:            bootstrapConfig(nil),
			wantRefusedBucket: testBucketName,
		},
		{
			name:              "missing access logging bucket",
			config:            bootstrapConfig(backend.Config{"accesslogging_bucket_name": testLogsBucketName}),
			bucketExists:      true,
			wantRefusedBucket: testLogsBucketName,
		},
		{
			name:         "configured state bucket",
			config:       bootstrapConfig(nil),
			bucketExists: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeS3()

			if tc.bucketExists {
				require.NoError(t, bootstrap(t, fake, bootstrapConfig(nil), &backend.Options{NonInteractive: true}))
			}

			changesBefore := fake.changes()

			err := bootstrap(t, fake, tc.config, &backend.Options{
				NonInteractive:               true,
				FailIfBucketCreationRequired: true,
			})

			assert.Equal(t, changesBefore, fake.changes(), "no bucket may be created or changed")

			if tc.wantRefusedBucket == "" {
				require.NoError(t, err)
				return
			}

			var notAllowed backend.BucketCreationNotAllowed

			require.ErrorAs(t, err, &notAllowed)
			assert.Equal(t, backend.BucketCreationNotAllowed(tc.wantRefusedBucket), notAllowed)
		})
	}
}

func TestMissingBucketIsReportedAsS3Bucket(t *testing.T) {
	t.Parallel()

	_, err := s3backend.NewBackend().IsVersionControlEnabled(
		t.Context(),
		logger.CreateLogger(),
		fakeS3Venv(newFakeS3()),
		bootstrapConfig(nil),
		&backend.Options{NonInteractive: true},
	)

	var missing *backend.BucketDoesNotExistError

	require.ErrorAs(t, err, &missing)
	require.EqualError(t, err, "S3 bucket "+testBucketName+" does not exist")
}

// bootstrap runs [s3backend.Backend.Bootstrap] against fake. Each call uses a new Backend, which has no record of the
// buckets an earlier call initialized.
func bootstrap(t *testing.T, fake *fakeS3, config backend.Config, opts *backend.Options) error {
	t.Helper()

	return s3backend.NewBackend().Bootstrap(t.Context(), logger.CreateLogger(), fakeS3Venv(fake), config, opts)
}

func fakeS3Venv(fake *fakeS3) *venv.Venv {
	return venv.MemVenv().
		WithHTTP(vhttp.NewMemClient(fake.handle)).
		WithEnv(map[string]string{
			"AWS_ACCESS_KEY_ID":     "fake-access-key-id",
			"AWS_SECRET_ACCESS_KEY": "fake-secret-access-key",
		})
}

// bootstrapConfig returns a remote_state config for testBucketName that sends every request to [fakeS3], with the
// attributes in overrides added.
func bootstrapConfig(overrides backend.Config) backend.Config {
	config := backend.Config{
		"bucket":   testBucketName,
		"key":      "terraform.tfstate",
		"region":   "us-east-1",
		"endpoint": "https://s3.example.test",
		// Path style puts the bucket in req.URL.Path, where fakeS3 reads it.
		"use_path_style":              true,
		"skip_credentials_validation": true,
	}

	maps.Copy(config, overrides)

	return config
}

// bucketSetting is how S3 answers for one bucket setting, such as its policy or versioning.
type bucketSetting struct {
	// putOperation is the S3 operation that sets it, as [fakeS3.changes] records it.
	putOperation string
	// notFoundCode is the error code S3 returns for a setting that was never put.
	notFoundCode string
	// emptyRoot, when set, is the root element of the empty document S3 returns with a 200 for a setting that was
	// never put, in place of an error.
	emptyRoot string
}

// bucketSettings holds the settings [fakeS3] stores, keyed by the query parameter that addresses each one.
var bucketSettings = map[string]bucketSetting{
	"policy":            {putOperation: "PutBucketPolicy", notFoundCode: "NoSuchBucketPolicy"},
	"publicAccessBlock": {putOperation: "PutPublicAccessBlock", notFoundCode: "NoSuchPublicAccessBlockConfiguration"},
	"versioning":        {putOperation: "PutBucketVersioning", emptyRoot: "VersioningConfiguration"},
	"encryption": {
		putOperation: "PutBucketEncryption",
		notFoundCode: "ServerSideEncryptionConfigurationNotFoundError",
	},
	"logging": {putOperation: "PutBucketLogging", emptyRoot: "BucketLoggingStatus"},
	"tagging": {putOperation: "PutBucketTagging", notFoundCode: "NoSuchTagSet"},
}

// fakeS3PageSize is the most entries one list response from [fakeS3] holds.
const fakeS3PageSize = 2

// objectVersion is one version of an object in [fakeS3], or a delete marker.
type objectVersion struct {
	key          string
	id           string
	deleteMarker bool
}

// listMarkers are the pagination markers that a list request sends, or that a list response returns as next.
type listMarkers struct {
	continuationToken string
	keyMarker         string
	versionIDMarker   string
}

// listPage is one list request to [fakeS3], with the markers it sent and the next markers of its response.
type listPage struct {
	operation string
	sent      listMarkers
	next      listMarkers
}

// createBucketRequest is one CreateBucket request to [fakeS3]. A parameter the request left out is empty.
type createBucketRequest struct {
	tags      map[string]string
	bucket    string
	ownership string
	location  string
}

// fakeS3 is an in-memory S3 that keeps buckets, their settings and object versions, and records each change request.
type fakeS3 struct {
	buckets       map[string]map[string][]byte
	versions      map[string][]objectVersion
	creates       []createBucketRequest
	log           []string
	pages         []listPage
	mu            sync.Mutex
	lastVersionID int
}

func newFakeS3() *fakeS3 {
	return &fakeS3{buckets: map[string]map[string][]byte{}, versions: map[string][]objectVersion{}}
}

// changes returns the create, update and delete requests, in the order they arrived, as "Operation bucket".
func (f *fakeS3) changes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.log)
}

// createRequests returns the CreateBucket requests, in the order they arrived.
func (f *fakeS3) createRequests() []createBucketRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.creates)
}

func (f *fakeS3) handle(_ context.Context, req *http.Request) (*http.Response, error) {
	// Enforced TLS and encryption read the partition and account ID from STS.
	if strings.HasPrefix(req.URL.Host, "sts.") {
		return vhttp.Respond(http.StatusOK, []byte(testCallerIdentityXML), nil), nil
	}

	bucket, key, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
	query := req.URL.Query()
	setting := bucketSettingIn(req)

	f.mu.Lock()
	defer f.mu.Unlock()

	settings, exists := f.buckets[bucket]

	switch {
	case key == "" && req.Method == http.MethodPut && setting == "" && !exists:
		create, err := parseCreateBucket(bucket, req)
		if err != nil {
			return nil, err
		}

		f.buckets[bucket] = map[string][]byte{}
		f.creates = append(f.creates, create)
		f.log = append(f.log, "CreateBucket "+bucket)

		return vhttp.Respond(http.StatusOK, nil, nil), nil
	case !exists && req.Method == http.MethodHead:
		// S3 answers HeadBucket with no body, so the SDK reports the 404 as NotFound.
		return vhttp.Respond(http.StatusNotFound, nil, nil), nil
	case !exists:
		return s3Error(http.StatusNotFound, "NoSuchBucket"), nil
	case key != "" && req.Method == http.MethodHead:
		if slices.Contains(liveKeysIn(f.versions[bucket]), key) {
			return vhttp.Respond(http.StatusOK, nil, nil), nil
		}

		return vhttp.Respond(http.StatusNotFound, nil, nil), nil
	case key != "" && req.Method == http.MethodDelete && query.Has("versionId"):
		f.versions[bucket] = slices.DeleteFunc(f.versions[bucket], func(v objectVersion) bool {
			return v.key == key && v.id == query.Get("versionId")
		})
		f.log = append(f.log, "DeleteObject "+bucket)

		return vhttp.Respond(http.StatusNoContent, nil, nil), nil
	case key != "" && req.Method == http.MethodDelete:
		// In a versioned bucket, a delete without a version ID adds a delete marker.
		f.appendVersion(bucket, objectVersion{key: key, deleteMarker: true})
		f.log = append(f.log, "DeleteObject "+bucket)

		return vhttp.Respond(http.StatusNoContent, nil, nil), nil
	case key != "":
		return s3Error(http.StatusNotImplemented, "NotImplemented"), nil
	case req.Method == http.MethodHead && setting == "":
		return vhttp.Respond(http.StatusOK, nil, nil), nil
	case req.Method == http.MethodPut && setting != "":
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}

		settings[setting] = body
		f.log = append(f.log, bucketSettings[setting].putOperation+" "+bucket)

		return vhttp.Respond(http.StatusOK, nil, nil), nil
	case req.Method == http.MethodGet && setting != "":
		if body, ok := settings[setting]; ok {
			return vhttp.Respond(http.StatusOK, body, nil), nil
		}

		if root := bucketSettings[setting].emptyRoot; root != "" {
			return vhttp.Respond(http.StatusOK, []byte("<"+root+"/>"), nil), nil
		}

		return s3Error(http.StatusNotFound, bucketSettings[setting].notFoundCode), nil
	case req.Method == http.MethodGet && query.Has("list-type"):
		sent := listMarkers{continuationToken: query.Get("continuation-token")}
		result := listObjects(f.versions[bucket], sent.continuationToken)
		next := listMarkers{continuationToken: result.NextContinuationToken}
		f.pages = append(f.pages, listPage{operation: "ListObjectsV2", sent: sent, next: next})

		return xmlResponse(result)
	case req.Method == http.MethodGet && query.Has("versions"):
		sent := listMarkers{keyMarker: query.Get("key-marker"), versionIDMarker: query.Get("version-id-marker")}
		result := listObjectVersions(f.versions[bucket], sent.keyMarker, sent.versionIDMarker)
		next := listMarkers{keyMarker: result.NextKeyMarker, versionIDMarker: result.NextVersionIDMarker}
		f.pages = append(f.pages, listPage{operation: "ListObjectVersions", sent: sent, next: next})

		return xmlResponse(result)
	case req.Method == http.MethodDelete && setting == "":
		if len(f.versions[bucket]) != 0 {
			return s3Error(http.StatusConflict, "BucketNotEmpty"), nil
		}

		delete(f.buckets, bucket)
		f.log = append(f.log, "DeleteBucket "+bucket)

		return vhttp.Respond(http.StatusNoContent, nil, nil), nil
	}

	return s3Error(http.StatusNotImplemented, "NotImplemented"), nil
}

// seed adds versions to bucket, oldest first, without a record in [fakeS3.changes].
func (f *fakeS3) seed(bucket string, versions ...objectVersion) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, v := range versions {
		f.appendVersion(bucket, v)
	}
}

// listPages returns the list requests in the order they arrived.
func (f *fakeS3) listPages() []listPage {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.pages)
}

// liveKeys returns the sorted keys in bucket whose newest version is an object.
func (f *fakeS3) liveKeys(bucket string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return liveKeysIn(f.versions[bucket])
}

// appendVersion gives v the next version ID and adds it to bucket as the newest version.
func (f *fakeS3) appendVersion(bucket string, v objectVersion) {
	f.lastVersionID++
	// Version IDs sort in the order they were written.
	v.id = fmt.Sprintf("%08d", f.lastVersionID)
	f.versions[bucket] = append(f.versions[bucket], v)
}

// bucketSettingIn returns the bucket setting req addresses, or "" when it addresses the bucket itself.
func bucketSettingIn(req *http.Request) string {
	query := req.URL.Query()

	for setting := range bucketSettings {
		if query.Has(setting) {
			return setting
		}
	}

	return ""
}

// parseCreateBucket reads the parameters of a CreateBucket request for bucket.
func parseCreateBucket(bucket string, req *http.Request) (createBucketRequest, error) {
	create := createBucketRequest{bucket: bucket, ownership: req.Header.Get("X-Amz-Object-Ownership")}

	// The SDK sends no body when the request has no CreateBucketConfiguration.
	if req.Body == nil {
		return create, nil
	}

	var config struct {
		LocationConstraint string `xml:"LocationConstraint"`
		Tags               []struct {
			Key   string `xml:"Key"`
			Value string `xml:"Value"`
		} `xml:"Tags>Tag"`
	}

	if err := xml.NewDecoder(req.Body).Decode(&config); err != nil && !errors.Is(err, io.EOF) {
		return createBucketRequest{}, err
	}

	create.location = config.LocationConstraint

	for _, tag := range config.Tags {
		if create.tags == nil {
			create.tags = map[string]string{}
		}

		create.tags[tag.Key] = tag.Value
	}

	return create, nil
}

func s3Error(status int, code string) *http.Response {
	body := fmt.Sprintf("<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)

	return vhttp.Respond(status, []byte(body), nil)
}

// listBucketResult is the body of a ListObjectsV2 response.
type listBucketResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	NextContinuationToken string   `xml:",omitempty"`
	Contents              []listedObject
	IsTruncated           bool
}

type listedObject struct {
	Key string
}

// listVersionsResult is the body of a ListObjectVersions response.
type listVersionsResult struct {
	XMLName             xml.Name        `xml:"ListVersionsResult"`
	NextKeyMarker       string          `xml:",omitempty"`
	NextVersionIDMarker string          `xml:"NextVersionIdMarker,omitempty"`
	Versions            []listedVersion `xml:"Version"`
	DeleteMarkers       []listedVersion `xml:"DeleteMarker"`
	IsTruncated         bool
}

type listedVersion struct {
	Key       string
	VersionID string `xml:"VersionId"`
}

// listObjects returns the ListObjectsV2 page of live keys after continuationToken, the last key of a page.
func listObjects(versions []objectVersion, continuationToken string) listBucketResult {
	keys := slices.DeleteFunc(liveKeysIn(versions), func(key string) bool {
		return key <= continuationToken
	})

	result := listBucketResult{IsTruncated: len(keys) > fakeS3PageSize}
	keys = keys[:min(len(keys), fakeS3PageSize)]

	for _, key := range keys {
		result.Contents = append(result.Contents, listedObject{Key: key})
	}

	if result.IsTruncated {
		result.NextContinuationToken = keys[len(keys)-1]
	}

	return result
}

// listObjectVersions returns the ListObjectVersions page of entries after keyMarker and versionIDMarker.
func listObjectVersions(versions []objectVersion, keyMarker, versionIDMarker string) listVersionsResult {
	entries := slices.SortedFunc(slices.Values(versions), func(a, b objectVersion) int {
		return cmp.Or(strings.Compare(a.key, b.key), strings.Compare(b.id, a.id))
	})

	entries = slices.DeleteFunc(entries, func(v objectVersion) bool {
		return v.key < keyMarker || (v.key == keyMarker && v.id >= versionIDMarker)
	})

	result := listVersionsResult{IsTruncated: len(entries) > fakeS3PageSize}
	entries = entries[:min(len(entries), fakeS3PageSize)]

	for _, v := range entries {
		listed := listedVersion{Key: v.key, VersionID: v.id}

		if v.deleteMarker {
			result.DeleteMarkers = append(result.DeleteMarkers, listed)
			continue
		}

		result.Versions = append(result.Versions, listed)
	}

	if result.IsTruncated {
		last := entries[len(entries)-1]
		result.NextKeyMarker, result.NextVersionIDMarker = last.key, last.id
	}

	return result
}

func xmlResponse(result any) (*http.Response, error) {
	body, err := xml.Marshal(result)
	if err != nil {
		return nil, err
	}

	return vhttp.Respond(http.StatusOK, body, nil), nil
}

// liveKeysIn returns the sorted keys whose newest version in versions, oldest first, is an object.
func liveKeysIn(versions []objectVersion) []string {
	deleted := map[string]bool{}

	for _, v := range versions {
		deleted[v.key] = v.deleteMarker
	}

	var keys []string

	for key, isDeleted := range deleted {
		if !isDeleted {
			keys = append(keys, key)
		}
	}

	slices.Sort(keys)

	return keys
}
