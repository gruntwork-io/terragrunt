package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
)

// Custom error types

// InvalidArgError reports an invalid argument in a config. The string is the whole message.
type InvalidArgError string

func (e InvalidArgError) Error() string {
	return string(e)
}

// IncludedConfigMissingPathError reports an `include` block without a `path`. The string is the path of
// the config that declares the block.
type IncludedConfigMissingPathError string

func (err IncludedConfigMissingPathError) Error() string {
	return fmt.Sprintf(
		"The include configuration in %s must specify a 'path' parameter",
		string(err),
	)
}

// IncludeConfigNotFoundError reports an `include` block whose `path` names a file that does not exist.
type IncludeConfigNotFoundError struct {
	IncludePath string
	SourcePath  string
}

func (err IncludeConfigNotFoundError) Error() string {
	return fmt.Sprintf(
		"Include configuration not found: %s (referenced from: %s)",
		err.IncludePath,
		err.SourcePath,
	)
}

// TooManyLevelsOfInheritanceError reports a config that includes a config which itself includes another.
// Only one level of includes is allowed.
type TooManyLevelsOfInheritanceError struct {
	ConfigPath             string
	FirstLevelIncludePath  string
	SecondLevelIncludePath string
}

func (err TooManyLevelsOfInheritanceError) Error() string {
	return fmt.Sprintf(
		"%s includes %s, which itself includes %s. Only one level of includes is allowed.",
		err.ConfigPath,
		err.FirstLevelIncludePath,
		err.SecondLevelIncludePath,
	)
}

// CouldNotResolveTerragruntConfigInFileError reports a config file that decoded to no Terragrunt config. The
// string is the file path.
type CouldNotResolveTerragruntConfigInFileError string

func (err CouldNotResolveTerragruntConfigInFileError) Error() string {
	return "Could not find Terragrunt configuration settings in " + string(err)
}

// InvalidMergeStrategyTypeError reports an unknown merge strategy, or [DeepMerge] set as the merge strategy
// of a dependency's mock outputs.
type InvalidMergeStrategyTypeError string

func (err InvalidMergeStrategyTypeError) Error() string {
	return fmt.Sprintf(
		"Include merge strategy %s is unknown. Valid strategies are: %s, %s, %s, %s",
		string(err),
		NoMerge,
		ShallowMerge,
		DeepMerge,
		DeepMergeMapOnly,
	)
}

// IncludeMergeStrategyNotSupportedError reports a merge strategy that parses but
// applies only to dependency mock outputs, so an include block cannot use it.
type IncludeMergeStrategyNotSupportedError string

func (err IncludeMergeStrategyNotSupportedError) Error() string {
	return fmt.Sprintf(
		"Include merge strategy %s is not supported for include blocks. Valid strategies are: %s, %s, %s",
		string(err),
		NoMerge,
		ShallowMerge,
		DeepMerge,
	)
}

// DependencyDirNotFoundError reports `dependencies` block paths that are not directories.
type DependencyDirNotFoundError struct {
	Dir []string
}

func (err DependencyDirNotFoundError) Error() string {
	return fmt.Sprintf(
		"Found paths in the 'dependencies' block that do not exist: %v", err.Dir,
	)
}

// DuplicatedGenerateBlocksError reports `generate` blocks that share a name.
type DuplicatedGenerateBlocksError struct {
	BlockName []string
}

func (err DuplicatedGenerateBlocksError) Error() string {
	return fmt.Sprintf(
		"Detected generate blocks with the same name: %v", err.BlockName,
	)
}

// InvalidGenerateBlockError wraps a validation error with the generate block name.
type InvalidGenerateBlockError struct {
	Err       error
	BlockName string
}

func (err InvalidGenerateBlockError) Error() string {
	return fmt.Sprintf("generate block %q: %s", err.BlockName, err.Err)
}

func (err InvalidGenerateBlockError) Unwrap() error {
	return err.Err
}

// TFVarFileNotFoundError reports a `read_tfvars_file` argument naming a file that does not exist.
type TFVarFileNotFoundError struct {
	File  string
	Cause string
}

func (err TFVarFileNotFoundError) Error() string {
	return fmt.Sprintf("TFVarFileNotFound: Could not find a %s. Cause: %s.", err.File, err.Cause)
}

// WrongNumberOfParamsError reports an HCL function call with the wrong number of arguments.
type WrongNumberOfParamsError struct {
	Func     string
	Expected string
	Actual   int
}

func (err WrongNumberOfParamsError) Error() string {
	return fmt.Sprintf(
		"Expected %s params for function %s, but got %d",
		err.Expected,
		err.Func,
		err.Actual,
	)
}

