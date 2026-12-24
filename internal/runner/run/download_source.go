package run

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/internal/report"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/spinner"
	"github.com/gruntwork-io/terragrunt/internal/strict/controls"
	"github.com/gruntwork-io/terragrunt/internal/telemetry"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// ErrNonOSFilesystem is returned when a source can only be fetched by a getter
// that bypasses the venv filesystem. See [requireOSFilesystemForSource].
var ErrNonOSFilesystem = errors.New("download requires an OS-backed filesystem")

// ErrNilSource is the panic value [requireOSFilesystemForSource] raises when
// handed a nil source. Sources are built by [tf.NewSource], whose error every
// caller checks first, so a nil arriving here is a programming mistake rather
// than a condition to recover from.
var ErrNilSource = errors.New("terraform source is required but nil")

// ModuleManifestName is the manifest for files copied from terragrunt module folder (i.e., the folder that contains the current terragrunt.hcl).
const (
	ModuleManifestName = ".terragrunt-module-manifest"

	// ModuleInitRequiredFile is a file to indicate that init should be executed.
	ModuleInitRequiredFile = ".terragrunt-init-required"

	tfLintConfig = ".tflint.hcl"

	fileURIScheme = "file://"
)

// DownloadTerraformSource downloads the given source URL, which should use Terraform's module source syntax,
// into a temporary folder, then:
// 1. Check if module directory exists in temporary folder
// 2. Copy the contents of opts.UnitDir into the temporary folder.
// 3. Return a clone whose CacheDir points at the temporary folder.
//
// See the NewTerraformSource method for how we determine the temporary folder so we can reuse it across multiple
// runs of Terragrunt to avoid downloading everything from scratch every time.
func DownloadTerraformSource(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	source string,
	opts *Options,
	cfg *runcfg.RunConfig,
	r *report.Report,
) (*Options, error) {
	walkWithSymlinks := opts.Experiments.Evaluate(experiment.Symlinks)

	source = tf.RewriteLegacyGCSPublicSource(ctx, l, source, opts.StrictControls)

	source, err := resolveTerraformModuleVersion(ctx, l, v, source, opts, cfg)
	if err != nil {
		return nil, err
	}

	terraformSource, err := tf.NewSource(
		l,
		v.FS,
		source,
		opts.DownloadDir,
		opts.UnitDir,
		walkWithSymlinks,
	)
	if err != nil {
		return nil, err
	}

	if err := requireOSFilesystemForSource(v.FS, terraformSource); err != nil {
		return nil, err
	}

	// Serialize concurrent downloads to the same cache directory. Without this,
	// manifest.Clean() in one goroutine can delete files while another goroutine
	// is checking for them (e.g. during CheckFolderContainsTerraformCode).
	rawLock, _ := sourceChangeLocks.LoadOrStore(terraformSource.DownloadDir, &sync.Mutex{})
	dirLock := rawLock.(*sync.Mutex)
	shownDir := util.RelPathForLog(opts.RootWorkingDir, terraformSource.DownloadDir, opts.LogShowAbsPaths)

	if err := spinner.ShowAfter(ctx, l, spinner.Messages{
		Working: "Acquiring lock on " + shownDir + "...",
		Done:    "Acquired lock on " + shownDir,
	}, func() error {
		dirLock.Lock()

		return ctx.Err()
	}); err != nil {
		dirLock.Unlock()

		return nil, err
	}

	defer dirLock.Unlock()

	downloaded, err := DownloadTerraformSourceIfNecessary(ctx, l, v, terraformSource, opts, cfg, r)
	if err != nil {
		return nil, err
	}

	// When no download was needed (AlreadyHaveLatestCode=true) and the source
	// directory IS the working directory (source="."), skip the module copy: the
	// version hash incorporates the mod times of every file the copy would
	// deliver, so no relevant files have changed and the cache already has the
	// correct content from a previous run. Skipping avoids manifest.Clean()
	// deleting files that a concurrent goroutine expects to exist.
	//
	// When the source is a different directory (local or remote), the module copy
	// overlays working-dir files on top of the downloaded source. These files may
	// change independently of the source version hash, so the copy must always run.
	sourceIsWorkingDir := tf.IsLocalSource(terraformSource.CanonicalSourceURL) &&
		filepath.Clean(terraformSource.CanonicalSourceURL.Path) == filepath.Clean(opts.UnitDir)
	needsModuleCopy := downloaded || !sourceIsWorkingDir

	if needsModuleCopy {
		l.Debugf(
			"Copying files from %s into %s",
			util.RelPathForLog(opts.UnitDir, opts.UnitDir, opts.LogShowAbsPaths),
			util.RelPathForLog(
				opts.RootWorkingDir,
				terraformSource.WorkingDir,
				opts.LogShowAbsPaths,
			),
		)

		copyOpts := ModuleCopyOptions(opts, cfg)

		err = telemetry.TelemeterFromContext(ctx).
			Collect(ctx, l, "copy_folder_contents", map[string]any{
				"src":  opts.UnitDir,
				"dest": terraformSource.WorkingDir,
			}, func(_ context.Context, l log.Logger) error {
				return util.CopyFolderContents(
					l,
					v.FS,
					opts.UnitDir,
					terraformSource.WorkingDir,
					ModuleManifestName,
					copyOpts...)
			})
		if err != nil {
			return nil, err
		}
	}

	l, updatedOpts, err := opts.CloneWithConfigPath(l, opts.TerragruntConfigPath)
	if err != nil {
		return nil, err
	}

	l.Debugf(
		"Setting working directory to %s",
		util.RelPathForLog(
			opts.RootWorkingDir,
			terraformSource.WorkingDir,
			opts.LogShowAbsPaths,
		),
	)
	updatedOpts.CacheDir = terraformSource.WorkingDir

	return updatedOpts, nil
}

