package s3_test

import (
	"bytes"
	"reflect"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/gruntwork-io/terragrunt/internal/awshelper"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3backend "github.com/gruntwork-io/terragrunt/internal/remotestate/backend/s3"
)

func TestConfig_CreateS3LoggingInput(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		config        s3backend.Config
		loggingInput  s3.PutBucketLoggingInput
		shouldBeEqual bool
	}{
		{
			"equal-default-prefix-no-partition-date-source",
			s3backend.Config{
				"bucket":                    "source-bucket",
				"accesslogging_bucket_name": "logging-bucket",
			},
			s3.PutBucketLoggingInput{
				Bucket: new("source-bucket"),
				BucketLoggingStatus: &s3types.BucketLoggingStatus{
					LoggingEnabled: &s3types.LoggingEnabled{
						TargetBucket: new("logging-bucket"),
						TargetPrefix: new(
							s3backend.DefaultS3BucketAccessLoggingTargetPrefix,
						),
					},
				},
			},
			true,
		},
		{
			"equal-no-prefix-no-partition-date-source",
			s3backend.Config{
				"bucket":                      "source-bucket",
				"accesslogging_bucket_name":   "logging-bucket",
				"accesslogging_target_prefix": "",
			},
			s3.PutBucketLoggingInput{
				Bucket: new("source-bucket"),
				BucketLoggingStatus: &s3types.BucketLoggingStatus{
					LoggingEnabled: &s3types.LoggingEnabled{
						TargetBucket: new("logging-bucket"),
					},
				},
			},
			true,
		},
		{
			"equal-custom-prefix-no-partition-date-source",
			s3backend.Config{
				"bucket":                      "source-bucket",
				"accesslogging_bucket_name":   "logging-bucket",
				"accesslogging_target_prefix": "custom-prefix/",
			},
			s3.PutBucketLoggingInput{
				Bucket: new("source-bucket"),
				BucketLoggingStatus: &s3types.BucketLoggingStatus{
					LoggingEnabled: &s3types.LoggingEnabled{
						TargetBucket: new("logging-bucket"),
						TargetPrefix: new("custom-prefix/"),
					},
				},
			},
			true,
		},
		{
			"equal-custom-prefix-custom-partition-date-source",
			s3backend.Config{
				"bucket":                    "source-bucket",
				"accesslogging_bucket_name": "logging-bucket",
				"accesslogging_target_object_partition_date_source": "EventTime",
				"accesslogging_target_prefix":                       "custom-prefix/",
			},
			s3.PutBucketLoggingInput{
				Bucket: new("source-bucket"),
				BucketLoggingStatus: &s3types.BucketLoggingStatus{
					LoggingEnabled: &s3types.LoggingEnabled{
						TargetBucket: new("logging-bucket"),
						TargetPrefix: new("custom-prefix/"),
						TargetObjectKeyFormat: &s3types.TargetObjectKeyFormat{
							PartitionedPrefix: &s3types.PartitionedPrefix{
								PartitionDateSource: s3types.PartitionDateSource("EventTime"),
							},
						},
					},
				},
			},
			true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			extS3Cfg, err := tc.config.Normalize(log.Default()).ParseExtendedS3Config()
			require.NoError(t, err, "Unexpected error parsing config for test: %v", err)

			createdLoggingInput := extS3Cfg.CreateS3LoggingInput()

			actual := reflect.DeepEqual(createdLoggingInput, tc.loggingInput)
			assert.Equal(
				t,
				tc.shouldBeEqual,
				actual,
				"s3.PutBucketLoggingInput mismatch:\ncreated: %+v\nexpected: %+v",
				createdLoggingInput,
				tc.loggingInput,
			)
		})
	}
}

