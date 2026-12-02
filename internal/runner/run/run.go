// Package run provides the main entry point for running orchestrated runs.
//
// These runs are typically OpenTofu/Terraform invocations, but they might be other commands as well.
package run

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"errors"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/codegen"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/iacargs"
	"github.com/gruntwork-io/terragrunt/internal/iam"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/internal/remotestate"
	"github.com/gruntwork-io/terragrunt/internal/report"
	"github.com/gruntwork-io/terragrunt/internal/runner/run/creds"
	"github.com/gruntwork-io/terragrunt/internal/runner/run/creds/providers/amazonsts"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/telemetry"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"

	"github.com/gruntwork-io/terragrunt/pkg/log"
)

const (
	// CommandNameTerragruntReadConfig is the pseudo command set while after hooks run once Terragrunt has read the
	// config, so a hook whose commands list includes it runs at that point.
	CommandNameTerragruntReadConfig = "terragrunt-read-config"
	// NullTFVarsFile is the auto-loaded tfvars file that passes inputs set to null, since TF_VAR_ environment
	// variables cannot express null.
	NullTFVarsFile     = ".terragrunt-null-vars.auto.tfvars.json"
	varsFileMode       = 0o600
	tofuCPUProfileName = "tofu_cpu.prof"
	tofuProfileDirMode = 0o700
	// envNameTFInput names the variable that stops OpenTofu/Terraform prompts for input when it is "0".
	envNameTFInput = "TF_INPUT"
)

// TerraformCommandsThatUseState lists the tofu commands that read or write state. Only these commands bootstrap
// the remote state backend before they run.
var TerraformCommandsThatUseState = []string{
	"init",
	"apply",
	"destroy",
	"env",
	"import",
	"graph",
	"output",
	"plan",
	"push",
	"refresh",
	"show",
	"taint",
	"untaint",
	"validate",
	"force-unlock",
	"state",
}

// TerraformCommandsThatDoNotNeedInit is a list of Terraform commands that do not require 'terraform init' to be executed.
var TerraformCommandsThatDoNotNeedInit = []string{
	"version",

	// The engine command is a special command that engines can implement to provide additional functionality.
	// It's not part of the OpenTofu/Terraform CLI API, so we know that we don't consistently need to run 'init'.
	// Engines can decide to selectively perform inits based on the logic of their engine commands.
	"engine",
}

// sourceChangeLocks is a map of per-directory mutexes that serializes concurrent access to cache directories.
// It prevents generated code from being overwritten while a hook (e.g. `tflint`) is running, and prevents
// concurrent source downloads from racing on the same cache directory (see DownloadTerraformSource).
var sourceChangeLocks = sync.Map{}

// Run downloads terraform source if necessary, then runs terraform with the given options and CLI args.
// This will forward all the args and extra_arguments directly to Terraform.
func Run(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *Options,
	r *report.Report,
	cfg *runcfg.RunConfig,
	credsGetter *creds.Getter,
) error {
	// A TOFU_CPU_PROFILE present in the environment before Terragrunt derives one was set by the user.
	if _, set := v.Env[tf.EnvNameTofuCPUProfile]; set {
		opts.TofuCPUProfileUserSet = true
	}

	engine, err := cfg.EngineOptions()
	if err != nil {
		return err
	}

	opts.EngineConfig = engine

	errConfig, err := cfg.ErrorsConfig()
	if err != nil {
		return err
	}

	// Only overwrite when the config actually defines error rules;
	// otherwise preserve the built-in default retryable errors.
	if errConfig != nil {
		opts.Errors = errConfig
	}

	l, terragruntOptionsClone, err := opts.CloneWithConfigPath(l, opts.TerragruntConfigPath)
	if err != nil {
		return err
	}

	terragruntOptionsClone.TerraformCommand = CommandNameTerragruntReadConfig

	if err = terragruntOptionsClone.RunWithErrorHandling(ctx, l, v.FS, r, func() error {
		return ProcessHooks(ctx, l, v, ProcessHooksParams{
			Hooks:    cfg.Terraform.AfterHooks,
			Opts:     terragruntOptionsClone,
			Cfg:      cfg,
			HookType: HookTypeAfter,
		})
	}); err != nil {
		return err
	}

	// We merge the OriginalIAMRoleOptions into the one from the config, because the CLI passed IAMRoleOptions has
	// precedence.
	opts.IAMRoleOptions = iam.MergeRoleOptions(
		cfg.GetIAMRoleOptions(),
		opts.OriginalIAMRoleOptions,
	)

	if err = opts.RunWithErrorHandling(ctx, l, v.FS, r, func() error {
		return credsGetter.ObtainAndUpdateEnvIfNecessary(
			ctx, l, v,
			amazonsts.NewProvider(l, opts.IAMRoleOptions, v.Env),
		)
	}); err != nil {
		return err
	}

	// get the default download dir
	_, defaultDownloadDir := util.DefaultWorkingAndDownloadDirs(opts.TerragruntConfigPath)

	// if the download dir hasn't been changed from default, and is set in the config,
	// then use it
	if opts.DownloadDir == defaultDownloadDir && cfg.DownloadDir != "" {
		opts.DownloadDir = cfg.DownloadDir
	}

	updatedOpts := opts

	sourceURL, err := runcfg.GetTerraformSourceURL(
		opts.Source,
		opts.SourceMap,
		opts.OriginalTerragruntConfigPath,
		cfg,
	)
	if err != nil {
		return err
	}

	skipCache, err := runcfg.ShouldSkipCache(
		opts.Experiments.Evaluate(experiment.NoDotTerragruntCache),
		opts.Source,
		opts.TerragruntConfigPath,
		cfg,
	)
	if err != nil {
		return err
	}

	if !skipCache {
		err = telemetry.TelemeterFromContext(ctx).
			Collect(ctx, l, "download_terraform_source", map[string]any{
				"sourceUrl": redact.NewURL(sourceURL),
			}, func(ctx context.Context, l log.Logger) error {
				updatedOpts, err = DownloadTerraformSource(ctx, l, v, sourceURL, opts, cfg, r)
				return err
			})
		if err != nil {
			return err
		}
	}

	// Handle code generation configs, both generate blocks and generate attribute of remote_state.
	// Note that relative paths are relative to the terragrunt working dir (where terraform is called).
	if err = GenerateConfig(ctx, l, v, updatedOpts, cfg); err != nil {
		return err
	}

	// We do the debug file generation here, after all the terragrunt generated terraform files are created so that we
	// can ensure the tfvars json file only includes the vars that are defined in the module.
	if updatedOpts.Debug {
		if err := WriteTerragruntDebugFile(l, v, updatedOpts, cfg); err != nil {
			return err
		}
	}

	if err := CheckFolderContainsTerraformCode(v.FS, updatedOpts); err != nil {
		return err
	}

	var applied appliedOutputs

	if err := opts.RunWithErrorHandling(ctx, l, v.FS, r, func() error {
		applied = nil

		return runTerragruntWithConfig(ctx, l, v, opts, updatedOpts, cfg, r, &applied)
	}); err != nil {
		return err
	}

	return opts.RunWithErrorHandling(ctx, l, v.FS, r, func() error {
		return requireOutputs(updatedOpts, cfg, applied)
	})
}

