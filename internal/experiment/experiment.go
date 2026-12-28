// Package experiment provides utilities used by Terragrunt to support an "experiment" mode.
// By default, experiment mode is disabled, but when enabled, experimental features can be enabled.
// These features are not yet stable and may change in the future.
//
// Note that any behavior outlined here should be documented in /docs/_docs/04_reference/experiments.md
//
// That is how users will know what to expect when they enable experiment mode, and how to customize it.
package experiment

import (
	"slices"

	"github.com/gruntwork-io/terragrunt/pkg/log"
)

const (
	// Symlinks is the experiment that allows symlinks to be used in Terragrunt configurations.
	Symlinks = "symlinks"
	// CLIRedesign is an experiment that allows users to use new commands related to the CLI redesign.
	CLIRedesign = "cli-redesign"
	// Stacks is the experiment that allows stacks to be used in Terragrunt.
	Stacks = "stacks"
	// CAS names the now-stable content-addressable storage behavior. CAS speeds up
	// catalog cloning, OpenTofu/Terraform source cloning, and stack generation by
	// avoiding redundant downloads of Git repositories. It is enabled by default and
	// can be disabled with the --no-cas flag.
	CAS = "cas"
	// Report is the experiment that enables the new run report.
	Report = "report"
	// RunnerPool is the experiment that allows using a pool of runners for parallel execution.
	RunnerPool = "runner-pool"
	// AutoProviderCacheDir is the experiment that automatically enables central
	// provider caching by setting TF_PLUGIN_CACHE_DIR.
	//
	// Only works with OpenTofu version >= 1.10.
	AutoProviderCacheDir = "auto-provider-cache-dir"
	// FilterFlag is the experiment that enables usage of the filter flag for filtering components
	FilterFlag = "filter-flag"
	// IacEngine is the experiment that enables usage of Terragrunt IaC engines for running IaC operations.
	IacEngine = "iac-engine"
	// DependencyFetchOutputFromState names the now-stable reading of dependency
	// outputs straight from state files instead of running tofu/terraform output.
	// It is enabled by default and is opted out of with
	// --no-dependency-fetch-output-from-state.
	DependencyFetchOutputFromState = "dependency-fetch-output-from-state"
	// SlowTaskReporting names the now-stable progress reporting for slow
	// operations: a progress line on terminals and log lines elsewhere. It is
	// enabled by default and the flag is retained only for backwards compatibility.
	SlowTaskReporting = "slow-task-reporting"
	// DAGQueueDisplay is the experiment that shows the run queue as a DAG tree
	// with dependency hierarchy instead of a flat list.
	DAGQueueDisplay = "dag-queue-display"
	// StackDependencies is the experiment that enables the autoinclude block
	// in terragrunt.stack.hcl files, allowing units and stacks to define
	// dependency relationships and arbitrary configuration overrides during
	// stack generation. See RFC #5663.
	StackDependencies = "stack-dependencies"
	// CatalogRedesign names the now-default catalog experience: whole-repository
	// discovery, tabbed browsing, and an interactive scaffolding form. It is no
	// longer gated and the flag is retained only for backwards compatibility.
	CatalogRedesign = "catalog-redesign"
	// MarkManyAsRead names the now-stable behaviors that mark many files as
	// read in one step: automatic marking of files inside a local terraform
	// module source (so reading-based filter expressions detect changes to
	// the module) and the mark_glob_as_read HCL function. Both are enabled
	// by default.
	MarkManyAsRead = "mark-many-as-read"
	// AzureBackend names the now-stable Terragrunt-managed Azure Storage (azurerm)
	// remote state bootstrap, delete, and migrate operations and, together with
	// DependencyFetchOutputFromState, direct dependency state reads. They are
	// enabled by default and the flag is retained only for backwards compatibility.
	AzureBackend = "azure-backend"
	// DeepMerge enables the deep_merge HCL function.
	DeepMerge = "deep-merge"
	// OptOutAuth names the now-stable flags that opt out of running
	// --auth-provider-cmd in specific phases. The
	// --no-discovery-auth-provider-cmd flag is enabled by default.
	OptOutAuth = "opt-out-auth"
	// HookContextEnv names the now-stable TG_CTX_HOOK_TYPE, TG_CTX_SOURCE, and
	// TG_CTX_TERRAGRUNT_DIR environment variables set for every hook. They are
	// set without enabling the experiment.
	HookContextEnv = "hook-context-env"
	// OptionalHooks names the now-stable --no-hooks flag, which skips
	// before_hook, after_hook, and error_hook blocks during a run. The flag is
	// available without enabling the experiment.
	OptionalHooks = "optional-hooks"
	// Profiling names the now-stable collection of runtime profiles (CPU,
	// memory/heap, goroutine) via CLI flags or env vars. It is enabled by default.
	Profiling = "profiling"
	// OCI names the now-stable support for downloading modules from OCI
	// Distribution registries via oci:// sources. It is enabled by default and
	// the flag is retained only for backwards compatibility.
	OCI = "oci"
	// VersionAttribute names the now-stable version attribute on the terraform
	// block, which resolves a tfr:// registry module from a version constraint.
	// It is enabled by default.
	VersionAttribute = "version-attribute"
	// OtelLogs names the now-stable OpenTelemetry logs signal, which exports
	// Terragrunt's log records through the exporter that TG_TELEMETRY_LOGS_EXPORTER
	// selects and correlates them with traces via the active span. It is
	// available by default and the flag is retained only for backwards
	// compatibility.
	OtelLogs = "otel-logs"
	// CatalogFormat names the now-stable non-interactive output formats for the
	// catalog command, which render discovered components as JSON Lines or
	// Markdown on standard output instead of launching the terminal user
	// interface. They are enabled by default.
	CatalogFormat = "catalog-format"
	// BoundedDiscovery names the now-stable inline "(dir)" graph boundary operand
	// and --discovery-boundary flag, which enclose graph discovery within a
	// directory instead of the git repository root: dependencies and dependents
	// resolving outside it are not discovered. Both are enabled by default.
	BoundedDiscovery = "bounded-discovery"
	// BlockIteration names the now-stable expansion block, which iterates a
	// dependency, unit, or stack block over a count or for_each, and the enabled
	// attribute on unit and stack blocks. Both are enabled by default.
	BlockIteration = "block-iteration"
	// BrowseTUI gates the interactive Miller-columns browser for `terragrunt browse`.
	BrowseTUI = "browse-tui"
	// MutableGenerate names the now-stable deduplication of generated files:
	// generate block output is stored in content-addressable storage and
	// hard-linked read-only into each working directory, unless the block sets
	// the mutable attribute. It is enabled by default and can be disabled with
	// the --no-cas flag.
	MutableGenerate = "mutable-generate"
	// OptionalDependencyOutputs names the now-stable --no-dependency-outputs flag,
	// which skips all dependency output resolution during a run. The flag is
	// available without enabling the experiment.
	OptionalDependencyOutputs = "optional-dependency-outputs"
	// TGLogin gates `terragrunt login`, which signs the user in to the
	// Gruntwork Developer Portal so an admin can define a catalog there for
	// the CLI to read.
	TGLogin = "tg-login"
	// Base64GzipCompat enables the base64gzip_compat HCL function.
	Base64GzipCompat = "base64gzip-compat"
	// OfflineCAS names the now-stable CAS probe cache and the flags that
	// control it: --cas-offline, --cas-refresh, and --cas-probe-ttl. They are
	// available without enabling the experiment.
	OfflineCAS = "offline-cas"
	// MCPCommand names the now-stable `terragrunt mcp` command, which serves
	// Terragrunt operations to AI agents over the Model Context Protocol. The
	// command is available without enabling the experiment.
	MCPCommand = "mcp-command"
	// NoDotTerragruntCache names the now-stable terraform.no_dot_terragrunt_cache
	// attribute, which skips copying the unit source to .terragrunt-cache and
	// runs OpenTofu/Terraform directly from the unit directory when no source
	// is configured. It is available without enabling the experiment.
	NoDotTerragruntCache = "no-dot-terragrunt-cache"
	// VariablesBlock names the now-stable variables block, which sets OpenTofu/Terraform
	// variables through TF_VAR_ environment variables or through auto-loaded
	// .tfvars and .tfvars.json files.
	VariablesBlock = "variables-block"
	// OutputsBlock names the now-stable outputs block, which declares the outputs of a unit and their mock values.
	OutputsBlock = "outputs-block"
	// EmptyDependencyOutputs names the now-stable resolution of the outputs of
	// a dependency block to an empty object when the dependency has no outputs
	// or has not been applied and no mock outputs apply. It is enabled by default.
	EmptyDependencyOutputs = "empty-dependency-outputs"
	// AuthProviderCache names the now-stable cache object of the
	// --auth-provider-cmd response, which lets Terragrunt reuse the response for
	// every unit whose directory matches its globs. It is enabled by default.
	AuthProviderCache = "auth-provider-cache"
	// ValuesBlock names the now-stable values block, which declares the values a unit or stack accepts, each with an
	// optional type, default, description, and nullable setting. It is available without enabling the experiment.
	ValuesBlock = "values-block"
	// PathVariable names the now-stable `path` variable, which exposes the paths of a unit and of a stack by name. It
	// is available without enabling the experiment.
	PathVariable = "path-variable"
	// CommandsVariable names the now-stable `commands` variable, which exposes the lists of OpenTofu/Terraform commands
	// by name. It is available without enabling the experiment.
	CommandsVariable = "commands-variable"
	// SlashFns names the now-stable to_slash and from_slash HCL functions. They are available without enabling the
	// experiment.
	SlashFns = "slash-fns"
	// OverwriteTerragruntOrSkip gates the "overwrite_terragrunt_or_skip" value for the
	// if_exists attribute of generate blocks, which leaves a file terragrunt did not
	// generate as-is instead of erroring out.
	OverwriteTerragruntOrSkip = "overwrite-terragrunt-or-skip"
)