func TestConfig_ForcePathStyleClientSession(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config   s3backend.Config
		name     string
		expected bool
	}{
		{
			name:     "path-style-true",
			config:   s3backend.Config{"force_path_style": true},
			expected: true,
		},
		{
			name:     "path-style-false",
			config:   s3backend.Config{"force_path_style": false},
			expected: false,
		},
		{
			name:     "path-style-non-existent",
			config:   s3backend.Config{},
			expected: false,
		},
		{
			name:     "use-path-style-true",
			config:   s3backend.Config{"use_path_style": true},
			expected: true,
		},
		{
			name:     "use-path-style-false",
			config:   s3backend.Config{"use_path_style": false},
			expected: false,
		},
		{
			name:     "use-path-style-string-true",
			config:   s3backend.Config{"use_path_style": "true"},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			extS3Cfg, err := tc.config.Normalize(log.Default()).ParseExtendedS3Config()
			require.NoError(t, err, "Unexpected error parsing config for test: %v", err)

			awsSessionConfig, err := extS3Cfg.GetAwsSessionConfig()
			require.NoError(t, err)

			actual := awsSessionConfig.S3ForcePathStyle
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestConfig_CustomStateEndpoints(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config   s3backend.Config
		expected *awshelper.AwsSessionConfig
		name     string
	}{
		{
			name:   "using pre 1.6.x settings only",
			config: s3backend.Config{"endpoint": "foo", "dynamodb_endpoint": "bar"},
			expected: &awshelper.AwsSessionConfig{
				CustomS3Endpoint:       "foo",
				CustomDynamoDBEndpoint: "bar",
			},
		},
		{
			name: "using 1.6+ settings",
			config: s3backend.Config{
				"endpoint": "foo", "dynamodb_endpoint": "bar",
				"endpoints": s3backend.Config{
					"s3":       "fooBar",
					"dynamodb": "barFoo",
				},
			},
			expected: &awshelper.AwsSessionConfig{
				CustomS3Endpoint:       "fooBar",
				CustomDynamoDBEndpoint: "barFoo",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			extS3Cfg, err := tc.config.Normalize(log.Default()).ParseExtendedS3Config()
			require.NoError(t, err, "Unexpected error parsing config for test: %v", err)

			actual, err := extS3Cfg.GetAwsSessionConfig()
			require.NoError(t, err)

			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestConfig_GetAwsSessionConfig(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config s3backend.Config
		name   string
	}{
		{
			name: "all-values",
			config: s3backend.Config{
				"region":                  "foo",
				"endpoint":                "bar",
				"profile":                 "baz",
				"role_arn":                "arn::it",
				"shared_credentials_file": "my-file",
				"force_path_style":        true,
			},
		},
		{
			name:   "no-values",
			config: s3backend.Config{},
		},
		{
			name: "extra-values",
			config: s3backend.Config{
				"something":               "unexpected",
				"region":                  "foo",
				"endpoint":                "bar",
				"dynamodb_endpoint":       "foobar",
				"profile":                 "baz",
				"role_arn":                "arn::it",
				"shared_credentials_file": "my-file",
				"force_path_style":        false,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			extS3Cfg, err := tc.config.Normalize(log.Default()).ParseExtendedS3Config()
			require.NoError(t, err, "Unexpected error parsing config for test: %v", err)

			expected := &awshelper.AwsSessionConfig{
				Region:                  extS3Cfg.RemoteStateConfigS3.Region,
				CustomS3Endpoint:        extS3Cfg.RemoteStateConfigS3.Endpoint,
				CustomDynamoDBEndpoint:  extS3Cfg.RemoteStateConfigS3.DynamoDBEndpoint,
				Profile:                 extS3Cfg.RemoteStateConfigS3.Profile,
				RoleArn:                 extS3Cfg.RemoteStateConfigS3.RoleArn,
				CredsFilename:           extS3Cfg.RemoteStateConfigS3.CredsFilename,
				S3ForcePathStyle:        extS3Cfg.RemoteStateConfigS3.S3ForcePathStyle,
				DisableComputeChecksums: extS3Cfg.DisableAWSClientChecksums,
			}

			actual, err := extS3Cfg.GetAwsSessionConfig()
			require.NoError(t, err)

			assert.Equal(t, expected, actual)
		})
	}
}

func TestConfig_GetAwsSessionConfigWithAssumeRole(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config s3backend.Config
		name   string
	}{
		{
			name: "all-values",
			config: s3backend.Config{
				"role_arn":     "arn::it",
				"external_id":  "123",
				"session_name": "foobar",
				"tags":         map[string]string{"foo": "bar"},
			},
		},
		{
			name:   "no-tags",
			config: s3backend.Config{"role_arn": "arn::it", "external_id": "123", "session_name": "foobar"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			config := s3backend.Config{"assume_role": tc.config}

			extS3Cfg, err := config.Normalize(log.Default()).ParseExtendedS3Config()
			require.NoError(t, err, "Unexpected error parsing config for test: %v", err)

			expected := &awshelper.AwsSessionConfig{
				RoleArn:     extS3Cfg.RemoteStateConfigS3.AssumeRole.RoleArn,
				ExternalID:  extS3Cfg.RemoteStateConfigS3.AssumeRole.ExternalID,
				SessionName: extS3Cfg.RemoteStateConfigS3.AssumeRole.SessionName,
				Tags:        extS3Cfg.RemoteStateConfigS3.AssumeRole.Tags,
			}

			actual, err := extS3Cfg.GetAwsSessionConfig()
			require.NoError(t, err)

			assert.Equal(t, expected, actual)
		})
	}
}

func TestConfig_GetAwsSessionConfigWithEveryAssumeRoleKey(t *testing.T) {
	t.Parallel()

	const (
		roleARN     = "arn:aws:iam::222222222222:role/state-reader"
		policy      = `{"Version":"2012-10-17","Statement":[]}`
		readOnlyARN = "arn:aws:iam::aws:policy/ReadOnlyAccess"
	)

	config := s3backend.Config{
		"assume_role": map[string]any{
			"role_arn":            roleARN,
			"duration":            "1h30m",
			"external_id":         "ext1",
			"session_name":        "mysess",
			"source_identity":     "srcid",
			"policy":              policy,
			"policy_arns":         []any{readOnlyARN},
			"tags":                map[string]any{"team": "core"},
			"transitive_tag_keys": []any{"team"},
		},
	}

	extS3Cfg, err := config.Normalize(log.Default()).ParseExtendedS3Config()
	require.NoError(t, err)

	actual, err := extS3Cfg.GetAwsSessionConfig()
	require.NoError(t, err)

	expected := &awshelper.AwsSessionConfig{
		RoleArn:           roleARN,
		Duration:          90 * time.Minute,
		ExternalID:        "ext1",
		SessionName:       "mysess",
		SourceIdentity:    "srcid",
		Policy:            policy,
		PolicyARNs:        []string{readOnlyARN},
		Tags:              map[string]string{"team": "core"},
		TransitiveTagKeys: []string{"team"},
	}
	assert.Equal(t, expected, actual)
}

func TestConfig_GetAwsSessionConfigRejectsInvalidDuration(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		duration any
		name     string
		want     string
	}{
		{name: "number-without-unit", duration: 3600, want: "3600"},
		{name: "words", duration: "2 hours", want: "2 hours"},
		{name: "unknown-unit", duration: "1d", want: "1d"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			config := s3backend.Config{
				"assume_role": map[string]any{
					"role_arn": "arn:aws:iam::222222222222:role/state",
					"duration": tc.duration,
				},
			}

			extS3Cfg, err := config.Normalize(log.Default()).ParseExtendedS3Config()
			require.NoError(t, err)

			actual, err := extS3Cfg.GetAwsSessionConfig()

			var durationErr s3backend.InvalidAssumeRoleDuration
			require.ErrorAs(t, err, &durationErr)
			assert.Equal(t, tc.want, durationErr.Duration)
			assert.Nil(t, actual)
		})
	}
}

func TestConfig_GetAwsSessionConfigKeepsUserDuration(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		duration string
		name     string
		want     time.Duration
	}{
		{name: "minutes", duration: "10m", want: 10 * time.Minute},
		{name: "seconds", duration: "900s", want: 15 * time.Minute},
		{name: "hours", duration: "13h", want: 13 * time.Hour},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			config := s3backend.Config{
				"assume_role": map[string]any{
					"role_arn": "arn:aws:iam::222222222222:role/state",
					"duration": tc.duration,
				},
			}

			extS3Cfg, err := config.Normalize(log.Default()).ParseExtendedS3Config()
			require.NoError(t, err)

			actual, err := extS3Cfg.GetAwsSessionConfig()
			require.NoError(t, err)
			assert.Equal(t, tc.want, actual.Duration)
		})
	}
}