// GenerateConfig handles code generation using config types (for backwards compatibility).
func GenerateConfig(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *Options,
	cfg *runcfg.RunConfig,
) error {
	rawActualLock, _ := sourceChangeLocks.LoadOrStore(opts.DownloadDir, &sync.Mutex{})

	actualLock := rawActualLock.(*sync.Mutex)
	actualLock.Lock()
	defer actualLock.Unlock()

	writeOpts := generateWriteOptions(l, v, opts)

	for _, genCfg := range cfg.GenerateConfigs {
		if err := codegen.WriteToFile(ctx, l, v, opts.CacheDir, &genCfg, writeOpts...); err != nil {
			return err
		}
	}

	if cfg.RemoteState.Config != nil && cfg.RemoteState.Generate != nil {
		if err := cfg.RemoteState.GenerateOpenTofuCode(ctx, l, v, opts.CacheDir); err != nil {
			return err
		}
	} else if cfg.RemoteState.Config != nil {
		// We use else if here because we don't need to check the backend configuration is defined when the remote state
		// block has a `generate` attribute configured.
		if err := checkTerraformCodeDefinesBackend(
			v.FS,
			opts,
			cfg.RemoteState.BackendName,
		); err != nil {
			return err
		}
	}

	return nil
}

// generateWriteOptions decides whether generated files are deduplicated through
// the CAS store.
//
// A CAS that cannot be initialized is not fatal: generation falls back to direct
// writes, matching how source downloads degrade.
func generateWriteOptions(l log.Logger, v *venv.Venv, opts *Options) []codegen.WriteOption {
	if opts.NoCAS {
		return nil
	}

	c, err := cas.New(v)
	if err != nil {
		l.Warnf("Failed to initialize CAS: %v. Generated files will not be deduplicated.", err)

		return nil
	}

	return []codegen.WriteOption{codegen.WithContentStore(cas.NewContent(c.BlobStore()))}
}

// Runs tofu/terraform with the given options and CLI args.
// This will forward all the args and extra_arguments directly to Terraform.
//
// This function takes in the "original" options which has the unmodified 'WorkingDir' from before downloading the code from the source URL,
// and the "updated" options that will contain the updated 'WorkingDir' into which the code has been downloaded
func runTerragruntWithConfig(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	originalOpts *Options,
	opts *Options,
	cfg *runcfg.RunConfig,
	r *report.Report,
	applied *appliedOutputs,
) error {
	v.RequireEnv()

	if cfg.Exclude.ShouldPreventRun(opts.TerraformCliArgs.CommandName(opts.TerraformCommand)) {
		l.Infof(
			"Early exit in terragrunt unit %s due to exclude block with no_run = true",
			opts.CacheDir,
		)

		return nil
	}

	if len(cfg.Terraform.ExtraArgs) > 0 {
		args := FilterTerraformExtraArgs(l, v.FS, opts, cfg)
		cmd := opts.TerraformCliArgs.CommandName(opts.TerraformCliArgs.First())
		extraEnvVars := extraArgsEnvVars(cfg, cmd)

		opts.InsertTerraformCliArgs(args...)

		if _, set := extraEnvVars[tf.EnvNameTofuCPUProfile]; set {
			opts.TofuCPUProfileUserSet = true
		}

		maps.Copy(v.Env, extraEnvVars)
	}

	if err := SetTerragruntInputsAsEnvVars(l, v, opts, cfg); err != nil {
		return err
	}

	if err := validateDeclaredInputs(v.FS, opts.CacheDir, cfg.ValidatedInputs); err != nil {
		return err
	}

	if opts.TerraformCliArgs.First() == tf.CommandNameInit {
		if err := prepareInitCommandRunCfg(ctx, l, v, opts, cfg); err != nil {
			return err
		}
	} else {
		if err := PrepareNonInitCommand(ctx, l, v, originalOpts, opts, cfg, r); err != nil {
			return err
		}
	}

	var runVarFiles []string

	defer func() {
		for _, path := range runVarFiles {
			if removeErr := v.FS.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				l.Debugf("Failed to remove variables file %s: %v", path, removeErr)
			}
		}
	}()

	nullVarsFile, err := setTerragruntNullValuesRunCfg(v, opts, cfg)
	if err != nil {
		return err
	}

	if nullVarsFile != "" {
		runVarFiles = append(runVarFiles, nullVarsFile)
	}

	inPlaceVarFiles, err := writeVarFiles(v.FS, opts, cfg)
	runVarFiles = append(runVarFiles, inPlaceVarFiles...)

	if err != nil {
		return err
	}

	// Now that we've run 'init' and have all the source code locally, we can finally run the patch command
	if err := CheckProtectedModuleRunCfg(opts, cfg); err != nil {
		return err
	}

	return RunActionWithHooks(
		ctx,
		l,
		v,
		"terraform",
		opts,
		cfg,
		r,
		func(childCtx context.Context) error {
			// Set the per-command downstream profile path here so auto-init and the main command can use distinct profiles.
			if err := SetTofuCPUProfileEnv(l, v, opts); err != nil {
				return err
			}

			// Execute the underlying command once; retries and ignores are handled by outer RunWithErrorHandling
			out, runTerraformError := tf.RunCommandWithOutput(
				childCtx, l, v,
				opts.tfRunOptions(v.Exec, v.Env), opts.TerraformCliArgs.Slice()...,
			)

			var lockFileError error
			if ShouldCopyLockFile(opts.TerraformCliArgs, &cfg.Terraform) {
				// Copy the lock file from the Terragrunt working dir (e.g., .terragrunt-cache/xxx/<some-module>) to the
				// user's working dir (e.g., /live/stage/vpc). That way, the lock file will end up right next to the user's
				// terragrunt.hcl and can be checked into version control. Note that in the past, Terragrunt allowed the
				// user's working dir to be different than the directory where the terragrunt.hcl file lived, so just in
				// case, we are using the user's working dir here, rather than just looking at the parent dir of the
				// terragrunt.hcl. However, the default value for the user's working dir, set in options.go, IS just the
				// parent dir of terragrunt.hcl, so these will likely always be the same.
				// Use directory from OriginalTerragruntConfigPath to copy locks since WorkingDir point to cache directory
				lockFileError = runcfg.CopyLockFile(
					l,
					v.FS,
					opts.RootWorkingDir,
					opts.LogShowAbsPaths,
					opts.CacheDir,
					filepath.Dir(opts.OriginalTerragruntConfigPath),
				)
			}

			// If command failed, log a helpful message
			if runTerraformError != nil {
				if out == nil {
					l.Errorf("%s invocation failed in %s", opts.TofuImplementation, opts.CacheDir)
				}

				return errors.Join(runTerraformError, lockFileError)
			}

			*applied = readAppliedOutputs(childCtx, l, v, opts, cfg)

			var recordInitError error
			if opts.TerraformCliArgs.First() == tf.CommandNameInit {
				recordInitError = recordInit(v.FS, opts, cfg, v.Env)
			}

			return errors.Join(lockFileError, recordInitError)
		},
	)
}

