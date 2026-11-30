package config

import (
	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/gruntwork-io/terragrunt/internal/remotestate"
)

// CatalogHCL is a catalog block.
type CatalogHCL struct {
	Remain hcl.Body `hcl:",remain"`
}

// CatalogBody is decoded from [CatalogHCL.Remain].
type CatalogBody struct {
	NoShell         *bool    `hcl:"no_shell,optional"`
	NoHooks         *bool    `hcl:"no_hooks,optional"`
	DefaultTemplate string   `hcl:"default_template,optional"`
	URLs            []string `hcl:"urls,attr"`
}

// EngineHCL is an engine block.
type EngineHCL struct {
	Remain  hcl.Body `hcl:",remain"`
	Version *string  `hcl:"version,attr"`
	Type    *string  `hcl:"type,attr"`
	Source  string   `hcl:"source,attr"`
}

// EngineBody is decoded from [EngineHCL.Remain].
type EngineBody struct {
	Meta *cty.Value `hcl:"meta,attr"`
}

// TerraformHCL is a terraform block.
type TerraformHCL struct {
	Remain      hcl.Body            `hcl:",remain"`
	Source      *string             `hcl:"source,attr"`
	ExtraArgs   []ExtraArgumentsHCL `hcl:"extra_arguments,block"`
	BeforeHooks []HookHCL           `hcl:"before_hook,block"`
	AfterHooks  []HookHCL           `hcl:"after_hook,block"`
	ErrorHooks  []ErrorHookHCL      `hcl:"error_hook,block"`
}

// TerraformBody is decoded from [TerraformHCL.Remain].
type TerraformBody struct {
	Version               *string   `hcl:"version,attr"`
	UpdateSourceWithCAS   *bool     `hcl:"update_source_with_cas,attr"`
	Mutable               *bool     `hcl:"mutable,attr"`
	IncludeInCopy         *[]string `hcl:"include_in_copy,attr"`
	ExcludeFromCopy       *[]string `hcl:"exclude_from_copy,attr"`
	CopyTerraformLockFile *bool     `hcl:"copy_terraform_lock_file,attr"`
	NoDotTerragruntCache  *bool     `hcl:"no_dot_terragrunt_cache,attr"`
}

// ExtraArgumentsHCL is an extra_arguments block.
type ExtraArgumentsHCL struct {
	Remain hcl.Body `hcl:",remain"`
	Name   string   `hcl:"name,label"`
}

// ExtraArgumentsBody is decoded from [ExtraArgumentsHCL.Remain].
type ExtraArgumentsBody struct {
	Arguments        *[]string          `hcl:"arguments,attr"`
	RequiredVarFiles *[]string          `hcl:"required_var_files,attr"`
	OptionalVarFiles *[]string          `hcl:"optional_var_files,attr"`
	EnvVars          *map[string]string `hcl:"env_vars,attr"`
	Commands         []string           `hcl:"commands,attr"`
}

// HookHCL is a before_hook or after_hook block.
type HookHCL struct {
	Remain hcl.Body `hcl:",remain"`
	Name   string   `hcl:"name,label"`
}

// HookBody is decoded from [HookHCL.Remain].
type HookBody struct {
	If             *bool    `hcl:"if,attr"`
	RunOnError     *bool    `hcl:"run_on_error,attr"`
	SuppressStdout *bool    `hcl:"suppress_stdout,attr"`
	WorkingDir     *string  `hcl:"working_dir,attr"`
	Commands       []string `hcl:"commands,attr"`
	Execute        []string `hcl:"execute,attr"`
}

// ErrorHookHCL is an error_hook block.
type ErrorHookHCL struct {
	Remain hcl.Body `hcl:",remain"`
	Name   string   `hcl:"name,label"`
}

// ErrorHookBody is decoded from [ErrorHookHCL.Remain].
type ErrorHookBody struct {
	SuppressStdout *bool    `hcl:"suppress_stdout,attr"`
	WorkingDir     *string  `hcl:"working_dir,attr"`
	Commands       []string `hcl:"commands,attr"`
	Execute        []string `hcl:"execute,attr"`
	OnErrors       []string `hcl:"on_errors,attr"`
}

// RemoteStateHCL is a remote_state block.
type RemoteStateHCL struct {
	Remain hcl.Body `hcl:",remain"`
}

// RemoteStateBody is decoded from [RemoteStateHCL.Remain].
type RemoteStateBody struct {
	BackendConfig                 cty.Value                       `hcl:"config,attr"`
	Encryption                    *cty.Value                      `hcl:"encryption,attr"`
	DisableInit                   *bool                           `hcl:"disable_init,attr"`
	DisableDependencyOptimization *bool                           `hcl:"disable_dependency_optimization,attr"`
	Generate                      *remotestate.ConfigFileGenerate `hcl:"generate,attr"`
	BackendName                   string                          `hcl:"backend,attr"`
}

// ModuleDependenciesHCL is a dependencies block.
type ModuleDependenciesHCL struct {
	Paths []string `hcl:"paths,attr"`
}

// ExcludeHCL is an exclude block.
type ExcludeHCL struct {
	Remain hcl.Body `hcl:",remain"`
}