// InvalidParameterTypeError reports an HCL function argument of the wrong type.
type InvalidParameterTypeError struct {
	Expected string
	Actual   string
}

func (err InvalidParameterTypeError) Error() string {
	return fmt.Sprintf("Expected param of type %s but got %s", err.Expected, err.Actual)
}

// ParentFileNotFoundError reports a `find_in_parent_folders` call that found no matching file.
type ParentFileNotFoundError struct {
	Path  string
	File  string
	Cause string
}

func (err ParentFileNotFoundError) Error() string {
	return fmt.Sprintf(
		"ParentFileNotFoundError: Could not find a %s in any of the parent folders of %s. Cause: %s.",
		err.File,
		err.Path,
		err.Cause,
	)
}

// InvalidGetEnvParamsError reports a `get_env` call with other than one or two arguments.
type InvalidGetEnvParamsError struct {
	Example         string
	ActualNumParams int
}

func (err InvalidGetEnvParamsError) Error() string {
	return fmt.Sprintf(
		"InvalidGetEnvParamsError: Expected one or two parameters (%s) for get_env but got %d.",
		err.Example,
		err.ActualNumParams,
	)
}

// EnvVarNotFoundError reports a `get_env` call without a default for an environment variable that is not set.
type EnvVarNotFoundError struct {
	EnvVar string
}

func (err EnvVarNotFoundError) Error() string {
	return fmt.Sprintf(
		"EnvVarNotFoundError: Required environment variable %s - not found",
		err.EnvVar,
	)
}

// InvalidEnvParamNameError reports a `get_env` call whose variable name is empty.
type InvalidEnvParamNameError struct {
	EnvName string
}

func (err InvalidEnvParamNameError) Error() string {
	return fmt.Sprintf(
		"InvalidEnvParamNameError: Invalid environment variable name - (%s) ",
		err.EnvName,
	)
}

// EmptyStringNotAllowedError reports an empty `run_cmd` argument. The string names the argument.
type EmptyStringNotAllowedError string

func (err EmptyStringNotAllowedError) Error() string {
	return "Empty string value is not allowed for " + string(err)
}

// ConflictingRunCmdCacheOptionsError reports a `run_cmd` call that passes both `--terragrunt-global-cache` and
// `--terragrunt-no-cache`.
type ConflictingRunCmdCacheOptionsError struct{}

func (err ConflictingRunCmdCacheOptionsError) Error() string {
	return "The --terragrunt-global-cache and --terragrunt-no-cache options cannot be used together. Choose one caching option for run_cmd."
}

// TerragruntConfigNotFoundError reports a Terragrunt config file that does not exist.
type TerragruntConfigNotFoundError struct {
	Path string
}

func (err TerragruntConfigNotFoundError) Error() string {
	return fmt.Sprintf(
		"You attempted to run terragrunt in a folder that does not contain a terragrunt.hcl file. Please add a terragrunt.hcl file and try again.\n\nPath: %q",
		err.Path,
	)
}

// InvalidSourceURLError reports a module source that `--source` cannot replace because it has neither a URL nor
// a subdirectory.
type InvalidSourceURLError struct {
	ModulePath       string
	ModuleSourceURL  string
	TerragruntSource string
}

func (err InvalidSourceURLError) Error() string {
	return fmt.Sprintf(
		"The --source parameter is set to '%s', but the source URL in the module at '%s' is invalid: '%s'. Note that the module URL must have a double-slash to separate the repo URL from the path within the repo!",
		err.TerragruntSource,
		err.ModulePath,
		err.ModuleSourceURL,
	)
}

// InvalidSourceURLWithMapError reports a module source that `--source-map` cannot rewrite because it has
// neither a URL nor a subdirectory.
type InvalidSourceURLWithMapError struct {
	ModulePath      string
	ModuleSourceURL string
}

func (err InvalidSourceURLWithMapError) Error() string {
	return fmt.Sprintf(
		"The --source-map parameter was passed in, but the source URL in the module at '%s' is invalid: '%s'. Note that the module URL must have a double-slash to separate the repo URL from the path within the repo!",
		err.ModulePath,
		err.ModuleSourceURL,
	)
}

// ParsingModulePathError reports a module source URL without a `//` from which no module name can be
// extracted.
type ParsingModulePathError struct {
	ModuleSourceURL string
}

func (err ParsingModulePathError) Error() string {
	return fmt.Sprintf(
		"Unable to obtain the module path from the source URL '%s'. Ensure that the URL is in a supported format.",
		err.ModuleSourceURL,
	)
}

