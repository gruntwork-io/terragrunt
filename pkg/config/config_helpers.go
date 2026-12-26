package config

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/git"
	semver "github.com/gruntwork-io/terragrunt/internal/semver"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/gocty"

	"errors"

	"github.com/gruntwork-io/terragrunt/internal/awshelper"
	"github.com/gruntwork-io/terragrunt/internal/cache"
	"github.com/gruntwork-io/terragrunt/internal/clihelper"
	"github.com/gruntwork-io/terragrunt/internal/ctyhelper"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/glob"
	"github.com/gruntwork-io/terragrunt/internal/gzipcompat"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/internal/retry"
	"github.com/gruntwork-io/terragrunt/internal/shell"
	"github.com/gruntwork-io/terragrunt/internal/strict/controls"
	"github.com/gruntwork-io/terragrunt/internal/telemetry"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/patch"
	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/upstream/lang"
	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/upstream/lang/funcs"
	"github.com/gruntwork-io/terragrunt/internal/vsops"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

const (
	noMatchedPats = 1
	matchedPats   = 2
)

// RunCmdCacheEntry stores run_cmd results including output for replay.
// This allows the output to be replayed on cache hits, which is necessary
// when the command was first executed during discovery phase (with io.Discard writers)
// but needs to show output during the execution phase (with real writers).
type RunCmdCacheEntry struct {
	// Stdout is the raw stdout of the command.
	Stdout string
	// Stderr is the raw stderr of the command.
	Stderr string
	// replayOnce ensures output is replayed exactly once to a real (non-Discard) writer.
	replayOnce sync.Once
}

// Value returns the whitespace-trimmed stdout, which is the return value of run_cmd.
func (e *RunCmdCacheEntry) Value() string {
	return strings.TrimSuffix(e.Stdout, "\n")
}

const (
	// FuncNameFindInParentFolders names the `find_in_parent_folders` function.
	FuncNameFindInParentFolders = "find_in_parent_folders"
	// FuncNamePathRelativeToInclude names the `path_relative_to_include` function.
	FuncNamePathRelativeToInclude = "path_relative_to_include"
	// FuncNamePathRelativeFromInclude names the `path_relative_from_include` function.
	FuncNamePathRelativeFromInclude = "path_relative_from_include"
	// FuncNameGetEnv names the `get_env` function.
	FuncNameGetEnv = "get_env"
	// FuncNameRunCmd names the `run_cmd` function.
	FuncNameRunCmd = "run_cmd"
	// FuncNameReadTerragruntConfig names the `read_terragrunt_config` function.
	FuncNameReadTerragruntConfig = "read_terragrunt_config"
	// FuncNameGetPlatform names the `get_platform` function.
	FuncNameGetPlatform = "get_platform"
	// FuncNameGetRepoRoot names the `get_repo_root` function.
	FuncNameGetRepoRoot = "get_repo_root"
	// FuncNameGetPathFromRepoRoot names the `get_path_from_repo_root` function.
	FuncNameGetPathFromRepoRoot = "get_path_from_repo_root"
	// FuncNameGetPathToRepoRoot names the `get_path_to_repo_root` function.
	FuncNameGetPathToRepoRoot = "get_path_to_repo_root"
	// FuncNameGetTerragruntDir names the `get_terragrunt_dir` function.
	FuncNameGetTerragruntDir = "get_terragrunt_dir"
	// FuncNameGetOriginalTerragruntDir names the `get_original_terragrunt_dir` function.
	FuncNameGetOriginalTerragruntDir = "get_original_terragrunt_dir"
	// FuncNameGetTerraformCommand names the `get_terraform_command` function.
	FuncNameGetTerraformCommand = "get_terraform_command"
	// FuncNameGetTerraformCLIArgs names the `get_terraform_cli_args` function.
	FuncNameGetTerraformCLIArgs = "get_terraform_cli_args"
	// FuncNameGetParentTerragruntDir names the `get_parent_terragrunt_dir` function.
	FuncNameGetParentTerragruntDir = "get_parent_terragrunt_dir"
	// FuncNameGetAWSAccountAlias names the `get_aws_account_alias` function.
	FuncNameGetAWSAccountAlias = "get_aws_account_alias"
	// FuncNameGetAWSAccountID names the `get_aws_account_id` function.
	FuncNameGetAWSAccountID = "get_aws_account_id"
	// FuncNameGetAWSCallerIdentityArn names the `get_aws_caller_identity_arn` function.
	FuncNameGetAWSCallerIdentityArn = "get_aws_caller_identity_arn"
	// FuncNameGetAWSCallerIdentityUserID names the `get_aws_caller_identity_user_id` function.
	FuncNameGetAWSCallerIdentityUserID = "get_aws_caller_identity_user_id"
	// FuncNameGetTerraformCommandsThatNeedVars names the `get_terraform_commands_that_need_vars` function.
	FuncNameGetTerraformCommandsThatNeedVars = "get_terraform_commands_that_need_vars"
	// FuncNameGetTerraformCommandsThatNeedLocking names the `get_terraform_commands_that_need_locking` function.
	FuncNameGetTerraformCommandsThatNeedLocking = "get_terraform_commands_that_need_locking"
	// FuncNameGetTerraformCommandsThatNeedInput names the `get_terraform_commands_that_need_input` function.
	FuncNameGetTerraformCommandsThatNeedInput = "get_terraform_commands_that_need_input"
	// FuncNameGetTerraformCommandsThatNeedParallelism names the `get_terraform_commands_that_need_parallelism`
	// function.
	FuncNameGetTerraformCommandsThatNeedParallelism = "get_terraform_commands_that_need_parallelism"
	// FuncNameSopsDecryptFile names the `sops_decrypt_file` function.
	FuncNameSopsDecryptFile = "sops_decrypt_file"
	// FuncNameGetTerragruntSourceCLIFlag names the `get_terragrunt_source_cli_flag` function.
	FuncNameGetTerragruntSourceCLIFlag = "get_terragrunt_source_cli_flag"
	// FuncNameGetDefaultRetryableErrors names the `get_default_retryable_errors` function.
	FuncNameGetDefaultRetryableErrors = "get_default_retryable_errors"
	// FuncNameReadTfvarsFile names the `read_tfvars_file` function.
	FuncNameReadTfvarsFile = "read_tfvars_file"
	// FuncNameGetWorkingDir names the `get_working_dir` function.
	FuncNameGetWorkingDir = "get_working_dir"
	// FuncNameMarkAsRead names the `mark_as_read` function.
	FuncNameMarkAsRead = "mark_as_read"
	// FuncNameMarkGlobAsRead names the `mark_glob_as_read` function.
	FuncNameMarkGlobAsRead = "mark_glob_as_read"
	// FuncNameConstraintCheck names the `constraint_check` function.
	FuncNameConstraintCheck = "constraint_check"
	// FuncNameDeepMerge names the `deep_merge` function.
	FuncNameDeepMerge = "deep_merge"
	// FuncNameBase64Gzip names the `base64gzip` function, which comes from the OpenTofu function library.
	FuncNameBase64Gzip = "base64gzip"
	// FuncNameBase64GzipCompat names the `base64gzip_compat` function, which reproduces the `base64gzip` output of
	// Terragrunt v1.1.3 and earlier.
	FuncNameBase64GzipCompat = "base64gzip_compat"
	// FuncNameToSlash names the `to_slash` function, which replaces each path separator of the operating system with
	// a forward slash.
	FuncNameToSlash = "to_slash"
	// FuncNameFromSlash names the `from_slash` function, which replaces each forward slash with the path separator of
	// the operating system.
	FuncNameFromSlash = "from_slash"
)

// TerraformCommandsNeedLocking is a list of terraform commands that accept -lock-timeout
var TerraformCommandsNeedLocking = []string{
	"apply",
	"destroy",
	"import",
	"plan",
	"refresh",
	"taint",
	"untaint",
}

// TerraformCommandsNeedVars is a list of terraform commands that accept -var or -var-file
var TerraformCommandsNeedVars = []string{
	"apply",
	"console",
	"destroy",
	"import",
	"plan",
	"push",
	"refresh",
}

// TerraformCommandsNeedInput is list of terraform commands that accept -input=
var TerraformCommandsNeedInput = []string{
	"apply",
	"import",
	"init",
	"plan",
	"refresh",
}

// TerraformCommandsNeedParallelism is a list of terraform commands that accept -parallelism=
var TerraformCommandsNeedParallelism = []string{
	"apply",
	"plan",
	"destroy",
}

// EnvVar holds the arguments of a `get_env` call. IsRequired is set when the call passes no default.
type EnvVar struct {
	Name         string
	DefaultValue string
	IsRequired   bool
}

// TrackInclude is used to differentiate between an included config in the current parsing ctx, and an included
// config that was passed through from a previous parsing ctx.
type TrackInclude struct {
	// CurrentMap is the map version of CurrentList that maps the block labels to the included config.
	CurrentMap map[string]IncludeConfig
	// Original is used to track the original included config, and is used for resolving the include related
	// functions.
	Original *IncludeConfig
	// AutoIncludeOverride is the sibling terragrunt.autoinclude.hcl registered as a high-priority override that is merged on top and wins, kept off CurrentList/CurrentMap so include-identity readers never see it.
	AutoIncludeOverride *IncludeConfig
	// CurrentList is used to track the list of configs that should be imported and merged before the final
	// TerragruntConfig is returned. This preserves the order of the blocks as they appear in the config, so that we can
	// merge the included config in the right order.
	CurrentList IncludeConfigs
}

