// Package awshelper provides helper functions for working with AWS services.
package awshelper

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awsiam "github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/gruntwork-io/terragrunt/internal/iam"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/version"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

const (
	// Minimum ARN parts required for a valid ARN
	minARNParts = 2

	// defaultAWSRegion is used when neither the session config nor the
	// environment names one.
	defaultAWSRegion = "us-east-1"
)

// AwsSessionConfig is a representation of the configuration options for an AWS Config
type AwsSessionConfig struct {
	Tags                    map[string]string
	Region                  string
	CustomS3Endpoint        string
	CustomDynamoDBEndpoint  string
	Profile                 string
	RoleArn                 string
	CredsFilename           string
	ExternalID              string
	SessionName             string
	SourceIdentity          string
	Policy                  string
	PolicyARNs              []string
	TransitiveTagKeys       []string
	Duration                time.Duration
	S3ForcePathStyle        bool
	DisableComputeChecksums bool
}

// TokenFetcher resolves a web identity token that was configured either as the
// token itself or as the path to one on disk.
type TokenFetcher struct {
	FS    vfs.FS
	Token string
}

// FetchToken implements the token fetcher interface.
// Supports providing a token value or the path to a token on disk
func (f TokenFetcher) FetchToken(_ context.Context) ([]byte, error) {
	exists, err := vfs.FileExists(f.FS, f.Token)
	if err != nil && !vfs.IsNameTooLong(err) {
		return nil, fmt.Errorf("checking web identity token path %s: %w", f.Token, err)
	}

	// Nothing on disk at that path, so the configured value is the token itself.
	if !exists {
		return []byte(f.Token), nil
	}

	return vfs.ReadFile(f.FS, f.Token)
}

// AWSConfigBuilder builds an AWS config using the builder pattern.
// Use NewAwsConfigBuilder to create, chain With* methods for optional parameters, then call Build().
type AWSConfigBuilder struct {
	sessionConfig *AwsSessionConfig
	creds         aws.CredentialsProvider
	iamRoleOpts   iam.RoleOptions
}

// NewAWSConfigBuilder creates a new builder for AWS config.
func NewAWSConfigBuilder() *AWSConfigBuilder {
	return &AWSConfigBuilder{}
}

// WithSessionConfig sets the AWS session configuration (region, profile, credentials file, etc.).
func (b *AWSConfigBuilder) WithSessionConfig(cfg *AwsSessionConfig) *AWSConfigBuilder {
	b.sessionConfig = cfg
	return b
}

// WithCredentialsProvider pins the credentials, for a caller that carries its
// own rather than resolving them from the environment. It outranks the
// environment and any role the session config names, the way credentials
// supplied inline outrank ambient ones everywhere else.
func (b *AWSConfigBuilder) WithCredentialsProvider(
	creds aws.CredentialsProvider,
) *AWSConfigBuilder {
	b.creds = creds
	return b
}

// WithIAMRoleOptions sets IAM role options for assuming a role.
func (b *AWSConfigBuilder) WithIAMRoleOptions(opts iam.RoleOptions) *AWSConfigBuilder {
	b.iamRoleOpts = opts
	return b
}