// recordInit updates what [needsInitRunCfg] reads on later runs after a successful init: it
// stores the [tf.InitFingerprint] of the working directory and removes the
// [ModuleInitRequiredFile] that requested the init.
func recordInit(fsys vfs.FS, opts *Options, cfg *runcfg.RunConfig, env map[string]string) error {
	fingerprint, err := tf.ComputeInitFingerprint(
		fsys,
		opts.CacheDir,
		opts.DataDir(env),
		initInputs(cfg, env),
	)
	if err != nil {
		return err
	}

	if err := tf.WriteInitFingerprint(fsys, opts.DataDir(env), fingerprint); err != nil {
		return err
	}

	initRequiredFile := filepath.Join(opts.CacheDir, ModuleInitRequiredFile)
	if !vfs.Exists(fsys, initRequiredFile) {
		return nil
	}

	return fsys.Remove(initRequiredFile)
}

// ShouldCopyLockFile verifies if the lock file should be copied to the user's working directory
// Terraform 0.14 now manages a lock file for providers. This can be updated
// in three ways:
// * `terraform init` in a module where no `.terraform.lock.hcl` exists
// * `terraform init -upgrade`
// * `terraform providers lock`
//
// In any of these cases, terragrunt should attempt to copy the generated
// `.terraform.lock.hcl`
//
// terraform init is not guaranteed to pull all checksums depending on platforms,
// if you already have the provider requested in a cache, or if you are using a mirror.
// There are lots of details at [hashicorp/terraform#27264](https://github.com/hashicorp/terraform/issues/27264#issuecomment-743389837)
// The `providers lock` sub command enables you to ensure that the lock file is
// fully populated.
func ShouldCopyLockFile(args *iacargs.IacArgs, terraformConfig *runcfg.TerraformConfig) bool {
	// If the user has explicitly set NoCopyTerraformLockFile to true, then we should not copy the lock file on any command
	// This is useful for users who want to manage the lock file themselves outside the working directory
	if terraformConfig != nil && terraformConfig.NoCopyTerraformLockFile {
		return false
	}

	if args.First() == tf.CommandNameInit {
		return true
	}

	if args.First() == tf.CommandNameProviders && args.Second() == tf.CommandNameLock {
		return true
	}

	return false
}

// RunActionWithHooks runs the given action function surrounded by hooks. That is, run the before hooks first, then, if there were no
// errors, run the action, and finally, run the after hooks. Return any errors hit from the hooks or action.
func RunActionWithHooks(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	description string,
	opts *Options,
	cfg *runcfg.RunConfig,
	r *report.Report,
	action func(ctx context.Context) error,
) error {
	var allErrors []error

	beforeHookErrors := ProcessHooks(ctx, l, v, ProcessHooksParams{
		Hooks:              cfg.Terraform.BeforeHooks,
		Opts:               opts,
		Cfg:                cfg,
		HookType:           HookTypeBefore,
		PreviousExecErrors: allErrors,
	})
	if beforeHookErrors != nil {
		allErrors = append(allErrors, beforeHookErrors)
	}

	if beforeHookErrors == nil {
		if actionErrors := action(ctx); actionErrors != nil {
			allErrors = append(allErrors, actionErrors)
		}
	} else {
		l.Errorf("Errors encountered running before_hooks. Not running '%s'.", description)
	}

	if postHookErrors := ProcessHooks(ctx, l, v, ProcessHooksParams{
		Hooks:              cfg.Terraform.AfterHooks,
		Opts:               opts,
		Cfg:                cfg,
		HookType:           HookTypeAfter,
		PreviousExecErrors: allErrors,
	}); postHookErrors != nil {
		allErrors = append(allErrors, postHookErrors)
	}

	if errorHookErrors := ProcessErrorHooks(
		ctx,
		l,
		v,
		cfg.Terraform.ErrorHooks,
		cfg,
		opts,
		allErrors,
	); errorHookErrors != nil {
		allErrors = append(allErrors, errorHookErrors)
	}

	return errors.Join(allErrors...)
}

