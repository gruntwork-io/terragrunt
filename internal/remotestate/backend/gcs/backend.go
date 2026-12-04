// Package gcs represents GCS backend for interacting with remote state.
package gcs

import (
	"context"
	"fmt"
	"path"

	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend"
	"github.com/gruntwork-io/terragrunt/internal/shell"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

const (
	// BackendName is the remote_state backend value this backend handles.
	BackendName = "gcs"

	defaultTfState = "default.tfstate"
)

var _ backend.Backend = new(Backend)

// Backend bootstraps, migrates, and deletes remote state stored in a GCS bucket.
type Backend struct {
	*backend.CommonBackend
}

// NewBackend returns the gcs [Backend].
func NewBackend() *Backend {
	return &Backend{
		CommonBackend: backend.NewCommonBackend(BackendName),
	}
}

// NeedsBootstrap returns true if the GCS bucket specified in the given config does not exist or if the bucket
// exists but versioning is not enabled.
//
// Returns true if:
//
// 1. Any of the existing backend settings are different than the current config
// 2. The configured GCS bucket does not exist
func (backend *Backend) NeedsBootstrap(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	backendConfig backend.Config,
	opts *backend.Options,
) (bool, error) {
	extGCSCfg, err := Config(backendConfig).ExtendedGCSConfig()
	if err != nil {
		return false, err
	}

	var (
		gcsCfg     = &extGCSCfg.RemoteStateConfigGCS
		bucketName = gcsCfg.Bucket
	)

	client, err := NewClient(ctx, v, extGCSCfg, opts)
	if err != nil {
		return false, err
	}

	defer func() {
		if err := client.Close(); err != nil {
			l.Warnf("Error closing GCS client: %v", err)
		}
	}()

	exists, err := client.DoesGCSBucketExist(ctx, bucketName)
	if err != nil {
		return false, err
	}

	return !exists, nil
}

// Bootstrap the remote state GCS bucket specified in the given config. This function will validate the config
// parameters, create the GCS bucket if it doesn't already exist, and check that versioning is enabled.
func (backend *Backend) Bootstrap(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	backendConfig backend.Config,
	opts *backend.Options,
) error {
	extGCSCfg, err := Config(backendConfig).ExtendedGCSConfig()
	if err != nil {
		return err
	}

	client, err := NewClient(ctx, v, extGCSCfg, opts)
	if err != nil {
		return err
	}

	defer func() {
		if err := client.Close(); err != nil {
			l.Warnf("Error closing GCS client: %v", err)
		}
	}()

	var (
		gcsCfg     = &extGCSCfg.RemoteStateConfigGCS
		bucketName = gcsCfg.Bucket
	)

	// ensure that only one goroutine can initialize bucket
	mu := backend.GetBucketMutex(bucketName)

	mu.Lock()
	defer mu.Unlock()

	if backend.IsConfigInited(gcsCfg) {
		l.Debugf(
			"%s bucket %s has already been confirmed to be initialized, skipping initialization checks",
			backend.Name(),
			bucketName,
		)

		return nil
	}

	// If bucket is specified and skip_bucket_creation is false then check if Bucket needs to be created
	if !extGCSCfg.SkipBucketCreation && bucketName != "" {
		if err := client.CreateGCSBucketIfNecessary(ctx, l, v, bucketName, opts); err != nil {
			return err
		}
	}
	// If bucket is specified and skip_bucket_versioning is false then warn user if versioning is disabled on bucket
	if !extGCSCfg.SkipBucketVersioning && bucketName != "" {
		if _, err := client.CheckIfGCSVersioningEnabled(ctx, l, bucketName); err != nil {
			return err
		}
	}

	backend.MarkConfigInited(gcsCfg)

	return nil
}

// IsVersionControlEnabled returns true if version control for gcs bucket is enabled.
func (backend *Backend) IsVersionControlEnabled(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	backendConfig backend.Config,
	opts *backend.Options,
) (bool, error) {
	extGCSCfg, err := Config(backendConfig).ExtendedGCSConfig()
	if err != nil {
		return false, err
	}

	var bucketName = extGCSCfg.RemoteStateConfigGCS.Bucket

	client, err := NewClient(ctx, v, extGCSCfg, opts)
	if err != nil {
		return false, err
	}

	return client.CheckIfGCSVersioningEnabled(ctx, l, bucketName)
}

// Migrate moves the default.tfstate object under the source config's prefix to the destination config's bucket
// and prefix. It does nothing when the source object does not exist.
//
// Returns an error when the destination object already exists.
func (backend *Backend) Migrate(
	ctx context.Context,
	l log.Logger,
	srcV, _ *venv.Venv,
	srcBackendConfig, dstBackendConfig backend.Config,
	opts *backend.Options,
) error {
	srcExtGCSCfg, err := Config(srcBackendConfig).ExtendedGCSConfig()
	if err != nil {
		return err
	}

	dstExtGCSCfg, err := Config(dstBackendConfig).ExtendedGCSConfig()
	if err != nil {
		return err
	}

	var (
		srcBucketName = srcExtGCSCfg.RemoteStateConfigGCS.Bucket
		srcBucketKey  = path.Join(srcExtGCSCfg.RemoteStateConfigGCS.Prefix, defaultTfState)

		dstBucketName = dstExtGCSCfg.RemoteStateConfigGCS.Bucket
		dstBucketKey  = path.Join(dstExtGCSCfg.RemoteStateConfigGCS.Prefix, defaultTfState)
	)

	client, err := NewClient(ctx, srcV, srcExtGCSCfg, opts)
	if err != nil {
		return err
	}

	return client.MoveGCSObjectIfNecessary(
		ctx,
		l,
		srcBucketName,
		srcBucketKey,
		dstBucketName,
		dstBucketKey,
	)
}

// Delete deletes the remote state specified in the given config.
func (backend *Backend) Delete(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	backendConfig backend.Config,
	opts *backend.Options,
) error {
	extGCSCfg, err := Config(backendConfig).ExtendedGCSConfig()
	if err != nil {
		return err
	}

	var (
		bucketName = extGCSCfg.RemoteStateConfigGCS.Bucket
		prefix     = extGCSCfg.RemoteStateConfigGCS.Prefix
	)

	client, err := NewClient(ctx, v, extGCSCfg, opts)
	if err != nil {
		return err
	}

	prompt := fmt.Sprintf(
		"GCS bucket %s objects with prefix %s will be deleted. Do you want to continue?",
		bucketName,
		prefix,
	)
	if yes, err := shell.PromptUserForYesNo(ctx, l, v, prompt, opts.NonInteractive); err != nil {
		return err
	} else if yes {
		return client.DeleteGCSObjectIfNecessary(ctx, l, bucketName, prefix)
	}

	return nil
}

// DeleteBucket deletes the entire bucket specified in the given config.
func (backend *Backend) DeleteBucket(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	backendConfig backend.Config,
	opts *backend.Options,
) error {
	extGCSCfg, err := Config(backendConfig).ExtendedGCSConfig()
	if err != nil {
		return err
	}

	client, err := NewClient(ctx, v, extGCSCfg, opts)
	if err != nil {
		return err
	}

	var bucketName = extGCSCfg.RemoteStateConfigGCS.Bucket

	prompt := fmt.Sprintf(
		"GCS bucket %s will be completely deleted. Do you want to continue?",
		bucketName,
	)
	if yes, err := shell.PromptUserForYesNo(ctx, l, v, prompt, opts.NonInteractive); err != nil {
		return err
	} else if yes {
		return client.DeleteGCSBucketIfNecessary(ctx, l, bucketName)
	}

	return nil
}

// GetTFInitArgs returns the subset of the given config that should be passed to terraform init
// when initializing the remote state.
func (backend *Backend) GetTFInitArgs(config backend.Config) map[string]any {
	return Config(config).GetTFInitArgs()
}