// CreateTerragruntEvalContext creates an EvalContext for the HCL2 parser. We can define functions and variables in this
// ctx that the HCL2 parser will make available to the Terragrunt configuration during parsing. The functions reach the
// OS through v.
//
// The context may leave out the functions that calls does not name, so pass the calls of the HCL it evaluates. The
// `include` variable holds what exposed gives for each exposed include block.
func CreateTerragruntEvalContext(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	cfgPath string,
	calls hclparse.FunctionCalls,
	exposed ExposedInclude,
) (*hcl.EvalContext, error) {
	vars, err := TerragruntEvalVariables(ctx, l, pctx, cfgPath, exposed)
	if err != nil {
		return nil, err
	}

	return TerragruntEvalContext(ctx, l, v, s, pctx, cfgPath, calls, vars), nil
}

// evalContextWithoutIncludes returns the eval context [CreateTerragruntEvalContext] builds for a file that has no
// include blocks, such as a stack or values file, so it defines no `include` variable whatever include blocks pctx
// tracks.
func evalContextWithoutIncludes(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	cfgPath string,
	calls hclparse.FunctionCalls,
) *hcl.EvalContext {
	return TerragruntEvalContext(ctx, l, v, s, pctx, cfgPath, calls, evalVariablesWithoutIncludes(pctx))
}

// TerragruntEvalContext returns an eval context with vars and the functions of the config at cfgPath: the OpenTofu
// functions with Terragrunt's patches, and the Terragrunt functions. The functions use ctx, l, v, s, and pctx
// when called.
//
// The context may leave out the functions that calls does not name, so pass the calls of the HCL it evaluates.
//
// The context defines only the functions bound to the parse. Its parent, which every such context shares, defines
// the rest. [EvalFunctions] returns the functions of both. When calls names a function no context defines, the context
// also holds every function of its parent, so the error for that call can suggest any of them.
func TerragruntEvalContext(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	cfgPath string,
	calls hclparse.FunctionCalls,
	vars map[string]cty.Value,
) *hcl.EvalContext {
	evalCtx := sharedFunctions().NewChild()
	evalCtx.Functions = boundFunctions(ctx, l, v, s, pctx, cfgPath, calls)
	evalCtx.Variables = vars

	// hcl suggests a name for an unknown function only from the functions of the context it evaluates with, not of
	// its parents.
	if calls.Known() && callsUndefined(calls, evalCtx.Functions) {
		evalCtx.Functions = EvalFunctions(evalCtx)
	}

	return evalCtx
}

// EvalFunctions returns every function evalCtx and its parents define. A function of a context hides one of the same
// name in its parents.
func EvalFunctions(evalCtx *hcl.EvalContext) map[string]function.Function {
	functions := map[string]function.Function{}

	for c := evalCtx; c != nil; c = c.Parent() {
		for name, fn := range c.Functions {
			if _, hidden := functions[name]; !hidden {
				functions[name] = fn
			}
		}
	}

	return functions
}

const (
	funcNameTemplateString = "templatestring"
	funcNameJSONDecode     = "jsondecode"
)

// openTofuFunctions returns the context that defines the OpenTofu functions that read nothing from a parse. Nothing
// may write to it, since parses read it concurrently.
var openTofuFunctions = sync.OnceValue(func() *hcl.EvalContext {
	functions := lang.MakeBaseFunctionTable("")
	delete(functions, funcNameTemplateString)
	functions[funcNameJSONDecode] = ctyhelper.JSONDecodeFunc()

	return &hcl.EvalContext{Functions: functions}
})

// sharedFunctions returns the parent context of every context [TerragruntEvalContext] builds. It defines the
// Terragrunt functions that read nothing from a parse, and its parent the OpenTofu ones. Nothing may write to it,
// since parses read it concurrently.
var sharedFunctions = sync.OnceValue(func() *hcl.EvalContext {
	evalCtx := openTofuFunctions().NewChild()
	evalCtx.Functions = map[string]function.Function{
		FuncNameGetTerraformCommandsThatNeedVars: wrapStaticValueToStringSliceAsFuncImpl(
			TerraformCommandsNeedVars,
		),
		FuncNameGetTerraformCommandsThatNeedLocking: wrapStaticValueToStringSliceAsFuncImpl(
			TerraformCommandsNeedLocking,
		),
		FuncNameGetTerraformCommandsThatNeedInput: wrapStaticValueToStringSliceAsFuncImpl(
			TerraformCommandsNeedInput,
		),
		FuncNameGetTerraformCommandsThatNeedParallelism: wrapStaticValueToStringSliceAsFuncImpl(
			TerraformCommandsNeedParallelism,
		),
		FuncNameGetDefaultRetryableErrors: wrapStaticValueToStringSliceAsFuncImpl(retry.DefaultRetryableErrors),
		FuncNameConstraintCheck:           wrapStringSliceToBoolAsFuncImpl(ConstraintCheck),
		FuncNameToSlash:                   slashFunc(filepath.ToSlash),
		FuncNameFromSlash:                 slashFunc(filepath.FromSlash),
	}

	return evalCtx
})

// ExposedInclude returns the value the `include` variable holds for include, a block with expose set. pctx is the
// context of the including file, without its include blocks.
type ExposedInclude func(
	ctx context.Context,
	l log.Logger,
	pctx *ParsingContext,
	include *IncludeConfig,
) (cty.Value, error)

// TerragruntEvalVariables returns the variables of the eval context [CreateTerragruntEvalContext] builds for pctx,
// with no functions. The `include` variable holds what exposed gives for each exposed include block.
func TerragruntEvalVariables(
	ctx context.Context,
	l log.Logger,
	pctx *ParsingContext,
	cfgPath string,
	exposed ExposedInclude,
) (map[string]cty.Value, error) {
	vars := evalVariablesWithoutIncludes(pctx)

	if pctx.includes != nil && len(pctx.includes.List) > 0 {
		// For each include block, check if we want to expose the included config, and if so, add under the include
		// variable.
		exposedInclude, err := includeMapAsCtyVal(ctx, l, pctx, exposed)
		if err != nil && len(pctx.PartialParseDecodeList) == 0 {
			return nil, fmt.Errorf(
				"could not resolve exposed includes for eval context in %s: %w",
				cfgPath,
				err,
			)
		}

		if err != nil {
			// Include resolution can fail during partial parsing of configs in dependency chains,
			// e.g. when an included config has a dependency block whose outputs aren't yet available.
			// This is expected and non-fatal — locals referencing the include will be left unevaluated,
			// and the system will fall back to full parsing when needed.
			l.Debugf(
				"Could not resolve exposed includes for eval context in %s (partial parse): %v",
				cfgPath,
				err,
			)
		}

		if err == nil {
			vars[MetadataInclude] = exposedInclude
		}
	}

	return vars, nil
}

// evalVariablesWithoutIncludes returns the variables of [TerragruntEvalVariables] other than `include`.
func evalVariablesWithoutIncludes(pctx *ParsingContext) map[string]cty.Value {
	vars := map[string]cty.Value{}

	if pctx.Path != nil {
		vars[MetadataPath] = *pctx.Path
	}

	vars[MetadataCommands] = commandsVariable()

	if pctx.Locals != nil {
		vars[MetadataLocal] = *pctx.Locals
	}

	if pctx.Features != nil {
		vars[MetadataFeatureFlag] = *pctx.Features
	}

	if pctx.Values != nil {
		vars[MetadataValues] = *pctx.Values
	}

	if pctx.DecodedDependencies != nil {
		vars[MetadataDependency] = *pctx.DecodedDependencies
	}

	return vars
}

// boundFunctions returns the functions of the eval context [TerragruntEvalContext] builds that are bound to the parse
// and that calls names: the OpenTofu functions Terragrunt patches or wraps, and the Terragrunt functions. It returns
// all of them when calls may call any function, and when calls names a function that no context defines, since the
// error for that call suggests a name from the functions the context defines.
func boundFunctions(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	cfgPath string,
	calls hclparse.FunctionCalls,
) map[string]function.Function {
	if !calls.Known() {
		return allBoundFunctions(ctx, l, v, s, pctx, cfgPath)
	}

	functions := terragruntFunctions(ctx, l, v, s, pctx, calls)

	if !callsUndefined(calls, functions) {
		return functions
	}

	maps.Copy(functions, tofuFunctions(ctx, l, v, pctx, cfgPath))

	if callsUndefined(calls, functions) {
		return allBoundFunctions(ctx, l, v, s, pctx, cfgPath)
	}

	return functions
}

// allBoundFunctions returns every function of the eval context [TerragruntEvalContext] builds that is bound to the
// parse.
func allBoundFunctions(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	cfgPath string,
) map[string]function.Function {
	functions := terragruntFunctions(ctx, l, v, s, pctx, hclparse.AnyFunctionCalls())
	maps.Copy(functions, tofuFunctions(ctx, l, v, pctx, cfgPath))

	return functions
}

