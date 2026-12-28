package run

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"errors"

	"github.com/gruntwork-io/terragrunt/internal/cloner"
	"github.com/gruntwork-io/terragrunt/internal/engine"
	"github.com/gruntwork-io/terragrunt/internal/errorconfig"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/iacargs"
	"github.com/gruntwork-io/terragrunt/internal/iam"
	"github.com/gruntwork-io/terragrunt/internal/remotestate"
	"github.com/gruntwork-io/terragrunt/internal/report"
	"github.com/gruntwork-io/terragrunt/internal/shell"
	"github.com/gruntwork-io/terragrunt/internal/strict"
	"github.com/gruntwork-io/terragrunt/internal/telemetry"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/internal/tflint"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/log/format/placeholders"
)

const (
	defaultTFDataDir   = ".terraform"
	defaultSignalsFile = "error-signals.json"
)

// NewOptions returns an empty Options.
func NewOptions() *Options {
	return &Options{}
}

// Options contains the configuration needed by run.Run and its helpers.
// This is a focused subset of options.TerragruntOptions.
type Options struct {
	TerraformCliArgs             *iacargs.IacArgs
	EngineConfig                 *engine.EngineConfig
	EngineOptions                *engine.EngineOptions
	Errors                       *errorconfig.Config
	FeatureFlags                 map[string]string
	Telemetry                    *telemetry.Options
	SourceMap                    map[string]string
	TFPath                       string
	TerraformCommand             string
	TofuImplementation           tfimpl.Type
	TerragruntConfigPath         string
	OriginalTerragruntConfigPath string
	UnitDir                      string
	CacheDir                     string
	DownloadDir                  string
	RootWorkingDir               string
	ProfileDir                   string
	OriginalTofuCommand          string
	Source                       string
	AuthProviderCmd              string
	OriginalIAMRoleOptions       iam.RoleOptions
	IAMRoleOptions               iam.RoleOptions
	Experiments                  experiment.Experiments
	VariablesBlockTip            Tip
	StrictControls               strict.Controls
	MaxFoldersToCheck            int
	CASCloneDepth                int
	CASProbeTTL                  time.Duration
	NoCAS                        bool
	CASOffline                   bool
	CASRefresh                   bool
	NoHooks                      bool
	TofuCPUProfileUserSet        bool
	AutoRetry                    bool
	Headless                     bool
	NonInteractive               bool
	Debug                        bool
	AutoInit                     bool
	JSONLogFormat                bool
	BackendBootstrap             bool
	FailIfBucketCreationRequired bool
	DisableBucketUpdate          bool
	SourceUpdate                 bool
	ForwardTFStdout              bool
	LogShowAbsPaths              bool
	LogDisableErrorSummary       bool
}

// Clone performs a deep copy of Options.
func (o *Options) Clone() *Options {
	return cloner.Clone(o)
}

// CloneWithConfigPath creates a copy of Options with updated config path and working directory.
func (o *Options) CloneWithConfigPath(
	l log.Logger,
	configPath string,
) (log.Logger, *Options, error) {
	newOpts := o.Clone()

	configPath = filepath.Clean(configPath)
	if !filepath.IsAbs(configPath) {
		absConfigPath, err := filepath.Abs(configPath)
		if err != nil {
			return l, nil, err
		}

		configPath = filepath.Clean(absConfigPath)
	}

	workingDir := filepath.Dir(configPath)

	if configPath != filepath.Clean(o.TerragruntConfigPath) {
		l = l.WithField(placeholders.WorkDirKeyName, workingDir)
	}

	newOpts.TerragruntConfigPath = configPath
	newOpts.UnitDir = workingDir
	newOpts.CacheDir = workingDir

	return l, newOpts, nil
}

// InsertTerraformCliArgs inserts the given args after the terraform command argument.
func (o *Options) InsertTerraformCliArgs(argsToInsert ...string) {
	if o.TerraformCliArgs == nil {
		o.TerraformCliArgs = iacargs.New()
	}

	parsed := iacargs.New(argsToInsert...)

	o.TerraformCliArgs.InsertFlag(0, parsed.Flags...)

	// Handle command field
	switch {
	case o.TerraformCliArgs.Command == "":
		o.TerraformCliArgs.Command = parsed.Command
	case parsed.Command == "" || parsed.Command == o.TerraformCliArgs.Command:
		// no-op
	case iacargs.IsKnownSubCommand(parsed.Command):
		o.TerraformCliArgs.SubCommand = []string{parsed.Command}
	default:
		o.TerraformCliArgs.InsertArguments(0, parsed.Command)
	}

	if len(parsed.SubCommand) > 0 {
		o.TerraformCliArgs.SubCommand = parsed.SubCommand
	}

	o.TerraformCliArgs.InsertArguments(0, parsed.Arguments...)
}

