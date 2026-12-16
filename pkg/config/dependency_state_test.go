package config_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/iacargs"
	"github.com/gruntwork-io/terragrunt/internal/iam"
	"github.com/gruntwork-io/terragrunt/internal/remotestate"
	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDependencyStateDirectReadRoutesByBackendAndWorkspace(t *testing.T) {
	t.Parallel()

	accessKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	testCases := []struct {
		name          string
		backend       string
		backendConfig string
		workspace     string
		wantRequest   string
	}{
		{
			name:    "S3 default workspace",
			backend: "s3",
			backendConfig: `
        bucket              = "state-bucket"
        key                 = "service.tfstate"
        region              = "us-east-1"
        endpoint            = "https://s3.example.com"
        force_path_style    = true
        skip_credentials_validation = true`,
			wantRequest: "s3.example.com/state-bucket/service.tfstate",
		},
		{
			name:      "S3 named workspace",
			backend:   "s3",
			workspace: "production",
			backendConfig: `
        bucket               = "state-bucket"
        key                  = "service.tfstate"
        region               = "us-east-1"
        endpoint             = "https://s3.example.com"
        force_path_style     = true
        workspace_key_prefix = "workspaces"
        skip_credentials_validation = true`,
			wantRequest: "s3.example.com/state-bucket/workspaces/production/service.tfstate",
		},
		{
			name:    "GCS default workspace",
			backend: "gcs",
			backendConfig: `
        access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
			wantRequest: "storage.googleapis.com/state-bucket/environment/service/default.tfstate",
		},
		{
			name:      "GCS named workspace",
			backend:   "gcs",
			workspace: "production",
			backendConfig: `
        access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
			wantRequest: "storage.googleapis.com/state-bucket/environment/service/production.tfstate",
		},
		{
			name:    "Azure default workspace",
			backend: "azurerm",
			backendConfig: fmt.Sprintf(`
        access_key           = %q
        container_name       = "state"
        key                  = "service.tfstate"
        storage_account_name = "stateaccount"`, accessKey),
			wantRequest: "stateaccount.blob.core.windows.net/state/service.tfstate",
		},
		{
			name:      "Azure named workspace",
			backend:   "azurerm",
			workspace: "production",
			backendConfig: fmt.Sprintf(`
        access_key           = %q
        container_name       = "state"
        key                  = "service.tfstate"
        storage_account_name = "stateaccount"`, accessKey),
			wantRequest: "stateaccount.blob.core.windows.net/state/service.tfstateenv:production",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recorder := newDependencyStateRecorder(t, http.StatusOK, terraformState("from-direct"))

			env := map[string]string{}
			if testCase.backend == "s3" {
				env["AWS_ACCESS_KEY_ID"] = "test-access-key"
				env["AWS_SECRET_ACCESS_KEY"] = "test-secret-key"
			}

			if testCase.workspace != "" {
				env["TF_WORKSPACE"] = testCase.workspace
			}

			cfg, err := parseDependencyStateFixture(
				t,
				recorder,
				testCase.backend,
				testCase.backendConfig,
				env,
				"",
			)
			require.NoError(t, err)
			assert.Equal(t, "from-direct", cfg.Inputs["result"])
			assert.Empty(t, recorder.invocations(), "a direct state read must not invoke OpenTofu")
			assert.Equal(t, 1, recorder.closeCount(), "the state response body must be closed")

			requestPaths := recorder.requestPaths()
			require.Len(t, requestPaths, 1)
			assert.Equal(t, testCase.wantRequest, requestPaths[0])
		})
	}
}

// TestDependencyStateS3AssumeRoleUsedForDirectRead verifies backend assume_role.role_arn is used for direct S3 read (issue #4979).
func TestDependencyStateS3AssumeRoleUsedForDirectRead(t *testing.T) {
	t.Parallel()

	const backendRoleARN = "arn:aws:iam::999999999999:role/backend-state-reader"

	var (
		rolesMu        sync.Mutex
		requestedRoles []string
	)

	recordRole := func(roleARN string) {
		rolesMu.Lock()
		defer rolesMu.Unlock()

		requestedRoles = append(requestedRoles, roleARN)
	}

	recorder := newDependencyStateRecorder(t, 0, nil)
	recorder.respond = stsAndS3Responder(t, backendRoleARN, recordRole)

	cfg, err := parseDependencyStateFixture(
		t,
		recorder,
		"s3",
		fmt.Sprintf(`
        bucket              = "state-bucket"
        key                 = "service.tfstate"
        region              = "us-east-1"
        endpoint            = "https://s3.example.com"
        force_path_style    = true
        skip_credentials_validation = true
        assume_role = {
          role_arn = %q
        }`, backendRoleARN),
		map[string]string{
			"AWS_ACCESS_KEY_ID":     "base-access-key",
			"AWS_SECRET_ACCESS_KEY": "base-secret-key",
		},
		"",
	)
	require.NoError(t, err)
	assert.Equal(t, "from-assumed-role", cfg.Inputs["result"])

	requestPaths := recorder.requestPaths()
	stsIdx := slices.IndexFunc(requestPaths, func(p string) bool {
		return strings.Contains(p, "sts")
	})
	s3Idx := slices.IndexFunc(requestPaths, func(p string) bool {
		return strings.Contains(p, "s3.example.com")
	})

	require.GreaterOrEqual(t, stsIdx, 0, "an STS AssumeRole request must be made for the backend role")
	require.GreaterOrEqual(t, s3Idx, 0, "an S3 GetObject request must be made")
	assert.Less(t, stsIdx, s3Idx, "STS role assumption must precede the S3 state read")

	rolesMu.Lock()
	defer rolesMu.Unlock()

	require.Equal(t, []string{backendRoleARN}, requestedRoles)
}

func TestDependencyStateS3DirectReadSendsEveryAssumeRoleKey(t *testing.T) {
	t.Parallel()

	const (
		backendRoleARN = "arn:aws:iam::999999999999:role/backend-state-reader"
		readOnlyARN    = "arn:aws:iam::aws:policy/ReadOnlyAccess"
	)

	var assumeRoleForm atomic.Pointer[url.Values]

	recorder := newDependencyStateRecorder(t, 0, nil)
	recorder.respond = func(req *http.Request) *http.Response {
		if !strings.Contains(req.URL.Host, "sts") {
			return vhttp.Respond(http.StatusOK, terraformState("from-tagged-session"), nil)
		}

		body, err := io.ReadAll(req.Body)
		if err != nil {
			return vhttp.Respond(http.StatusInternalServerError, nil, nil)
		}

		form, err := url.ParseQuery(string(body))
		if err != nil {
			return vhttp.Respond(http.StatusBadRequest, nil, nil)
		}

		assumeRoleForm.Store(&form)

		return vhttp.Respond(http.StatusOK, stsAssumeRoleResponse(backendRoleARN), nil)
	}

	cfg, err := parseDependencyStateFixture(
		t,
		recorder,
		"s3",
		fmt.Sprintf(`
        bucket              = "state-bucket"
        key                 = "service.tfstate"
        region              = "us-east-1"
        endpoint            = "https://s3.example.com"
        force_path_style    = true
        skip_credentials_validation = true
        assume_role = {
          role_arn            = %q
          duration            = "2h"
          external_id         = "ext1"
          session_name        = "state-reader"
          source_identity     = "srcid"
          policy              = "{\"Version\":\"2012-10-17\",\"Statement\":[]}"
          policy_arns         = [%q]
          tags                = { team = "core" }
          transitive_tag_keys = ["team"]
        }`, backendRoleARN, readOnlyARN),
		map[string]string{
			"AWS_ACCESS_KEY_ID":     "base-access-key",
			"AWS_SECRET_ACCESS_KEY": "base-secret-key",
		},
		"",
	)
	require.NoError(t, err)
	assert.Equal(t, "from-tagged-session", cfg.Inputs["result"])
	assert.Empty(t, recorder.invocations(), "a direct state read must not invoke OpenTofu")

	form := assumeRoleForm.Load()
	require.NotNil(t, form, "an STS AssumeRole request must be made for the backend role")

	want := url.Values{
		"Action":                     {"AssumeRole"},
		"Version":                    {"2011-06-15"},
		"RoleArn":                    {backendRoleARN},
		"RoleSessionName":            {"state-reader"},
		"DurationSeconds":            {"7200"},
		"ExternalId":                 {"ext1"},
		"Policy":                     {`{"Version":"2012-10-17","Statement":[]}`},
		"PolicyArns.member.1.arn":    {readOnlyARN},
		"SourceIdentity":             {"srcid"},
		"Tags.member.1.Key":          {"team"},
		"Tags.member.1.Value":        {"core"},
		"TransitiveTagKeys.member.1": {"team"},
	}
	assert.Equal(t, want, *form)
}