// SetTerragruntInputsAsEnvVars merges the inputs from Terragrunt
// configurations into env as TF_VAR_* entries, preserving any keys
// already present. It writes them into v.Env and reads variable
// declarations from the module in opts.CacheDir.
//
// It shows opts.VariablesBlockTip when one entry it writes is over
// [MaxTFVarSize], or all of them together are over [MaxTFVarsSize].
//
// Requires a non-nil v.Env: it is the destination the entries are written into.
func SetTerragruntInputsAsEnvVars(
	l log.Logger,
	v *venv.Venv,
	opts *Options,
	cfg *runcfg.RunConfig,
) error {
	env := v.Env
	if env == nil {
		panic(venv.ErrVenvEnvUnset)
	}

	asEnvVars, err := ToTerraformEnvVars(l, cfg.Inputs, nil)
	if err != nil {
		return err
	}

	if hasTemplateSequence(asEnvVars) {
		asEnvVars, err = ToTerraformEnvVars(l, cfg.Inputs, declaredVariables(l, v.FS, opts.CacheDir))
		if err != nil {
			return err
		}
	}

	written := make(map[string]string, len(asEnvVars))

	for key, value := range asEnvVars {
		// Don't override any env vars the user has already set
		if _, envVarAlreadySet := env[key]; !envVarAlreadySet {
			env[key] = value
			written[key] = value
		}
	}

	giveVariablesBlockTip(l, v, opts, written, cfg.InputSources)

	return nil
}

// CheckFolderContainsTerraformCode checks if the folder contains OpenTofu/Terraform code
func CheckFolderContainsTerraformCode(fsys vfs.FS, opts *Options) error {
	found, err := util.DirContainsTFFiles(fsys, opts.CacheDir)
	if err != nil {
		return err
	}

	if !found {
		return NoTerraformFilesFound(opts.CacheDir)
	}

	return nil
}

// Check that the specified Terraform code defines a backend { ... } block and return an error if doesn't.
func checkTerraformCodeDefinesBackend(fsys vfs.FS, opts *Options, backendType string) error {
	terraformBackendRegexp, err := regexp.Compile(
		fmt.Sprintf(`backend[[:blank:]]+"%s"`, backendType),
	)
	if err != nil {
		return err
	}

	// Check for backend definitions in .tf and .tofu files using WalkDir
	definesBackend, err := util.RegexFoundInTFFiles(fsys, opts.CacheDir, terraformBackendRegexp)
	if err != nil {
		return err
	}

	if definesBackend {
		return nil
	}

	terraformJSONBackendRegexp, err := regexp.Compile(
		fmt.Sprintf(`(?m)"backend":[[:space:]]*{[[:space:]]*"%s"`, backendType),
	)
	if err != nil {
		return err
	}

	definesJSONBackend, err := util.GrepFilesWithSuffix(
		fsys,
		terraformJSONBackendRegexp,
		opts.CacheDir,
		".tf.json",
	)
	if err != nil {
		return err
	}

	if definesJSONBackend {
		return nil
	}

	return BackendNotDefined{
		ConfigPath:  opts.TerragruntConfigPath,
		WorkingDir:  opts.CacheDir,
		BackendType: backendType,
	}
}

// Returns true if we need to run `terraform init` to download providers
func providersNeedInit(fsys vfs.FS, opts *Options, env map[string]string) bool {
	pluginsPath := filepath.Join(opts.DataDir(env), "plugins")
	providersPath := filepath.Join(opts.DataDir(env), "providers")
	terraformLockPath := filepath.Join(opts.CacheDir, tf.TerraformLockFile)

	return (!vfs.Exists(fsys, pluginsPath) && !vfs.Exists(fsys, providersPath)) ||
		!vfs.Exists(fsys, terraformLockPath)
}

// prepareInitOptions clones opts for a `terraform init` invocation. The
// caller is responsible for discarding stdout via the venv when running
// init with a non plan/apply parent command.
func prepareInitOptions(l log.Logger, opts *Options) (log.Logger, *Options, bool, error) {
	// Need to clone the options, so the TerraformCliArgs can be configured to run the init command
	l, initOptions, err := opts.CloneWithConfigPath(l, opts.TerragruntConfigPath)
	if err != nil {
		return l, nil, false, err
	}

	initOptions.TerraformCliArgs = iacargs.New().SetCommand(tf.CommandNameInit)
	initOptions.UnitDir = opts.UnitDir
	initOptions.CacheDir = opts.CacheDir
	initOptions.TerraformCommand = tf.CommandNameInit
	initOptions.Headless = true

	initOutputForCommands := []string{tf.CommandNamePlan, tf.CommandNameApply}
	terraformCommand := opts.TerraformCliArgs.First()

	// Some commands return JSON, so init stdout must be suppressed.
	suppressInitStdout := !slices.Contains(initOutputForCommands, terraformCommand)

	if l.Formatter().DisabledColors() || opts.TerraformCliArgs.Contains(tf.FlagNameNoColor) {
		initOptions.TerraformCliArgs.AppendFlag(tf.FlagNameNoColor)
	}

	return l, initOptions, suppressInitStdout, nil
}

// modulesNeedInit reports whether init must run to install modules: the root module calls
// modules and none are installed yet. It only detects missing modules, not stale ones; a
// source change requests init through [ModuleInitRequiredFile] instead.
func modulesNeedInit(fsys vfs.FS, opts *Options, env map[string]string) (bool, error) {
	modulesPath := filepath.Join(opts.DataDir(env), "modules")
	if vfs.Exists(fsys, modulesPath) {
		return false, nil
	}

	return tf.HasModuleCalls(fsys, opts.CacheDir)
}