// InvalidSopsFormatError reports a `sops_decrypt_file` argument that is not a UTF-8 YAML or JSON file.
type InvalidSopsFormatError struct {
	SourceFilePath string
}

func (err InvalidSopsFormatError) Error() string {
	return fmt.Sprintf(
		"File %s is not a valid format or encoding. Terragrunt will only decrypt yaml or json files in UTF-8 encoding.",
		err.SourceFilePath,
	)
}

// InvalidIncludeKeyError reports a call such as `path_relative_to_include` naming an `include` block label
// the config does not declare.
type InvalidIncludeKeyError struct {
	name string
}

func (err InvalidIncludeKeyError) Error() string {
	return fmt.Sprintf(
		"There is no include block in the current config with the label '%s'",
		err.name,
	)
}

// DependencyFileNotFoundError reports a config file that does not exist when checking it for dependency
// blocks.
type DependencyFileNotFoundError struct {
	Path string
}

func (err DependencyFileNotFoundError) Error() string {
	return "Dependency file not found: " + err.Path
}

// Dependency Custom error types

// DependencyConfigPathNotStringError reports a dependency whose config_path did not
// evaluate to a known string, so there is no config to read outputs from.
type DependencyConfigPathNotStringError struct {
	Name string
}

func (err DependencyConfigPathNotStringError) Error() string {
	return fmt.Sprintf("config_path of dependency %q did not evaluate to a string", err.Name)
}

// DependencyConfigNotFound reports a dependency whose `config_path` leads to no config file.
type DependencyConfigNotFound struct {
	Path string
}

func (err DependencyConfigNotFound) Error() string {
	return err.Path + " does not exist"
}

// DependencyBlockError reports a failure in one dependency block of a configuration file.
type DependencyBlockError struct {
	// Err is what went wrong with the dependency.
	Err error
	// Name is the label of the dependency block.
	Name string
	// ConfigPath is the configuration file that declares the block.
	ConfigPath string
}

func (err DependencyBlockError) Error() string {
	return fmt.Sprintf("dependency %q in %s: %v", err.Name, err.ConfigPath, err.Err)
}

func (err DependencyBlockError) Unwrap() error {
	return err.Err
}

// DependencyStateReadError reports a failure while reading a dependency's remote state body.
type DependencyStateReadError struct {
	// Err is the underlying reader failure.
	Err error
	// Location identifies the remote state object that was being read.
	Location string
}

func (err DependencyStateReadError) Error() string {
	return "reading dependency state body from " + err.Location + ": " + err.Err.Error()
}

func (err DependencyStateReadError) Unwrap() error {
	return err.Err
}

// DependencyStateParseError reports malformed dependency remote state JSON.
type DependencyStateParseError struct {
	// Err is the underlying JSON parsing failure.
	Err error
	// Location identifies the remote state object that could not be parsed.
	Location string
}

func (err DependencyStateParseError) Error() string {
	return "parsing dependency state JSON from " + err.Location + ": " + err.Err.Error()
}

func (err DependencyStateParseError) Unwrap() error {
	return err.Err
}

// ErrDependencyStateEncrypted reports state that OpenTofu encrypted client-side, which a
// direct backend read has no key material to decrypt.
var ErrDependencyStateEncrypted = errors.New("dependency state is encrypted")

// DependencyStateEncryptedError reports a dependency state protected by OpenTofu's
// client-side state encryption, so its outputs have to come from OpenTofu itself.
type DependencyStateEncryptedError struct {
	// Location identifies the encrypted remote state object.
	Location string
}

func (err DependencyStateEncryptedError) Error() string {
	return ErrDependencyStateEncrypted.Error() + ": " + err.Location
}

func (err DependencyStateEncryptedError) Unwrap() error {
	return ErrDependencyStateEncrypted
}

// TerragruntOutputParsingError reports dependency outputs that could not be parsed as JSON.
type TerragruntOutputParsingError struct {
	Err  error
	Path string
}

func (err TerragruntOutputParsingError) Error() string {
	return fmt.Sprintf(
		"Could not parse output from terragrunt config %s. Underlying error: %s",
		err.Path,
		err.Err,
	)
}

// TerragruntOutputEncodingError reports dependency outputs that could not be converted to a cty value.
type TerragruntOutputEncodingError struct {
	Err  error
	Path string
}

func (err TerragruntOutputEncodingError) Error() string {
	return fmt.Sprintf(
		"Could not encode output from terragrunt config %s. Underlying error: %s",
		err.Path,
		err.Err,
	)
}

// InvalidTFWorkspaceError is returned when TF_WORKSPACE cannot name a state object.
type InvalidTFWorkspaceError struct {
	Workspace string
}