// Build creates the AWS config from the builder's configuration.
func (b *AWSConfigBuilder) Build(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
) (aws.Config, error) {
	v.RequireEnv()
	v.RequireFS()
	v.RequireHTTP()

	var configOptions []func(*config.LoadOptions) error

	configOptions = append(
		configOptions,
		config.WithAppID("terragrunt/"+version.GetVersion()),
		config.WithHTTPClient(AWSBuildableClient(v.HTTP)),
	)

	envCreds := createCredentialsFromEnv(v.Env)

	switch {
	case b.creds != nil:
		configOptions = append(configOptions, config.WithCredentialsProvider(b.creds))
	case envCreds != nil:
		l.Debugf("Using AWS credentials from auth provider command")

		configOptions = append(configOptions, config.WithCredentialsProvider(envCreds))
	case b.sessionConfig != nil && b.sessionConfig.CredsFilename != "":
		configOptions = append(
			configOptions,
			config.WithSharedConfigFiles([]string{b.sessionConfig.CredsFilename}),
		)
	}

	// Prioritize configured region over environment variables
	// This fixes the issue where AWS_REGION/AWS_DEFAULT_REGION env vars override the backend config region
	var configured string
	if b.sessionConfig != nil {
		configured = b.sessionConfig.Region
	}

	region := cmp.Or(configured, getRegionFromEnv(v.Env), defaultAWSRegion)

	configOptions = append(configOptions, config.WithRegion(region))

	if b.sessionConfig != nil && b.sessionConfig.Profile != "" {
		configOptions = append(
			configOptions,
			config.WithSharedConfigProfile(b.sessionConfig.Profile),
		)
	}

	//nolint:forbidigo // This is the wrapper the rule points callers at; configOptions carries the venv's client.
	cfg, err := config.LoadDefaultConfig(ctx, configOptions...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("error loading AWS config: %w", err)
	}

	// Callers that set iamRoleOpts (iam_role / TG_IAM_ASSUME_ROLE) run the amazonsts credentials
	// provider first, which writes the assumed role's session into the env. When env credentials
	// are present, re-assuming that role here would make the role assume itself, so only the
	// session config's role (assume_role in the remote_state block) is chained on top of them.
	iamRoleOpts := b.iamRoleOpts
	if envCreds != nil || b.creds != nil {
		iamRoleOpts = iam.RoleOptions{}
	}

	mergedIAMRoleOptions := getMergedIAMRoleOptions(b.sessionConfig, iamRoleOpts)
	if mergedIAMRoleOptions.RoleARN == "" {
		return cfg, nil
	}

	if mergedIAMRoleOptions.WebIdentityToken != "" {
		l.Debugf("Assuming role %s using WebIdentity token", mergedIAMRoleOptions.RoleARN)
		cfg.Credentials = getWebIdentityCredentialsFromIAMRoleOptions(
			v.FS,
			cfg,
			mergedIAMRoleOptions,
		)

		return cfg, nil
	}

	l.Debugf("Assuming role %s", mergedIAMRoleOptions.RoleARN)
	cfg.Credentials = getSTSCredentialsFromIAMRoleOptions(
		cfg,
		mergedIAMRoleOptions,
		b.sessionConfig,
	)

	return cfg, nil
}

// BuildS3Client creates an S3 client from the builder's configuration.
// The session config (set via WithSessionConfig) provides S3-specific options like custom endpoint and path style.
func (b *AWSConfigBuilder) BuildS3Client(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
) (*s3.Client, error) {
	cfg, err := b.Build(ctx, l, v)
	if err != nil {
		return nil, err
	}

	if b.sessionConfig == nil {
		return s3.NewFromConfig(cfg), nil
	}

	var customFN []func(*s3.Options)

	if b.sessionConfig.CustomS3Endpoint != "" {
		customFN = append(customFN, func(o *s3.Options) {
			o.BaseEndpoint = new(b.sessionConfig.CustomS3Endpoint)
		})
	}

	if b.sessionConfig.S3ForcePathStyle {
		customFN = append(customFN, func(o *s3.Options) {
			o.UsePathStyle = true
		})
	}

	return s3.NewFromConfig(cfg, customFN...), nil
}

// AWSBuildableClient returns an AWS-SDK-compatible HTTP client that preserves the venv's transport
// behavior while enabling the SDK's IMDS fail-fast timeouts for container environments where IMDSv2
// is unreachable (hop-limit 1). When the venv carries a standard *http.Transport (production) or a
// nil transport (stdlib default), the transport is cloned into an *awshttp.BuildableClient so the
// IMDS provider can apply its 250ms dial and 500ms response-header caps. When the transport is
// something else (in-memory test mock, no-network sentinel), the original client is returned as-is
// to preserve hermetic test behavior.
func AWSBuildableClient(c vhttp.Client) aws.HTTPClient {
	src, _ := c.Transport.(*http.Transport)

	// A nil Transport is the stdlib's documented default: use http.DefaultTransport.
	if src == nil && c.Transport != nil {
		return c
	}

	bc := awshttp.NewBuildableClient()
	if src != nil {
		bc = bc.WithTransportOptions(func(tr *http.Transport) {
			*tr = *src.Clone()
		})
	}

	if c.Timeout > 0 {
		bc = bc.WithTimeout(c.Timeout)
	}

	return bc
}

// getRegionFromEnv extracts region from environment variables.
func getRegionFromEnv(env map[string]string) string {
	return cmp.Or(env["AWS_REGION"], env["AWS_DEFAULT_REGION"])
}

