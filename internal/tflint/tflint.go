// Package tflint embeds execution of tflint, which is under an MPL license, and you can
// find its source code at https://github.com/terraform-linters/tflint
package tflint

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/shell"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"

	"github.com/gruntwork-io/terragrunt/internal/util"
)

// TFLintOptions contains the subset of configuration needed by tflint execution.
type TFLintOptions struct {
	ShellOptions         *shell.ShellOptions
	WorkingDir           string
	RootWorkingDir       string
	TerragruntConfigPath string
	MaxFoldersToCheck    int
	LogShowAbsPaths      bool
}

const (
	// tfVarPrefix Prefix to use for terraform variables set with environment variables.
	tfVarPrefix      = "TF_VAR_"
	tfExternalTFLint = "--terragrunt-external-tflint"
)

// RunTflintWithOpts runs tflint with the given options and returns an error if there are any issues.
func RunTflintWithOpts(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *TFLintOptions,
	cfg *runcfg.RunConfig,
	hook *runcfg.Hook,
) error {
	hookExecute := slices.Clone(hook.Execute)
	hookExecute = slices.DeleteFunc(hookExecute, func(arg string) bool {
		return arg == tfExternalTFLint
	})

	// try to fetch configuration file from hook parameters
	configFile, err := ConfigFilePath(l, v.FS, opts, hookExecute)
	if err != nil {
		return err
	}

	l.Debugf("Using .tflint.hcl file in %s",
		util.RelPathForLog(opts.RootWorkingDir, configFile, opts.LogShowAbsPaths))

	variables, err := InputsToTflintVar(cfg.Inputs)
	if err != nil {
		return err
	}

	tfVariables, err := TFArgumentsToVar(l, v.FS, hook, &cfg.Terraform)
	if err != nil {
		return err
	}

	l.Debugf(
		"Initializing tflint in directory %s",
		util.RelPathForLog(opts.RootWorkingDir, opts.WorkingDir, opts.LogShowAbsPaths),
	)

	tflintArgs := hookExecute[1:]

	configFileRel := util.RelPathForLog(opts.WorkingDir, configFile, opts.LogShowAbsPaths)
	chdirRel := util.RelPathForLog(opts.RootWorkingDir, opts.WorkingDir, opts.LogShowAbsPaths)

	// tflint init
	initArgs := []string{"tflint", "--init", "--config", configFileRel, "--chdir", chdirRel}
	l.Debugf("Running external tflint init with args %v", initArgs)

	_, err = shell.RunCommandWithOutput(
		ctx,
		l,
		v,
		opts.ShellOptions,
		opts.RootWorkingDir,
		false,
		false,
		initArgs[0],
		initArgs[1:]...)
	if err != nil {
		return ErrorRunningTflint{Args: initArgs, Err: err}
	}

	// tflint execution
	args := make([]string, 0, 5+len(variables)+len(tfVariables)+len(tflintArgs))
	args = append(args,
		"tflint",
		"--config", configFileRel,
		"--chdir", chdirRel,
	)
	args = append(args, variables...)
	args = append(args, tfVariables...)
	args = append(args, tflintArgs...)

	l.Debugf("Running external tflint with args %v", args)

	_, err = shell.RunCommandWithOutput(
		ctx,
		l,
		v,
		opts.ShellOptions,
		opts.RootWorkingDir,
		false,
		false,
		args[0],
		args[1:]...)
	if err != nil {
		return ErrorRunningTflint{Args: args, Err: err}
	}

	l.Info("Tflint has run successfully. No issues found.")

	return nil
}

// InputsToTflintVar converts the inputs map to a list of tflint variables.
func InputsToTflintVar(inputs map[string]any) ([]string, error) {
	variables := make([]string, 0, len(inputs))

	// Sorted so that repeated runs produce the same command line.
	for _, key := range slices.Sorted(maps.Keys(inputs)) {
		varValue, err := util.AsTerraformEnvVarJSONValue(inputs[key])
		if err != nil {
			return nil, err
		}

		newVar := fmt.Sprintf("--var=%s=%s", key, varValue)
		variables = append(variables, newVar)
	}

	return variables, nil
}

// Custom error types

// ErrorRunningTflint is returned when `tflint --init` or the `tflint` run itself fails. A non-zero exit
// because tflint reported issues counts as a failure.
type ErrorRunningTflint struct {
	Err  error
	Args []string
}

func (err ErrorRunningTflint) Error() string {
	if err.Err != nil {
		return fmt.Sprintf(
			"Error encountered while running tflint with args: '%v': %s",
			err.Args,
			err.Err,
		)
	}

	return fmt.Sprintf("Error encountered while running tflint with args: '%v'", err.Args)
}

func (err ErrorRunningTflint) Unwrap() error {
	return err.Err
}

// IssuesFound is the error for a tflint run that reported issues.
type IssuesFound struct{}

func (err IssuesFound) Error() string {
	return "Tflint found issues in the project. Check for the tflint logs."
}

// UnknownError is the error for a tflint exit status that has no defined meaning.
type UnknownError struct {
	statusCode int
}

func (err UnknownError) Error() string {
	return fmt.Sprintf("Unknown status code from tflint: %d", err.statusCode)
}

// ConfigNotFound is returned when no .tflint.hcl exists in the unit's directory or its parents, searching up to
// the root or the folder limit.
type ConfigNotFound struct {
	cause string
}

func (err ConfigNotFound) Error() string {
	return "Could not find .tflint.hcl config file in the parent folders: " + err.cause
}