func (err InvalidTFWorkspaceError) Error() string {
	return fmt.Sprintf(
		"determining dependency workspace: invalid TF_WORKSPACE value %q",
		err.Workspace,
	)
}

// StackUnitOutputFetchError is returned when a dependency on a stack cannot read a unit's outputs
// and has no mock to stand in for them.
type StackUnitOutputFetchError struct {
	Err      error
	UnitName string
}

func (err StackUnitOutputFetchError) Error() string {
	return fmt.Sprintf("stack unit %s output fetch failed: %s", err.UnitName, err.Err)
}

func (err StackUnitOutputFetchError) Unwrap() error {
	return err.Err
}

// StackPackageFetchError is returned when a stack component's package cannot be fetched through the CAS.
type StackPackageFetchError struct {
	Err    error
	Source redact.URL
}

func (err StackPackageFetchError) Error() string {
	return fmt.Sprintf("failed to fetch %s through CAS: %v", err.Source, err.Err)
}

func (err StackPackageFetchError) Unwrap() error {
	return err.Err
}

// StackMockOutputsTypeError is returned when a dependency on a stack declares mock_outputs, or a
// nested stack's entry in it, that isn't keyed by name, so no unit can be matched against it.
type StackMockOutputsTypeError struct {
	DependencyName string
	UnitName       string
	Actual         string
}

func (err StackMockOutputsTypeError) Error() string {
	return fmt.Sprintf(
		"mock_outputs for dependency %s must be a map or object keyed by stack unit or nested stack name (e.g. { %s = { ... } }), but got %s",
		err.DependencyName,
		err.UnitName,
		err.Actual,
	)
}

// StackOutputAddressCollisionError is returned when a unit and a nested stack declared in one
// stack file share a name. A dependency on that stack reads both at the same address, so keeping
// either would drop the other's outputs.
type StackOutputAddressCollisionError struct {
	StackDir string
	Name     string
}

func (err StackOutputAddressCollisionError) Error() string {
	return fmt.Sprintf(
		"a unit and a nested stack in %s are both named %q, so a dependency on the stack cannot address their outputs separately",
		err.StackDir,
		err.Name,
	)
}

// DependencyLabelCollisionError is returned when one dependency label has to address both a
// whole block and the instances of an expanded block.
type DependencyLabelCollisionError struct {
	Name string
}

func (err DependencyLabelCollisionError) Error() string {
	return fmt.Sprintf(
		"dependency %q is declared both with and without an expansion, so the block and its instances claim the same address; rename one of them",
		err.Name,
	)
}

// DuplicateDependencyError is returned when two dependency blocks in one config claim the
// same address, which leaves no way to reference either but the last.
type DuplicateDependencyError struct {
	ConfigPath string
	Address    string
}

func (err DuplicateDependencyError) Error() string {
	return fmt.Sprintf(
		"%s: dependency %s is declared more than once; every dependency needs an address of its own",
		err.ConfigPath,
		err.Address,
	)
}

// DuplicateDependencyConfigPathError is returned when two dependency blocks in one config
// point at the same config_path under different addresses.
type DuplicateDependencyConfigPathError struct {
	ConfigPath     string
	DependencyPath string
	FirstAddress   string
	SecondAddress  string
}

func (err DuplicateDependencyConfigPathError) Error() string {
	return fmt.Sprintf(
		"%s: dependencies %s and %s both point at %s; declare that dependency once and reference it under one name",
		err.ConfigPath,
		err.FirstAddress,
		err.SecondAddress,
		err.DependencyPath,
	)
}

// DependencyConfigPathFileError reports a dependency block that sets config_path to a file. It
// is returned when the dependency-config-path-file strict control is enabled, and its message
// is logged as a warning otherwise.
type DependencyConfigPathFileError struct {
	// ConfigPath is the configuration file that declares the block.
	ConfigPath string
	// Address names the dependency block, as its label and any expansion key.
	Address string
	// DependencyPath is the config_path of the block, as written.
	DependencyPath string
}

func (err DependencyConfigPathFileError) Error() string {
	return fmt.Sprintf(
		"%s: dependency %s sets config_path to the file %s; set it to the directory of the unit or stack",
		err.ConfigPath,
		err.Address,
		err.DependencyPath,
	)
}

// CASSourceInsideStackError reports a unit or stack block with update_source_with_cas whose
// source lies inside the directory of its stack file. It is returned when the
// cas-source-inside-stack strict control is enabled, and its message is logged as a warning
// otherwise.
type CASSourceInsideStackError struct {
	// Block is the block whose source lies inside the stack directory.
	Block *cas.SourceInsideStack
	// Component is the kind and address of the generated component whose source contains the
	// stack file.
	Component string
}