// responder builds the response a dependencyStateRecorder returns for one request.
type responder func(*http.Request) *http.Response

// stsAndS3Responder returns a responder handling STS AssumeRole and S3 state requests.
func stsAndS3Responder(t *testing.T, defaultRoleARN string, onAssumeRole func(string)) responder {
	t.Helper()

	return func(req *http.Request) *http.Response {
		if strings.Contains(req.URL.Host, "sts") {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)

			if strings.Contains(string(body), "AssumeRole") {
				roleARN := defaultRoleARN

				if vals, err := url.ParseQuery(string(body)); err == nil {
					if r := vals.Get("RoleArn"); r != "" {
						roleARN = r
					}
				}

				if onAssumeRole != nil {
					onAssumeRole(roleARN)
				}

				return vhttp.Respond(http.StatusOK, stsAssumeRoleResponse(roleARN), nil)
			}
		}

		if strings.Contains(req.URL.Host, "s3") {
			return vhttp.Respond(http.StatusOK, terraformState("from-assumed-role"), nil)
		}

		return vhttp.Respond(http.StatusNotFound, nil, nil)
	}
}

// stsAssumeRoleResponse returns a minimal valid STS AssumeRole XML response.
func stsAssumeRoleResponse(roleARN string) []byte {
	return []byte(fmt.Sprintf(`<AssumeRoleResponse>
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>ASSUMED_ACCESS_KEY</AccessKeyId>
      <SecretAccessKey>ASSUMED_SECRET_KEY</SecretAccessKey>
      <SessionToken>ASSUMED_SESSION_TOKEN</SessionToken>
      <Expiration>2030-12-31T23:59:59Z</Expiration>
    </Credentials>
    <AssumedRoleUser>
      <AssumedRoleId>AROA_ASSUMED:terragrunt-session</AssumedRoleId>
      <Arn>%s</Arn>
    </AssumedRoleUser>
  </AssumeRoleResult>
</AssumeRoleResponse>`, roleARN))
}

// TestDependencyStateS3AssumeRoleWithClearedIAMOptions checks target iam_role and backend assume_role are used when caller IAM differs (issue #4979).
func TestDependencyStateS3AssumeRoleWithClearedIAMOptions(t *testing.T) {
	t.Parallel()

	const (
		callerRoleARN   = "arn:aws:iam::111111111111:role/caller-deploy-role"
		producerRoleARN = "arn:aws:iam::222222222222:role/producer-base-role"
		backendRoleARN  = "arn:aws:iam::999999999999:role/backend-state-reader"
	)

	var (
		rolesMu        sync.Mutex
		requestedRoles []string
	)

	recordRole := func(roleARN string) {
		rolesMu.Lock()
		defer rolesMu.Unlock()

		requestedRoles = append(requestedRoles, roleARN)
	}

	recorder := newDependencyStateRecorder(t, 0, nil)
	recorder.respond = stsAndS3Responder(t, backendRoleARN, recordRole)

	ctx, v, pctx, configPath := prepareDependencyStateFixture(
		t,
		recorder,
		"s3",
		"",
		map[string]string{
			"AWS_ACCESS_KEY_ID":     "caller-access-key",
			"AWS_SECRET_ACCESS_KEY": "caller-secret-key",
		},
		"",
	)

	producerHCL := fmt.Sprintf(`iam_role = %q

remote_state {
  backend = "s3"
  config = {
    bucket              = "state-bucket"
    key                 = "service.tfstate"
    region              = "us-east-1"
    endpoint            = "https://s3.example.com"
    force_path_style    = true
    skip_credentials_validation = true
    assume_role = {
      role_arn = %q
    }
  }
}
`, producerRoleARN, backendRoleARN)
	require.NoError(t, vfs.WriteFile(v.FS, venvtest.Root("/repo/producer/terragrunt.hcl"), []byte(producerHCL), 0o600))

	pctx.IAMRoleOptions = iam.RoleOptions{
		RoleARN: callerRoleARN,
	}

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)
	require.NoError(t, err)
	assert.Equal(t, "from-assumed-role", cfg.Inputs["result"])

	requestPaths := recorder.requestPaths()
	require.True(t, slices.ContainsFunc(requestPaths, func(p string) bool {
		return strings.Contains(p, "sts")
	}), "STS AssumeRole must be called")
	require.True(t, slices.ContainsFunc(requestPaths, func(p string) bool {
		return strings.Contains(p, "s3.example.com")
	}), "S3 GetObject must be called for the state file")

	rolesMu.Lock()
	defer rolesMu.Unlock()

	require.Equal(t, []string{producerRoleARN, backendRoleARN}, requestedRoles)
	assert.NotContains(t, requestedRoles, callerRoleARN)
}

// s3AccessDeniedBody is the S3 error body for a read the caller may not make.
const s3AccessDeniedBody = `<?xml version="1.0" encoding="UTF-8"?>` +
	`<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`

// TestDependencyStateS3DirectReadFailureFallsBackToNativeOutput verifies fallback to native output when direct S3 read fails.
func TestDependencyStateS3DirectReadFailureFallsBackToNativeOutput(t *testing.T) {
	t.Parallel()

	const backendRoleARN = "arn:aws:iam::999999999999:role/backend-state-reader"

	recorder := newDependencyStateRecorder(t, 0, nil)
	recorder.respond = func(req *http.Request) *http.Response {
		if strings.Contains(req.URL.Host, "sts") {
			return vhttp.Respond(http.StatusOK, stsAssumeRoleResponse(backendRoleARN), nil)
		}

		if strings.Contains(req.URL.Host, "s3") {
			// AccessDenied is not retried, so the fallback runs on the first attempt.
			return vhttp.Respond(http.StatusForbidden, []byte(s3AccessDeniedBody), nil)
		}

		return vhttp.Respond(http.StatusNotFound, nil, nil)
	}

	cfg, err := parseDependencyStateFixture(
		t,
		recorder,
		"s3",
		fmt.Sprintf(`
        bucket              = "state-bucket"
        key                 = "service.tfstate"
        region              = "us-east-1"
        endpoint            = "https://s3.example.com"
        force_path_style    = true
        skip_credentials_validation = true
        assume_role = {
          role_arn = %q
        }`, backendRoleARN),
		map[string]string{
			"AWS_ACCESS_KEY_ID":     "base-access-key",
			"AWS_SECRET_ACCESS_KEY": "base-secret-key",
		},
		"",
	)
	require.NoError(t, err)
	assert.Equal(t, "from-native-output", cfg.Inputs["result"])

	outputs := recorder.outputInvocations()
	require.Len(t, outputs, 1, "direct read failure must trigger native output retrieval")

	s3Requests := 0

	for _, p := range recorder.requestPaths() {
		if strings.Contains(p, "s3.example.com") {
			s3Requests++
		}
	}

	assert.Equal(t, 1, s3Requests, "a denied read must not be retried before falling back")
}