// remoteStateNeedsInit determines whether remote state initialization is required before running a Terraform command.
// It returns true if:
//   - BackendBootstrap is enabled in options
//   - Remote state configuration is provided
//   - The Terraform command uses state (e.g., plan, apply, destroy, output, etc.)
//   - The remote state backend needs bootstrapping
func remoteStateNeedsInit(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	remoteState *remotestate.RemoteState,
	opts *Options,
) (bool, error) {
	// If backend bootstrap is disabled, we don't need to initialize remote state
	if !opts.BackendBootstrap {
		return false, nil
	}
	// We only configure remote state for the commands that use the tfstate files. We do not configure it for
	// commands such as "get" or "version".
	if remoteState == nil || remoteState.Config == nil || !slices.Contains(
		TerraformCommandsThatUseState,
		opts.TerraformCliArgs.First(),
	) {
		return false, nil
	}

	if ok, err := remoteState.NeedsBootstrap(ctx, l, v, opts.remoteStateOpts(v.Exec, v.Env)); err != nil || !ok {
		return false, err
	}

	return true, nil
}

// FilterTerraformExtraArgs extracts terraform extra arguments using runcfg types.
func FilterTerraformExtraArgs(l log.Logger, fsys vfs.FS, opts *Options, cfg *runcfg.RunConfig) []string {
	cmd := opts.TerraformCliArgs.CommandName(opts.TerraformCliArgs.First())

	appliesPlanFile := (cmd == tf.CommandNameApply || cmd == tf.CommandNameDestroy) &&
		vfs.IsFile(fsys, opts.TerraformCliArgs.Last())

	vars := keepVarArgs
	if appliesPlanFile {
		vars = dropVarArgs
	}

	return extraArgs(cfg, cmd, vars)
}

// varArgs selects whether [extraArgs] keeps the -var arguments and var files of extra_arguments.
type varArgs int

const (
	// keepVarArgs keeps them.
	keepVarArgs varArgs = iota
	// dropVarArgs leaves them out, as apply and destroy of a saved plan file take no variables.
	dropVarArgs
)

// extraArgs returns the arguments that the extra_arguments of cfg give cmd, with the -var arguments and var files
// that vars selects.
func extraArgs(cfg *runcfg.RunConfig, cmd string, vars varArgs) []string {
	out := []string{}

	for i := range cfg.Terraform.ExtraArgs {
		arg := &cfg.Terraform.ExtraArgs[i]
		for _, argCmd := range arg.Commands {
			if cmd != argCmd {
				continue
			}

			if vars == keepVarArgs {
				out = append(out, arg.Arguments...)

				for _, file := range arg.VarFiles {
					out = append(out, "-var-file="+file)
				}

				continue
			}

			for _, a := range arg.Arguments {
				if !strings.HasPrefix(a, "-var") {
					out = append(out, a)
				}
			}
		}
	}

	return out
}

// ToTerraformEnvVars converts the given variables to a map of environment variables that will expose those variables to Terraform. The
// keys will be of the format TF_VAR_xxx and the values will be converted to JSON, which Terraform knows how to read
// natively.
//
// Template sequences have to be escaped in a value OpenTofu/Terraform parse as HCL, and left alone
// in a value they read literally, where escaping would deliver $${...} to the module instead of
// ${...}. The type constraint in declared decides which applies. For a variable missing from
// declared, a string is left alone and a map or list is escaped.
func ToTerraformEnvVars(
	l log.Logger,
	vars map[string]any,
	declared map[string]tf.ModuleVariable,
) (map[string]string, error) {
	out := map[string]string{}

	for varName, varValue := range vars {
		if varValue == nil {
			continue
		}

		envVarName := fmt.Sprintf(tf.EnvNameTFVarFmt, varName)

		envVarValue, err := terraformEnvVarValue(varValue, declared[varName].ParsingMode)
		if err != nil {
			return nil, err
		}

		out[envVarName] = envVarValue
	}

	return out, nil
}

// terraformEnvVarValue encodes value for a TF_VAR_* environment variable that OpenTofu/Terraform
// read in the given mode.
//
// With [tf.VariableParseUnknown], a string is encoded for a variable read literally and any other
// value for a variable parsed as HCL. An unescaped map or list makes OpenTofu/Terraform fail when
// they do parse it as HCL.
func terraformEnvVarValue(value any, mode tf.VariableParsingMode) (string, error) {
	str, isString := value.(string)

	switch {
	case isString && mode == tf.VariableParseHCL:
		return util.EscapeTemplateSequencesInString(str), nil
	case isString, mode == tf.VariableParseLiteral:
		return util.AsLiteralTerraformEnvVarJSONValue(value)
	}

	return util.AsTerraformEnvVarJSONValue(value)
}

// hasTemplateSequence reports whether any of the given environment variable values contains ${ or %{.
func hasTemplateSequence(envVars map[string]string) bool {
	for _, value := range envVars {
		if strings.Contains(value, "${") || strings.Contains(value, "%{") {
			return true
		}
	}

	return false
}

// declaredVariables reads how the module at modulePath declared its variables, so that only the
// values OpenTofu/Terraform parse as HCL get escaped.
//
// A module that cannot be read yields no declarations at all, and OpenTofu/Terraform report the
// malformed module themselves.
func declaredVariables(l log.Logger, fsys vfs.FS, modulePath string) map[string]tf.ModuleVariable {
	declared, err := tf.ModuleVariables(fsys, modulePath)
	if err != nil {
		l.Debugf("Failed to read variable declarations in %s: %v", modulePath, err)

		return nil
	}

	return declared
}

// extraArgsEnvVars returns the environment variables that the extra_arguments of cfg set for cmd.
func extraArgsEnvVars(cfg *runcfg.RunConfig, cmd string) map[string]string {
	out := map[string]string{}

	for i := range cfg.Terraform.ExtraArgs {
		arg := &cfg.Terraform.ExtraArgs[i]
		if len(arg.EnvVars) == 0 {
			continue
		}

		for _, argcmd := range arg.Commands {
			if cmd == argcmd {
				maps.Copy(out, arg.EnvVars)
			}
		}
	}

	return out
}