func (err CASSourceInsideStackError) Error() string {
	return fmt.Sprintf(
		"%[1]s: %[2]s %[3]q in %[4]s sets update_source_with_cas on source %[5]q inside the directory of that stack file, "+
			"so the generated stack also contains a copy of it; move the %[2]s directory out of that directory "+
			"and use // in the stack's source to separate the catalog from the stack directory",
		err.Component,
		err.Block.BlockType,
		err.Block.Name,
		err.Block.StackFile,
		err.Block.Source,
	)
}

// CASRewriteRequiredError is returned when the CAS fails to fetch a component that sets
// update_source_with_cas. The standard getter would copy those sources unrewritten, and they
// resolve only inside the component's own repository.
type CASRewriteRequiredError struct {
	Err       error
	Component string
}

func (err CASRewriteRequiredError) Error() string {
	return fmt.Sprintf(
		"%s sets update_source_with_cas, which only the CAS can rewrite, and fetching it through the CAS failed: %v",
		err.Component,
		err.Err,
	)
}

func (err CASRewriteRequiredError) Unwrap() error {
	return err.Err
}

// TerragruntOutputListEncodingError reports outputs of a config's dependencies that could not be combined
// into one cty value.
type TerragruntOutputListEncodingError struct {
	Err   error
	Paths []string
}

func (err TerragruntOutputListEncodingError) Error() string {
	return fmt.Sprintf(
		"Could not encode output from list of terragrunt configs %v. Underlying error: %s",
		err.Paths,
		err.Err,
	)
}

// TerragruntOutputTargetNoOutputs reports a dependency that returned no outputs when no mock outputs may
// stand in for them. Its message suggests `mock_outputs` and the `dependencies` block.
type TerragruntOutputTargetNoOutputs struct {
	targetName    string
	targetPath    string
	targetConfig  string
	currentConfig string
}

// ExitCode returns 1, the exit code Terragrunt exits with on this error.
func (err TerragruntOutputTargetNoOutputs) ExitCode() int {
	return 1
}

func (err TerragruntOutputTargetNoOutputs) Unwrap() error {
	return nil
}

func (err TerragruntOutputTargetNoOutputs) Error() string {
	msg := `
If this dependency is accessed before the outputs are ready (which can happen during the planning phase of an unapplied stack), consider using mock_outputs:

dependency "` + err.targetName + `" {
    config_path = "` + err.targetPath + `"

    mock_outputs = {
        ` + err.targetName + `_output = "mock-` + err.targetName + `-output"
    }
}

For more info, see:
https://docs.terragrunt.com/features/stacks/#unapplied-dependency-and-mock-outputs

If you do not require outputs from your dependency, consider using the dependencies block instead:
https://docs.terragrunt.com/reference/config-blocks-and-attributes/#dependencies
`

	return fmt.Sprintf(
		"%s is a dependency of %s but detected no outputs. Either the target module has not been applied yet, or the module has no outputs.\n%s",
		err.targetConfig,
		err.currentConfig,
		msg,
	)
}

// DependencyCycleError reports a cycle of dependencies. It lists the config paths along the cycle.
type DependencyCycleError []string

func (err DependencyCycleError) Error() string {
	return "Found a dependency cycle between modules: " + strings.Join([]string(err), " -> ")
}

// DependencyInvalidConfigPathError reports a dependency whose `config_path` is null, unknown, empty, or not
// a string.
type DependencyInvalidConfigPathError struct {
	DependencyName string
}

func (err DependencyInvalidConfigPathError) Error() string {
	return fmt.Sprintf("dependency %q has invalid config_path", err.DependencyName)
}

// DependencyNullConfigPathError is returned when an enabled dependency block sets config_path to null.
type DependencyNullConfigPathError struct {
	// ConfigPath is the configuration file that declares the block.
	ConfigPath string
	// Address names the dependency block, as its label and any expansion key.
	Address string
}

func (err DependencyNullConfigPathError) Error() string {
	return fmt.Sprintf(
		"%s: dependency %s sets config_path to null; set it to a path, or set enabled to false",
		err.ConfigPath,
		err.Address,
	)
}

// TerraformSourceReferencesDependencyError is returned when the terraform `source` references the `dependency`
// namespace. The module source must be resolvable before dependencies are evaluated, so the reference can never
// be satisfied; without this the user only sees a cryptic "value must be known" decode error.
type TerraformSourceReferencesDependencyError struct {
	ConfigPath string
}

func (err TerraformSourceReferencesDependencyError) Error() string {
	return fmt.Sprintf(
		"terraform.source in %s cannot reference dependency outputs; the module source must be resolvable before dependencies are evaluated",
		err.ConfigPath,
	)
}