func TestDependencyStateUnsupportedConfigFallsBackToNativeOutput(t *testing.T) {
	t.Parallel()

	accessKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	testCases := []struct {
		env           map[string]string
		name          string
		backend       string
		backendConfig string
	}{
		{
			name:    "S3 invalid workspace prefix",
			backend: "s3",
			backendConfig: `
        bucket               = "state-bucket"
        key                  = "service.tfstate"
        region               = "us-east-1"
        workspace_key_prefix = "/workspaces"`,
		},
		{
			name:    "GCS custom endpoint",
			backend: "gcs",
			backendConfig: `
        access_token            = "test-token"
        bucket                  = "state-bucket"
        prefix                  = "environment/service"
        storage_custom_endpoint = "https://storage.example.com"`,
		},
		{
			name:    "GCS executable environment set",
			backend: "gcs",
			backendConfig: `
        access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
			env: map[string]string{"GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES": "1"},
		},
		{
			name:    "GCS invalid workspace",
			backend: "gcs",
			backendConfig: `
        access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
			env: map[string]string{"TF_WORKSPACE": "invalid/workspace"},
		},
		{
			name:    "GCS dot workspace",
			backend: "gcs",
			backendConfig: `
        access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
			env: map[string]string{"TF_WORKSPACE": "."},
		},
		{
			name:    "GCS parent-directory workspace",
			backend: "gcs",
			backendConfig: `
        access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
			env: map[string]string{"TF_WORKSPACE": ".."},
		},
		{
			name:    "Azure metadata host",
			backend: "azurerm",
			backendConfig: fmt.Sprintf(`
        access_key           = %q
        container_name       = "state"
        key                  = "service.tfstate"
        metadata_host        = "https://metadata.example.com"
        storage_account_name = "stateaccount"`, accessKey),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recorder := newDependencyStateRecorder(t, http.StatusOK, terraformState("unexpected-direct"))

			env := testCase.env
			if env == nil {
				env = map[string]string{}
			}

			ctx, v, pctx, configPath := prepareDependencyStateFixture(
				t,
				recorder,
				testCase.backend,
				testCase.backendConfig,
				env,
				"",
			)

			s := new(config.Store)

			cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)
			require.NoError(t, err)
			assert.Equal(t, "from-native-output", cfg.Inputs["result"])
			assert.Empty(t, recorder.requestPaths(), "an unsupported config must not use the direct state client")

			invocations := recorder.invocations()
			require.NotEmpty(t, invocations)
			assert.True(t, slices.ContainsFunc(invocations, func(inv vexec.Invocation) bool {
				return slices.Contains(inv.Args, "output") && slices.Contains(inv.Args, "-json")
			}))
		})
	}
}

func TestShouldFetchDependencyOutputFromStateAzureDevOpsOIDC(t *testing.T) {
	t.Parallel()

	const (
		connectionEnv = "ARM_ADO_PIPELINE_SERVICE_CONNECTION_ID"
		requestURLEnv = "SYSTEM_OIDCREQUESTURI"
		requestURL    = "https://dev.azure.example/oidc"
	)

	tokenFile := venvtest.Root("/tokens/azure-identity-token")

	envOf := func(pairs ...string) map[string]string {
		env := make(map[string]string, len(pairs)/2)
		for i := 0; i+1 < len(pairs); i += 2 {
			env[pairs[i]] = pairs[i+1]
		}

		return env
	}

	devOpsEnv := func(extra ...string) map[string]string {
		return envOf(append([]string{
			connectionEnv, "service-connection",
			requestURLEnv, requestURL,
			"ARM_OIDC_REQUEST_TOKEN", "request-token",
		}, extra...)...)
	}

	testCases := []struct {
		config backend.Config
		env    map[string]string
		name   string
		want   bool
	}{
		{
			name: "service connection from the environment",
			env:  devOpsEnv(),
			want: true,
		},
		{
			name:   "service connection from the backend config",
			config: backend.Config{"ado_service_connection_id": "service-connection"},
			env:    envOf(requestURLEnv, requestURL, "SYSTEM_ACCESSTOKEN", "ado-token"),
			want:   false,
		},
		{
			name:   "service connection in the backend config and the environment",
			config: backend.Config{"ado_service_connection_id": "service-connection"},
			env:    devOpsEnv(),
			want:   false,
		},
		{
			name: "service connection from the task variable",
			env: envOf(
				"AZURESUBSCRIPTION_SERVICE_CONNECTION_ID", "service-connection",
				requestURLEnv, requestURL,
				"SYSTEM_ACCESSTOKEN", "ado-token",
			),
			want: false,
		},
		{
			name: "task variable beside the pipeline variable",
			env:  devOpsEnv("AZURESUBSCRIPTION_SERVICE_CONNECTION_ID", "task-connection"),
			want: true,
		},
		{
			name: "request token from the system access token",
			env: envOf(
				connectionEnv, "service-connection",
				requestURLEnv, requestURL,
				"SYSTEM_ACCESSTOKEN", "ado-token",
			),
			want: true,
		},
		{
			name: "request url names another service connection",
			env:  devOpsEnv(requestURLEnv, requestURL+"?serviceConnectionId=other-connection"),
			want: false,
		},
		{
			name: "request url with a query",
			env:  devOpsEnv(requestURLEnv, requestURL+"?api-version=7.1"),
			want: false,
		},
		{
			name:   "microsoft entra blob authorization without a subscription",
			config: backend.Config{"subscription_id": "", "use_azuread_auth": true},
			env:    devOpsEnv(),
			want:   true,
		},
		{
			name:   "token file without azure devops inputs",
			config: backend.Config{"oidc_token_file_path": tokenFile},
			env:    envOf(),
			want:   true,
		},
		{
			name: "no request token",
			env:  envOf(connectionEnv, "service-connection", requestURLEnv, requestURL),
			want: false,
		},
		{
			name: "no request url",
			env:  envOf(connectionEnv, "service-connection", "ARM_OIDC_REQUEST_TOKEN", "request-token"),
			want: false,
		},
		{
			name: "no service connection",
			env:  envOf(requestURLEnv, requestURL, "ARM_OIDC_REQUEST_TOKEN", "request-token"),
			want: false,
		},
		{
			name:   "use_oidc is off",
			config: backend.Config{"use_oidc": false},
			env:    devOpsEnv(),
			want:   false,
		},
		{
			name:   "no client id",
			config: backend.Config{"client_id": ""},
			env:    devOpsEnv(),
			want:   false,
		},
		{
			name:   "token file is also set",
			config: backend.Config{"oidc_token_file_path": tokenFile},
			env:    devOpsEnv(),
			want:   false,
		},
		{
			name:   "token file with a stray request url",
			config: backend.Config{"oidc_token_file_path": tokenFile},
			env:    envOf(requestURLEnv, requestURL),
			want:   false,
		},
		{
			name: "client secret is also set",
			env:  devOpsEnv("ARM_CLIENT_SECRET", "secret"),
			want: false,
		},
		{
			name: "access key is also set",
			env:  devOpsEnv("ARM_ACCESS_KEY", "key"),
			want: false,
		},
		{
			name: "token is also set",
			env:  devOpsEnv("ARM_OIDC_TOKEN", "assertion-jwt"),
			want: false,
		},
		{
			name: "explicit request url is also set",
			env:  devOpsEnv("ARM_OIDC_REQUEST_URL", "https://pipelines.example/token"),
			want: false,
		},
		{
			name: "github actions request token is also set",
			env:  devOpsEnv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "runner-token"),
			want: false,
		},
		{
			name: "padded service connection",
			env:  devOpsEnv(connectionEnv, " service-connection"),
			want: false,
		},
		{
			name:   "empty service connection in the backend config",
			config: backend.Config{"ado_service_connection_id": ""},
			env:    devOpsEnv(),
			want:   false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			fsys := vfs.NewMemMapFS()
			require.NoError(t, vfs.WriteFile(fsys, tokenFile, []byte("assertion-jwt"), 0o600))

			backendConfig := backend.Config{
				"client_id":            "cid",
				"container_name":       "state",
				"key":                  "service.tfstate",
				"resource_group_name":  "rg-state",
				"storage_account_name": "stateaccount",
				"subscription_id":      "00000000-0000-0000-0000-000000000000",
				"tenant_id":            "tid",
				"use_oidc":             true,
			}
			maps.Copy(backendConfig, testCase.config)

			remoteState := remotestate.New(&remotestate.Config{
				BackendName:   "azurerm",
				BackendConfig: backendConfig,
			})
			v := &venv.Venv{Env: testCase.env, FS: fsys}

			got := config.ShouldFetchDependencyOutputFromState(v, config.NewParsingContext(), remoteState)
			require.Equal(t, testCase.want, got)
		})
	}
}