// AppendTerraformCliArgs appends the given args after the current TerraformCliArgs.
func (o *Options) AppendTerraformCliArgs(argsToAppend ...string) {
	if o.TerraformCliArgs == nil {
		o.TerraformCliArgs = iacargs.New()
	}

	parsed := iacargs.New(argsToAppend...)

	o.TerraformCliArgs.AppendFlag(parsed.Flags...)

	if parsed.Command != "" {
		o.TerraformCliArgs.AppendArgument(parsed.Command)
	}

	o.TerraformCliArgs.AppendArgument(parsed.Arguments...)

	if len(parsed.SubCommand) > 0 {
		o.TerraformCliArgs.SubCommand = parsed.SubCommand
	}
}

// TerraformDataDir returns Terraform data directory (.terraform by default,
// overridden by the TF_DATA_DIR entry in env).
func (o *Options) TerraformDataDir(env map[string]string) string {
	if tfDataDir, ok := env["TF_DATA_DIR"]; ok {
		return tfDataDir
	}

	return defaultTFDataDir
}

// DataDir returns the Terraform data directory prepended with the working
// directory path.
func (o *Options) DataDir(env map[string]string) string {
	tfDataDir := o.TerraformDataDir(env)
	if filepath.IsAbs(tfDataDir) {
		return tfDataDir
	}

	return filepath.Join(o.CacheDir, tfDataDir)
}

// shellRunOptions builds a *shell.ShellOptions from this Options.
func (o *Options) shellRunOptions(e vexec.Exec, env map[string]string) *shell.ShellOptions {
	s := shell.NewShellOptions(env).
		WithWorkingDir(o.CacheDir).
		WithUnitDir(o.UnitDir).
		WithTelemetry(o.Telemetry).
		WithEngine(o.EngineConfig, o.EngineOptions).
		WithTFPath(tfimpl.BinaryOrDefault(e, o.TFPath)).
		WithRootWorkingDir(o.RootWorkingDir).
		WithExperiments(o.Experiments).
		WithHeadless(o.Headless).
		WithForwardTFStdout(o.ForwardTFStdout)
	s.LogShowAbsPaths = o.LogShowAbsPaths
	s.LogDisableErrorSummary = o.LogDisableErrorSummary

	return s
}

// tfRunOptions builds a *tf.TFOptions from this Options.
func (o *Options) tfRunOptions(e vexec.Exec, env map[string]string) *tf.TFOptions {
	return &tf.TFOptions{
		JSONLogFormat:                o.JSONLogFormat,
		OriginalTerragruntConfigPath: o.OriginalTerragruntConfigPath,
		TerragruntConfigPath:         o.TerragruntConfigPath,
		TofuImplementation:           o.TofuImplementation,
		TerraformCliArgs:             o.TerraformCliArgs,
		ShellOptions:                 o.shellRunOptions(e, env),
	}
}

// remoteStateOpts builds a *remotestate.Options from this Options.
func (o *Options) remoteStateOpts(e vexec.Exec, env map[string]string) *remotestate.Options {
	return &remotestate.Options{
		Experiments:                  o.Experiments,
		IAMRoleOptions:               o.IAMRoleOptions,
		StrictControls:               o.StrictControls,
		NonInteractive:               o.NonInteractive,
		FailIfBucketCreationRequired: o.FailIfBucketCreationRequired,
		TFRunOpts:                    o.tfRunOptions(e, env),
		DisableBucketUpdate:          o.DisableBucketUpdate,
	}
}