// requireOSFilesystemForSource rejects sources whose getter cannot honor a
// virtual filesystem. The file and oci getters read and write through the
// filesystem they are handed; every other protocol either shells out (git,
// hg, smb) or writes through os, so on a virtual filesystem it would silently
// touch the real disk.
//
// A tfr source is rejected because the registry answers with an archive or
// git address, which the http or git getter then fetches.
//
// A cas:: source is rejected because the store it reads and writes is a real
// git repository on disk, which is why
// [github.com/gruntwork-io/terragrunt/internal/cas] refuses a non-OS
// filesystem itself.
//
// It panics with [ErrNilSource] on a nil source, so the contract fails where
// it is broken rather than at whichever field is read first.
func requireOSFilesystemForSource(fsys vfs.FS, src *tf.Source) error {
	if src == nil {
		panic(ErrNilSource)
	}

	if vfs.IsOSFS(fsys) {
		return nil
	}

	if tf.IsLocalSource(src.CanonicalSourceURL) {
		return nil
	}

	if src.CanonicalSourceURL.Scheme == getter.SchemeOCI {
		return nil
	}

	return ErrNonOSFilesystem
}

// ModuleCopyOptions returns the copy options for the module copy into the
// cache working directory. The source version hash uses the same options so it
// covers exactly the files a copy would deliver: when the source directory is
// the working directory, the module copy is skipped whenever the hash is
// unchanged, so any file the hash ignored must be one no copy would refresh.
func ModuleCopyOptions(opts *Options, cfg *runcfg.RunConfig) []util.CopyOption {
	// Always include the .tflint.hcl file, if it exists
	includeInCopy := slices.Concat(cfg.Terraform.IncludeInCopy, []string{tfLintConfig})

	copyOpts := []util.CopyOption{
		util.WithIncludeInCopy(includeInCopy...),
		util.WithExcludeFromCopy(cfg.Terraform.ExcludeFromCopy...),
	}
	if controls.IsFastCopyEnabled(opts.StrictControls) {
		copyOpts = append(copyOpts, util.WithFastCopy())
	}

	if opts.Experiments.Evaluate(experiment.Symlinks) {
		copyOpts = append(copyOpts, util.WithSymlinkedGlobRoots())
	}

	return copyOpts
}