func TestShouldFetchDependencyOutputFromStateAKSWorkloadIdentity(t *testing.T) {
	t.Parallel()

	const (
		flagEnv   = "ARM_USE_AKS_WORKLOAD_IDENTITY"
		clientEnv = "AZURE_CLIENT_ID"
		tenantEnv = "AZURE_TENANT_ID"
		fileEnv   = "AZURE_FEDERATED_TOKEN_FILE"
		podClient = "pod-client"
		podTenant = "pod-tenant"
	)

	const relativeTokenFile = "tokens/azure-identity-token"

	tokenDir := venvtest.Root("/var/run/secrets/azure/tokens")
	tokenFile := filepath.Join(tokenDir, "azure-identity-token")

	podEnv := func(pairs ...string) map[string]string {
		env := map[string]string{
			flagEnv:                "true",
			clientEnv:              podClient,
			tenantEnv:              podTenant,
			fileEnv:                tokenFile,
			"AZURE_AUTHORITY_HOST": "https://login.microsoftonline.com/",
		}

		for i := 0; i+1 < len(pairs); i += 2 {
			env[pairs[i]] = pairs[i+1]
		}

		return env
	}

	testCases := []struct {
		config backend.Config
		env    map[string]string
		name   string
		want   bool
	}{
		{
			name: "pod identity from the webhook",
			env:  podEnv(),
			want: true,
		},
		{
			name:   "flag in the backend config",
			config: backend.Config{"use_aks_workload_identity": true},
			env:    podEnv(flagEnv, ""),
			want:   true,
		},
		{
			name:   "flag is off in the backend config",
			config: backend.Config{"use_aks_workload_identity": false},
			env:    podEnv(),
			want:   false,
		},
		{
			name: "flag is not a boolean",
			env:  map[string]string{flagEnv: "enabled", "ARM_ACCESS_KEY": "key"},
			want: false,
		},
		{
			name: "access key without the flag",
			env:  podEnv(flagEnv, "", "ARM_ACCESS_KEY", "key"),
			want: false,
		},
		{
			name: "access key with the flag off and no pod identity",
			env:  map[string]string{flagEnv: "false", "ARM_ACCESS_KEY": "key"},
			want: true,
		},
		{
			name: "access key beside the pod identity",
			env:  podEnv("ARM_ACCESS_KEY", "key"),
			want: true,
		},
		{
			name: "no client id from the webhook",
			env:  podEnv(clientEnv, ""),
			want: false,
		},
		{
			name: "no tenant id from the webhook",
			env:  podEnv(tenantEnv, ""),
			want: false,
		},
		{
			name: "no token file from the webhook",
			env:  podEnv(fileEnv, ""),
			want: false,
		},
		{
			name: "token file does not exist",
			env:  podEnv(fileEnv, filepath.Join(tokenDir, "missing-token")),
			want: false,
		},
		{
			name: "token file is a directory",
			env:  podEnv(fileEnv, tokenDir),
			want: false,
		},
		{
			name: "token file path is relative",
			env:  podEnv(fileEnv, relativeTokenFile),
			want: false,
		},
		{
			name: "padded client id from the webhook",
			env:  podEnv(clientEnv, " "+podClient),
			want: false,
		},
		{
			name: "padded tenant id from the webhook",
			env:  podEnv(tenantEnv, podTenant+" "),
			want: false,
		},
		{
			name: "padded token file from the webhook",
			env:  podEnv(fileEnv, tokenFile+" "),
			want: false,
		},
		{
			name:   "client id names the pod identity",
			config: backend.Config{"client_id": podClient},
			env:    podEnv(),
			want:   true,
		},
		{
			name:   "client id names another identity",
			config: backend.Config{"client_id": "other-client"},
			env:    podEnv(),
			want:   false,
		},
		{
			name: "client id in the environment names another identity",
			env:  podEnv("ARM_CLIENT_ID", "other-client"),
			want: false,
		},
		{
			name:   "tenant id names the pod tenant",
			config: backend.Config{"tenant_id": podTenant},
			env:    podEnv(),
			want:   true,
		},
		{
			name:   "tenant id names another tenant",
			config: backend.Config{"tenant_id": "other-tenant"},
			env:    podEnv(),
			want:   false,
		},
		{
			name: "client secret is also set",
			env:  podEnv("ARM_CLIENT_SECRET", "secret"),
			want: false,
		},
		{
			name: "use_oidc is also on",
			config: backend.Config{
				"client_id":            podClient,
				"oidc_token_file_path": tokenFile,
				"tenant_id":            podTenant,
				"use_oidc":             true,
			},
			env:  podEnv(),
			want: false,
		},
		{
			name:   "use_msi is also on",
			config: backend.Config{"use_msi": true},
			env:    podEnv(),
			want:   false,
		},
		{
			name:   "oidc token file is also set",
			config: backend.Config{"oidc_token_file_path": tokenFile},
			env:    podEnv(),
			want:   false,
		},
		{
			name: "token proxy is set",
			env:  podEnv("AZURE_KUBERNETES_TOKEN_PROXY", "https://proxy.example"),
			want: false,
		},
		{
			name:   "azure cli is off beside the pod identity",
			config: backend.Config{"use_cli": false},
			env:    podEnv(),
			want:   true,
		},
		{
			name:   "azure cli is off without the flag",
			config: backend.Config{"use_cli": false},
			env:    map[string]string{"ARM_ACCESS_KEY": "key"},
			want:   false,
		},
		{
			name:   "azure cli setting is not a boolean",
			config: backend.Config{"use_cli": "false"},
			env:    podEnv(),
			want:   false,
		},
		{
			name: "github actions token request beside the pod identity",
			env: podEnv(
				"ACTIONS_ID_TOKEN_REQUEST_URL", "https://pipelines.example/token",
				"ACTIONS_ID_TOKEN_REQUEST_TOKEN", "runner-token",
			),
			want: true,
		},
		{
			name: "github actions token request without the flag",
			env: map[string]string{
				"ACTIONS_ID_TOKEN_REQUEST_URL":   "https://pipelines.example/token",
				"ACTIONS_ID_TOKEN_REQUEST_TOKEN": "runner-token",
				"ARM_ACCESS_KEY":                 "key",
			},
			want: false,
		},
		{
			name: "azure devops request url is also set",
			env:  podEnv("SYSTEM_OIDCREQUESTURI", "https://dev.azure.example/oidc"),
			want: false,
		},
		{
			name:   "storage key lookup without a resource group",
			config: backend.Config{"use_azuread_auth": false},
			env:    podEnv(),
			want:   false,
		},
		{
			name: "storage key lookup with a resource group and a subscription",
			config: backend.Config{
				"resource_group_name": "rg-state",
				"subscription_id":     "00000000-0000-0000-0000-000000000000",
				"use_azuread_auth":    false,
			},
			env:  podEnv(),
			want: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			fsys := vfs.NewMemMapFS()
			for _, path := range []string{tokenFile, tokenFile + " ", relativeTokenFile} {
				require.NoError(t, vfs.WriteFile(fsys, path, []byte("assertion-jwt"), 0o600))
			}

			backendConfig := backend.Config{
				"container_name":       "state",
				"key":                  "service.tfstate",
				"storage_account_name": "stateaccount",
				"use_azuread_auth":     true,
			}
			maps.Copy(backendConfig, testCase.config)

			remoteState := remotestate.New(&remotestate.Config{
				BackendName:   "azurerm",
				BackendConfig: backendConfig,
			})
			v := &venv.Venv{Env: testCase.env, FS: fsys}

			got := config.ShouldFetchDependencyOutputFromState(v, config.NewParsingContext(), remoteState)
			require.Equal(t, testCase.want, got)
		})
	}
}