// ExcludeBody is decoded from [ExcludeHCL.Remain].
type ExcludeBody struct {
	ExcludeDependencies *bool    `hcl:"exclude_dependencies,attr"`
	NoRun               *bool    `hcl:"no_run,attr"`
	Actions             []string `hcl:"actions,attr"`
	If                  bool     `hcl:"if,attr"`
}

// ErrorsHCL is an errors block.
type ErrorsHCL struct {
	Retry  []RetryHCL  `hcl:"retry,block"`
	Ignore []IgnoreHCL `hcl:"ignore,block"`
}

// RetryHCL is a retry block.
type RetryHCL struct {
	Remain hcl.Body `hcl:",remain"`
	Label  string   `hcl:"name,label"`
}

// RetryBody is decoded from [RetryHCL.Remain].
type RetryBody struct {
	RetryableErrors  []string `hcl:"retryable_errors,attr"`
	MaxAttempts      int      `hcl:"max_attempts,attr"`
	SleepIntervalSec int      `hcl:"sleep_interval_sec,attr"`
}

// IgnoreHCL is an ignore block.
type IgnoreHCL struct {
	Remain hcl.Body `hcl:",remain"`
	Label  string   `hcl:"name,label"`
}

// IgnoreBody is decoded from [IgnoreHCL.Remain].
type IgnoreBody struct {
	Signals         map[string]cty.Value `hcl:"signals,optional"`
	Message         string               `hcl:"message,optional"`
	IgnorableErrors []string             `hcl:"ignorable_errors,attr"`
}

// OutputsHCL is an outputs block.
type OutputsHCL struct {
	MockStrategy *MockStrategyHCL `hcl:"mock_strategy,block"`
	Output       []OutputHCL      `hcl:"output,block"`
}

// MockStrategyHCL is the mock_strategy block of an outputs block or of an output block.
type MockStrategyHCL struct {
	AllowedCommands *[]string          `hcl:"allowed_commands,attr"`
	MergeWithState  *MergeStrategyType `hcl:"merge_with_state,attr"`
}

// OutputHCL is an output block of an outputs block.
type OutputHCL struct {
	MockValue    *hcl.Attribute   `hcl:"mock_value,optional"`
	Type         *hcl.Attribute   `hcl:"type,optional"`
	Nullable     *bool            `hcl:"nullable,optional"`
	MockStrategy *MockStrategyHCL `hcl:"mock_strategy,block"`
	Name         string           `hcl:"name,label"`
}

// FeatureFlagHCL is a feature block.
type FeatureFlagHCL struct {
	Default *cty.Value `hcl:"default,attr"`
	Name    string     `hcl:",label"`
}

// GenerateHCL is a generate block.
type GenerateHCL struct {
	Remain hcl.Body `hcl:",remain"`
	Name   string   `hcl:",label"`
}

// GenerateBody is decoded from [GenerateHCL.Remain].
type GenerateBody struct {
	IfDisabled       *string `hcl:"if_disabled,attr"`
	CommentPrefix    *string `hcl:"comment_prefix,attr"`
	DisableSignature *bool   `hcl:"disable_signature,attr"`
	Disable          *bool   `hcl:"disable,attr"`
	HclFmt           *bool   `hcl:"hcl_fmt,attr"`
	Mutable          *bool   `hcl:"mutable,attr"`
	Path             string  `hcl:"path,attr"`
	IfExists         string  `hcl:"if_exists,attr"`
	Contents         string  `hcl:"contents,attr"`
}

// VariablesHCL is a variables block.
type VariablesHCL struct {
	Remain hcl.Body `hcl:",remain"`
}

// VariablesBody is decoded from [VariablesHCL.Remain].
type VariablesBody struct {
	Kind     *string   `hcl:"kind,attr"`
	Nullable *bool     `hcl:"nullable,attr"`
	Validate *bool     `hcl:"validate,attr"`
	Inputs   cty.Value `hcl:"inputs,attr"`
}

// DependencyHCL is a dependency block. Its body decodes into [UnitConfig.DependencyConfigs].
type DependencyHCL struct {
	Remain hcl.Body `hcl:",remain"`
	Name   string   `hcl:",label"`
}

// IncludeHCL is an include block. Its body decodes into [UnitConfig.Includes].
type IncludeHCL struct {
	Remain hcl.Body `hcl:",remain"`
	Name   string   `hcl:"name,label"`
}

// LocalsHCL is a locals block. Its body evaluates into [UnitConfig.Locals].
type LocalsHCL struct {
	Remain hcl.Body `hcl:",remain"`
}

// ValuesHCL keeps a values block in the schema of a config, so decoding the config accepts the block. [ReadValues]
// decodes the block from the file, not from this type.
type ValuesHCL struct {
	Remain hcl.Body `hcl:",remain"`
}

// ValueHCL keeps a value block outside the values block in the schema of a config, so [ReadValues] reports where the
// block belongs in place of a generic unsupported block error.
type ValueHCL struct {
	Remain hcl.Body `hcl:",remain"`
	Name   string   `hcl:"name,label"`
}