// TFArgumentsToVar converts variables from the terraform config to a list of tflint variables.
func TFArgumentsToVar(l log.Logger, fsys vfs.FS, hook *runcfg.Hook,
	tfCfg *runcfg.TerraformConfig) ([]string, error) {
	var variables []string

	for i := range tfCfg.ExtraArgs {
		arg := &tfCfg.ExtraArgs[i]
		// use extra args which will be used on same command as hook
		if !slices.ContainsFunc(arg.Commands, func(cmd string) bool {
			return slices.Contains(hook.Commands, cmd)
		}) {
			continue
		}

		if len(arg.EnvVars) > 0 {
			// extract env_vars, sorted so that repeated runs produce the same command line
			for _, name := range slices.Sorted(maps.Keys(arg.EnvVars)) {
				if after, ok := strings.CutPrefix(name, tfVarPrefix); ok {
					varName := after

					varValue, err := util.AsTerraformEnvVarJSONValue(arg.EnvVars[name])
					if err != nil {
						return nil, err
					}

					newVar := fmt.Sprintf("--var=%s=%s", varName, varValue)
					variables = append(variables, newVar)
				}
			}
		}

		variables = append(variables, varFlagsFromArguments(arg.Arguments)...)

		if len(arg.RequiredVarFiles) > 0 {
			// extract required variables
			for _, file := range arg.RequiredVarFiles {
				newVar := "--var-file=" + file
				variables = append(variables, newVar)
			}
		}

		if len(arg.OptionalVarFiles) > 0 {
			// extract optional variables
			for _, file := range util.RemoveDuplicatesKeepLast(arg.OptionalVarFiles) {
				exists, err := vfs.FileExists(fsys, file)
				if err != nil {
					l.Debugf("Skipping tflint var-file %s: %v", file, err)
					continue
				}

				if exists {
					newVar := "--var-file=" + file
					variables = append(variables, newVar)

					continue
				}

				l.Debugf("Skipping tflint var-file %s as it does not exist", file)
			}
		}
	}

	return variables, nil
}

// FindConfigInProject looks for a .tflint.hcl file in the current
// folder or it's parents. When running from cache, we start searching
// from the original config directory to find config in the source directory.
func FindConfigInProject(l log.Logger, fsys vfs.FS, opts *TFLintOptions) (string, error) {
	startDir := opts.WorkingDir
	if opts.TerragruntConfigPath != "" {
		startDir = filepath.Dir(opts.TerragruntConfigPath)
	}

	previousDir := startDir

	// To avoid getting into an accidental infinite loop (e.g. do to cyclical symlinks), set a max on the number of
	// parent folders we'll check
	for range opts.MaxFoldersToCheck {
		currentDir := filepath.Dir(previousDir)
		l.Debugf("Finding .tflint.hcl file from %s and going to %s",
			util.RelPathForLog(opts.RootWorkingDir, previousDir, opts.LogShowAbsPaths),
			util.RelPathForLog(opts.RootWorkingDir, currentDir, opts.LogShowAbsPaths))

		if currentDir == previousDir {
			return "", ConfigNotFound{cause: "Traversed all the day to the root"}
		}

		fileToFind := filepath.Join(previousDir, ".tflint.hcl")

		exists, err := vfs.FileExists(fsys, fileToFind)
		if err != nil {
			return "", err
		}

		if exists {
			l.Debugf("Found .tflint.hcl in %s",
				util.RelPathForLog(opts.RootWorkingDir, fileToFind, opts.LogShowAbsPaths))

			return fileToFind, nil
		}

		previousDir = currentDir
	}

	return "", ConfigNotFound{
		cause: fmt.Sprintf("Exceeded maximum folders to check (%d)", opts.MaxFoldersToCheck),
	}
}

// ConfigFilePath returns the configuration file specified in the --config argument,
// or the result of walking parents to find a .tflint.hcl file.
func ConfigFilePath(
	l log.Logger,
	fsys vfs.FS,
	opts *TFLintOptions,
	arguments []string,
) (string, error) {
	// The spellings tflint accepts for the flag that names its configuration file.
	configFlags := []string{"--config", "-c"}

	for i, arg := range arguments {
		for _, flag := range configFlags {
			if arg == flag && len(arguments) > i+1 {
				return arguments[i+1], nil
			}

			if after, ok := strings.CutPrefix(arg, flag+"="); ok {
				return after, nil
			}
		}
	}
	// find .tflint.hcl configuration in project files if it is not provided in arguments
	projectConfigFile, err := FindConfigInProject(l, fsys, opts)
	if err != nil {
		return "", err
	}

	return projectConfigFile, nil
}

// varFlagsFromArguments returns a tflint --var or --var-file flag for each -var and -var-file flag in args.
//
// It reads -var, --var, -var-file and --var-file, with the value after an equals sign or in the next argument, as
// OpenTofu does.
func varFlagsFromArguments(args []string) []string {
	var flags []string

	for i := 0; i < len(args); i++ {
		flag, ok := strings.CutPrefix(args[i], "-")
		if !ok {
			continue
		}

		flag, value, inline := strings.Cut(strings.TrimPrefix(flag, "-"), "=")
		if flag != "var" && flag != "var-file" {
			continue
		}

		if !inline {
			i++
			if i == len(args) {
				// A run can still give the flag its value, from the next extra_arguments block or the command line.
				break
			}

			value = args[i]
		}

		flags = append(flags, "--"+flag+"="+value)
	}

	return flags
}