func TestDependencyStateAzureAKSWorkloadIdentityReadsStateDirectly(t *testing.T) {
	t.Parallel()

	tokenFile := filepath.Join(t.TempDir(), "azure-identity-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("pod-assertion"), 0o600))

	const authority = "https://login.microsoftonline.com/pod-tenant"

	recorder := newDependencyStateRecorder(t, http.StatusOK, nil)
	recorder.respond = func(req *http.Request) *http.Response {
		headers := http.Header{"Content-Type": []string{"application/json"}}

		switch {
		case strings.HasSuffix(req.URL.Path, "/openid-configuration"):
			return vhttp.Respond(http.StatusOK, []byte(fmt.Sprintf(
				`{"issuer":"%[1]s/v2.0","authorization_endpoint":"%[1]s/oauth2/v2.0/authorize",`+
					`"token_endpoint":"%[1]s/oauth2/v2.0/token"}`,
				authority,
			)), headers)
		case strings.HasSuffix(req.URL.Path, "/token"):
			return vhttp.Respond(http.StatusOK, []byte(
				`{"token_type":"Bearer","expires_in":3600,"access_token":"pod-access-token"}`,
			), headers)
		}

		return vhttp.Respond(http.StatusOK, terraformState("from-direct"), nil)
	}

	ctx, v, pctx, configPath := prepareDependencyStateFixture(
		t,
		recorder,
		"azurerm",
		`container_name       = "state"
        key                  = "service.tfstate"
        storage_account_name = "stateaccount"
        use_azuread_auth     = true`,
		map[string]string{
			"ARM_USE_AKS_WORKLOAD_IDENTITY": "true",
			"AZURE_AUTHORITY_HOST":          "https://login.microsoftonline.com/",
			"AZURE_CLIENT_ID":               "pod-client",
			"AZURE_FEDERATED_TOKEN_FILE":    tokenFile,
			"AZURE_TENANT_ID":               "pod-tenant",
		},
		"",
	)
	require.NoError(t, vfs.WriteFile(v.FS, tokenFile, []byte("pod-assertion"), 0o600))

	cfg, err := new(config.Store).ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)
	require.NoError(t, err)
	require.Equal(t, "from-direct", cfg.Inputs["result"])
	require.Empty(t, recorder.invocations())

	requests := recorder.requestPaths()
	require.Contains(t, requests, "login.microsoftonline.com/pod-tenant/oauth2/v2.0/token")

	stateRequest := slices.Index(requests, "stateaccount.blob.core.windows.net/state/service.tfstate")
	require.NotEqual(t, -1, stateRequest)
	require.Equal(t, "Bearer pod-access-token", recorder.requestHeaders()[stateRequest].Get("Authorization"))
}

func TestDependencyStateGCSCustomerEncryptionKey(t *testing.T) {
	t.Parallel()

	encryptionKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	recorder := newDependencyStateRecorder(t, http.StatusOK, terraformState("encrypted"))
	cfg, err := parseDependencyStateFixture(
		t,
		recorder,
		"gcs",
		fmt.Sprintf(`access_token  = "test-token"
        bucket        = "state-bucket"
        encryption_key = %q`, encryptionKey),
		map[string]string{},
		"",
	)

	require.NoError(t, err)
	assert.Equal(t, "encrypted", cfg.Inputs["result"])

	headers := recorder.requestHeaders()
	require.Len(t, headers, 1)
	assert.Equal(t, "AES256", headers[0].Get("X-Goog-Encryption-Algorithm"))
	assert.Equal(t, encryptionKey, headers[0].Get("X-Goog-Encryption-Key"))
}