// callsUndefined reports whether calls has a function that neither functions nor a context every parse shares defines.
func callsUndefined(calls hclparse.FunctionCalls, functions map[string]function.Function) bool {
	for name := range calls.All {
		if _, defined := functions[name]; !defined && !sharedFunction(name) {
			return true
		}
	}

	return false
}

// sharedFunction reports whether a context every parse shares defines the function name, with no bound function
// hiding it.
func sharedFunction(name string) bool {
	if _, ok := sharedFunctions().Functions[name]; ok {
		return true
	}

	_, ok := openTofuFunctions().Functions[name]

	return ok && !slices.Contains(perCallFunctionNames, name)
}

// tofuFunctions returns the OpenTofu functions Terragrunt patches or wraps for a parse of the config at cfgPath. The
// templates of templatefile and templatestring call them, so they are built together.
func tofuFunctions(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	cfgPath string,
) map[string]function.Function {
	baseDir := filepath.Dir(cfgPath)
	shared := openTofuFunctions().Functions

	var functions map[string]function.Function

	templateFunctions := func() map[string]function.Function {
		all := maps.Clone(shared)
		maps.Copy(all, functions)

		return all
	}

	// Patch with our version of these OpenTofu functions
	// so we can thread venv and the logger through.
	functions = patch.Functions(v, l, baseDir, templateFunctions, func(path string) { pctx.FilesRead.Add(path) })
	functions[funcNameTemplateString] = funcs.MakeTemplateStringFunc(baseDir, templateFunctions)

	for _, name := range perCallFunctionNames {
		functions[name] = markingNotShareable(ctx, shared[name])
	}

	return functions
}

// terragruntFunctions returns the Terragrunt functions bound to a parse that calls may call, which use ctx, l, v, s,
// and pctx when called.
func terragruntFunctions(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	calls hclparse.FunctionCalls,
) map[string]function.Function {
	b := &functionBinder{ctx: ctx, l: l, v: v, pctx: pctx, calls: calls, functions: map[string]function.Function{}}

	b.stringsToString(FuncNameFindInParentFolders, FindInParentFolders)
	b.stringsToString(FuncNamePathRelativeToInclude, PathRelativeToInclude)
	b.stringsToString(FuncNamePathRelativeFromInclude, PathRelativeFromInclude)
	b.stringsToString(FuncNameGetEnv, getEnvironmentVariable)
	b.stringsToString(FuncNameRunCmd, RunCommand)
	b.stringsToString(FuncNameGetParentTerragruntDir, GetParentTerragruntDir)
	b.stringsToString(FuncNameSopsDecryptFile, sopsDecryptFile)
	b.stringsToString(FuncNameReadTfvarsFile, readTFVarsFile)
	b.stringsToString(FuncNameMarkAsRead, markAsRead)
	b.stringsToStrings(FuncNameMarkGlobAsRead, markGlobAsRead)
	b.voidToString(FuncNameGetPlatform, getPlatform)
	b.voidToString(FuncNameGetRepoRoot, getRepoRoot)
	b.voidToString(FuncNameGetPathFromRepoRoot, getPathFromRepoRoot)
	b.voidToString(FuncNameGetPathToRepoRoot, getPathToRepoRoot)
	b.voidToString(FuncNameGetTerragruntDir, GetTerragruntDir)
	b.voidToString(FuncNameGetOriginalTerragruntDir, getOriginalTerragruntDir)
	b.voidToString(FuncNameGetTerraformCommand, getTerraformCommand)
	b.voidToString(FuncNameGetAWSAccountAlias, getAWSAccountAlias)
	b.voidToString(FuncNameGetAWSAccountID, getAWSAccountID)
	b.voidToString(FuncNameGetAWSCallerIdentityArn, getAWSCallerIdentityARN)
	b.voidToString(FuncNameGetAWSCallerIdentityUserID, getAWSCallerIdentityUserID)
	b.voidToString(FuncNameGetTerragruntSourceCLIFlag, getTerragruntSourceCliFlag)
	b.voidToString(
		FuncNameGetWorkingDir,
		func(ctx context.Context, l log.Logger, v *venv.Venv, pctx *ParsingContext) (string, error) {
			return getWorkingDir(ctx, l, v, s, pctx)
		},
	)
	b.voidToStrings(FuncNameGetTerraformCLIArgs, getTerraformCliArgs)

	if calls.Calls(FuncNameReadTerragruntConfig) {
		b.functions[FuncNameReadTerragruntConfig] = readTerragruntConfigAsFuncImpl(ctx, l, v, s, pctx)
	}

	if calls.Calls(FuncNameDeepMerge) {
		b.functions[FuncNameDeepMerge] = deepMergeMapValuesAsFuncImpl(pctx)
	}

	if calls.Calls(FuncNameBase64GzipCompat) {
		b.functions[FuncNameBase64GzipCompat] = gzipcompat.Func(func() error {
			if pctx.Experiments.Evaluate(experiment.Base64GzipCompat) {
				return nil
			}

			return Base64GzipCompatRequiresExperimentError{ConfigPath: pctx.TerragruntConfigPath}
		})
	}

	if _, ok := b.functions[FuncNameGetWorkingDir]; ok && pctx.stubWorkingDirFunc {
		b.functions[FuncNameGetWorkingDir] = wrapVoidToEmptyStringAsFuncImpl()
	}

	return b.functions
}

// functionBinder builds the Terragrunt functions bound to a parse that its caller wants.
type functionBinder struct {
	ctx       context.Context
	l         log.Logger
	v         *venv.Venv
	pctx      *ParsingContext
	calls     hclparse.FunctionCalls
	functions map[string]function.Function
}

func (b *functionBinder) stringsToString(
	name string,
	toWrap func(ctx context.Context, l log.Logger, v *venv.Venv, pctx *ParsingContext, params []string) (string, error),
) {
	if b.calls.Calls(name) {
		b.functions[name] = wrapStringSliceToStringAsFuncImpl(b.ctx, b.l, b.v, b.pctx, toWrap)
	}
}

func (b *functionBinder) stringsToStrings(
	name string,
	toWrap func(ctx context.Context, l log.Logger, v *venv.Venv, pctx *ParsingContext, params []string) ([]string, error),
) {
	if b.calls.Calls(name) {
		b.functions[name] = wrapStringSliceToStringSliceAsFuncImpl(b.ctx, b.l, b.v, b.pctx, toWrap)
	}
}

func (b *functionBinder) voidToString(
	name string,
	toWrap func(ctx context.Context, l log.Logger, v *venv.Venv, pctx *ParsingContext) (string, error),
) {
	if b.calls.Calls(name) {
		b.functions[name] = wrapVoidToStringAsFuncImpl(b.ctx, b.l, b.v, b.pctx, toWrap)
	}
}

func (b *functionBinder) voidToStrings(
	name string,
	toWrap func(ctx context.Context, l log.Logger, v *venv.Venv, pctx *ParsingContext) ([]string, error),
) {
	if b.calls.Calls(name) {
		b.functions[name] = wrapVoidToStringSliceAsFuncImpl(b.ctx, b.l, b.v, b.pctx, toWrap)
	}
}

// slashFunc returns a function that takes a path and returns convert(path).
func slashFunc(convert func(path string) string) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "path", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			return cty.StringVal(convert(args[0].AsString())), nil
		},
	})
}

// Return the OS platform
func getPlatform(ctx context.Context, l log.Logger, v *venv.Venv, pctx *ParsingContext) (string, error) {
	v.RequireGOOS()

	return v.Platform.GOOS, nil
}

// Return the repository root as an absolute path
func getRepoRoot(ctx context.Context, _ log.Logger, v *venv.Venv, pctx *ParsingContext) (string, error) {
	return git.GoRepoRoot(ctx, v, pctx.WorkingDir)
}

// Return the path from the repository root
func getPathFromRepoRoot(ctx context.Context, _ log.Logger, v *venv.Venv, pctx *ParsingContext) (string, error) {
	repoAbsPath, err := git.GoRepoRoot(ctx, v, pctx.WorkingDir)
	if err != nil {
		return "", fmt.Errorf("getting git top level dir: %w", err)
	}

	repoAbsPath, workingDir := alignWithRepoRoot(v.FS, repoAbsPath, pctx.WorkingDir)

	repoRelPath, err := filepath.Rel(repoAbsPath, workingDir)
	if err != nil {
		return "", fmt.Errorf("computing path relative to repo root: %w", err)
	}

	return repoRelPath, nil
}

// Return the path to the repository root
func getPathToRepoRoot(ctx context.Context, _ log.Logger, v *venv.Venv, pctx *ParsingContext) (string, error) {
	repoAbsPath, err := git.GoRepoRoot(ctx, v, pctx.WorkingDir)
	if err != nil {
		return "", fmt.Errorf("getting git top level dir: %w", err)
	}

	repoAbsPath, workingDir := alignWithRepoRoot(v.FS, repoAbsPath, pctx.WorkingDir)

	repoRootPathAbs, err := filepath.Rel(workingDir, repoAbsPath)
	if err != nil {
		return "", fmt.Errorf("computing path to repo root: %w", err)
	}

	return strings.TrimSpace(repoRootPathAbs), nil
}