const (
	// StatusOngoing is the status of an experiment that is ongoing.
	StatusOngoing byte = iota
	// StatusCompleted is the status of an experiment that is completed.
	StatusCompleted
)

// Experiments is the set of known experiments with their enabled state and status.
type Experiments []*Experiment

// NewExperiments returns a new Experiments map with all experiments disabled.
//
// Bottom values for each experiment are the defaults, so only the names of experiments need to be set.
func NewExperiments() Experiments {
	return Experiments{
		{
			Name: Symlinks,
		},
		{
			Name:   CLIRedesign,
			Status: StatusCompleted,
		},
		{
			Name:   Stacks,
			Status: StatusCompleted,
		},
		{
			Name:   CAS,
			Status: StatusCompleted,
		},
		{
			Name:   Report,
			Status: StatusCompleted,
		},
		{
			Name:   RunnerPool,
			Status: StatusCompleted,
		},
		{
			Name:   AutoProviderCacheDir,
			Status: StatusCompleted,
		},
		{
			Name:   FilterFlag,
			Status: StatusCompleted,
		},
		{
			Name: IacEngine,
		},
		{
			Name:   DependencyFetchOutputFromState,
			Status: StatusCompleted,
		},
		{
			Name:   SlowTaskReporting,
			Status: StatusCompleted,
		},
		{
			Name:   DAGQueueDisplay,
			Status: StatusCompleted,
		},
		{
			Name:   StackDependencies,
			Status: StatusCompleted,
		},
		{
			Name:   CatalogRedesign,
			Status: StatusCompleted,
		},
		{
			Name:   MarkManyAsRead,
			Status: StatusCompleted,
		},
		{
			Name:   AzureBackend,
			Status: StatusCompleted,
		},
		{
			Name: DeepMerge,
		},
		{
			Name:   OptOutAuth,
			Status: StatusCompleted,
		},
		{
			Name:   HookContextEnv,
			Status: StatusCompleted,
		},
		{
			Name:   OptionalHooks,
			Status: StatusCompleted,
		},
		{
			Name:   Profiling,
			Status: StatusCompleted,
		},
		{
			Name:   OCI,
			Status: StatusCompleted,
		},
		{
			Name:   VersionAttribute,
			Status: StatusCompleted,
		},
		{
			Name:   OtelLogs,
			Status: StatusCompleted,
		},
		{
			Name:   CatalogFormat,
			Status: StatusCompleted,
		},
		{
			Name:   BoundedDiscovery,
			Status: StatusCompleted,
		},
		{
			Name:   BlockIteration,
			Status: StatusCompleted,
		},
		{
			Name: BrowseTUI,
		},
		{
			Name:   MutableGenerate,
			Status: StatusCompleted,
		},
		{
			Name:   OptionalDependencyOutputs,
			Status: StatusCompleted,
		},
		{
			Name: TGLogin,
		},
		{
			Name: Base64GzipCompat,
		},
		{
			Name:   OfflineCAS,
			Status: StatusCompleted,
		},
		{
			Name:   MCPCommand,
			Status: StatusCompleted,
		},
		{
			Name:   NoDotTerragruntCache,
			Status: StatusCompleted,
		},
		{
			Name:   VariablesBlock,
			Status: StatusCompleted,
		},
		{
			Name:   OutputsBlock,
			Status: StatusCompleted,
		},
		{
			Name:   EmptyDependencyOutputs,
			Status: StatusCompleted,
		},
		{
			Name:   AuthProviderCache,
			Status: StatusCompleted,
		},
		{
			Name:   ValuesBlock,
			Status: StatusCompleted,
		},
		{
			Name:   PathVariable,
			Status: StatusCompleted,
		},
		{
			Name:   CommandsVariable,
			Status: StatusCompleted,
		},
		{
			Name:   SlashFns,
			Status: StatusCompleted,
		},
		{
			Name: OverwriteTerragruntOrSkip,
		},
	}
}