func TestDependencyStateDirectReadFailureFallsBackToNativeOutput(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		state  string
		status int
	}{
		{
			name:   "permission denied",
			state:  `{"error":"forbidden"}`,
			status: http.StatusForbidden,
		},
		{
			name:   "truncated JSON",
			state:  `{"version":`,
			status: http.StatusOK,
		},
		{
			name:   "non-object JSON",
			state:  `[]`,
			status: http.StatusOK,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recorder := newDependencyStateRecorder(t, testCase.status, []byte(testCase.state))
			cfg, err := parseDependencyStateFixture(
				t,
				recorder,
				"gcs",
				`access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
				map[string]string{},
				"",
			)

			require.NoError(t, err, "a direct state read failure must fall back instead of aborting")
			assert.Equal(t, "from-native-output", cfg.Inputs["result"])
			assert.Len(t, recorder.outputInvocations(), 1, "a direct state read failure must invoke OpenTofu once")
			assert.Equal(t, 1, recorder.closeCount(), "a failed state response body must be closed")
		})
	}
}

func TestDependencyStateStopsReadingAfterOutputs(t *testing.T) {
	t.Parallel()

	recorder := newDependencyStateRecorder(t, http.StatusOK, nil)
	recorder.respond = func(*http.Request) *http.Response {
		resp := vhttp.Respond(http.StatusOK, nil, nil)
		resp.Body = io.NopCloser(&readerWithTerminalError{
			data: []byte(
				`{"version":4,"outputs":{"producer_value":{"sensitive":false,"type":"string","value":"from-direct"}},"resources":`,
			),
			err: io.ErrClosedPipe,
		})

		return resp
	}

	cfg, err := parseDependencyStateFixture(
		t,
		recorder,
		"s3",
		`bucket                      = "state-bucket"
        endpoint                    = "https://s3.example.com"
        force_path_style            = true
        key                         = "service.tfstate"
        region                      = "us-east-1"
        skip_credentials_validation = true`,
		map[string]string{
			"AWS_ACCESS_KEY_ID":     "test-access-key",
			"AWS_SECRET_ACCESS_KEY": "test-secret-key",
		},
		"",
	)

	require.NoError(t, err)
	assert.Equal(t, "from-direct", cfg.Inputs["result"])
	assert.Empty(t, recorder.invocations(), "an early direct read must not invoke OpenTofu")
	assert.Equal(t, 1, recorder.closeCount(), "an early direct read must close the state body")
}

func TestDependencyStateReadsOutputsAfterResources(t *testing.T) {
	t.Parallel()

	recorder := newDependencyStateRecorder(t, http.StatusOK, []byte(
		`{"version":4,"resources":[{"mode":"managed","type":"test_resource"}],"outputs":{"producer_value":{"sensitive":false,"type":"string","value":"from-direct"}}}`,
	))
	cfg, err := parseDependencyStateFixture(
		t,
		recorder,
		"gcs",
		`access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
		map[string]string{},
		"",
	)

	require.NoError(t, err)
	assert.Equal(t, "from-direct", cfg.Inputs["result"])
	assert.Empty(t, recorder.invocations(), "a direct state read must not invoke OpenTofu")
	assert.Equal(t, 1, recorder.closeCount(), "a direct state read must close the state body")
}

func TestDependencyStateTransportFailureFallsBackToNativeOutput(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		data string
	}{
		{
			name: "while decoding outputs",
			data: `{"version":4,"outputs":`,
		},
		{
			name: "between top-level fields",
			data: `{"version":4`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recorder := newDependencyStateRecorder(t, http.StatusOK, nil)
			recorder.respond = func(*http.Request) *http.Response {
				resp := vhttp.Respond(http.StatusOK, nil, nil)
				resp.Body = io.NopCloser(&readerWithTerminalError{
					data: []byte(testCase.data),
					err:  io.ErrClosedPipe,
				})

				return resp
			}

			cfg, err := parseDependencyStateFixture(
				t,
				recorder,
				"s3",
				`bucket                      = "state-bucket"
        endpoint                    = "https://s3.example.com"
        force_path_style            = true
        key                         = "service.tfstate"
        region                      = "us-east-1"
        skip_credentials_validation = true`,
				map[string]string{
					"AWS_ACCESS_KEY_ID":     "test-access-key",
					"AWS_SECRET_ACCESS_KEY": "test-secret-key",
				},
				"",
			)

			require.NoError(t, err, "a transport failure must fall back instead of aborting")
			assert.Equal(t, "from-native-output", cfg.Inputs["result"])
			assert.Len(t, recorder.outputInvocations(), 1, "a transport failure must invoke OpenTofu once")
			assert.Equal(t, 1, recorder.closeCount(), "a failed direct read must close the state body")
		})
	}
}

func TestDependencyStateMissingDirectStateUsesMockOutputs(t *testing.T) {
	t.Parallel()

	recorder := newDependencyStateRecorder(t, http.StatusNotFound, []byte(`{"error":{"code":404,"message":"missing"}}`))
	cfg, err := parseDependencyStateFixture(
		t,
		recorder,
		"gcs",
		`access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
		map[string]string{},
		`mock_outputs = { producer_value = "from-mock" }`,
	)

	require.NoError(t, err)
	assert.Equal(t, "from-mock", cfg.Inputs["result"])
	assert.Empty(t, recorder.invocations(), "missing direct state must use mocks without invoking OpenTofu")
	assert.Equal(t, 1, recorder.closeCount(), "a missing-state response body must be closed")
}

func TestDependencyStateMissingDirectStateRequiresEligibleMockOutputs(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		dependencyExtra string
	}{
		{
			name: "no mock outputs",
		},
		{
			name: "mock outputs are not allowed",
			dependencyExtra: `mock_outputs = { producer_value = "from-mock" }
        mock_outputs_allowed_terraform_commands = ["validate"]`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recorder := newDependencyStateRecorder(t, http.StatusNotFound, []byte(`{"error":{"code":404,"message":"missing"}}`))
			ctx, v, pctx, configPath := prepareDependencyStateFixture(
				t,
				recorder,
				"gcs",
				`access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
				map[string]string{},
				testCase.dependencyExtra,
			)
			pctx.OriginalTofuCommand = "plan"
			pctx.TerraformCliArgs = iacargs.New("plan")

			s := new(config.Store)

			_, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)

			require.Error(t, err)

			var noOutputs config.TerragruntOutputTargetNoOutputs
			require.ErrorAs(t, err, &noOutputs)
			assert.Empty(t, recorder.outputInvocations(), "missing direct state must not invoke OpenTofu")
		})
	}
}

func TestDependencyStateEmptyDependencyOutputsResolvesEmptyObject(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		httpBody   string
		httpStatus int
	}{
		{
			name:       "state is missing",
			httpStatus: http.StatusNotFound,
			httpBody:   `{"error":{"code":404,"message":"missing"}}`,
		},
		{
			name:       "state has no outputs",
			httpStatus: http.StatusOK,
			httpBody:   `{"version":4,"outputs":{}}`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recorder := newDependencyStateRecorder(t, testCase.httpStatus, []byte(testCase.httpBody))
			ctx, v, pctx, configPath := prepareEmptyDependencyOutputsFixture(
				t,
				recorder,
				`dependency "producer" {
  config_path = "../producer"
}

inputs = {
  output_names = keys(dependency.producer.outputs)
}
`,
			)

			s := new(config.Store)

			cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)

			require.NoError(t, err)
			assert.Empty(t, cfg.Inputs["output_names"])
			assert.Empty(t, recorder.outputInvocations(), "a direct state read must not invoke OpenTofu")
		})
	}
}

func TestDependencyStateEmptyDependencyOutputsReportsNoOutputsForMissingOutput(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		consumer string
	}{
		{
			name: "plain dependency",
			consumer: `dependency "producer" {
  config_path = "../producer"
}

inputs = {
  result = dependency.producer.outputs.producer_value
}
`,
		},
		{
			name: "expanded dependency with a literal key",
			consumer: `dependency "upstream" {
  expansion {
    for_each = toset(["producer"])
  }

  config_path = "../${each.key}"
}

inputs = {
  result = dependency.upstream["producer"].outputs.producer_value
}
`,
		},
		{
			name: "expanded dependency with a computed key",
			consumer: `locals {
  key = "producer"
}

dependency "upstream" {
  expansion {
    for_each = toset(["producer"])
  }

  config_path = "../${each.key}"
}

inputs = {
  result = dependency.upstream[local.key].outputs.producer_value
}
`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recorder := newDependencyStateRecorder(t, http.StatusNotFound, []byte(`{"error":{"code":404,"message":"missing"}}`))
			ctx, v, pctx, configPath := prepareEmptyDependencyOutputsFixture(t, recorder, testCase.consumer)

			s := new(config.Store)

			_, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)

			var noOutputs config.TerragruntOutputTargetNoOutputs
			require.ErrorAs(t, err, &noOutputs)
		})
	}
}