// getMergedIAMRoleOptions merges IAM role options from awsCfg and the provided IAM role options.
func getMergedIAMRoleOptions(
	awsCfg *AwsSessionConfig,
	iamRoleOpts iam.RoleOptions,
) iam.RoleOptions {
	// Merge in awsCfg role options if available
	if awsCfg != nil && awsCfg.RoleArn != "" {
		iamRoleOpts = iam.MergeRoleOptions(
			iamRoleOpts,
			iam.RoleOptions{
				RoleARN:               awsCfg.RoleArn,
				AssumeRoleSessionName: awsCfg.SessionName,
				AssumeRoleDuration:    int64(awsCfg.Duration / time.Second),
			},
		)
	}

	return iamRoleOpts
}

// ErrNoAssumedCredentials is returned when STS answers an assume-role call
// successfully but the response has no credentials.
var ErrNoAssumedCredentials = errors.New("STS returned no credentials for the assumed role")

// AssumeIamRole assumes an IAM role and returns the credentials.
//
// Returns [ErrNoAssumedCredentials] when the response has no credentials.
func AssumeIamRole(
	ctx context.Context,
	v *venv.Venv,
	iamRoleOpts iam.RoleOptions,
	externalID string,
) (*types.Credentials, error) {
	v.RequireEnv()
	v.RequireFS()
	v.RequireHTTP()

	region := cmp.Or(getRegionFromEnv(v.Env), defaultAWSRegion)

	configOptions := []func(*config.LoadOptions) error{
		config.WithRegion(region),
		config.WithAppID("terragrunt/" + version.GetVersion()),
		config.WithHTTPClient(AWSBuildableClient(v.HTTP)),
	}
	if envCreds := createCredentialsFromEnv(v.Env); envCreds != nil {
		configOptions = append(configOptions, config.WithCredentialsProvider(envCreds))
	}

	//nolint:forbidigo // This is the wrapper the rule points callers at; WithHTTPClient below carries the venv's client.
	cfg, err := config.LoadDefaultConfig(ctx, configOptions...)
	if err != nil {
		return nil, fmt.Errorf("error loading AWS config: %w", err)
	}

	stsClient := sts.NewFromConfig(cfg)

	roleSessionName := iamRoleOpts.AssumeRoleSessionName
	if roleSessionName == "" {
		roleSessionName = iam.GetDefaultAssumeRoleSessionName()
	}

	duration := time.Duration(iam.DefaultAssumeRoleDuration) * time.Second
	if iamRoleOpts.AssumeRoleDuration > 0 {
		duration = time.Duration(iamRoleOpts.AssumeRoleDuration) * time.Second
	}

	if iamRoleOpts.WebIdentityToken != "" {
		// Use sts AssumeRoleWithWebIdentity
		tb, err := TokenFetcher{FS: v.FS, Token: iamRoleOpts.WebIdentityToken}.FetchToken(ctx)
		if err != nil {
			return nil, fmt.Errorf("error reading web identity token file: %w", err)
		}

		input := &sts.AssumeRoleWithWebIdentityInput{
			RoleArn:          new(iamRoleOpts.RoleARN),
			RoleSessionName:  new(roleSessionName),
			WebIdentityToken: new(string(tb)),
			DurationSeconds:  aws.Int32(int32(duration.Seconds())),
		}

		result, err := stsClient.AssumeRoleWithWebIdentity(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("error assuming role with web identity: %w", err)
		}

		if result.Credentials == nil {
			return nil, ErrNoAssumedCredentials
		}

		return result.Credentials, nil
	}

	// Use regular sts AssumeRole
	input := &sts.AssumeRoleInput{
		RoleArn:         new(iamRoleOpts.RoleARN),
		RoleSessionName: new(roleSessionName),
		DurationSeconds: aws.Int32(int32(duration.Seconds())),
	}

	if externalID != "" {
		input.ExternalId = new(externalID)
	}

	result, err := stsClient.AssumeRole(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("error assuming role: %w", err)
	}

	if result.Credentials == nil {
		return nil, ErrNoAssumedCredentials
	}

	return result.Credentials, nil
}

// GetAWSCallerIdentity gets the caller identity from AWS
func GetAWSCallerIdentity(
	ctx context.Context,
	cfg *aws.Config,
) (*sts.GetCallerIdentityOutput, error) {
	stsClient := sts.NewFromConfig(*cfg)
	return stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
}