// alignWithRepoRoot returns repoRoot and workingDir spelled so that one contains the other. [git.GoRepoRoot] resolves
// symlinks, so for a working directory reached through a symlink its answer shares no prefix with workingDir.
//
// The root becomes the topmost ancestor of workingDir that resolves to repoRoot, so a symlink inside the repository
// that points back at its root stays part of the path. When workingDir is reached through a symlink to a directory
// below the root, no ancestor resolves to the root, and workingDir is resolved instead.
func alignWithRepoRoot(fsys vfs.FS, repoRoot, workingDir string) (string, string) {
	if rel, err := filepath.Rel(repoRoot, workingDir); err == nil && filepath.IsLocal(rel) {
		return repoRoot, workingDir
	}

	logicalRoot := ""

	for dir := filepath.Clean(workingDir); ; dir = filepath.Dir(dir) {
		if vfs.ResolveForCompare(fsys, dir) == repoRoot {
			logicalRoot = dir
		}

		if filepath.Dir(dir) == dir {
			break
		}
	}

	if logicalRoot != "" {
		return logicalRoot, workingDir
	}

	return repoRoot, vfs.ResolveForCompare(fsys, workingDir)
}

// GetTerragruntDir returns the directory where the Terragrunt configuration file lives.
func GetTerragruntDir(ctx context.Context, l log.Logger, _ *venv.Venv, pctx *ParsingContext) (string, error) {
	return filepath.Dir(pctx.TerragruntConfigPath), nil
}

// Return the directory where the original Terragrunt configuration file lives. This is primarily useful when one
// Terragrunt config is being read from another e.g., if /terraform-code/terragrunt.hcl
// calls read_terragrunt_config("/foo/bar.hcl"), and within bar.hcl, you call get_original_terragrunt_dir(), you'll
// get back /terraform-code.
func getOriginalTerragruntDir(
	ctx context.Context,
	l log.Logger,
	_ *venv.Venv,
	pctx *ParsingContext,
) (string, error) {
	markNotShareable(ctx)

	return filepath.Dir(pctx.OriginalTerragruntConfigPath), nil
}

// GetParentTerragruntDir returns the parent directory where the Terragrunt configuration file lives.
func GetParentTerragruntDir(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	params []string,
) (string, error) {
	parentPath, err := PathRelativeFromInclude(ctx, l, v, pctx, params)
	if err != nil {
		return "", fmt.Errorf("getting path relative from include: %w", err)
	}

	currentPath := filepath.Dir(pctx.TerragruntConfigPath)

	return filepath.Clean(filepath.Join(currentPath, parentPath)), nil
}

func parseGetEnvParameters(parameters []string) (EnvVar, error) {
	envVariable := EnvVar{}

	switch len(parameters) {
	case noMatchedPats:
		envVariable.IsRequired = true
		envVariable.Name = parameters[0]
	case matchedPats:
		envVariable.Name = parameters[0]
		envVariable.DefaultValue = parameters[1]
	default:
		return envVariable, InvalidGetEnvParamsError{
			ActualNumParams: len(parameters),
			Example:         `getEnv("<NAME>", "[DEFAULT]")`,
		}
	}

	if envVariable.Name == "" {
		return envVariable, InvalidEnvParamNameError{EnvName: parameters[0]}
	}

	return envVariable, nil
}

// RunCommand is a helper function that runs a command and returns the stdout as the interpolation
// for each `run_cmd` in locals section, function is called twice result.
//
// The command runs through v.Exec with v.Env as its environment.
func RunCommand(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	args []string,
) (string, error) {
	return runCommandImpl(ctx, l, v, pctx, args)
}

// runCommandImpl contains the actual implementation of RunCommand
func runCommandImpl(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	args []string,
) (string, error) {
	// runCommandCache - cache of evaluated `run_cmd` invocations
	// see: https://github.com/gruntwork-io/terragrunt/issues/1427
	runCommandCache := cache.ContextCache[*RunCmdCacheEntry](ctx, RunCmdCacheContextKey)

	if len(args) == 0 {
		return "", EmptyStringNotAllowedError("parameter to the run_cmd function")
	}

	// Clone the caller's slice before flag stripping. slices.Delete
	// reuses the backing array, so without this the caller's args would
	// be mutated in place and subsequent calls (or shared state in the
	// HCL evaluator) would see post-strip residue.
	args = slices.Clone(args)

	mode := runCmdEchoOutput
	disableCache := false
	useGlobalCache := false

	currentPath := filepath.Dir(pctx.TerragruntConfigPath)

	if pctx.catalogStubDir != "" && currentPath == pctx.catalogStubDir {
		currentPath = filepath.Dir(currentPath)
	}

	cachePath := currentPath

	checkOptions := true
	for checkOptions && len(args) > 0 {
		switch args[0] {
		case "--terragrunt-quiet":
			mode = runCmdQuiet

			args = slices.Delete(args, 0, 1)
		case "--terragrunt-global-cache":
			if disableCache {
				return "", ConflictingRunCmdCacheOptionsError{}
			}

			useGlobalCache = true
			cachePath = "_global_"

			args = slices.Delete(args, 0, 1)
		case "--terragrunt-no-cache":
			if useGlobalCache {
				return "", ConflictingRunCmdCacheOptionsError{}
			}

			disableCache = true

			args = slices.Delete(args, 0, 1)
		default:
			checkOptions = false
		}
	}

	// Re-check after option-stripping; otherwise args[0] / args[1:] below panics.
	if len(args) == 0 {
		return "", EmptyStringNotAllowedError(
			"command parameter to the run_cmd function (only option flags were supplied)",
		)
	}

	// To avoid re-running the same run_cmd command, results are memoized in an in-memory cache
	// keyed by the directory scope, the configured environment, and the exact argv.
	// see: https://github.com/gruntwork-io/terragrunt/issues/1427
	cacheKey := runCmdCacheKey(cachePath, v.Env, args)

	if disableCache {
		markNotShareable(ctx)
	}

	// Skip cache lookup if --terragrunt-no-cache is set
	if !disableCache {
		value, ok, err := cachedRunCmdOutput(ctx, l, v, runCommandCache, cacheKey, mode)
		if err != nil {
			return "", err
		}

		if ok {
			return value, nil
		}

		runCmdLocks := runCmdLocksFromContext(ctx)

		if err := runCmdLocks.LockContext(ctx, cacheKey); err != nil {
			return "", fmt.Errorf("waiting for an identical run_cmd: %w", err)
		}
		defer runCmdLocks.Unlock(cacheKey)

		value, ok, err = cachedRunCmdOutput(ctx, l, v, runCommandCache, cacheKey, mode)
		if err != nil {
			return "", err
		}

		if ok {
			return value, nil
		}
	}

	cmdOutput, err := shell.RunCommandWithOutput(
		ctx,
		l,
		v,
		shellRunOptsFromPctx(v, pctx),
		currentPath,
		true,
		false,
		args[0],
		args[1:]...,
	)
	if err != nil {
		return "", fmt.Errorf("running command: %w", err)
	}

	entry := &RunCmdCacheEntry{
		Stdout: cmdOutput.Stdout.String(),
		Stderr: cmdOutput.Stderr.String(),
	}

	value := entry.Value()

	l.Debugf("run_cmd output: [%s]", mode.loggable(value))

	if err := entry.replay(v, mode); err != nil {
		return "", err
	}

	if !disableCache {
		runCommandCache.Put(ctx, cacheKey, entry)
	}

	return value, nil
}

// runCmdOutputMode is whether a run_cmd call shows its command's stdout.
type runCmdOutputMode int

const (
	// runCmdEchoOutput writes stdout to the caller's writer and logs it.
	runCmdEchoOutput runCmdOutputMode = iota
	// runCmdQuiet, set by --terragrunt-quiet, keeps stdout out of both.
	runCmdQuiet
)

// loggable wraps value in a [redact.Secret] under runCmdQuiet and returns it
// unchanged otherwise.
func (m runCmdOutputMode) loggable(value string) any {
	if m == runCmdQuiet {
		return redact.NewSecret(value)
	}

	return value
}

// replay writes e's output to v's writers the first time a caller with a
// real writer reaches e. The command may first have run during discovery,
// whose writers are [io.Discard], so a later caller writes what it printed.
func (e *RunCmdCacheEntry) replay(v *venv.Venv, mode runCmdOutputMode) error {
	w := v.Writers.Writer
	if w == io.Discard {
		return nil
	}

	var err error

	e.replayOnce.Do(func() {
		if mode == runCmdEchoOutput && e.Stdout != "" {
			if _, err = io.WriteString(w, e.Stdout); err != nil {
				return
			}
		}

		if e.Stderr != "" {
			_, err = io.WriteString(v.Writers.ErrWriter, e.Stderr)
		}
	})

	return err
}

// cachedRunCmdOutput returns the cached stdout of a run_cmd invocation and
// whether one was cached under cacheKey. It errors when replaying the cached
// output to v's writers fails.
func cachedRunCmdOutput(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	runCommandCache *cache.Cache[*RunCmdCacheEntry],
	cacheKey string,
	mode runCmdOutputMode,
) (string, bool, error) {
	cachedEntry, foundInCache := runCommandCache.Get(ctx, cacheKey)
	if !foundInCache {
		return "", false, nil
	}

	if err := cachedEntry.replay(v, mode); err != nil {
		return "", false, err
	}

	value := cachedEntry.Value()

	l.Debugf("run_cmd, cached output: [%s]", mode.loggable(value))

	return value, true, nil
}