func TestDependencyStateEmptyDependencyOutputsKeepsDiagnosticForUnknownOutput(t *testing.T) {
	t.Parallel()

	recorder := newDependencyStateRecorder(t, http.StatusOK, terraformState("from-state"))
	ctx, v, pctx, configPath := prepareEmptyDependencyOutputsFixture(
		t,
		recorder,
		`dependency "producer" {
  config_path = "../producer"
}

inputs = {
  result = dependency.producer.outputs.misspelled_value
}
`,
	)

	s := new(config.Store)

	_, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)

	var diags hcl.Diagnostics
	require.ErrorAs(t, err, &diags)

	var noOutputs config.TerragruntOutputTargetNoOutputs
	require.NotErrorAs(t, err, &noOutputs)
}

func TestDependencyStateEmptyDependencyOutputsKeepsMockOutputs(t *testing.T) {
	t.Parallel()

	recorder := newDependencyStateRecorder(t, http.StatusNotFound, []byte(`{"error":{"code":404,"message":"missing"}}`))
	ctx, v, pctx, configPath := prepareDependencyStateFixture(
		t,
		recorder,
		"gcs",
		`access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
		map[string]string{},
		`mock_outputs = { producer_value = "from-mock" }`,
	)

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)

	require.NoError(t, err)
	assert.Equal(t, "from-mock", cfg.Inputs["result"])
}

func TestDependencyStateAzureClientSetupFailureFallsBackWithoutMocks(t *testing.T) {
	t.Parallel()

	recorder := newDependencyStateRecorder(t, http.StatusOK, nil)
	recorder.respond = func(req *http.Request) *http.Response {
		headers := http.Header{"Content-Type": []string{"application/json"}}

		switch {
		case strings.HasSuffix(req.URL.Path, "/discovery/instance"):
			return vhttp.Respond(http.StatusOK, []byte(
				`{"tenant_discovery_endpoint":"https://login.microsoftonline.com/tenant/v2.0/.well-known/openid-configuration","metadata":[{"preferred_network":"login.microsoftonline.com","preferred_cache":"login.microsoftonline.com","aliases":["login.microsoftonline.com"]}]}`,
			), headers)
		case strings.HasSuffix(req.URL.Path, "/openid-configuration"):
			return vhttp.Respond(http.StatusOK, []byte(
				`{"token_endpoint":"https://login.microsoftonline.com/tenant/oauth2/v2.0/token","issuer":"https://login.microsoftonline.com/tenant/v2.0","authorization_endpoint":"https://login.microsoftonline.com/tenant/oauth2/v2.0/authorize"}`,
			), headers)
		case strings.HasSuffix(req.URL.Path, "/token"):
			return vhttp.Respond(http.StatusOK, []byte(
				`{"token_type":"Bearer","expires_in":3600,"access_token":"test-token"}`,
			), headers)
		}

		headers.Set("X-Ms-Error-Code", "ResourceGroupNotFound")

		return vhttp.Respond(http.StatusNotFound, []byte(
			`{"error":{"code":"ResourceGroupNotFound","message":"missing resource group"}}`,
		), headers)
	}

	cfg, err := parseDependencyStateFixture(
		t,
		recorder,
		"azurerm",
		`client_id            = "client"
        client_secret        = "secret"
        container_name       = "state"
        key                  = "service.tfstate"
        resource_group_name  = "missing-group"
        storage_account_name = "stateaccount"
        subscription_id      = "subscription"
        tenant_id            = "tenant"`,
		map[string]string{},
		`mock_outputs = { producer_value = "from-mock" }`,
	)

	require.NoError(t, err, "a client setup failure must fall back instead of aborting")
	assert.Equal(t, "from-native-output", cfg.Inputs["result"], "the fallback must not substitute mock outputs")
	assert.Len(t, recorder.outputInvocations(), 1, "a client setup failure must invoke OpenTofu once")
	requests := recorder.requestPaths()
	assert.True(t, slices.ContainsFunc(requests, func(request string) bool {
		return strings.Contains(request, "/listKeys")
	}), "the direct read must reach the ARM key lookup")
	assert.False(t, slices.ContainsFunc(requests, func(request string) bool {
		return strings.Contains(request, ".blob.core.windows.net")
	}), "a failed ARM lookup must not reach blob storage")
}

func TestDependencyStateEncryptedDirectStateFallsBackToNativeOutput(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		state string
	}{
		{
			name:  "envelope first",
			state: `{"encrypted_data":"Y2lwaGVydGV4dA==","encryption_version":"v0","meta":{"key_provider.pbkdf2.default":{"salt":"c2FsdA=="}}}`,
		},
		{
			name:  "envelope after metadata",
			state: `{"serial":3,"lineage":"6d4c9f18","meta":{"key_provider.pbkdf2.default":{"salt":"c2FsdA=="}},"encryption_version":"v0","encrypted_data":"Y2lwaGVydGV4dA=="}`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recorder := newDependencyStateRecorder(t, http.StatusOK, []byte(testCase.state))
			cfg, err := parseDependencyStateFixture(
				t,
				recorder,
				"gcs",
				`access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
				map[string]string{},
				`mock_outputs = { producer_value = "from-mock" }`,
			)

			require.NoError(t, err)
			assert.Equal(t, "from-native-output", cfg.Inputs["result"])
			assert.Len(t, recorder.outputInvocations(), 1, "encrypted direct state must invoke OpenTofu once")
			assert.Equal(t, 1, recorder.closeCount(), "an encrypted state response body must be closed")
		})
	}
}

func TestDependencyStateRenderDirectReadFailureUsesMockOutputs(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		command string
		state   string
	}{
		{
			name:    "render encrypted state",
			command: "render",
			state:   `{"encrypted_data":"Y2lwaGVydGV4dA==","encryption_version":"v0"}`,
		},
		{
			name:    "render-json malformed state",
			command: "render-json",
			state:   `not-json`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			recorder := newDependencyStateRecorder(t, http.StatusOK, []byte(testCase.state))
			ctx, v, pctx, configPath := prepareDependencyStateFixture(
				t,
				recorder,
				"gcs",
				`access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
				map[string]string{},
				`mock_outputs = { producer_value = "from-mock" }`,
			)
			pctx.TerraformCliArgs = iacargs.New(testCase.command)

			s := new(config.Store)

			cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)

			require.NoError(t, err)
			assert.Equal(t, "from-mock", cfg.Inputs["result"])
			assert.Empty(t, recorder.outputInvocations(), "render must not invoke OpenTofu after a direct-read failure")
		})
	}
}

func TestDependencyStateEncryptedFallbackUsesRelativeDataDirInitFolder(t *testing.T) {
	t.Parallel()

	recorder := newDependencyStateRecorder(t, http.StatusOK, []byte(
		`{"encrypted_data":"Y2lwaGVydGV4dA==","encryption_version":"v0"}`,
	))
	ctx, v, pctx, configPath := prepareDependencyStateFixture(
		t,
		recorder,
		"gcs",
		`access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
		map[string]string{"TF_DATA_DIR": ".tf_data"},
		"",
	)

	l := logger.CreateLogger()

	// The fallback must run in the initialized unit so a relative TF_DATA_DIR retains its workspace.
	producerDir := venvtest.Root("/repo/producer")
	source, err := tf.NewSource(
		l,
		v.FS,
		".",
		filepath.Join(producerDir, util.TerragruntCacheDir),
		producerDir,
		false,
	)
	require.NoError(t, err)

	dataDir := filepath.Join(source.WorkingDir, ".tf_data")
	require.NoError(t, v.FS.MkdirAll(dataDir, 0o700))
	require.NoError(
		t,
		vfs.WriteFile(v.FS, filepath.Join(dataDir, "environment"), []byte("production"), 0o600),
	)

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, l, v, pctx, configPath)

	require.NoError(t, err)
	assert.Equal(t, "from-native-output", cfg.Inputs["result"])

	assert.True(t, slices.ContainsFunc(recorder.requestPaths(), func(request string) bool {
		return strings.Contains(request, "production.tfstate")
	}), "the direct read must target the selected workspace")

	outputs := recorder.outputInvocations()
	require.Len(t, outputs, 1, "the encrypted state must invoke OpenTofu output once")
	assert.Equal(
		t,
		source.WorkingDir,
		outputs[0].Dir,
		"the encrypted-state fallback must run output in the init folder so OpenTofu selects the workspace",
	)
}