// ModuleDirReferencesDependencyError reports a module directory attribute that references the `dependency` namespace.
type ModuleDirReferencesDependencyError struct {
	ConfigPath string
	Attribute  string
}

func (err ModuleDirReferencesDependencyError) Error() string {
	return fmt.Sprintf(
		"%s in %s cannot reference dependency outputs when path.download is read; the directory must be resolvable before dependencies are evaluated",
		err.Attribute,
		err.ConfigPath,
	)
}

// PathDownloadInLocalsError reports a local that reads `path.download`.
type PathDownloadInLocalsError struct {
	ConfigPath string
	Local      string
}

func (err PathDownloadInLocalsError) Error() string {
	return fmt.Sprintf(
		"local %s in %s reads path.download, which is not available in locals; read path.download in inputs or in a hook of the terraform block",
		err.Local,
		err.ConfigPath,
	)
}

// ExcludeReferencesDependencyError is returned when an `exclude` block references the `dependency` namespace.
// Discovery evaluates exclude blocks to build the run queue before any dependency has run, so the reference can
// never be satisfied there.
type ExcludeReferencesDependencyError struct {
	ConfigPath string
}

func (err ExcludeReferencesDependencyError) Error() string {
	return fmt.Sprintf(
		"exclude block in %s cannot reference dependency outputs; exclude blocks are evaluated before dependencies run",
		err.ConfigPath,
	)
}

// MaxParseDepthError is returned when config parsing exceeds the maximum allowed depth.
type MaxParseDepthError struct {
	Depth int
	Max   int
}

func (err MaxParseDepthError) Error() string {
	return fmt.Sprintf(
		"maximum parse depth of %d exceeded (current depth: %d). This usually indicates circular includes or extremely deep config nesting.",
		err.Max,
		err.Depth,
	)
}

// ReadTerragruntConfigCycleError is returned when read_terragrunt_config reads
// a config that is already being parsed further up the chain, either by an
// outer read_terragrunt_config call or through a dependency block.
type ReadTerragruntConfigCycleError struct {
	// Chain lists the configs being parsed, outermost first, including configs
	// reached through a dependency block, ending with the config that closes
	// the cycle.
	Chain []string
}

func (err ReadTerragruntConfigCycleError) Error() string {
	return "read_terragrunt_config cycle detected: " + strings.Join(err.Chain, " -> ")
}

// AutoIncludeParserStageError reports which stage of autoinclude parsing failed.
type AutoIncludeParserStageError struct {
	Err   error
	Stage string
	File  string
}

func (e AutoIncludeParserStageError) Error() string {
	return fmt.Sprintf("autoinclude parser %s stage failed for %s: %s", e.Stage, e.File, e.Err)
}

func (e AutoIncludeParserStageError) Unwrap() error {
	return e.Err
}

// DeepMergeRequiresExperimentError is returned when the deep_merge HCL function
// is called without the deep-merge experiment enabled.
type DeepMergeRequiresExperimentError struct {
	ConfigPath string
}

func (err DeepMergeRequiresExperimentError) Error() string {
	return fmt.Sprintf(
		"deep_merge in %s requires the 'deep-merge' experiment to be enabled",
		err.ConfigPath,
	)
}

// VariablesBlockRequiresExperimentError is returned when a config sets a variables block without the
// variables-block experiment enabled.
type VariablesBlockRequiresExperimentError struct {
	ConfigPath string
}

func (err VariablesBlockRequiresExperimentError) Error() string {
	return fmt.Sprintf(
		"the variables block in %s requires the 'variables-block' experiment; enable it with --experiment variables-block",
		err.ConfigPath,
	)
}

// InvalidVariablesKindError is returned when a variables block sets a kind Terragrunt does not know.
type InvalidVariablesKindError struct {
	ConfigPath string
	Kind       string
}

func (err InvalidVariablesKindError) Error() string {
	return fmt.Sprintf(
		"the variables block in %s sets kind %q; valid kinds are %q, %q, and %q",
		err.ConfigPath,
		err.Kind,
		VariablesKindEnv,
		VariablesKindTFVar,
		VariablesKindJSON,
	)
}

// InvalidVariablesInputsError is returned when a variables block sets inputs to something other than a map.
type InvalidVariablesInputsError struct {
	ConfigPath string
	Type       string
}

func (err InvalidVariablesInputsError) Error() string {
	return fmt.Sprintf(
		"the variables block in %s sets inputs to a %s; inputs must be a map of variable names to values",
		err.ConfigPath,
		err.Type,
	)
}