// ValidateAwsConfig validates that the AWS config has valid credentials
func ValidateAwsConfig(ctx context.Context, cfg *aws.Config) error {
	_, err := GetAWSCallerIdentity(ctx, cfg)
	return err
}

// GetAWSPartition gets the AWS partition from the caller identity
func GetAWSPartition(ctx context.Context, cfg *aws.Config) (string, error) {
	result, err := GetAWSCallerIdentity(ctx, cfg)
	if err != nil {
		return "", err
	}

	// Extract partition from ARN
	arn := aws.ToString(result.Arn)
	if arn == "" {
		return "", errors.New("empty ARN returned from GetCallerIdentity")
	}

	// ARN format: arn:partition:service:region:account:resource
	parts := strings.Split(arn, ":")
	if len(parts) < minARNParts {
		return "", fmt.Errorf("invalid ARN format: %s", arn)
	}

	return parts[1], nil
}

// GetAWSAccountAlias gets the AWS account alias
func GetAWSAccountAlias(ctx context.Context, cfg *aws.Config) (string, error) {
	iamClient := awsiam.NewFromConfig(*cfg)

	result, err := iamClient.ListAccountAliases(ctx, &awsiam.ListAccountAliasesInput{})
	if err != nil {
		return "", err
	}

	if len(result.AccountAliases) == 0 {
		return "", nil
	}

	return result.AccountAliases[0], nil
}

// GetAWSAccountID gets the AWS account ID from the caller identity
func GetAWSAccountID(ctx context.Context, cfg *aws.Config) (string, error) {
	result, err := GetAWSCallerIdentity(ctx, cfg)
	if err != nil {
		return "", err
	}

	return aws.ToString(result.Account), nil
}

// GetAWSIdentityArn gets the AWS identity ARN from the caller identity
func GetAWSIdentityArn(ctx context.Context, cfg *aws.Config) (string, error) {
	result, err := GetAWSCallerIdentity(ctx, cfg)
	if err != nil {
		return "", err
	}

	return aws.ToString(result.Arn), nil
}

// GetAWSUserID gets the AWS user ID from the caller identity
func GetAWSUserID(ctx context.Context, cfg *aws.Config) (string, error) {
	result, err := GetAWSCallerIdentity(ctx, cfg)
	if err != nil {
		return "", err
	}

	return aws.ToString(result.UserId), nil
}

// ValidatePublicAccessBlock validates the public access block configuration
func ValidatePublicAccessBlock(output *s3.GetPublicAccessBlockOutput) (bool, error) {
	if output.PublicAccessBlockConfiguration == nil {
		return false, nil
	}

	config := output.PublicAccessBlockConfiguration

	return aws.ToBool(config.BlockPublicAcls) &&
		aws.ToBool(config.BlockPublicPolicy) &&
		aws.ToBool(config.IgnorePublicAcls) &&
		aws.ToBool(config.RestrictPublicBuckets), nil
}

//nolint:gocritic // hugeParam: intentionally pass by value to avoid recursive credential resolution
func getWebIdentityCredentialsFromIAMRoleOptions(
	fsys vfs.FS,
	cfg aws.Config,
	iamRoleOptions iam.RoleOptions,
) aws.CredentialsProviderFunc {
	roleSessionName := iamRoleOptions.AssumeRoleSessionName
	if roleSessionName == "" {
		// Set a unique session name in the same way it is done in the SDK
		roleSessionName = strconv.FormatInt(time.Now().UTC().UnixNano(), 10)
	}

	return func(ctx context.Context) (aws.Credentials, error) {
		stsClient := sts.NewFromConfig(cfg)

		token, err := TokenFetcher{FS: fsys, Token: iamRoleOptions.WebIdentityToken}.FetchToken(ctx)
		if err != nil {
			return aws.Credentials{}, err
		}

		duration := time.Duration(iam.DefaultAssumeRoleDuration) * time.Second
		if iamRoleOptions.AssumeRoleDuration > 0 {
			duration = time.Duration(iamRoleOptions.AssumeRoleDuration) * time.Second
		}

		input := &sts.AssumeRoleWithWebIdentityInput{
			RoleArn:          new(iamRoleOptions.RoleARN),
			RoleSessionName:  new(roleSessionName),
			WebIdentityToken: new(string(token)),
			DurationSeconds:  aws.Int32(int32(duration.Seconds())),
		}

		result, err := stsClient.AssumeRoleWithWebIdentity(ctx, input)
		if err != nil {
			return aws.Credentials{}, err
		}

		return aws.Credentials{
			AccessKeyID:     aws.ToString(result.Credentials.AccessKeyId),
			SecretAccessKey: aws.ToString(result.Credentials.SecretAccessKey),
			SessionToken:    aws.ToString(result.Credentials.SessionToken),
			CanExpire:       true,
			Expires:         aws.ToTime(result.Credentials.Expiration),
		}, nil
	}
}