// prepareInitCommandRunCfg prepares for terraform init using runcfg types.
func prepareInitCommandRunCfg(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *Options,
	cfg *runcfg.RunConfig,
) error {
	if cfg.RemoteState.Config == nil {
		return nil
	}

	opts.InsertTerraformCliArgs(cfg.RemoteState.GetTFInitArgs()...)

	// Bootstrap is skipped when either BackendBootstrap is false (the default) or DisableInit is true.
	// DisableInit is also enforced in RemoteState.NeedsBootstrap (non-init auto-init path);
	// both must stay in sync to ensure consistent behavior across all command types.
	if !opts.BackendBootstrap || cfg.RemoteState.DisableInit {
		return nil
	}

	if err := cfg.RemoteState.Bootstrap(ctx, l, v, opts.remoteStateOpts(v.Exec, v.Env)); err != nil {
		return err
	}

	return nil
}

// PrepareNonInitCommand prepares for non-init commands using runcfg types.
func PrepareNonInitCommand(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	originalOpts *Options,
	opts *Options,
	cfg *runcfg.RunConfig,
	r *report.Report,
) error {
	needsInit, err := needsInitRunCfg(ctx, l, v, opts, cfg)
	if err != nil {
		return err
	}

	if needsInit {
		if err := runTerraformInitRunCfg(ctx, l, v, originalOpts, opts, cfg, r); err != nil {
			return err
		}
	}

	return nil
}

// needsInitRunCfg determines if terraform init is needed using runcfg types.
func needsInitRunCfg(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *Options,
	cfg *runcfg.RunConfig,
) (bool, error) {
	if slices.Contains(TerraformCommandsThatDoNotNeedInit, opts.TerraformCliArgs.First()) {
		return false, nil
	}

	// Marker check lives here, not in modulesNeedInit, so a populated .terraform/modules/
	// can't short-circuit past it. Refs: #1921, #6058.
	if vfs.Exists(v.FS, filepath.Join(opts.CacheDir, ModuleInitRequiredFile)) {
		return true, nil
	}

	state, err := checkInitFingerprint(v.FS, opts, cfg, v.Env)
	if err != nil {
		return false, err
	}

	if state == fingerprintStale {
		return true, nil
	}

	// Without a fingerprint, init last ran outside Terragrunt or under a version that recorded
	// none, so what it left behind is the only evidence.
	if state == fingerprintMissing {
		missing, err := initArtifactsMissing(v.FS, opts, v.Env)
		if err != nil {
			return false, err
		}

		if missing {
			return true, nil
		}
	}

	if cfg.RemoteState.Config == nil {
		return false, nil
	}

	return remoteStateNeedsInit(ctx, l, v, &cfg.RemoteState, opts)
}

// initInputs returns a function that gathers the [tf.InitInputs] of an init that runs with env and
// with the extra_arguments that cfg gives init. The function leaves env as it is.
func initInputs(cfg *runcfg.RunConfig, env map[string]string) func() (tf.InitInputs, error) {
	return func() (tf.InitInputs, error) {
		initEnv := maps.Clone(env)
		maps.Copy(initEnv, extraArgsEnvVars(cfg, tf.CommandNameInit))

		args := extraArgs(cfg, tf.CommandNameInit, keepVarArgs)

		generated := make(map[string]string, len(cfg.TFVarsInputs)+len(cfg.JSONInputs))

		for _, inputs := range []struct {
			values map[string]any
			kind   string
		}{
			{values: cfg.TFVarsInputs, kind: "tfvars"},
			{values: cfg.JSONInputs, kind: "json"},
		} {
			for name, value := range inputs.values {
				encoded, err := json.Marshal(value)
				if err != nil {
					return tf.InitInputs{}, err
				}

				generated[name] += inputs.kind + ":" + string(encoded) + "\n"
			}
		}

		for name, value := range cfg.Inputs {
			if value == nil {
				generated[name] += "null\n"
			}
		}

		return tf.InitInputs{
			Env:               initEnv,
			Args:              args,
			Generated:         generated,
			GeneratedVarFiles: []string{NullTFVarsFile, TFVarsFile, JSONVarsFile},
		}, nil
	}
}

// initFingerprintState is how the fingerprint recorded by the last init relates to the working
// directory as it is now.
type initFingerprintState int

const (
	fingerprintMissing initFingerprintState = iota
	fingerprintCurrent
	fingerprintStale
)

// checkInitFingerprint compares the fingerprint recorded by the last init, if any, against the
// working directory as it is now.
func checkInitFingerprint(
	fsys vfs.FS,
	opts *Options,
	cfg *runcfg.RunConfig,
	env map[string]string,
) (initFingerprintState, error) {
	recorded, err := tf.ReadInitFingerprint(fsys, opts.DataDir(env))
	if errors.Is(err, os.ErrNotExist) {
		return fingerprintMissing, nil
	}

	if err != nil {
		return fingerprintMissing, err
	}

	current, err := tf.InitFingerprintCurrent(
		fsys,
		opts.CacheDir,
		opts.DataDir(env),
		recorded,
		initInputs(cfg, env),
	)
	if err != nil {
		return fingerprintMissing, err
	}

	if !current {
		return fingerprintStale, nil
	}

	return fingerprintCurrent, nil
}

// initArtifactsMissing reports whether the working directory lacks something init installs.
func initArtifactsMissing(fsys vfs.FS, opts *Options, env map[string]string) (bool, error) {
	if providersNeedInit(fsys, opts, env) {
		return true, nil
	}

	return modulesNeedInit(fsys, opts, env)
}