// runCmdLocksFromContext returns the locks that make units with the same
// run_cmd wait for its first run.
func runCmdLocksFromContext(ctx context.Context) *util.KeyLocks {
	if val, ok := ctx.Value(RunCmdLocksContextKey).(*util.KeyLocks); ok && val != nil {
		return val
	}

	return util.NewKeyLocks()
}

func getEnvironmentVariable(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	parameters []string,
) (string, error) {
	parameterMap, err := parseGetEnvParameters(parameters)
	if err != nil {
		return "", fmt.Errorf("parsing get_env parameters: %w", err)
	}

	envValue, exists := v.Env[parameterMap.Name]
	if !exists {
		if parameterMap.IsRequired {
			return "", EnvVarNotFoundError{EnvVar: parameterMap.Name}
		}

		envValue = parameterMap.DefaultValue
	}

	return envValue, nil
}

// FindInParentFolders fings a parent Terragrunt configuration file in the parent
// folders above the current Terragrunt configuration file and return its path.
func FindInParentFolders(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	params []string,
) (string, error) {
	return findInParentFoldersImpl(ctx, l, v, pctx, params)
}

// findInParentFoldersImpl contains the actual implementation of FindInParentFolders
func findInParentFoldersImpl(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	params []string,
) (string, error) {
	numParams := len(params)

	var (
		fileToFindParam string
		fallbackParam   string
	)

	if numParams > 0 {
		fileToFindParam = params[0]
	}

	if numParams > 1 {
		fallbackParam = params[1]
	}

	if numParams > matchedPats {
		return "", WrongNumberOfParamsError{
			Func:     "find_in_parent_folders",
			Expected: "0, 1, or 2",
			Actual:   numParams,
		}
	}

	previousDir := filepath.Dir(pctx.TerragruntConfigPath)

	name := filepath.Clean(fileToFindParam)
	namesDefault := fileToFindParam == "" || name == DefaultTerragruntConfigPath
	namesRootFile := !namesDefault && namesUpwardDefaultConfig(name)

	if namesDefault {
		if err := evaluateRootTerragruntHCL(ctx, l, pctx); err != nil {
			return "", err
		}
	}

	// The strict control above will make this function return an error when no parameter is passed.
	// When this becomes a breaking change, we can remove the strict control and
	// do some validation here to ensure that users aren't using "terragrunt.hcl" as the root of their Terragrunt
	// configurations.
	fileToFindStr := DefaultTerragruntConfigPath
	if fileToFindParam != "" {
		fileToFindStr = fileToFindParam
	}

	probes := cache.ContextCache[bool](ctx, ParentFileProbeCacheContextKey)

	// To avoid getting into an accidental infinite loop (e.g. do to cyclical symlinks), set a max on the number of
	// parent folders we'll check
	for range pctx.MaxFoldersToCheck {
		currentDir := filepath.Dir(previousDir)
		if currentDir == previousDir {
			if numParams == matchedPats {
				return fallbackParam, nil
			}

			return "", ParentFileNotFoundError{
				Path:  pctx.TerragruntConfigPath,
				File:  fileToFindStr,
				Cause: "Traversed all the way to the root",
			}
		}

		fileToFind := parentFileCandidate(v.FS, currentDir, fileToFindParam)

		if parentFileExists(ctx, v.FS, probes, fileToFind) {
			if !namesRootFile {
				return fileToFind, nil
			}

			if err := evaluateFoundRootFile(ctx, l, v.FS, pctx, fileToFind); err != nil {
				return "", err
			}

			return fileToFind, nil
		}

		previousDir = currentDir
	}

	return "", ParentFileNotFoundError{
		Path:  pctx.TerragruntConfigPath,
		File:  fileToFindStr,
		Cause: fmt.Sprintf("Exceeded maximum folders to check (%d)", pctx.MaxFoldersToCheck),
	}
}

// evaluateRootTerragruntHCL returns the root-terragrunt-hcl error, or logs its warning when the control is disabled.
func evaluateRootTerragruntHCL(ctx context.Context, l log.Logger, pctx *ParsingContext) error {
	rootTGHCLControl := pctx.StrictControls.FilterByNames(controls.RootTerragruntHCL)

	if err := rootTGHCLControl.Evaluate(log.ContextWithLogger(ctx, l)); err != nil {
		return clihelper.NewExitError(err, clihelper.ExitCodeGeneralError)
	}

	return nil
}

// namesUpwardDefaultConfig reports whether a cleaned name is terragrunt.hcl in any letter case, reached only upward.
func namesUpwardDefaultConfig(name string) bool {
	if !strings.EqualFold(filepath.Base(name), DefaultTerragruntConfigPath) {
		return false
	}

	for part := range strings.SplitSeq(filepath.ToSlash(filepath.Dir(name)), "/") {
		if part != "." && part != ".." {
			return false
		}
	}

	return true
}

// evaluateFoundRootFile evaluates root-terragrunt-hcl when found resolves to a terragrunt.hcl file.
func evaluateFoundRootFile(ctx context.Context, l log.Logger, fsys vfs.FS, pctx *ParsingContext, found string) error {
	isDefault, err := isDefaultConfigFile(fsys, found)
	if err != nil {
		return fmt.Errorf("checking root file %s for %s: %w", found, controls.RootTerragruntHCL, err)
	}

	if !isDefault {
		return nil
	}

	return evaluateRootTerragruntHCL(ctx, l, pctx)
}

// isDefaultConfigFile reports whether path, named terragrunt.hcl in any letter case, resolves to a terragrunt.hcl file.
func isDefaultConfigFile(fsys vfs.FS, path string) (bool, error) {
	if !strings.EqualFold(filepath.Base(path), DefaultTerragruntConfigPath) {
		return false, nil
	}

	resolved, err := vfs.EvalSymlinks(fsys, path)
	if err != nil {
		return false, err
	}

	name := filepath.Base(resolved)
	if name == DefaultTerragruntConfigPath {
		return true, nil
	}

	if !strings.EqualFold(name, DefaultTerragruntConfigPath) {
		return false, nil
	}

	info, err := fsys.Stat(resolved)
	if err != nil {
		return false, err
	}

	defaultInfo, err := fsys.Stat(filepath.Join(filepath.Dir(resolved), DefaultTerragruntConfigPath))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return os.SameFile(info, defaultInfo), nil
}

// parentFileCandidate names the file to probe in dir. An empty fileName means
// the caller passed no argument and wants whichever default config name is
// present, which costs a probe per known name, so [GetDefaultConfigPath] is
// only consulted in that case.
func parentFileCandidate(fsys vfs.FS, dir, fileName string) string {
	if fileName == "" {
		return GetDefaultConfigPath(fsys, dir)
	}

	return filepath.Join(dir, fileName)
}

// parentFileExists reports whether path exists, memoizing the answer for the
// run. Units in the same sub-tree walk the same ancestor chain, so without this
// the run re-stats each shared ancestor once per unit.
//
// Negative answers are cached too, and that is where nearly all of the saving
// is: every level below the one holding the file is a miss. A config file
// created in an already-probed ancestor part-way through a run is therefore not
// observed. Nothing Terragrunt generates lands in an ancestor it has already
// walked past, and the cache lives only as long as one run.
func parentFileExists(
	ctx context.Context,
	fsys vfs.FS,
	probes *cache.Cache[bool],
	path string,
) bool {
	if exists, found := probes.Get(ctx, path); found {
		return exists
	}

	exists := vfs.Exists(fsys, path)
	probes.Put(ctx, path, exists)

	return exists
}

// PathRelativeToInclude returns the relative path between the included Terragrunt configuration file
// and the current Terragrunt configuration file. Name param is required and used to lookup the
// relevant import block when called in a child config with multiple import blocks.
func PathRelativeToInclude(
	ctx context.Context,
	l log.Logger,
	_ *venv.Venv,
	pctx *ParsingContext,
	params []string,
) (string, error) {
	if pctx.includes == nil {
		return ".", nil
	}

	var included IncludeConfig

	switch {
	case pctx.includes.IncludedVia != nil:
		included = *pctx.includes.IncludedVia
	case len(pctx.includes.List) > 0:
		// Called in child ctx, so we need to select the right include file.
		selected, err := getSelectedIncludeBlock(pctx.includes, params)
		if err != nil {
			return "", err
		}

		included = *selected
	default:
		return ".", nil
	}

	currentPath := filepath.Dir(pctx.TerragruntConfigPath)
	includePath := filepath.Dir(included.Path)

	result, err := filepath.Rel(includePath, currentPath)
	if err != nil {
		return "", fmt.Errorf(
			"relativize current path %q against include path %q: %w",
			currentPath,
			includePath,
			err,
		)
	}

	return result, nil
}