// Names returns all experiment names.
func (exps Experiments) Names() []string {
	names := make([]string, 0, len(exps))

	for _, exp := range exps {
		names = append(names, exp.Name)
	}

	slices.Sort(names)

	return names
}

// FilterByStatus returns experiments filtered by the given `status`.
func (exps Experiments) FilterByStatus(status byte) Experiments {
	var found Experiments

	for _, experiment := range exps {
		if experiment.Status == status {
			found = append(found, experiment)
		}
	}

	return found
}

// Find searches and returns the experiment by the given `name`.
func (exps Experiments) Find(name string) *Experiment {
	for _, experiment := range exps {
		if experiment.Name == name {
			return experiment
		}
	}

	return nil
}

// ExperimentMode enables the experiment mode.
func (exps Experiments) ExperimentMode() {
	for _, e := range exps {
		if e.Status == StatusOngoing {
			e.Enabled = true
		}
	}
}

// EnableExperiment validates that the specified experiment name is valid and enables this experiment.
func (exps Experiments) EnableExperiment(name string) error {
	for _, e := range exps {
		if e.Name == name {
			e.Enabled = true
			return nil
		}
	}

	return NewInvalidExperimentNameError(exps.FilterByStatus(StatusOngoing).Names())
}

// NotifyCompletedExperiments logs the experiment names that are Enabled and have completed Status.
func (exps Experiments) NotifyCompletedExperiments(logger log.Logger) {
	var completed Experiments

	for _, experiment := range exps.FilterByStatus(StatusCompleted) {
		if experiment.Enabled {
			completed = append(completed, experiment)
		}
	}

	if len(completed) == 0 {
		return
	}

	logger.Warnf("%s", NewCompletedExperimentsWarning(completed.Names()).String())
}

// Evaluate returns true if the experiment is found and evaluates to true, otherwise returns false.
//
// Completed experiments evaluate to true, per [Experiment.Evaluate].
func (exps Experiments) Evaluate(name string) bool {
	if experiment := exps.Find(name); experiment != nil {
		return experiment.Evaluate()
	}

	return false
}

// Experiment represents an experiment that can be enabled.
// When the experiment is enabled, Terragrunt will behave in a way that uses some experimental functionality.
type Experiment struct {
	// Name is the name of the experiment.
	Name string
	// Enabled determines if the experiment is enabled.
	Enabled bool
	// Status is the status of the experiment.
	Status byte
}

func (exps Experiment) String() string {
	return exps.Name
}

// Evaluate returns true the experiment is enabled.
//
// If the experiment is completed, consider it permanently enabled.
func (exps Experiment) Evaluate() bool {
	return exps.Enabled || exps.Status == StatusCompleted
}