// runTerraformInitRunCfg runs terraform init using runcfg types.
func runTerraformInitRunCfg(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	originalOpts *Options,
	opts *Options,
	cfg *runcfg.RunConfig,
	r *report.Report,
) error {
	if opts.TerraformCliArgs.First() != tf.CommandNameInit && !opts.AutoInit {
		l.Warnf(
			"Detected that init is needed, but Auto-Init is disabled. "+
				"Continuing with further actions, but subsequent %s commands may fail.",
			opts.TofuImplementation.DisplayName(),
		)

		return nil
	}

	l, initOptions, suppressInitStdout, err := prepareInitOptions(l, opts)
	if err != nil {
		return err
	}

	initV := v.WithEnvCloned()
	if suppressInitStdout {
		initV = initV.WithWriter(io.Discard)
	}

	return runTerragruntWithConfig(
		ctx,
		l,
		initV,
		originalOpts,
		initOptions,
		cfg,
		r,
		new(appliedOutputs),
	)
}

// CheckProtectedModuleRunCfg rejects a destroy of a unit that sets `prevent_destroy`.
//
// Returns [ModuleIsProtected] when the args in opts are a destroy and cfg sets `prevent_destroy`.
func CheckProtectedModuleRunCfg(opts *Options, cfg *runcfg.RunConfig) error {
	if !opts.TerraformCliArgs.IsDestroyCommand(opts.TerraformCliArgs.First()) {
		return nil
	}

	if cfg.PreventDestroy {
		return ModuleIsProtected{ConfigPath: opts.TerragruntConfigPath}
	}

	return nil
}

// setTerragruntNullValuesRunCfg writes null-valued inputs to a tfvars.json file
// that OpenTofu/Terraform will auto-load. This is necessary because OpenTofu/Terraform
// cannot accept null values via environment variables (TF_VAR_*), but it can read them
// from .auto.tfvars.json files.
//
// The file is removed after the run. When the unit runs in place, the file lands in the user's unit directory,
// so an existing file there is never replaced and the run stops with VarsFileExists. In the cache directory
// the file is a disposable copy and is overwritten.
func setTerragruntNullValuesRunCfg(v *venv.Venv, opts *Options, cfg *runcfg.RunConfig) (string, error) {
	jsonEmptyVars := make(map[string]any)

	for varName, varValue := range cfg.Inputs {
		if varValue == nil {
			jsonEmptyVars[varName] = nil
		}
	}

	if len(jsonEmptyVars) == 0 {
		return "", nil
	}

	jsonContents, err := json.MarshalIndent(jsonEmptyVars, "", "  ")
	if err != nil {
		return "", err
	}

	varFile := filepath.Join(opts.CacheDir, NullTFVarsFile)

	if err := writeVarsFile(v.FS, varFile, jsonContents, varsFileDirOf(opts)); err != nil {
		return "", err
	}

	return varFile, nil
}

// varsFileDir is the kind of directory a run writes its variable files to.
type varsFileDir int

const (
	// varsFileDirCache is a cache directory, where variable files are disposable and are overwritten.
	varsFileDirCache varsFileDir = iota
	// varsFileDirUnit is the user's unit directory, where a run never replaces an existing file.
	varsFileDirUnit
)

// varsFileDirOf returns the kind of directory opts.CacheDir is. It is the unit directory when the unit runs in place.
func varsFileDirOf(opts *Options) varsFileDir {
	if filepath.Clean(opts.CacheDir) == filepath.Clean(opts.UnitDir) {
		return varsFileDirUnit
	}

	return varsFileDirCache
}

// writeVarsFile writes contents to path atomically, so path never holds a partial file and nothing is left
// behind when the write fails. In the unit directory, it first reserves path with reserveVarsFile, and the atomic
// write then replaces only that reservation.
func writeVarsFile(fsys vfs.FS, path string, contents []byte, dir varsFileDir) error {
	if dir == varsFileDirCache {
		return vfs.WriteFileAtomic(fsys, path, contents, varsFileMode)
	}

	if err := reserveVarsFile(fsys, path); err != nil {
		return err
	}

	if err := vfs.WriteFileAtomic(fsys, path, contents, varsFileMode); err != nil {
		return errors.Join(err, fsys.Remove(path))
	}

	return nil
}

// reserveVarsFile creates an empty file at path with an exclusive create, so anything already at path, file or
// symlink, or created concurrently, stops the write with VarsFileExists rather than being replaced.
func reserveVarsFile(fsys vfs.FS, path string) error {
	reservation, err := fsys.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, varsFileMode)
	if errors.Is(err, os.ErrExist) {
		return VarsFileExists{Path: path}
	}

	if err != nil {
		return err
	}

	if err := reservation.Close(); err != nil {
		return errors.Join(err, fsys.Remove(path))
	}

	return nil
}

// SetTofuCPUProfileEnv points downstream OpenTofu at a unit-specific CPU profile path when directory collection is enabled.
func SetTofuCPUProfileEnv(l log.Logger, v *venv.Venv, opts *Options) error {
	if opts.ProfileDir == "" {
		return nil
	}

	if opts.TofuCPUProfileUserSet {
		l.Debugf("TOFU_CPU_PROFILE is already set, skipping the per-unit OpenTofu profile path for %s", opts.UnitDir)

		return nil
	}

	v.RequireEnv()

	unitRelDir := filepath.Join("external", filepath.Base(opts.UnitDir)+"-"+util.EncodeBase64Sha1(opts.UnitDir))
	if relPath, err := filepath.Rel(opts.RootWorkingDir, opts.OriginalTerragruntConfigPath); err == nil &&
		filepath.IsLocal(relPath) {
		unitRelDir = filepath.Dir(relPath)
	}

	tofuProfileDir := filepath.Join(opts.ProfileDir, unitRelDir)
	if err := v.FS.MkdirAll(tofuProfileDir, tofuProfileDirMode); err != nil {
		return fmt.Errorf("could not create tofu profile directory: %w", err)
	}

	v.Env[tf.EnvNameTofuCPUProfile] = filepath.Join(tofuProfileDir, tofuCPUProfileFileName(opts.TerraformCommand))

	return nil
}