// PathRelativeFromInclude returns the relative path from the current Terragrunt configuration to the included Terragrunt configuration file
func PathRelativeFromInclude(
	ctx context.Context,
	l log.Logger,
	_ *venv.Venv,
	pctx *ParsingContext,
	params []string,
) (string, error) {
	if pctx.includes == nil {
		return ".", nil
	}

	included, err := getSelectedIncludeBlock(pctx.includes, params)
	if err != nil {
		return "", err
	}

	if included == nil {
		return ".", nil
	}

	includePath := filepath.Dir(included.Path)
	currentPath := filepath.Dir(pctx.TerragruntConfigPath)

	result, err := filepath.Rel(currentPath, includePath)
	if err != nil {
		return "", fmt.Errorf(
			"relativize include path %q against current path %q: %w",
			includePath,
			currentPath,
			err,
		)
	}

	return result, nil
}

// getTerraformCommand returns the current terraform command in execution
func getTerraformCommand(ctx context.Context, l log.Logger, _ *venv.Venv, pctx *ParsingContext) (string, error) {
	return pctx.TerraformCliArgs.CommandName(pctx.TerraformCommand), nil
}

// getWorkingDir returns the current working dir
func getWorkingDir(ctx context.Context, l log.Logger, v *venv.Venv, s *Store, pctx *ParsingContext) (string, error) {
	l.Debugf("Start processing get_working_dir built-in function")
	defer l.Debugf("Complete processing get_working_dir built-in function")

	markNotShareable(ctx)

	sourcePctx := pctx.Clone()
	sourcePctx.stubWorkingDirFunc = true

	cfg, err := s.ResolveRunConfig(ctx, l, v, sourcePctx, pctx.TerragruntConfigPath)
	if err != nil {
		return "", err
	}

	sourceURL, err := GetTerraformSourceURL(
		pctx.Source,
		pctx.SourceMap,
		pctx.OriginalTerragruntConfigPath,
		cfg,
	)
	if err != nil {
		return "", err
	}

	// sourceURL will always be at least "." (current directory) to ensure cache is always used
	walkWithSymlinks := pctx.Experiments.Evaluate(experiment.Symlinks)
	// Apply the rewrite so this working-dir computation agrees with the
	// downloader's; otherwise a plain https://www.googleapis.com/storage/...
	// source resolves to a different cache directory.
	sourceURL = tf.RewriteLegacyGCSPublicSource(ctx, l, sourceURL, pctx.StrictControls)

	source, err := tf.NewSource(
		l,
		v.FS,
		sourceURL,
		pctx.DownloadDir,
		pctx.WorkingDir,
		walkWithSymlinks,
	)
	if err != nil {
		return "", err
	}

	return source.WorkingDir, nil
}

// getTerraformCliArgs returns cli args for terraform
func getTerraformCliArgs(
	ctx context.Context,
	l log.Logger,
	_ *venv.Venv,
	pctx *ParsingContext,
) ([]string, error) {
	if pctx.TerraformCliArgs == nil {
		return nil, nil
	}

	return pctx.TerraformCliArgs.Slice(), nil
}

// getAWSField is a common helper for fetching a single AWS field.
// It builds an AWS config from the parsing context, then calls fetchFn to get the value.
func getAWSField(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	fetchFn func(context.Context, *aws.Config) (string, error),
) (string, error) {
	awsConfig, err := awshelper.NewAWSConfigBuilder().
		WithIAMRoleOptions(pctx.IAMRoleOptions).
		Build(ctx, l, v)
	if err != nil {
		return "", err
	}

	var result string

	err = telemetry.TelemeterFromContext(ctx).
		Collect(ctx, l, "config_get_aws_field", map[string]any{
			"config_path": pctx.TerragruntConfigPath,
			"role_arn":    pctx.IAMRoleOptions.RoleARN,
		}, func(ctx context.Context, l log.Logger) error {
			var fetchErr error

			result, fetchErr = fetchFn(ctx, &awsConfig)

			return fetchErr
		})

	return result, err
}

func getAWSAccountAlias(ctx context.Context, l log.Logger, v *venv.Venv, pctx *ParsingContext) (string, error) {
	return getAWSField(ctx, l, v, pctx, awshelper.GetAWSAccountAlias)
}

func getAWSAccountID(ctx context.Context, l log.Logger, v *venv.Venv, pctx *ParsingContext) (string, error) {
	return getAWSField(ctx, l, v, pctx, awshelper.GetAWSAccountID)
}

func getAWSCallerIdentityARN(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
) (string, error) {
	return getAWSField(ctx, l, v, pctx, awshelper.GetAWSIdentityArn)
}

func getAWSCallerIdentityUserID(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
) (string, error) {
	return getAWSField(ctx, l, v, pctx, awshelper.GetAWSUserID)
}

// ParseTerragruntConfig parses the terragrunt config and return a
// representation that can be used as a reference. If given a default value,
// this will return the default if the terragrunt config file does not exist.
func ParseTerragruntConfig(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	cfgPath string,
	defaultVal *cty.Value,
) (cty.Value, error) {
	// target config check: make sure the target config exists. If the file does not exist, and there is no default val,
	// return an error. If the file does not exist but there is a default val, return the default val. Otherwise,
	// proceed to parse the file as a terragrunt config file.
	targetConfig := getCleanedTargetConfigPath(v.FS, cfgPath, pctx.TerragruntConfigPath)

	targetConfigFileExists := vfs.Exists(v.FS, targetConfig)

	if !targetConfigFileExists && defaultVal == nil {
		return cty.NilVal, TerragruntConfigNotFoundError{Path: targetConfig}
	}

	if !targetConfigFileExists {
		return *defaultVal, nil
	}

	path := targetConfig

	if !filepath.IsAbs(path) {
		path = filepath.Join(pctx.WorkingDir, path)
		path = filepath.Clean(path)
	}

	readingPath := pctx.TerragruntConfigPath
	if !filepath.IsAbs(readingPath) {
		readingPath = filepath.Clean(filepath.Join(pctx.WorkingDir, readingPath))
	}

	// The chain ends with the last read target. A reader that differs from it was reached through a
	// dependency block, so append it to keep that hop in the chain.
	reader := readConfigFrame{path: readingPath, originalPath: pctx.OriginalTerragruntConfigPath}
	target := readConfigFrame{path: path, originalPath: pctx.OriginalTerragruntConfigPath}

	// ReadStackConfigFile parses a stack file under its own original config, so record it that way.
	if base := filepath.Base(targetConfig); base == DefaultStackFile || base == DefaultAutoIncludeStackFile {
		target.originalPath = targetConfig
	}

	chain := pctx.readConfigChain
	if len(chain) == 0 || chain[len(chain)-1] != reader {
		chain = slices.Concat(chain, []readConfigFrame{reader})
	}

	if slices.Contains(chain, target) {
		return cty.NilVal, ReadTerragruntConfigCycleError{Chain: readConfigChainPaths(chain, target)}
	}

	pctx.FilesRead.Add(path)

	l, pctx, err := pctx.WithConfigPath(l, targetConfig)
	if err != nil {
		return cty.NilVal, err
	}

	pctx.readConfigChain = slices.Concat(chain, []readConfigFrame{target})

	pctx = pctx.WithDiagnosticsSuppressed().forReadTarget()

	// check if file is stack file, decode as stack file
	//
	// A stack-level autoinclude file (terragrunt.autoinclude.stack.hcl) is a stack-file
	// fragment holding unit and stack blocks, so it decodes through the same stack parsing
	// path; the strict unit decode below would reject those blocks.
	targetBase := filepath.Base(targetConfig)
	isStackAutoIncludeFile := targetBase == DefaultAutoIncludeStackFile

	if targetBase == DefaultStackFile || isStackAutoIncludeFile {
		stackFile, readErr := ReadStackConfigFile(ctx, l, v, s, pctx, targetConfig)
		if readErr != nil {
			return cty.NilVal, readErr
		}

		return stackConfigAsCty(stackFile)
	}

	// check if file is a values file, decode as values file
	if targetBase == valuesFile {
		content, readErr := readValuesFile(ctx, l, v, s, pctx, filepath.Dir(targetConfig))
		if readErr != nil {
			return cty.NilVal, readErr
		}

		// The file is gone when it was removed after the check above.
		if content == nil {
			return cty.NilVal, TerragruntConfigNotFoundError{Path: targetConfig}
		}

		return content.value, nil
	}

	return readTerragruntConfigCached(ctx, l, v, s, pctx)
}

// Create a cty Function that can be used to for calling read_terragrunt_config.
func readTerragruntConfigAsFuncImpl(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
) function.Function {
	return function.New(&function.Spec{
		// Takes one required string param
		Params: []function.Parameter{{Type: cty.String}},
		// And optional param that takes anything
		VarParam: &function.Parameter{Type: cty.DynamicPseudoType},
		// We don't know the return type until we parse the terragrunt config, so we use a dynamic type
		Type: function.StaticReturnType(cty.DynamicPseudoType),
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			numParams := len(args)

			if numParams == 0 || numParams > 2 {
				return cty.NilVal, WrongNumberOfParamsError{
					Func:     "read_terragrunt_config",
					Expected: "1 or 2",
					Actual:   numParams,
				}
			}

			strArgs, err := ctySliceToStringSlice(args[:1])
			if err != nil {
				return cty.NilVal, err
			}

			var defaultVal *cty.Value = nil
			if numParams == matchedPats {
				defaultVal = &args[1]
			}

			targetConfigPath := strArgs[0]

			return ParseTerragruntConfig(ctx, l, v, s, pctx, targetConfigPath, defaultVal)
		},
	})
}