// Base64GzipCompatRequiresExperimentError is returned when the base64gzip_compat HCL function
// is called without the base64gzip-compat experiment enabled.
type Base64GzipCompatRequiresExperimentError struct {
	ConfigPath string
}

func (err Base64GzipCompatRequiresExperimentError) Error() string {
	return fmt.Sprintf(
		"base64gzip_compat in %s requires the 'base64gzip-compat' experiment; enable it with --experiment base64gzip-compat",
		err.ConfigPath,
	)
}

// VersionAttributeNonRegistrySourceError is returned when the terraform block sets the
// version attribute but its source is not a tfr:// registry URL, where a version
// constraint has no meaning.
type VersionAttributeNonRegistrySourceError struct {
	ConfigPath string
}

func (err VersionAttributeNonRegistrySourceError) Error() string {
	return fmt.Sprintf(
		"the terraform block in %s sets version but its source is not a tfr:// registry URL; the version attribute only applies to registry (tfr://) sources",
		err.ConfigPath,
	)
}

// VersionAttributeSourceConstraintConflictError is returned when the terraform block sets
// both the version attribute and an inline ?version= constraint on its tfr:// source.
type VersionAttributeSourceConstraintConflictError struct {
	ConfigPath string
}

func (err VersionAttributeSourceConstraintConflictError) Error() string {
	return fmt.Sprintf(
		"the terraform block in %s sets both the version attribute and an inline ?version= on its source; specify the version in only one place",
		err.ConfigPath,
	)
}

// MisspelledExpansionBlockError is returned when a dependency, unit, or stack block nests a
// block whose name is a near miss of expansion.
type MisspelledExpansionBlockError struct {
	ConfigPath string
	BlockType  string
	BlockLabel string
	BlockName  string
}

func (err MisspelledExpansionBlockError) Error() string {
	block := err.BlockType
	if err.BlockLabel != "" {
		block = fmt.Sprintf("%s %q", err.BlockType, err.BlockLabel)
	}

	return fmt.Sprintf(
		"the %s block in %s declares a %q block, which Terragrunt does not recognize; did you mean %q?",
		block,
		err.ConfigPath,
		err.BlockName,
		hclparse.ExpansionBlockName,
	)
}

// ErrStackHasNoComponents is returned when a stack file declares no unit or stack block at
// all. A file whose blocks resolve to no components is a different thing entirely and stays
// valid: every block may be disabled, or expanded over an empty collection, leaving nothing
// to generate.
var ErrStackHasNoComponents = errors.New("stack config must contain at least one unit or stack")

// ComponentKind is the kind of block a stack component was declared as. The values reach
// users verbatim in validation messages.
type ComponentKind string

const (
	// ComponentKindUnit is a component declared with a `unit` block.
	ComponentKindUnit ComponentKind = "unit"
	// ComponentKindStack is a component declared with a `stack` block.
	ComponentKindStack ComponentKind = "stack"
)

// ComponentFieldEmptyError is returned when a unit or stack leaves a required attribute
// empty.
type ComponentFieldEmptyError struct {
	Kind  ComponentKind
	Field string
	Name  string
	Index int
}

func (err ComponentFieldEmptyError) Error() string {
	// The label names a component in every other message, so one missing its label has to be
	// identified by position.
	if err.Name == "" {
		return fmt.Sprintf("%s at index %d has empty %s", err.Kind, err.Index, err.Field)
	}

	return fmt.Sprintf("%s '%s' has empty %s", err.Kind, err.Name, err.Field)
}

// DuplicateComponentNameError is returned when two units or two stacks in one file claim the
// same address, leaving no way to reference one of them.
type DuplicateComponentNameError struct {
	Kind ComponentKind
	Name string
}

func (err DuplicateComponentNameError) Error() string {
	return fmt.Sprintf("duplicate %s name found: '%s'", err.Kind, err.Name)
}

// DuplicateComponentPathError is returned when two units or two stacks generate into the
// same directory.
type DuplicateComponentPathError struct {
	Kind ComponentKind
	Path string
}

func (err DuplicateComponentPathError) Error() string {
	return fmt.Sprintf("duplicate %s path found: '%s'", err.Kind, err.Path)
}

// ComponentPathCollisionError is returned when a unit and a stack generate into the same
// directory.
type ComponentPathCollisionError struct {
	Path string
}

func (err ComponentPathCollisionError) Error() string {
	return fmt.Sprintf("duplicate path found across unit and stack: '%s'", err.Path)
}

// BlockNestingExceededError reports a config whose blocks nest deeper than Limit levels.
type BlockNestingExceededError struct {
	ConfigPath string
	Limit      int
}