// tofuCPUProfileFileName returns a per-command profile file name so auto-init and the main command do not overwrite each other.
func tofuCPUProfileFileName(command string) string {
	if command == "" {
		return tofuCPUProfileName
	}

	return "tofu_cpu_" + command + ".prof"
}

// unverifiableApplyFlags names the apply flags that can keep an output of the module out of the state output reads.
var unverifiableApplyFlags = []string{
	"target", "exclude", "target-file", "exclude-file", "state", "state-out", "refresh-only", "help", "h",
}

// errOutputsNotProven is the read error for a stdout that does not prove to hold the object of the outputs.
var errOutputsNotProven = errors.New("the stdout of the output command is not the JSON object of the outputs")

// appliedOutputs holds the names of the outputs that a verifiable apply wrote, and is nil when none were read.
type appliedOutputs map[string]struct{}

// outputEntry is one entry of the JSON object that the output command prints.
type outputEntry struct {
	Sensitive *bool           `json:"sensitive"`
	Type      json.RawMessage `json:"type"`
	Value     json.RawMessage `json:"value"`
}

// requireOutputs returns [RequiredOutputsMissingError] for the required outputs of cfg that applied lacks.
func requireOutputs(opts *Options, cfg *runcfg.RunConfig, applied appliedOutputs) error {
	if applied == nil {
		return nil
	}

	missing := slices.DeleteFunc(slices.Clone(cfg.RequiredOutputs), func(name string) bool {
		_, ok := applied[name]

		return ok
	})
	if len(missing) == 0 {
		return nil
	}

	return RequiredOutputsMissingError{ConfigPath: opts.OriginalTerragruntConfigPath, Names: missing}
}

// readAppliedOutputs returns the outputs after a verifiable apply of a unit with required outputs, or nil.
func readAppliedOutputs(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *Options,
	cfg *runcfg.RunConfig,
) appliedOutputs {
	if len(cfg.RequiredOutputs) == 0 || opts.TerraformCliArgs.First() != tf.CommandNameApply {
		return nil
	}

	if !verifiableApply(opts.TerraformCliArgs, v.Env) {
		l.Debugf(
			"Skipping the check of the declared outputs of %s, because this apply can leave outputs out of the state",
			opts.OriginalTerragruntConfigPath,
		)

		return nil
	}

	outputs, err := readOutputs(ctx, l, v, opts)
	if err != nil {
		l.Warnf(
			"Skipping the check of the declared outputs of %s after apply, because the read of its outputs failed: %v",
			opts.OriginalTerragruntConfigPath,
			err,
		)

		return nil
	}

	return outputs
}

// readOutputs runs the output command in the environment of the apply and returns the names of the outputs.
func readOutputs(ctx context.Context, l log.Logger, v *venv.Venv, opts *Options) (appliedOutputs, error) {
	env := maps.Clone(v.Env)
	maps.DeleteFunc(env, func(name, _ string) bool {
		return name == tf.EnvNameTofuCPUProfile || strings.HasPrefix(name, tf.EnvNameTFCLIArgs)
	})

	env[envNameTFInput] = "0"

	outputV := v.WithWriter(io.Discard)
	outputV.Env = env

	args := iacargs.New(tf.CommandNameOutput, tf.FlagNameJSON)

	tfOpts := opts.tfRunOptions(v.Exec, env)
	tfOpts.TerraformCliArgs = args

	out, err := tf.RunCommandWithOutput(tf.ContextWithTerraformCommandHook(ctx, nil), l, outputV, tfOpts, args.Slice()...)
	if err != nil {
		return nil, err
	}

	return parseOutputs(out.Stdout.Bytes())
}

// parseOutputs returns the names in the object of outputs of stdout, or an error when no object proves to be it.
func parseOutputs(stdout []byte) (appliedOutputs, error) {
	object, err := tf.ExtractFirstJSONObject(stdout)
	if err != nil {
		return nil, err
	}

	entries := map[string]outputEntry{}
	if err := json.Unmarshal(object, &entries); err != nil {
		return nil, err
	}

	text := bytes.TrimSpace(stdout)
	if len(entries) == 0 && string(text) != "{}" && !bytes.HasPrefix(text, []byte("{}\n")) {
		return nil, errOutputsNotProven
	}

	outputs := make(appliedOutputs, len(entries))

	for name, entry := range entries {
		if entry.Sensitive == nil || entry.Type == nil || entry.Value == nil {
			return nil, errOutputsNotProven
		}

		outputs[name] = struct{}{}
	}

	return outputs, nil
}

// verifiableApply reports whether args with env run an apply that writes every output to the state output reads.
func verifiableApply(args *iacargs.IacArgs, env map[string]string) bool {
	fromEnv := env[tf.EnvNameTFCLIArgs+"_"+tf.CommandNameApply] + " " + env[tf.EnvNameTFCLIArgs]
	if args.First() != tf.CommandNameApply || strings.ContainsAny(fromEnv, `"'\`) || respelledCLIArgs(env) {
		return false
	}

	all := iacargs.New(slices.Concat(
		[]string{tf.CommandNameApply},
		strings.Fields(fromEnv),
		args.Flags,
		args.Arguments,
	)...)

	positional := len(args.SubCommand) + len(all.SubCommand) + len(all.Arguments)
	if positional > 0 || slices.Contains(all.Flags, "--") || all.IsDestroy(tf.CommandNameApply) {
		return false
	}

	return !slices.ContainsFunc(unverifiableApplyFlags, all.HasFlag)
}

// respelledCLIArgs reports whether env names a TF_CLI_ARGS variable in a letter case that only Windows reads.
func respelledCLIArgs(env map[string]string) bool {
	applyArgs := tf.EnvNameTFCLIArgs + "_" + tf.CommandNameApply

	for name := range env {
		if name != applyArgs && strings.EqualFold(name, applyArgs) {
			return true
		}

		upper := strings.ToUpper(name)
		if !strings.HasPrefix(name, tf.EnvNameTFCLIArgs) && strings.HasPrefix(upper, tf.EnvNameTFCLIArgs) {
			return true
		}
	}

	return false
}