// resolveTerraformModuleVersion rewrites a config-provided tfr:// source to pin
// the exact version that satisfies the terraform block's `version` constraint.
// A --source / TG_SOURCE override is a bare URL that must carry an exact pin
// itself, so a constraint there is rejected rather than resolved.
func resolveTerraformModuleVersion(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	source string,
	opts *Options,
	cfg *runcfg.RunConfig,
) (string, error) {
	if getter.SourceHasVersionConstraint(source) {
		return "", SourceVersionConstraintErr{Source: source}
	}

	if opts.Source != "" {
		return source, nil
	}

	constraint := cfg.Terraform.Version
	if constraint == "" {
		return source, nil
	}

	sourceURL, err := url.Parse(source)
	if err != nil {
		return "", err
	}

	if sourceURL.Scheme != getter.SchemeTFR {
		l.Debugf(
			"Ignoring version constraint %q: source %q is not a tfr:// registry URL",
			constraint,
			source,
		)

		return source, nil
	}

	pinned, err := ModuleVersionResolverFromContext(ctx, v).Pin(
		ctx,
		l,
		opts.TofuImplementation,
		source,
		constraint,
	)
	if err != nil {
		return "", err
	}

	l.Debugf("Resolved version constraint %q for source %s to %s", constraint, source, pinned)

	return pinned, nil
}

// SourceVersionConstraintErr is returned when a tfr:// source pins its module
// with a version constraint in the ?version= query instead of an exact version.
type SourceVersionConstraintErr struct {
	Source string
}

func (e SourceVersionConstraintErr) Error() string {
	return fmt.Sprintf(
		"the source %q sets a version constraint in its ?version= query, which accepts an exact version only; express a constraint with the terraform block's version attribute instead.",
		e.Source,
	)
}