func (err BlockNestingExceededError) Error() string {
	return fmt.Sprintf(
		"%s nests blocks more than %d levels deep. Flatten the nested blocks.",
		err.ConfigPath,
		err.Limit,
	)
}

// ValuesBlockRequiresExperimentError reports a values block declared without the values-block experiment.
type ValuesBlockRequiresExperimentError struct {
	ConfigPath string
}

func (err ValuesBlockRequiresExperimentError) Error() string {
	return fmt.Sprintf(
		"%s declares a values block, which needs the %s experiment. "+
			"Enable it with --experiment %s or TG_EXPERIMENT=%s, or remove the block.",
		err.ConfigPath,
		experiment.ValuesBlock,
		experiment.ValuesBlock,
		experiment.ValuesBlock,
	)
}

// ValuesBlockInIncludeError reports a values block in a file that another config includes, or in an autoinclude file.
type ValuesBlockInIncludeError struct {
	ConfigPath string
}

func (err ValuesBlockInIncludeError) Error() string {
	return fmt.Sprintf(
		"%s declares a values block, but it is included by another config or generated as an autoinclude. "+
			"Move the block to the terragrunt.hcl or terragrunt.stack.hcl of the component.",
		err.ConfigPath,
	)
}

// OutputsBlockRequiresExperimentError reports an outputs block declared without the outputs-block experiment.
type OutputsBlockRequiresExperimentError struct {
	ConfigPath string
}

func (err OutputsBlockRequiresExperimentError) Error() string {
	return fmt.Sprintf(
		"%s declares an outputs block, which needs the %s experiment. "+
			"Enable it with --experiment %s or TG_EXPERIMENT=%s, or remove the block.",
		err.ConfigPath,
		experiment.OutputsBlock,
		experiment.OutputsBlock,
		experiment.OutputsBlock,
	)
}

// DuplicateOutputDeclarationError reports an output declared more than once in an outputs block.
type DuplicateOutputDeclarationError struct {
	ConfigPath string
	Name       string
}

func (err DuplicateOutputDeclarationError) Error() string {
	return fmt.Sprintf(
		"%s declares output %q more than once in its outputs block. Keep one output %q block.",
		err.ConfigPath,
		err.Name,
		err.Name,
	)
}

// InvalidOutputsMergeStrategyError reports a merge_with_state value that is not a known strategy.
type InvalidOutputsMergeStrategyError struct {
	ConfigPath string
	Strategy   string
}

func (err InvalidOutputsMergeStrategyError) Error() string {
	valid := make([]string, 0, len(mockMergeStrategies))
	for _, strategy := range mockMergeStrategies {
		valid = append(valid, string(strategy))
	}

	return fmt.Sprintf(
		"merge_with_state %q in the outputs block of %s is unknown. Valid values are: %s.",
		err.Strategy,
		err.ConfigPath,
		strings.Join(valid, ", "),
	)
}

// DeclaredOutputMissingError reports a declared output that the state of TargetConfig lacks.
type DeclaredOutputMissingError struct {
	TargetConfig string
	Output       string
}

func (err DeclaredOutputMissingError) Error() string {
	return fmt.Sprintf(
		"%s declares output %q in its outputs block, but its state has no output %q. "+
			"Apply %s after adding the output to its module, remove the declaration, "+
			"or set merge_with_state = \"shallow\" in its mock_strategy block, with the command in allowed_commands, "+
			"to fill it from mock_value. Set nullable = true on the output if its value can be null.",
		err.TargetConfig,
		err.Output,
		err.Output,
		err.TargetConfig,
	)
}

// DeclaredOutputTypeError reports a state output of TargetConfig that does not convert to the type it declares.
type DeclaredOutputTypeError struct {
	Err          error
	TargetConfig string
	Output       string
	Type         string
}

func (err DeclaredOutputTypeError) Error() string {
	return fmt.Sprintf(
		"%s declares output %q with type %s in its outputs block, but the output in its state does not match: %v. "+
			"Change the type in the declaration, or change the output in its module and apply %s.",
		err.TargetConfig,
		err.Output,
		err.Type,
		err.Err,
		err.TargetConfig,
	)
}

func (err DeclaredOutputTypeError) Unwrap() error {
	return err.Err
}

// UnknownMockValueError reports a mock_value that the units reading the output cannot evaluate.
type UnknownMockValueError struct {
	ConfigPath string
	Output     string
}

func (err UnknownMockValueError) Error() string {
	return fmt.Sprintf(
		"mock_value of output %q in the outputs block of %s is not known to the units that read it. "+
			"Set it to a literal, a local, or a function result that reads no dependency output.",
		err.Output,
		err.ConfigPath,
	)
}