type dependencyStateRecorder struct {
	respond    responder
	httpBody   []byte
	requests   []string
	headers    []http.Header
	execs      []vexec.Invocation
	mu         sync.Mutex
	httpStatus int
	closes     int
}

func newDependencyStateRecorder(t *testing.T, status int, body []byte) *dependencyStateRecorder {
	t.Helper()

	return &dependencyStateRecorder{httpStatus: status, httpBody: body}
}

func (r *dependencyStateRecorder) httpClient() vhttp.Client {
	return vhttp.NewMemClient(func(_ context.Context, req *http.Request) (*http.Response, error) {
		r.mu.Lock()
		r.requests = append(r.requests, req.URL.Host+req.URL.Path)
		r.headers = append(r.headers, req.Header.Clone())
		r.mu.Unlock()

		resp := vhttp.Respond(r.httpStatus, r.httpBody, nil)
		if r.respond != nil {
			resp = r.respond(req)
		}

		resp.Body = &trackingReadCloser{
			ReadCloser: resp.Body,
			onClose: func() {
				r.mu.Lock()
				r.closes++
				r.mu.Unlock()
			},
		}

		return resp, nil
	})
}

func (r *dependencyStateRecorder) exec() vexec.Exec {
	return vexec.NewMemExec(func(_ context.Context, inv vexec.Invocation) vexec.Result {
		r.mu.Lock()
		r.execs = append(r.execs, inv)
		r.mu.Unlock()

		if slices.Contains(inv.Args, "output") {
			return vexec.Result{Stdout: terraformOutput("from-native-output")}
		}

		return vexec.Result{}
	})
}

func (r *dependencyStateRecorder) requestPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.requests)
}

func (r *dependencyStateRecorder) invocations() []vexec.Invocation {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.execs)
}

func (r *dependencyStateRecorder) outputInvocations() []vexec.Invocation {
	invocations := r.invocations()

	return slices.DeleteFunc(invocations, func(invocation vexec.Invocation) bool {
		return !slices.Contains(invocation.Args, "output")
	})
}

func (r *dependencyStateRecorder) requestHeaders() []http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.headers)
}

func (r *dependencyStateRecorder) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.closes
}

type trackingReadCloser struct {
	io.ReadCloser
	onClose func()
}

func (r *trackingReadCloser) Close() error {
	r.onClose()

	return r.ReadCloser.Close()
}

type readerWithTerminalError struct {
	err  error
	data []byte
}

func (r *readerWithTerminalError) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}

	n := copy(p, r.data)
	r.data = r.data[n:]

	return n, nil
}

func parseDependencyStateFixture(
	t *testing.T,
	recorder *dependencyStateRecorder,
	backend string,
	backendConfig string,
	env map[string]string,
	dependencyExtra string,
) (*config.TerragruntConfig, error) {
	t.Helper()

	ctx, v, pctx, configPath := prepareDependencyStateFixture(
		t,
		recorder,
		backend,
		backendConfig,
		env,
		dependencyExtra,
	)

	s := new(config.Store)

	return s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)
}

func prepareDependencyStateFixture(
	t *testing.T,
	recorder *dependencyStateRecorder,
	backend string,
	backendConfig string,
	env map[string]string,
	dependencyExtra string,
) (context.Context, *venv.Venv, *config.ParsingContext, string) {
	t.Helper()

	var (
		consumerPath = venvtest.Root("/repo/consumer/terragrunt.hcl")
		producerPath = venvtest.Root("/repo/producer/terragrunt.hcl")
	)

	effectiveEnv := maps.Clone(env)
	if effectiveEnv == nil {
		effectiveEnv = map[string]string{}
	}

	v := venv.MemVenv().
		WithEnv(effectiveEnv).
		WithExec(recorder.exec()).
		WithHTTP(recorder.httpClient())

	for _, dir := range []string{filepath.Dir(consumerPath), filepath.Dir(producerPath)} {
		require.NoError(t, v.FS.MkdirAll(dir, 0o700))
	}

	producer := fmt.Sprintf(`remote_state {
  backend = %q
  config = {
%s
  }
}
`, backend, backendConfig)
	consumer := fmt.Sprintf(`dependency "producer" {
  config_path = "../producer"
  %s
}

inputs = {
  result = dependency.producer.outputs.producer_value
}
`, dependencyExtra)

	require.NoError(t, vfs.WriteFile(v.FS, producerPath, []byte(producer), 0o600))
	require.NoError(t, vfs.WriteFile(v.FS, consumerPath, []byte(consumer), 0o600))

	ctx, pctx := newTestParsingContext(t, consumerPath)
	ctx = config.WithCaches(ctx)
	pctx.OriginalTerragruntConfigPath = consumerPath

	return ctx, v, pctx, consumerPath
}

// prepareEmptyDependencyOutputsFixture is [prepareDependencyStateFixture] with a plan command and consumer as
// the consumer's config.
func prepareEmptyDependencyOutputsFixture(
	t *testing.T,
	recorder *dependencyStateRecorder,
	consumer string,
) (context.Context, *venv.Venv, *config.ParsingContext, string) {
	t.Helper()

	ctx, v, pctx, configPath := prepareDependencyStateFixture(
		t,
		recorder,
		"gcs",
		`access_token = "test-token"
        bucket       = "state-bucket"
        prefix       = "environment/service"`,
		map[string]string{},
		"",
	)
	pctx.OriginalTofuCommand = "plan"
	pctx.TerraformCliArgs = iacargs.New("plan")

	require.NoError(t, vfs.WriteFile(v.FS, configPath, []byte(consumer), 0o600))

	return ctx, v, pctx, configPath
}

func terraformState(value string) []byte {
	return []byte(fmt.Sprintf(
		`{"version":4,"outputs":{"producer_value":{"sensitive":false,"type":"string","value":%q}}}`,
		value,
	))
}

func terraformOutput(value string) []byte {
	return []byte(fmt.Sprintf(
		`{"producer_value":{"sensitive":false,"type":"string","value":%q}}`,
		value,
	))
}