// Returns a cleaned path to the target config (the `terragrunt.hcl` or `terragrunt.hcl.json` file), handling relative
// paths correctly. This will automatically append `terragrunt.hcl` or `terragrunt.hcl.json` to the path if the target
// path is a directory.
func getCleanedTargetConfigPath(fsys vfs.FS, cfgPath string, workingPath string) string {
	cwd := filepath.Dir(workingPath)

	targetConfig := cfgPath
	if !filepath.IsAbs(targetConfig) {
		targetConfig = filepath.Join(cwd, targetConfig)
	}

	if vfs.IsDir(fsys, targetConfig) {
		targetConfig = GetDefaultConfigPath(fsys, targetConfig)
	}

	return filepath.Clean(targetConfig)
}

// GetTerragruntSourceForModule returns the source path for a module based on the source path of the parent module and the
// source path specified in the module's terragrunt.hcl file.
//
// If one of the xxx-all commands is called with the --source parameter, then for each module, we need to
// build its own --source parameter by doing the following:
//
// 1. Read the source URL from the Terragrunt configuration of each module
// 2. Extract the path from that URL (the part after a double-slash)
// 3. Append the path to the --source parameter
//
// Example:
//
// --source: /source/infrastructure-modules
// source param in module's terragrunt.hcl: git::git@github.com:acme/infrastructure-modules.git//networking/vpc?ref=v0.0.1
//
// This method will return: /source/infrastructure-modules//networking/vpc
func GetTerragruntSourceForModule(
	sourcePath string,
	modulePath string,
	moduleTerragruntConfig *TerragruntConfig,
) (string, error) {
	if sourcePath == "" || moduleTerragruntConfig.Terraform == nil ||
		moduleTerragruntConfig.Terraform.Source == nil ||
		*moduleTerragruntConfig.Terraform.Source == "" {
		return "", nil
	}

	// Split the module source string into a valid URL and subdirectory (if // is present).
	moduleURL, moduleSubdir := getter.SourceDirSubdir(*moduleTerragruntConfig.Terraform.Source)

	// if both URL and subdir are missing, something went terribly wrong
	if moduleURL == "" && moduleSubdir == "" {
		return "", InvalidSourceURLError{
			ModulePath:       modulePath,
			ModuleSourceURL:  *moduleTerragruntConfig.Terraform.Source,
			TerragruntSource: sourcePath,
		}
	}

	// if only subdir is missing, check if we can obtain a valid module name from the URL portion
	if moduleURL != "" && moduleSubdir == "" {
		moduleSubdirFromURL, err := getModulePathFromSourceURL(moduleURL)
		if err != nil {
			return moduleSubdirFromURL, err
		}

		return util.JoinTerraformModulePath(sourcePath, moduleSubdirFromURL), nil
	}

	return util.JoinTerraformModulePath(sourcePath, moduleSubdir), nil
}

// Parse sourceUrl not containing '//', and attempt to obtain a module path.
// Example:
//
// sourceUrl = "git::ssh://git@ghe.ourcorp.com/OurOrg/module-name.git"
// will return "module-name".
func getModulePathFromSourceURL(sourceURL string) (string, error) {
	// Regexp for module name extraction. It assumes that the query string has already been stripped off.
	// Then we simply capture anything after the last slash, and before `.` or end of string.
	var moduleNameRegexp = regexp.MustCompile(`(?:.+/)(.+?)(?:\.|$)`)

	// strip off the query string if present
	sourceURL = strings.Split(sourceURL, "?")[0]

	matches := moduleNameRegexp.FindStringSubmatch(sourceURL)

	// if regexp returns less/more than the full match + 1 capture group, then something went wrong with regex (invalid source string)
	if len(matches) != matchedPats {
		return "", ParsingModulePathError{ModuleSourceURL: sourceURL}
	}

	return matches[1], nil
}

// decrypts and returns sops encrypted utf-8 yaml or json data as a string
func sopsDecryptFile(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	params []string,
) (string, error) {
	if len(params) != 1 {
		return "", WrongNumberOfParamsError{
			Func:     "sops_decrypt_file",
			Expected: "1",
			Actual:   len(params),
		}
	}

	sourceFile := params[0]

	format := vsops.FormatForPath(sourceFile)

	path := sourceFile

	if !filepath.IsAbs(path) {
		path = filepath.Join(pctx.WorkingDir, path)
		path = filepath.Clean(path)
	}

	pctx.FilesRead.Add(path)

	return SopsDecryptFileWithDecrypter(ctx, l, v, pctx, path, format, v.Sops)
}

// SopsDecryptFileWithDecrypter decrypts the SOPS-encrypted file at `path` with `d`,
// caching the plaintext for the rest of the run.
func SopsDecryptFileWithDecrypter(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	path string,
	format string,
	d vsops.Decrypter,
) (string, error) {
	v.RequireEnv()

	sopsCache := cache.ContextCache[string](ctx, SopsCacheContextKey)

	if val, ok := sopsCache.Get(ctx, path); ok {
		l.Debugf("sops decrypt: cache hit for %s (len=%d)", path, len(val))

		return val, nil
	}

	sopsLocks := sopsLocksFromContext(ctx)

	sopsLocks.Lock(path)
	defer sopsLocks.Unlock(path)

	// Whoever held the lock may have been decrypting this very path, so the
	// cache is consulted again before paying for a decrypt of our own.
	if val, ok := sopsCache.Get(ctx, path); ok {
		l.Debugf("sops decrypt: cache hit after lock for %s (len=%d)", path, len(val))

		return val, nil
	}

	l.Debugf("sops decrypt: decrypting %s (format=%s)", path, format)

	var rawData []byte

	err := telemetry.TelemeterFromContext(ctx).
		Collect(ctx, l, "config_sops_decrypt", map[string]any{
			"path":   path,
			"format": format,
		}, func(ctx context.Context, l log.Logger) error {
			var decryptErr error

			rawData, decryptErr = d.DecryptFile(v.Env, path, format)

			return decryptErr
		})
	if err != nil {
		return "", err
	}

	if utf8.Valid(rawData) {
		value := string(rawData)
		sopsCache.Put(ctx, path, value)

		return value, nil
	}

	return "", InvalidSopsFormatError{SourceFilePath: path}
}

// sopsLocksFromContext returns the per-path decrypt locks, so units sharing an
// encrypted file wait for the first decrypt rather than each paying for one. A
// decrypt can be a KMS round-trip, which is why the duplicate work is worth
// waiting out.
func sopsLocksFromContext(ctx context.Context) *util.KeyLocks {
	if val, ok := ctx.Value(SopsLocksContextKey).(*util.KeyLocks); ok && val != nil {
		return val
	}

	return util.NewKeyLocks()
}

// Return the location of the Terraform files provided via --source
func getTerragruntSourceCliFlag(
	ctx context.Context,
	l log.Logger,
	_ *venv.Venv,
	pctx *ParsingContext,
) (string, error) {
	return pctx.Source, nil
}

// Return the selected include block based on a label passed in as a function param. Note that the assumption is that:
//   - If the Original attribute is set, we are in the parent ctx so return that.
//   - If there are no include blocks, no param is required and nil is returned.
//   - If there is only one include block, no param is required and that is automatically returned.
//   - If there is more than one include block, 1 param is required to use as the label name to lookup the include block
//     to use.
func getSelectedIncludeBlock(includes *Includes, params []string) (*IncludeConfig, error) {
	if includes.IncludedVia != nil {
		return includes.IncludedVia, nil
	}

	importMap := includes.ByName()

	if len(importMap) == 0 {
		return nil, nil
	}

	if len(importMap) == 1 {
		for _, val := range importMap {
			return &val, nil
		}
	}

	numParams := len(params)
	if numParams != 1 {
		return nil, WrongNumberOfParamsError{
			Func:     "path_relative_from_include",
			Expected: "1",
			Actual:   numParams,
		}
	}

	importName := params[0]

	imported, hasKey := importMap[importName]
	if !hasKey {
		return nil, InvalidIncludeKeyError{name: importName}
	}

	return &imported, nil
}

// readTFVarsFile reads a *.tfvars or *.tfvars.json file and returns the contents as a JSON encoded string
func readTFVarsFile(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	args []string,
) (string, error) {
	return readTFVarsFileImpl(l, v, pctx, args)
}

// readTFVarsFileImpl contains the actual implementation of readTFVarsFile
func readTFVarsFileImpl(l log.Logger, v *venv.Venv, pctx *ParsingContext, args []string) (string, error) {
	if len(args) != 1 {
		return "", WrongNumberOfParamsError{
			Func:     "read_tfvars_file",
			Expected: "1",
			Actual:   len(args),
		}
	}

	varFile := args[0]

	if !filepath.IsAbs(varFile) {
		varFile = filepath.Join(pctx.WorkingDir, varFile)
		varFile = filepath.Clean(varFile)
	}

	if !vfs.Exists(v.FS, varFile) {
		return "", TFVarFileNotFoundError{File: varFile}
	}

	// Track that this file was read during parsing
	pctx.FilesRead.Add(varFile)

	fileContents, err := vfs.ReadFile(v.FS, varFile)
	if err != nil {
		return "", fmt.Errorf("could not read file %q: %w", varFile, err)
	}

	if strings.HasSuffix(varFile, "json") {
		var variables map[string]any
		// just want to be sure that the file is valid json
		if err := json.Unmarshal(fileContents, &variables); err != nil {
			return "", fmt.Errorf("could not unmarshal json body of tfvar file: %w", err)
		}

		return string(fileContents), nil
	}

	var variables map[string]any
	if err := ParseAndDecodeVarFile(l, varFile, fileContents, &variables); err != nil {
		return "", err
	}

	data, err := json.Marshal(variables)
	if err != nil {
		return "", fmt.Errorf("could not marshal json body of tfvar file: %w", err)
	}

	return string(data), nil
}

