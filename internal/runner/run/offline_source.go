package run

import (
	"context"

	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// offlineCheckDirPrefix names the scratch directory [CheckSourceOffline]
// fetches into.
const offlineCheckDirPrefix = "offline-check-"

// CheckSourceOffline fetches source through the CAS, as a unit's download
// would under --cas-offline, into a scratch directory under opts.DownloadDir
// that it removes before returning. A local source is not checked. Callers
// set opts.CASOffline: without it, the fetch may contact the remote.
func CheckSourceOffline(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	source string,
	opts *Options,
	cfg *runcfg.RunConfig,
) (err error) {
	source = tf.RewriteLegacyGCSPublicSource(ctx, l, source, opts.StrictControls)

	source, err = resolveTerraformModuleVersion(ctx, l, v, source, opts, cfg)
	if err != nil {
		return err
	}

	const ownerReadWriteExecutePerms = 0o700

	if err := v.FS.MkdirAll(opts.DownloadDir, ownerReadWriteExecutePerms); err != nil {
		return err
	}

	scratchDir, err := vfs.MkdirTemp(v.FS, opts.DownloadDir, offlineCheckDirPrefix)
	if err != nil {
		return err
	}

	defer func() {
		if removeErr := v.FS.RemoveAll(scratchDir); removeErr != nil && err == nil {
			err = removeErr
		}
	}()

	src, err := tf.NewSource(l, v.FS, source, scratchDir, opts.UnitDir, opts.Experiments.Evaluate(experiment.Symlinks))
	if err != nil {
		return err
	}

	if tf.IsLocalSource(src.CanonicalSourceURL) {
		return nil
	}

	if err := requireOSFilesystemForSource(v.FS, src); err != nil {
		return err
	}

	_, err = tryCASDownload(ctx, l, v, src, opts, cfg.Terraform.Mutable)

	return err
}