// tflintRunOptions builds a *tflint.TFLintOptions from this Options.
func (o *Options) tflintRunOptions(e vexec.Exec, env map[string]string) *tflint.TFLintOptions {
	return &tflint.TFLintOptions{
		ShellOptions:         o.shellRunOptions(e, env),
		LogShowAbsPaths:      o.LogShowAbsPaths,
		WorkingDir:           o.CacheDir,
		RootWorkingDir:       o.RootWorkingDir,
		TerragruntConfigPath: o.TerragruntConfigPath,
		MaxFoldersToCheck:    o.MaxFoldersToCheck,
	}
}

// RunWithErrorHandling runs the given operation and handles errors according to the configuration.
func (o *Options) RunWithErrorHandling(
	ctx context.Context,
	l log.Logger,
	fsys vfs.FS,
	r *report.Report,
	operation func() error,
) error {
	if o.Errors == nil {
		return operation()
	}

	currentAttempt := 1

	reportWorkingDir := o.CacheDir
	if o.OriginalTerragruntConfigPath != "" {
		reportWorkingDir = filepath.Dir(o.OriginalTerragruntConfigPath)
	}

	reportDir := filepath.Clean(reportWorkingDir)

	for {
		err := operation()
		if err == nil {
			return nil
		}

		action, recoveryErr := o.Errors.AttemptErrorRecovery(l, err, currentAttempt)
		if recoveryErr != nil {
			if maxAttemptsReachedError, ok := errors.AsType[*errorconfig.MaxAttemptsReachedError](recoveryErr); ok {
				return maxAttemptsReachedError
			}

			return fmt.Errorf("encountered error while attempting error recovery: %w", recoveryErr)
		}

		if action == nil {
			return err
		}

		if action.ShouldIgnore {
			l.Warnf("Ignoring error, reason: %s", action.IgnoreMessage)

			clearDetailedExitCodeError(ctx, filepath.Dir(o.OriginalTerragruntConfigPath))

			if len(action.IgnoreSignals) > 0 {
				if err := o.handleIgnoreSignals(l, fsys, action.IgnoreSignals); err != nil {
					return err
				}
			}

			run, err := r.EnsureRun(l, reportDir)
			if err != nil {
				return err
			}

			if err := r.EndRun(
				l,
				run.Path,
				report.WithResult(report.ResultSucceeded),
				report.WithReason(report.ReasonErrorIgnored),
				report.WithCauseIgnoreBlock(action.IgnoreBlockName),
			); err != nil {
				return err
			}

			return nil
		}

		if action.ShouldRetry {
			if !o.AutoRetry {
				return err
			}

			l.Warnf(
				"Encountered retryable error: %s\nAttempt %d of %d. Waiting %d second(s) before retrying...",
				action.RetryBlockName,
				currentAttempt,
				action.RetryAttempts,
				action.RetrySleepSecs,
			)

			run, err := r.EnsureRun(l, reportDir)
			if err != nil {
				return err
			}

			if err := r.EndRun(
				l,
				run.Path,
				report.WithResult(report.ResultSucceeded),
				report.WithReason(report.ReasonRetrySucceeded),
				report.WithCauseRetryBlock(action.RetryBlockName),
			); err != nil {
				return err
			}

			select {
			case <-time.After(time.Duration(action.RetrySleepSecs) * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}

			currentAttempt++

			continue
		}

		return err
	}
}

func (o *Options) handleIgnoreSignals(l log.Logger, fsys vfs.FS, signals map[string]any) error {
	signalsFile := filepath.Join(o.CacheDir, defaultSignalsFile)

	signalsJSON, err := json.MarshalIndent(signals, "", "  ")
	if err != nil {
		return err
	}

	const ownerPerms = 0644

	l.Warnf("Writing error signals to %s", signalsFile)

	if err := vfs.WriteFile(fsys, signalsFile, signalsJSON, ownerPerms); err != nil {
		return fmt.Errorf("failed to write signals file %s: %w", signalsFile, err)
	}

	return nil
}

// clearDetailedExitCodeError replaces an error exit code recorded for unitDir in the context's
// [tf.DetailedExitCodeMap] with [tf.DetailedExitCodeSuccess]. Any other recorded code is kept.
func clearDetailedExitCodeError(ctx context.Context, unitDir string) {
	exitCodes := tf.DetailedExitCodeFromContext(ctx)
	if exitCodes == nil {
		return
	}

	if exitCodes.Get(unitDir) != tf.DetailedExitCodeError {
		return
	}

	exitCodes.Set(unitDir, tf.DetailedExitCodeSuccess)
}