//nolint:gocritic // hugeParam: intentionally pass by value to avoid recursive credential resolution
func getSTSCredentialsFromIAMRoleOptions(
	cfg aws.Config,
	iamRoleOptions iam.RoleOptions,
	awsCfg *AwsSessionConfig,
) aws.CredentialsProviderFunc {
	return func(ctx context.Context) (aws.Credentials, error) {
		stsClient := sts.NewFromConfig(cfg)

		roleSessionName := iamRoleOptions.AssumeRoleSessionName
		if roleSessionName == "" {
			roleSessionName = strconv.FormatInt(time.Now().UTC().UnixNano(), 10)
		}

		duration := time.Duration(iam.DefaultAssumeRoleDuration) * time.Second
		if iamRoleOptions.AssumeRoleDuration > 0 {
			duration = time.Duration(iamRoleOptions.AssumeRoleDuration) * time.Second
		}

		input := &sts.AssumeRoleInput{
			RoleArn:         new(iamRoleOptions.RoleARN),
			RoleSessionName: new(roleSessionName),
			DurationSeconds: aws.Int32(int32(duration.Seconds())),
		}

		applyAssumeRoleSessionConfig(input, awsCfg)

		result, err := stsClient.AssumeRole(ctx, input)
		if err != nil {
			return aws.Credentials{}, err
		}

		return aws.Credentials{
			AccessKeyID:     aws.ToString(result.Credentials.AccessKeyId),
			SecretAccessKey: aws.ToString(result.Credentials.SecretAccessKey),
			SessionToken:    aws.ToString(result.Credentials.SessionToken),
			CanExpire:       true,
			Expires:         aws.ToTime(result.Credentials.Expiration),
		}, nil
	}
}

// createCredentialsFromEnv creates AWS credentials from environment variables.
func createCredentialsFromEnv(env map[string]string) aws.CredentialsProvider {
	if len(env) == 0 {
		return nil
	}

	accessKeyID := env["AWS_ACCESS_KEY_ID"]
	secretAccessKey := env["AWS_SECRET_ACCESS_KEY"]
	sessionToken := env["AWS_SESSION_TOKEN"]

	// If we don't have at least access key and secret key, return nil
	if accessKeyID == "" || secretAccessKey == "" {
		return nil
	}

	return credentials.NewStaticCredentialsProvider(accessKeyID, secretAccessKey, sessionToken)
}

// applyAssumeRoleSessionConfig copies the external ID, policies, source identity and session tags of awsCfg to input.
func applyAssumeRoleSessionConfig(input *sts.AssumeRoleInput, awsCfg *AwsSessionConfig) {
	if awsCfg == nil || awsCfg.RoleArn == "" {
		return
	}

	if awsCfg.ExternalID != "" {
		input.ExternalId = new(awsCfg.ExternalID)
	}

	if awsCfg.Policy != "" {
		input.Policy = new(awsCfg.Policy)
	}

	if awsCfg.SourceIdentity != "" {
		input.SourceIdentity = new(awsCfg.SourceIdentity)
	}

	for _, arn := range awsCfg.PolicyARNs {
		input.PolicyArns = append(input.PolicyArns, types.PolicyDescriptorType{Arn: new(arn)})
	}

	for _, key := range slices.Sorted(maps.Keys(awsCfg.Tags)) {
		input.Tags = append(input.Tags, types.Tag{Key: new(key), Value: new(awsCfg.Tags[key])})
	}

	if len(awsCfg.TransitiveTagKeys) > 0 {
		input.TransitiveTagKeys = awsCfg.TransitiveTagKeys
	}
}