func TestConfig_Validate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		extConfig      *s3backend.ExtendedRemoteStateConfigS3
		expectedErr    error
		expectedOutput string
	}{
		{
			name:        "no-region",
			extConfig:   &s3backend.ExtendedRemoteStateConfigS3{},
			expectedErr: s3backend.MissingRequiredS3RemoteStateConfig("region"),
		},
		{
			name: "no-bucket",
			extConfig: &s3backend.ExtendedRemoteStateConfigS3{
				RemoteStateConfigS3: s3backend.RemoteStateConfigS3{
					Region: "us-west-2",
				},
			},
			expectedErr: s3backend.MissingRequiredS3RemoteStateConfig("bucket"),
		},
		{
			name: "no-key",
			extConfig: &s3backend.ExtendedRemoteStateConfigS3{
				RemoteStateConfigS3: s3backend.RemoteStateConfigS3{
					Region: "us-west-2",
					Bucket: "state-bucket",
				},
			},
			expectedErr: s3backend.MissingRequiredS3RemoteStateConfig("key"),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			buf := &bytes.Buffer{}
			logger := logrus.New()
			logger.SetLevel(logrus.DebugLevel)
			logger.SetOutput(buf)

			err := tc.extConfig.Validate()
			require.ErrorIs(t, err, tc.expectedErr)

			assert.Contains(t, buf.String(), tc.expectedOutput)
		})
	}
}