// markAsRead marks a file as explicitly read. This is useful for detection via TerragruntUnitsReading flag.
func markAsRead(
	ctx context.Context,
	l log.Logger,
	_ *venv.Venv,
	pctx *ParsingContext,
	args []string,
) (string, error) {
	if len(args) != 1 {
		return "", WrongNumberOfParamsError{Func: "mark_as_read", Expected: "1", Actual: len(args)}
	}

	file := args[0]

	// Copy the file path to avoid modifying the original.
	// This is necessary so that the HCL function doesn't
	// return a different value than the original file path.
	path := file

	if !filepath.IsAbs(path) {
		path = filepath.Join(pctx.WorkingDir, path)
		path = filepath.Clean(path)
	}

	pctx.FilesRead.Add(path)

	return file, nil
}

// markGlobBoundaryFlag, when passed as a leading argument to mark_glob_as_read,
// overrides the default Git-root boundary on the directory the glob may walk.
// It accepts an inline value ("--terragrunt-boundary=/path") or the value as
// the next argument ("--terragrunt-boundary", "/path"). Setting it to a
// filesystem root effectively removes the boundary, permitting a full scan.
const markGlobBoundaryFlag = "--terragrunt-boundary"

// markGlobAsRead expands the given glob pattern and marks each matched file as
// read. Pattern syntax follows the internal/glob package: '/' is the
// separator, `**` matches any sequence of characters, `*` matches within a
// single segment, and '\' escapes the next metacharacter. `**` only
// collapses the flanking separators when the adjacent segments are literals,
// so "a/**/*.tf" will not match "a/b.tf"; use "a/{*.tf,**/*.tf}" to cover
// both depths. Returns the list of absolute file paths that were marked.
//
// The walk is constrained to a boundary directory so that a pattern built from
// an empty string, such as the "/{*.yaml}" produced by "${dir}/{*.yaml}" when
// dir is "", does not scan the whole filesystem. A leading
// [markGlobBoundaryFlag] argument sets the boundary explicitly; otherwise it
// defaults to the enclosing Git repository root. Outside a Git repository and
// without the flag, no boundary applies.
func markGlobAsRead(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	pctx *ParsingContext,
	args []string,
) ([]string, error) {
	boundary, args, err := parseMarkGlobBoundary(pctx, args)
	if err != nil {
		return nil, err
	}

	if len(args) != 1 {
		return nil, WrongNumberOfParamsError{
			Func:     FuncNameMarkGlobAsRead,
			Expected: "1",
			Actual:   len(args),
		}
	}

	if boundary == "" {
		// Default to the enclosing Git repository root. [git.GoRepoRoot] errors
		// when the working directory is not inside a repository; treat that as
		// "no boundary" rather than a failure.
		if repoRoot, repoErr := git.GoRepoRoot(ctx, v, pctx.WorkingDir); repoErr == nil {
			boundary = repoRoot
		}
	}

	raw := args[0]

	// Keep the pattern in forward-slash space end-to-end. filepath.Join and
	// filepath.Clean would rewrite '/' to '\' on Windows, and a subsequent
	// filepath.ToSlash would then clobber any user-supplied '\' escapes that
	// gobwas relies on to match literal metacharacters.
	var pattern string
	if filepath.IsAbs(raw) {
		pattern = path.Clean(raw)
	} else {
		pattern = path.Clean(filepath.ToSlash(pctx.WorkingDir) + "/" + raw)
	}

	opts := []glob.ExpandOption{glob.WithFilesOnly()}
	if boundary != "" {
		opts = append(opts, glob.WithBoundary(boundary))
	}

	matches, err := glob.Expand(v.FS, pattern, opts...)
	if err != nil {
		if errors.Is(err, glob.ErrOutsideBoundary) {
			return nil, fmt.Errorf(
				"mark_glob_as_read pattern %q resolves outside the boundary %q; "+
					"widen the boundary by passing %s as the first argument, "+
					"for example mark_glob_as_read(%q, %q): %w",
				raw, boundary, markGlobBoundaryFlag, markGlobBoundaryFlag+"=/", raw, err)
		}

		return nil, fmt.Errorf("could not expand glob %q: %w", raw, err)
	}

	result := make([]string, 0, len(matches))

	for _, match := range matches {
		pctx.FilesRead.Add(match)
		result = append(result, match)
	}

	return result, nil
}

// parseMarkGlobBoundary strips a leading [markGlobBoundaryFlag] from args and
// returns the resolved absolute boundary directory alongside the remaining
// arguments. A relative boundary is resolved against the unit's working
// directory. An empty boundary means no flag was supplied.
func parseMarkGlobBoundary(pctx *ParsingContext, args []string) (string, []string, error) {
	if len(args) == 0 || !strings.HasPrefix(args[0], markGlobBoundaryFlag) {
		return "", args, nil
	}

	// Clone before deleting: slices.Delete reuses the backing array, so
	// mutating in place would leave residue in the HCL evaluator's slice.
	args = slices.Clone(args)

	var raw string

	switch {
	case args[0] == markGlobBoundaryFlag:
		// lenFlagWithValue counts the flag and the directory it takes.
		const lenFlagWithValue = 2

		if len(args) < lenFlagWithValue {
			return "", nil, fmt.Errorf("%s requires a directory value", markGlobBoundaryFlag)
		}

		raw = args[1]
		args = slices.Delete(args, 0, lenFlagWithValue)
	case strings.HasPrefix(args[0], markGlobBoundaryFlag+"="):
		raw = strings.TrimPrefix(args[0], markGlobBoundaryFlag+"=")
		args = slices.Delete(args, 0, 1)
	default:
		return "", nil, fmt.Errorf("unrecognized flag %q for %s", args[0], FuncNameMarkGlobAsRead)
	}

	if raw == "" {
		return "", nil, fmt.Errorf("%s requires a non-empty directory value", markGlobBoundaryFlag)
	}

	if !filepath.IsAbs(raw) {
		raw = filepath.Join(pctx.WorkingDir, raw)
	}

	return filepath.Clean(raw), args, nil
}

// warnWhenFileNotMarkedAsRead warns when a file is not being marked as read, even though a user might expect it to be.
// Situations where this is the case include:
// - A user specifies a file in the UnitsReading flag and that file is being read while parsing the inputs attribute.
//
// When the file is not marked as read, the function will return true, otherwise false.

// ParseAndDecodeVarFile uses the HCL2 file to parse the given varfile string into an HCL file body, and then decode it
// into the provided output.
func ParseAndDecodeVarFile(l log.Logger, varFile string, fileContents []byte, out any) error {
	parser := hclparse.NewParser(hclparse.WithLogger(l))

	file, err := parser.ParseFromBytes(fileContents, varFile)
	if err != nil {
		return err
	}

	attrs, err := file.JustAttributes()
	if err != nil {
		return err
	}

	valMap := map[string]cty.Value{}

	for _, attr := range attrs {
		val, err := attr.Value(
			nil,
		) // nil because no function calls or variable references are allowed here
		if err != nil {
			return err
		}

		valMap[attr.Name] = val
	}

	ctyVal, err := ConvertValuesMapToCtyVal(valMap)
	if err != nil {
		return err
	}

	if ctyVal.IsNull() {
		// If the file is empty, doesn't make sense to do conversion
		return nil
	}

	typedOut, hasType := out.(*map[string]any)
	if hasType {
		genericMap, err := ctyhelper.ParseCtyValueToMap(ctyVal)
		if err != nil {
			return err
		}

		*typedOut = genericMap

		return nil
	}

	return gocty.FromCtyValue(ctyVal, out)
}

// ConstraintCheck Implementation of Terraform's StartsWith function
func ConstraintCheck(args []string) (bool, error) {
	if len(args) != matchedPats {
		return false, WrongNumberOfParamsError{
			Func:     FuncNameConstraintCheck,
			Expected: "2",
			Actual:   len(args),
		}
	}

	return semver.CheckConstraint(args[0], args[1])
}

// runCmdCacheKey identifies one run_cmd result by its directory scope (the directory the command
// runs in, or the global scope), the configured environment, and the exact argv. The environment
// is hashed because Terragrunt injects per-unit credentials into it (--auth-provider-cmd): a
// command evaluated from a shared file under two units must not replay the first unit's output
// for the second, and the hash keeps secrets out of the key. The args are %q-formatted so every
// element boundary survives: ("x y") and ("x", "y") get different keys. NUL separates the parts
// because it cannot occur in a path, in hex, or unescaped inside a %q string.
func runCmdCacheKey(scope string, env map[string]string, args []string) string {
	return fmt.Sprintf("%s\x00%x\x00%q", scope, HashEnv(env), args)
}