// DownloadTerraformSourceIfNecessary downloads the specified TerraformSource if the latest code hasn't already been
// downloaded. It returns true if a download was performed, or false if the existing cache was up to date.
//
// Returns [ErrNonOSFilesystem] when the source needs a getter that cannot
// honor v.FS; see [requireOSFilesystemForSource].
func DownloadTerraformSourceIfNecessary(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	terraformSource *tf.Source,
	opts *Options,
	cfg *runcfg.RunConfig,
	r *report.Report,
) (bool, error) {
	if err := requireOSFilesystemForSource(v.FS, terraformSource); err != nil {
		return false, err
	}

	copyOpts := ModuleCopyOptions(opts, cfg)

	if opts.SourceUpdate {
		l.Debugf(
			"The --source-update flag is set, so deleting the temporary folder %s before downloading source.",
			terraformSource.DownloadDir,
		)

		if err := v.FS.RemoveAll(terraformSource.DownloadDir); err != nil {
			return false, err
		}
	} else {
		alreadyLatest, err := AlreadyHaveLatestCode(l, v, terraformSource, opts, copyOpts...)
		if err != nil {
			return false, err
		}

		if alreadyLatest {
			if err := ValidateWorkingDir(v.FS, terraformSource); err != nil {
				return false, err
			}

			l.Debugf(
				"%s files in %s are up to date. Will not download again.",
				opts.TofuImplementation,
				util.RelPathForLog(
					opts.RootWorkingDir,
					terraformSource.WorkingDir,
					opts.LogShowAbsPaths,
				),
			)

			return false, nil
		}
	}

	var previousVersion = ""
	// read previous source version
	// https://github.com/gruntwork-io/terragrunt/issues/1921
	versionFileInfo, err := vfs.Lstat(v.FS, terraformSource.VersionFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	previousVersionUnknown := err == nil && !versionFileInfo.Mode().IsRegular()

	if err == nil && !previousVersionUnknown {
		previousVersion, err = readVersionFile(v.FS, terraformSource)
		if err != nil {
			return false, err
		}
	}

	// When downloading source, we need to process any hooks waiting on `init-from-module`. Therefore, we clone the
	// options struct, set the command to the value the hooks are expecting, and run the download action surrounded by
	// before and after hooks (if any).
	l, optsForDownload, err := opts.CloneWithConfigPath(l, opts.TerragruntConfigPath)
	if err != nil {
		return false, err
	}

	optsForDownload.TerraformCommand = tf.CommandNameInitFromModule

	downloadErr := RunActionWithHooks(
		ctx,
		l,
		v,
		"download source",
		optsForDownload,
		cfg,
		r,
		func(childCtx context.Context) error {
			sourceURL := util.RelPathForLog(
				opts.RootWorkingDir,
				strings.TrimPrefix(redact.NewURL(terraformSource.CanonicalSourceURL.String()).String(), fileURIScheme),
				opts.LogShowAbsPaths,
			)

			return spinner.ShowAfter(
				childCtx,
				l,
				spinner.Messages{
					Working: "Downloading source from " + sourceURL + "...",
					Done:    "Downloaded source from " + sourceURL,
					Started: true,
				},
				func() error {
					return downloadSource(childCtx, l, v, terraformSource, opts, cfg, r)
				},
			)
		},
	)
	if downloadErr != nil {
		return false, DownloadingTerraformSourceErr{
			ErrMsg: downloadErr,
			URL:    redact.NewURL(terraformSource.CanonicalSourceURL.String()),
		}
	}

	if err := terraformSource.WriteVersionFile(l, v.FS, copyOpts...); err != nil {
		return false, err
	}

	if err := ValidateWorkingDir(v.FS, terraformSource); err != nil {
		return false, err
	}

	currentVersion, err := terraformSource.EncodeSourceVersion(l, v.FS, copyOpts...)
	// if source versions are different or calculating version failed, create file to run init
	// https://github.com/gruntwork-io/terragrunt/issues/1921
	if previousVersionUnknown || (previousVersion != "" && previousVersion != currentVersion) || err != nil {
		l.Debugf(
			"Requesting re-init, source version has changed from %s to %s recently.",
			previousVersion,
			currentVersion,
		)

		const initFilePerms = 0644

		initFile := filepath.Join(terraformSource.WorkingDir, ModuleInitRequiredFile)

		if err := vfs.WriteFileAtomic(v.FS, initFile, nil, initFilePerms); err != nil {
			return false, err
		}
	}

	return true, nil
}

// AlreadyHaveLatestCode returns true if the specified TerraformSource, of the exact same version, has already been downloaded into the
// DownloadFolder. This helps avoid downloading the same code multiple times. Note that if the TerraformSource points
// to a local file path, a hash will be generated from the files in the source dir that a copy configured with
// copyOpts would deliver. See the ProcessTerraformSource method for more info.
func AlreadyHaveLatestCode(
	l log.Logger,
	v *venv.Venv,
	terraformSource *tf.Source,
	opts *Options,
	copyOpts ...util.CopyOption,
) (bool, error) {
	for _, path := range []string{terraformSource.DownloadDir, terraformSource.WorkingDir, terraformSource.VersionFile} {
		exists, err := vfs.FileExists(v.FS, path)
		if err != nil {
			return false, err
		}

		if !exists {
			return false, nil
		}
	}

	versionFileInfo, err := vfs.Lstat(v.FS, terraformSource.VersionFile)
	if err != nil {
		return false, err
	}

	if !versionFileInfo.Mode().IsRegular() {
		return false, nil
	}

	hasFiles, err := util.DirContainsTFFiles(v.FS, terraformSource.WorkingDir)
	if err != nil {
		return false, err
	}

	if !hasFiles {
		l.Debugf(
			"Working dir %s exists but contains no OpenTofu/Terraform files, "+
				"so assuming code needs to be downloaded again.",
			terraformSource.WorkingDir,
		)

		return false, nil
	}

	currentVersion, err := terraformSource.EncodeSourceVersion(l, v.FS, copyOpts...)
	// If we fail to calculate the source version (e.g. because walking the
	// directory tree failed) use a random version instead, bypassing the cache.
	if err != nil {
		currentVersion, err = util.GenerateRandomSha256()
		if err != nil {
			return false, err
		}
	}

	previousVersion, err := readVersionFile(v.FS, terraformSource)
	if err != nil {
		return false, err
	}

	return previousVersion == currentVersion, nil
}

// Return the version number stored in the DownloadDir. This version number can be used to check if the Terraform code
// that has already been downloaded is the same as the version the user is currently requesting. The version number is
// calculated using the encodeSourceVersion method.
func readVersionFile(fsys vfs.FS, terraformSource *tf.Source) (string, error) {
	contents, err := vfs.ReadFileSharingDelete(fsys, terraformSource.VersionFile)
	if err != nil {
		return "", fmt.Errorf("error reading file at path %s: %w", terraformSource.VersionFile, err)
	}

	return string(contents), nil
}

// downloadSource downloads the canonical source URL into src.DownloadDir.
//
// When CAS is enabled and the source is remote, it tries the CAS-only client
// first (cas::sha1:<hash> + git-via-CAS). On CAS failure or for local
// sources, it falls through to the standard Terragrunt-configured client
// from internal/getter, which registers the full default protocol set
// (s3, gcs, git, hg, smb, http(s), file) plus the FileCopy and tfr
// customizations.
func downloadSource(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	src *tf.Source,
	opts *Options,
	cfg *runcfg.RunConfig,
	r *report.Report,
) error {
	// Strip file:// so file://../../path/to/dir doesn't show up in user-facing logs.
	canonicalSourceURL := strings.TrimPrefix(
		redact.NewURL(src.CanonicalSourceURL.String()).String(),
		fileURIScheme,
	)

	l.Infof(
		"Downloading OpenTofu/Terraform configurations from %s into %s",
		util.RelPathForLog(opts.RootWorkingDir, canonicalSourceURL, opts.LogShowAbsPaths),
		util.RelPathForLog(opts.RootWorkingDir, src.DownloadDir, opts.LogShowAbsPaths))

	allowCAS := !opts.NoCAS

	if cfg.Terraform.UpdateSourceWithCAS && !allowCAS {
		return &cas.UpdateSourceWithCASRequiresCASError{
			BlockType: "terraform",
			Path:      opts.TerragruntConfigPath,
		}
	}

	isLocalSource := tf.IsLocalSource(src.CanonicalSourceURL)

	if allowCAS && !isLocalSource {
		done, err := tryCASDownload(ctx, l, v, src, opts, cfg.Terraform.Mutable)
		if err != nil {
			return err
		}

		if done {
			return nil
		}
	}

	return opts.RunWithErrorHandling(ctx, l, v.FS, r, func() error {
		client, err := BuildDownloadClient(l, v, opts, cfg)
		if err != nil {
			return err
		}

		_, err = getter.Download(ctx, client, &getter.Request{
			Src:     src.CanonicalSourceURL.String(),
			Dst:     src.DownloadDir,
			GetMode: getter.ModeAny,
		})

		return err
	})
}

// tryCASDownload attempts a CAS-backed fetch.
//
// Returns (true, nil) on success. Caller is done.
// Returns (false, nil) when the CAS path could not be taken but the failure
// is recoverable (CAS init failure, CAS-getter download failure). Caller
// should fall through to the standard getter.
// Returns (false, err) for fatal misconfiguration the user must fix
// (e.g. an invalid CASCloneDepth) and for any failure the caller must not
// recover from (see [casFailureIsFatal]). Caller must propagate the error.
func tryCASDownload(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	src *tf.Source,
	opts *Options,
	mutable bool,
) (bool, error) {
	canonicalSourceURL := src.CanonicalSourceURL.String()
	reportedSourceURL := redact.NewURL(canonicalSourceURL)

	l.Debugf(
		"CAS enabled: attempting to use Content Addressable Storage for source: %s",
		reportedSourceURL,
	)

	if err := cas.ValidateCASCloneDepth(opts.CASCloneDepth); err != nil {
		return false, err
	}

	casOpts := []cas.Option{cas.WithCloneDepth(opts.CASCloneDepth), cas.WithProbeTTL(opts.CASProbeTTL)}

	if opts.CASOffline {
		casOpts = append(casOpts, cas.WithOffline())
	}

	if opts.CASRefresh {
		casOpts = append(casOpts, cas.WithProbeRefresh())
	}

	c, err := cas.New(v, casOpts...)
	if err != nil {
		if casFailureIsFatal(opts, err) {
			return false, err
		}

		l.Warnf("Failed to initialize CAS: %v. Falling back to standard getter.", err)
		cas.RecordFallback(
			ctx,
			l,
			cas.FallbackReasonInitError,
			map[string]any{"url": reportedSourceURL},
		)

		return false, nil
	}

	if _, err := git.NewGitRunner(v); err != nil {
		if casFailureIsFatal(opts, err) {
			return false, err
		}

		l.Warnf("Failed to initialize CAS environment: %v. Falling back to standard getter.", err)
		cas.RecordFallback(
			ctx,
			l,
			cas.FallbackReasonInitError,
			map[string]any{"url": reportedSourceURL},
		)

		return false, nil
	}

	cloneOpts := cas.CloneOptions{
		Dir:              src.DownloadDir,
		IncludedGitFiles: []string{"HEAD", "config"},
		Mutable:          mutable,
	}

	casProtocol := getter.NewCASProtocolGetter(l, c, v)
	casProtocol.Mutable = mutable

	dispatchOpts := []getter.GenericFetcherOption{
		getter.WithDispatchLogger(l),
		getter.WithDispatchFS(v.FS),
		getter.WithDispatchVenv(v),
		getter.WithTFRConfig(opts.TofuImplementation),
		getter.WithOCIConfig(v),
	}

	// CAS-only client: CASProtocolGetter handles cas::sha1:<hash> sources
	// (from CAS-rewritten stacks); CASGetter handles git:: and other remote
	// sources via CAS. No fallback getters here, so a failure means the
	// caller should retry through the standard client.
	client := &getter.Client{
		Getters: []getter.Getter{
			casProtocol,
			getter.NewCASGetter(
				l,
				c,
				v,
				&cloneOpts,
				getter.WithDefaultGenericDispatch(dispatchOpts...),
			),
		},
	}

	if _, err := getter.Download(ctx, client, &getter.Request{
		Src: canonicalSourceURL,
		Dst: src.DownloadDir,
		Pwd: opts.CacheDir,
	}); err != nil {
		if casFailureIsFatal(opts, err) {
			return false, err
		}

		l.Warnf("CAS download failed: %v. Falling back to standard getter.", err)
		cas.RecordFallback(
			ctx,
			l,
			cas.FallbackReasonGetterError,
			map[string]any{"url": reportedSourceURL},
		)

		// Clear any partial CAS output before the fallback runs; mixing
		// leftover CAS files with the standard getter's output leaves the
		// module dir in an inconsistent state.
		if removeErr := v.FS.RemoveAll(src.DownloadDir); removeErr != nil {
			l.Warnf("Failed to clean partial CAS output at %s: %v", src.DownloadDir, removeErr)
		}

		return false, nil
	}

	l.Debugf("Successfully downloaded source using CAS: %s", reportedSourceURL)

	return true, nil
}

// casFailureIsFatal reports whether err ends the run instead of sending
// the source through the standard getter. An offline miss says so
// outright, and while --cas-offline is set no source reaching here has a
// fallback left: a local path never gets this far, so every route the
// standard getter has is to the remote the flag forbids.
// A checksum mismatch or an unresolved subdir glob fails the same way after a second download.
func casFailureIsFatal(opts *Options, err error) bool {
	var checksumErr *getter.ChecksumError

	if errors.Is(err, cas.ErrCASOffline) || errors.Is(err, getter.ErrSubdirNotResolved) || errors.As(err, &checksumErr) {
		return true
	}

	return opts.CASOffline
}

// BuildDownloadClient constructs the go-getter client used for the standard
// (non-CAS) download path. The customizations layered on top of the default
// protocol set are: FileCopyGetter (copies local sources instead of
// symlinking), RegistryGetter (resolves tfr:// sources), and OCIGetter
// (resolves oci:// sources).
//
// The client carries the full protocol set whatever v.FS is. Sources that
// need a getter which cannot honor a virtual filesystem are rejected up front
// by [requireOSFilesystemForSource], so they never reach the client.
//
// Exported so tests can assert the protocol set directly.
func BuildDownloadClient(
	l log.Logger,
	v *venv.Venv,
	opts *Options,
	cfg *runcfg.RunConfig,
) (*getter.Client, error) {
	clientOpts := []getter.Option{
		getter.WithFileCopy(getter.NewFileCopyGetter(v.FS).
			WithLogger(l).
			WithIncludeInCopy(cfg.Terraform.IncludeInCopy...).
			WithExcludeFromCopy(cfg.Terraform.ExcludeFromCopy...).
			WithFastCopy(controls.IsFastCopyEnabled(opts.StrictControls)).
			WithSymlinkedGlobRoots(opts.Experiments.Evaluate(experiment.Symlinks))),
		getter.WithTFRegistry(getter.NewRegistryGetter(l, v).
			WithTofuImplementation(opts.TofuImplementation)),
		getter.WithOCI(getter.NewOCIGetter(l, v)),
	}

	return getter.NewClient(l, v, clientOpts...), nil
}

// ValidateWorkingDir checks that terraformSource.WorkingDir is a directory inside terraformSource.DownloadDir.
func ValidateWorkingDir(fsys vfs.FS, terraformSource *tf.Source) error {
	workingLocalDir := strings.ReplaceAll(
		terraformSource.WorkingDir,
		terraformSource.DownloadDir+filepath.FromSlash("/"),
		"",
	)

	info, err := fsys.Stat(terraformSource.WorkingDir)
	if errors.Is(err, fs.ErrNotExist) {
		return WorkingDirNotFound{
			Dir:    workingLocalDir,
			Source: terraformSource.CanonicalSourceURL.String(),
		}
	}

	if err != nil {
		return err
	}

	if !info.IsDir() {
		return WorkingDirNotDir{
			Dir:    workingLocalDir,
			Source: terraformSource.CanonicalSourceURL.String(),
		}
	}

	if !vfs.Within(fsys, terraformSource.DownloadDir, terraformSource.WorkingDir) {
		return WorkingDirOutsideSource{
			Dir:    workingLocalDir,
			Source: redact.NewURL(terraformSource.CanonicalSourceURL.String()).String(),
		}
	}

	return nil
}

// WorkingDirNotFound is returned by [ValidateWorkingDir] when the working directory inside the downloaded source
// does not exist.
type WorkingDirNotFound struct {
	Source string
	Dir    string
}

func (err WorkingDirNotFound) Error() string {
	return fmt.Sprintf("Working dir %s from source %s does not exist", err.Dir, err.Source)
}

// WorkingDirNotDir is returned by [ValidateWorkingDir] when the working directory path inside the downloaded
// source is not a directory.
type WorkingDirNotDir struct {
	Source string
	Dir    string
}

func (err WorkingDirNotDir) Error() string {
	return fmt.Sprintf("Valid working dir %s from source %s", err.Dir, err.Source)
}

// WorkingDirOutsideSource is returned by [ValidateWorkingDir] when a symlink leads out of the downloaded source.
type WorkingDirOutsideSource struct {
	Source string
	Dir    string
}

func (err WorkingDirOutsideSource) Error() string {
	return fmt.Sprintf(
		"Working dir %s from source %s resolves through a symlink to a path outside the downloaded source. "+
			"Point the source at a directory inside the repository",
		err.Dir,
		err.Source,
	)
}

// DownloadingTerraformSourceErr is the error for a terraform source that failed to download. It wraps the
// download error.
type DownloadingTerraformSourceErr struct {
	ErrMsg error
	URL    redact.URL
}

func (err DownloadingTerraformSourceErr) Error() string {
	return fmt.Sprintf("downloading source url %s\n%v", err.URL, err.ErrMsg)
}

func (err DownloadingTerraformSourceErr) Unwrap() error {
	return err.ErrMsg
}
