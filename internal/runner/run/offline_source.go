package run

import (
	"context"

	"github.com/gruntwork-io/terragrunt/internal/cas"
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

// PendingCASSource returns the source that [DownloadTerraformSource] would
// fetch through the CAS for source under opts and cfg, and reports whether
// the download would fetch it at all. It would not for a local source, or
// when opts.DownloadDir already holds the current version of the source and
// opts.SourceUpdate is unset.
func PendingCASSource(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	source string,
	opts *Options,
	cfg *runcfg.RunConfig,
) (*tf.Source, bool, error) {
	source = tf.RewriteLegacyGCSPublicSource(ctx, l, source, opts.StrictControls)

	source, err := resolveTerraformModuleVersion(ctx, l, v, source, opts, cfg)
	if err != nil {
		return nil, false, err
	}

	src, err := tf.NewSource(
		l,
		v.FS,
		source,
		opts.DownloadDir,
		opts.UnitDir,
		opts.Experiments.Evaluate(experiment.Symlinks),
	)
	if err != nil {
		return nil, false, err
	}

	if tf.IsLocalSource(src.CanonicalSourceURL) {
		return nil, false, nil
	}

	if err := requireOSFilesystemForSource(v.FS, src); err != nil {
		return nil, false, err
	}

	if opts.SourceUpdate {
		return src, true, nil
	}

	current, err := AlreadyHaveLatestCode(l, v, src, opts, ModuleCopyOptions(opts, cfg)...)
	if err != nil {
		return nil, false, err
	}

	return src, !current, nil
}

// CheckSourceOffline fetches src from the local CAS store, as a download of it
// under --cas-offline would, into a scratch directory under opts.DownloadDir
// that it removes before returning. It never contacts a remote, whatever
// opts.CASOffline and opts.CASRefresh say.
func CheckSourceOffline(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	src *tf.Source,
	opts *Options,
	mutable bool,
) (err error) {
	if err := v.FS.MkdirAll(opts.DownloadDir, cas.DefaultDirPerms); err != nil {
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

	scratch := *src
	scratch.DownloadDir = scratchDir

	offlineOpts := opts.Clone()
	offlineOpts.CASOffline = true
	offlineOpts.CASRefresh = false

	_, err = tryCASDownload(ctx, l, v, &scratch, offlineOpts, mutable)

	return err
}
