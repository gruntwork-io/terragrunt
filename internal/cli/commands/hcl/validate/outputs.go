package validate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	hclparser "github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/gruntwork-io/terragrunt/internal/codegen"
	"github.com/gruntwork-io/terragrunt/internal/configbridge"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/iam"
	"github.com/gruntwork-io/terragrunt/internal/report"
	"github.com/gruntwork-io/terragrunt/internal/runner/run"
	"github.com/gruntwork-io/terragrunt/internal/runner/run/creds"
	"github.com/gruntwork-io/terragrunt/internal/runner/run/creds/providers/amazonsts"
	"github.com/gruntwork-io/terragrunt/internal/runner/run/creds/providers/externalcmd"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
)

const (
	summaryDeclaredOutputNotInModule  = "Declared output not in module"
	summaryUndeclaredDependencyOutput = "Undeclared dependency output"
	summaryUndeclaredMockOutput       = "Undeclared mock output"
	summaryUnknownMockValue           = "Unknown mock value"
	summaryUnmockedDependencyOutput   = "Unmocked dependency output"
)

var (
	includeBlockSchema = &hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{{Type: config.MetadataInclude, LabelNames: []string{"name"}}},
	}
	outputsBlockSchema = &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: config.MetadataOutputs}}}
)

type contractDiagnostics struct {
	file  *hclparse.File
	diags hcl.Diagnostics
}

type unitModule struct {
	dir   string
	files []string
}

type moduleLocation struct {
	copied util.CopyFilter
	dir    string
}

// moduleLoader returns the filesystem holding the module the unit of cfg runs, and the module in it.
type moduleLoader func(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *options.TerragruntOptions,
	cfg *config.TerragruntConfig,
) (vfs.FS, unitModule, error)

// validateOutputsContracts collects a diagnostic per outputs contract the unit breaks, or [OutputsContractError].
func (p ComponentParser) validateOutputsContracts(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *options.TerragruntOptions,
	pctx *config.ParsingContext,
	cfg *config.TerragruntConfig,
) error {
	checks, err := outputsContractChecks(ctx, l, v, p.Store, opts, pctx, cfg, viewModule)
	if err != nil {
		return err
	}

	errs := make([]error, 0, len(checks))

	for _, check := range checks {
		p.Collector.dropEvaluationDiagnostics(check.diags)

		errs = append(errs, p.Collector.keepDistinct(check.file.File, check.diags))
	}

	return errors.Join(errs...)
}

// validateOutputsContractsPrepared returns the outputs contract diagnostics of the unit against the module at dir.
func validateOutputsContractsPrepared(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	opts *options.TerragruntOptions,
	cfg *config.TerragruntConfig,
	moduleDir string,
) error {
	pctx := configbridge.NewParsingContext(opts)

	checks, err := outputsContractChecks(ctx, l, v, s, opts, pctx, cfg, preparedModule(moduleDir))
	if err != nil {
		return err
	}

	var errs []error

	for _, check := range checks {
		for _, diag := range check.diags {
			errs = append(errs, diag)
		}
	}

	return errors.Join(errs...)
}

// outputsContractChecks returns the outputs contract diagnostics of the unit by file, none without an outputs flag.
func outputsContractChecks(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	opts *options.TerragruntOptions,
	pctx *config.ParsingContext,
	cfg *config.TerragruntConfig,
	load moduleLoader,
) ([]contractDiagnostics, error) {
	if !opts.HCLValidateOutputs && !opts.HCLValidateOutputsMocked {
		return nil, nil
	}

	if err := outputsExperimentErr(opts); err != nil {
		return nil, err
	}

	declared, err := declaredOutputsChecks(ctx, l, v, s, opts, pctx, cfg, load)
	if err != nil {
		return nil, OutputsContractError{ConfigPath: opts.TerragruntConfigPath, Err: err}
	}

	references, err := referenceChecks(ctx, l, v, s, opts, pctx, cfg)
	if err != nil {
		return nil, err
	}

	return slices.Concat(declared, references), nil
}

// referenceChecks reports each reference of the unit and its includes that the selected outputs checks reject.
func referenceChecks(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	opts *options.TerragruntOptions,
	pctx *config.ParsingContext,
	cfg *config.TerragruntConfig,
) ([]contractDiagnostics, error) {
	contracts := readDependencyContracts(ctx, l, v, s, opts, pctx, cfg)
	if !opts.HCLValidateOutputsMocked && !contracts.bind() {
		return nil, nil
	}

	configPath := opts.TerragruntConfigPath

	autoInclude, err := autoIncludeTree(ctx, l, v, s, pctx, configPath)
	if err != nil {
		return nil, OutputsContractError{ConfigPath: configPath, Err: err}
	}

	var autoIncludes config.IncludeConfigsMap

	if autoInclude != nil {
		autoIncludes, err = autoIncludeIncludes(ctx, l, v, s, pctx, autoInclude)
		if err != nil {
			return nil, OutputsContractError{ConfigPath: configPath, Err: err}
		}
	}

	replaced, err := autoIncludeReplacements(ctx, l, v, s, pctx, autoInclude, autoIncludes)
	if err != nil {
		return nil, OutputsContractError{ConfigPath: configPath, Err: err}
	}

	included, err := includedFiles(ctx, l, v, s, pctx, cfg, configPath, autoInclude, autoIncludes, replaced)
	if err != nil {
		return nil, OutputsContractError{ConfigPath: configPath, Err: err}
	}

	checks := make([]contractDiagnostics, len(included)+1)
	errs := make([]error, len(included)+1)

	unit := includedFile{path: configPath, replaced: replaced}
	checks[0], errs[0] = fileReferenceCheck(ctx, l, v, s, opts, pctx, cfg, contracts, unit)

	for i, file := range included {
		checks[i+1], errs[i+1] = fileReferenceCheck(ctx, l, v, s, opts, pctx, cfg, contracts, file)
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return checks, nil
}

// fileReferenceCheck reports each reference in the config of included that the selected outputs checks reject.
func fileReferenceCheck(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	opts *options.TerragruntOptions,
	pctx *config.ParsingContext,
	cfg *config.TerragruntConfig,
	contracts dependencyContracts,
	included includedFile,
) (contractDiagnostics, error) {
	file, err := syntaxTree(ctx, l, v, s, pctx, included.path)
	if err != nil {
		return contractDiagnostics{}, OutputsContractError{ConfigPath: included.path, Err: err}
	}

	diags, err := dependencyOutputReferenceDiagnostics(opts, cfg, contracts, file, included.replaced)
	if err != nil {
		return contractDiagnostics{}, contractErrors(included.path, err)
	}

	if opts.HCLValidateOutputs && !included.unmerged {
		diags = append(diags, mockOutputDiagnostics(cfg, contracts, file, included)...)
	}

	return contractDiagnostics{file: file, diags: diags}, nil
}

// contractErrors wraps each error that err joins in an [OutputsContractError] of the config at path.
func contractErrors(path string, err error) error {
	leaves := joinedErrors(err)
	wrapped := make([]error, 0, len(leaves))

	for _, leaf := range leaves {
		wrapped = append(wrapped, OutputsContractError{ConfigPath: path, Err: leaf})
	}

	return errors.Join(wrapped...)
}

// syntaxTree returns the syntax tree of the config at path, parsed once for the run by the parse store.
func syntaxTree(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	path string,
) (*hclparse.File, error) {
	info, err := v.FS.Stat(path)
	if err != nil {
		return nil, err
	}

	return s.ParseUnitAST(ctx, v.FS, path, info, pctx.NewParser(l, v))
}

// autoIncludeTree returns the syntax tree of the autoinclude file a parse merges beside configPath, or nil.
func autoIncludeTree(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	configPath string,
) (*hclparse.File, error) {
	base := filepath.Base(configPath)
	if base == config.DefaultAutoIncludeFile || base == config.DefaultAutoIncludeStackFile {
		return nil, nil
	}

	autoInclude := filepath.Join(filepath.Dir(configPath), config.DefaultAutoIncludeFile)
	if !vfs.Exists(v.FS, autoInclude) {
		return nil, nil
	}

	return syntaxTree(ctx, l, v, s, pctx, autoInclude)
}

// includedFile is a file of the unit config, with the labels of the dependency blocks in it that the unit drops.
type includedFile struct {
	replaced map[string]struct{}
	path     string
	unmerged bool
	deep     bool
}

// includedFiles returns the merged or exposed include files of the unit, its autoinclude file and theirs.
func includedFiles(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	cfg *config.TerragruntConfig,
	configPath string,
	autoInclude *hclparse.File,
	autoIncludes config.IncludeConfigsMap,
	autoIncludeLabels map[string]struct{},
) ([]includedFile, error) {
	files, err := mergedIncludes(ctx, l, v, s, pctx, configPath, cfg.ProcessedIncludes, autoIncludeLabels)
	if err != nil || autoInclude == nil {
		return files, err
	}

	autoFiles, err := mergedIncludes(ctx, l, v, s, pctx, autoInclude.ConfigPath, autoIncludes, nil)
	if err != nil {
		return nil, err
	}

	files = append(files, includedFile{path: autoInclude.ConfigPath})

	return append(files, autoFiles...), nil
}

// mergedIncludes returns the merged or exposed includes of the config at configPath in label order.
func mergedIncludes(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	configPath string,
	includes config.IncludeConfigsMap,
	replacing map[string]struct{},
) ([]includedFile, error) {
	labels, err := mergedIncludeLabels(includes)
	if err != nil {
		return nil, err
	}

	merges, err := includeMerges(ctx, l, v, s, pctx, configPath, includes, replacing)
	if err != nil {
		return nil, err
	}

	files := make([]includedFile, 0, len(labels))

	for _, label := range labels {
		file := merges[label]
		file.path = includes[label].Path

		files = append(files, file)
	}

	return files, nil
}

// autoIncludeIncludes returns the includes of the autoinclude file by name.
func autoIncludeIncludes(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	autoInclude *hclparse.File,
) (config.IncludeConfigsMap, error) {
	autoPctx := pctx.WithDecodeList(config.TerragruntFlags)
	autoPctx.SkipAutoIncludeMerge = true

	autoCfg, err := s.ResolvePartialConfig(ctx, l, v, autoPctx, autoInclude.ConfigPath)
	if err != nil {
		return nil, err
	}

	return autoCfg.ProcessedIncludes, nil
}

// mergedIncludePaths returns the paths of the includes that are merged or exposed, in label order.
func mergedIncludePaths(includes config.IncludeConfigsMap) ([]string, error) {
	labels, err := mergedIncludeLabels(includes)
	if err != nil {
		return nil, err
	}

	paths := make([]string, 0, len(labels))

	for _, label := range labels {
		paths = append(paths, includes[label].Path)
	}

	return paths, nil
}

// mergedIncludeLabels returns the labels of the includes that are merged or exposed, in label order.
func mergedIncludeLabels(includes config.IncludeConfigsMap) ([]string, error) {
	labels := make([]string, 0, len(includes))
	errs := make([]error, 0, len(includes))

	for _, name := range slices.Sorted(maps.Keys(includes)) {
		include := includes[name]

		strategy, err := include.GetMergeStrategy()
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if strategy == config.NoMerge && !include.GetExpose() {
			continue
		}

		labels = append(labels, name)
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return labels, nil
}

// includeMerges returns how the unit merges the dependency blocks of each include of the config at configPath by label.
func includeMerges(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	configPath string,
	includes config.IncludeConfigsMap,
	replacing map[string]struct{},
) (map[string]includedFile, error) {
	if len(includes) == 0 {
		return nil, nil
	}

	file, err := syntaxTree(ctx, l, v, s, pctx, configPath)
	if err != nil {
		return nil, err
	}

	kept, err := file.UnexpandedLabels(config.MetadataDependency, &config.Dependency{})
	if err != nil {
		return nil, err
	}

	maps.Copy(kept, replacing)

	merges := make(map[string]includedFile, len(includes))

	for _, label := range slices.Backward(includeNames(file)) {
		include, ok := includes[label]
		if !ok {
			continue
		}

		strategy, err := include.GetMergeStrategy()
		if err != nil {
			return nil, err
		}

		if strategy == config.NoMerge {
			merges[label] = includedFile{unmerged: true}

			continue
		}

		if strategy == config.ShallowMerge {
			merges[label] = includedFile{replaced: maps.Clone(kept)}
		}

		if strategy == config.DeepMerge {
			merges[label] = includedFile{deep: true, replaced: maps.Clone(replacing)}
		}

		included, err := dependencyLabels(ctx, l, v, s, pctx, include.Path)
		if err != nil {
			return nil, err
		}

		maps.Copy(kept, included)
	}

	return merges, nil
}

// autoIncludeReplacements returns the unexpanded dependency labels of the autoinclude and its merged includes, or none.
func autoIncludeReplacements(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	autoInclude *hclparse.File,
	autoIncludes config.IncludeConfigsMap,
) (map[string]struct{}, error) {
	if autoInclude == nil {
		return nil, nil
	}

	labels, err := autoInclude.UnexpandedLabels(config.MetadataDependency, &config.Dependency{})
	if err != nil {
		return nil, err
	}

	for _, name := range slices.Sorted(maps.Keys(autoIncludes)) {
		include := autoIncludes[name]

		strategy, err := include.GetMergeStrategy()
		if err != nil {
			return nil, err
		}

		if strategy == config.NoMerge {
			continue
		}

		included, err := dependencyLabels(ctx, l, v, s, pctx, include.Path)
		if err != nil {
			return nil, err
		}

		maps.Copy(labels, included)
	}

	return labels, nil
}

// dependencyLabels returns the unexpanded dependency labels of the config at path.
func dependencyLabels(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	path string,
) (map[string]struct{}, error) {
	file, err := syntaxTree(ctx, l, v, s, pctx, path)
	if err != nil {
		return nil, err
	}

	return file.UnexpandedLabels(config.MetadataDependency, &config.Dependency{})
}

// unitTFImpl returns the OpenTofu/Terraform implementation the unit runs, Unknown with an engine or a failed probe.
func unitTFImpl(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *options.TerragruntOptions,
	cfg *config.TerragruntConfig,
) tfimpl.Type {
	if cfg.Engine != nil {
		return tfimpl.Unknown
	}

	probeOpts := opts.Clone()
	probeOpts.SetTFPathFromConfig(cfg.TerraformBinary)

	_, probe, err := configbridge.ProbeTF(ctx, l, v, probeOpts)
	if err != nil {
		l.Debugf(
			"Reading every module file of %s, the probe of %s failed: %v",
			opts.WorkingDir,
			tfimpl.BinaryOrDefault(v.Exec, probeOpts.TFPath),
			err,
		)

		return tfimpl.Unknown
	}

	return probe.Type
}

// declaredOutputsChecks reports each declared output the unit's module lacks, or its files that do not parse.
func declaredOutputsChecks(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	opts *options.TerragruntOptions,
	pctx *config.ParsingContext,
	cfg *config.TerragruntConfig,
	load moduleLoader,
) ([]contractDiagnostics, error) {
	if cfg.Outputs == nil || !opts.HCLValidateOutputs {
		return nil, nil
	}

	moduleFS, module, err := load(ctx, l, v, opts, cfg)
	if err != nil {
		return nil, err
	}

	moduleOutputs, err := tf.ModuleOutputs(moduleFS, module.files)
	if err != nil {
		var moduleDiags hcl.Diagnostics
		if !errors.As(err, &moduleDiags) {
			return nil, err
		}

		return moduleParseDiagnostics(moduleFS, module.files, moduleDiags)
	}

	missing := slices.DeleteFunc(cfg.Outputs.Names(), func(name string) bool {
		return slices.Contains(moduleOutputs, name)
	})
	if len(missing) == 0 {
		return nil, nil
	}

	files, err := declarationFiles(ctx, l, v, s, pctx, cfg, opts.TerragruntConfigPath)
	if err != nil {
		return nil, err
	}

	return missingOutputDiagnostics(files, module.dir, missing), nil
}

// declarationFiles returns the files whose output declarations the unit keeps, each before the files it overrides.
func declarationFiles(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	cfg *config.TerragruntConfig,
	configPath string,
) ([]*hclparse.File, error) {
	unit, err := syntaxTree(ctx, l, v, s, pctx, configPath)
	if err != nil {
		return nil, err
	}

	files, err := autoIncludeDeclarationFiles(ctx, l, v, s, pctx, configPath)
	if err != nil {
		return nil, err
	}

	if !slices.ContainsFunc(files, declaresOutputs) {
		files = []*hclparse.File{unit}
	}

	siblings, err := siblingDeclarationFiles(ctx, l, v, s, pctx, cfg.ProcessedIncludes)
	if err != nil {
		return nil, err
	}

	return withMergedIncludes(ctx, l, v, s, pctx, files, unit, cfg.ProcessedIncludes, siblings)
}

// siblingDeclarationFiles returns the autoinclude files that declare outputs beside each include, by the include path.
func siblingDeclarationFiles(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	includes config.IncludeConfigsMap,
) (map[string][]*hclparse.File, error) {
	paths, err := mergedIncludePaths(includes)
	if err != nil {
		return nil, err
	}

	siblings := make(map[string][]*hclparse.File, len(paths))

	for _, path := range paths {
		files, err := autoIncludeDeclarationFiles(ctx, l, v, s, pctx, path)
		if err != nil {
			return nil, err
		}

		if slices.ContainsFunc(files, declaresOutputs) {
			siblings[path] = files
		}
	}

	return siblings, nil
}

// autoIncludeDeclarationFiles returns the autoinclude file beside configPath, then its merged includes, or none.
func autoIncludeDeclarationFiles(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	configPath string,
) ([]*hclparse.File, error) {
	autoInclude, err := autoIncludeTree(ctx, l, v, s, pctx, configPath)
	if err != nil || autoInclude == nil {
		return nil, err
	}

	includes, err := autoIncludeIncludes(ctx, l, v, s, pctx, autoInclude)
	if err != nil {
		return nil, err
	}

	return withMergedIncludes(ctx, l, v, s, pctx, []*hclparse.File{autoInclude}, autoInclude, includes, nil)
}

// withMergedIncludes returns files, then each merged include of owner or its siblings entry, the last one first.
func withMergedIncludes(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	pctx *config.ParsingContext,
	files []*hclparse.File,
	owner *hclparse.File,
	includes config.IncludeConfigsMap,
	siblings map[string][]*hclparse.File,
) ([]*hclparse.File, error) {
	declared := slices.ContainsFunc(files, declaresOutputs)

	for _, name := range slices.Backward(includeNames(owner)) {
		include, ok := includes[name]
		if !ok {
			continue
		}

		strategy, err := include.GetMergeStrategy()
		if err != nil {
			return nil, err
		}

		if strategy == config.NoMerge || strategy == config.ShallowMerge && declared {
			continue
		}

		kept := siblings[include.Path]

		if len(kept) == 0 {
			included, err := syntaxTree(ctx, l, v, s, pctx, include.Path)
			if err != nil {
				return nil, err
			}

			kept = []*hclparse.File{included}
		}

		files = append(files, kept...)
		declared = declared || slices.ContainsFunc(kept, declaresOutputs)
	}

	return files, nil
}

// includeNames returns the name of each include block of file in source order, empty for a bare include.
func includeNames(file *hclparse.File) []string {
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return jsonIncludeNames(file)
	}

	var names []string

	for _, block := range body.Blocks {
		if block.Type == config.MetadataInclude {
			names = append(names, strings.Join(block.Labels, ""))
		}
	}

	return names
}

// jsonIncludeNames returns the include names of a JSON file in source order, one empty name for a bare include.
func jsonIncludeNames(file *hclparse.File) []string {
	content, _, diags := file.Body.PartialContent(includeBlockSchema)
	if diags.HasErrors() {
		return []string{""}
	}

	names := make([]string, 0, len(content.Blocks))
	for _, block := range content.Blocks {
		names = append(names, block.Labels[0])
	}

	return names
}

// declaresOutputs reports whether file has an outputs block.
func declaresOutputs(file *hclparse.File) bool {
	content, _, diags := file.Body.PartialContent(outputsBlockSchema)

	return !diags.HasErrors() && len(content.Blocks) > 0
}

// missingOutputDiagnostics reports each output the module at dir lacks, at its first declaration in files.
func missingOutputDiagnostics(files []*hclparse.File, dir string, missing []string) []contractDiagnostics {
	checks := make([]contractDiagnostics, len(files))
	ranges := make([]map[string]hcl.Range, len(files))

	for i, file := range files {
		checks[i].file = file
		ranges[i] = config.OutputDeclarationRanges(file)
	}

	for _, name := range missing {
		declaredIn := max(0, slices.IndexFunc(ranges, func(declared map[string]hcl.Range) bool {
			return !declared[name].Empty()
		}))

		checks[declaredIn].diags = append(checks[declaredIn].diags, &hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  summaryDeclaredOutputNotInModule,
			Detail: fmt.Sprintf(
				"The outputs block declares output %q, but the OpenTofu/Terraform module at %s has no output %q. "+
					"Remove the declaration or add the output to the module.",
				name,
				dir,
				name,
			),
			Subject: declarationSubject(files[declaredIn], ranges[declaredIn], name),
		})
	}

	return slices.DeleteFunc(checks, func(check contractDiagnostics) bool {
		return len(check.diags) == 0
	})
}

// moduleParseDiagnostics reports each of files in moduleFS that fails to parse, or moduleDiags when none does.
func moduleParseDiagnostics(
	moduleFS vfs.FS,
	files []string,
	moduleDiags hcl.Diagnostics,
) ([]contractDiagnostics, error) {
	checks := make([]contractDiagnostics, 0, len(files))
	errs := make([]error, 0, len(files))

	for _, path := range files {
		src, err := vfs.ReadFile(moduleFS, path)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		parse := hclparser.NewParser().ParseHCL
		if strings.HasSuffix(path, ".json") {
			parse = hclparser.NewParser().ParseJSON
		}

		parsed, diags := parse(src, path)
		if !diags.HasErrors() {
			diags = diagnosticsIn(moduleDiags, path)
		}

		if len(diags) == 0 {
			continue
		}

		checks = append(checks, contractDiagnostics{
			file:  &hclparse.File{File: parsed, ConfigPath: path},
			diags: diags,
		})
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	if len(checks) == 0 {
		return nil, moduleDiags
	}

	return checks, nil
}

// diagnosticsIn returns the diagnostics of diags whose subject is in the file at path.
func diagnosticsIn(diags hcl.Diagnostics, path string) hcl.Diagnostics {
	var in hcl.Diagnostics

	for _, diag := range diags {
		if diag.Subject != nil && diag.Subject.Filename == path {
			in = append(in, diag)
		}
	}

	return in
}

// viewModule returns an in-memory overlay of the module the unit runs, generate blocks written on top.
func viewModule(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *options.TerragruntOptions,
	cfg *config.TerragruntConfig,
) (vfs.FS, unitModule, error) {
	impl := unitTFImpl(ctx, l, v, opts, cfg)
	runCfg := cfg.ToRunConfig(l, v.FS)

	source, err := moduleSource(ctx, l, v, opts, runCfg, impl)
	if err != nil {
		return nil, unitModule{}, err
	}

	view := vfs.NewOverlayFS(v.FS, vfs.NewMemMapFS())

	if err := generateInView(ctx, l, v.WithFS(view), source.dir, runCfg); err != nil {
		return nil, unitModule{}, err
	}

	files, err := moduleFiles(view, source, impl)
	if err != nil {
		return nil, unitModule{}, err
	}

	return view, unitModule{dir: source.dir, files: files}, nil
}

// preparedModule returns the loader of a module that a run has already prepared at dir.
func preparedModule(dir string) moduleLoader {
	return func(
		ctx context.Context,
		l log.Logger,
		v *venv.Venv,
		opts *options.TerragruntOptions,
		cfg *config.TerragruntConfig,
	) (vfs.FS, unitModule, error) {
		source := moduleLocation{dir: dir, copied: keepEveryFile}

		files, err := moduleFiles(v.FS, source, unitTFImpl(ctx, l, v, opts, cfg))
		if err != nil {
			return nil, unitModule{}, err
		}

		return v.FS, unitModule{dir: dir, files: files}, nil
	}
}

// moduleFiles returns the files of the module at source in fsys that the run copies and impl reads.
func moduleFiles(fsys vfs.FS, source moduleLocation, impl tfimpl.Type) ([]string, error) {
	paths, err := util.ListTfFiles(fsys, source.dir)
	if err != nil {
		return nil, err
	}

	copied := slices.DeleteFunc(paths, func(path string) bool {
		return !source.copied(path, false)
	})

	return tf.ImplFiles(copied, impl), nil
}

// moduleSource returns where the module the unit runs is, and the filter of the files the run copies from there.
func moduleSource(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *options.TerragruntOptions,
	runCfg *runcfg.RunConfig,
	impl tfimpl.Type,
) (moduleLocation, error) {
	inPlace, err := runcfg.ShouldSkipCache(
		opts.Experiments.Evaluate(experiment.NoDotTerragruntCache),
		opts.Source,
		opts.TerragruntConfigPath,
		runCfg,
	)
	if err != nil {
		return moduleLocation{}, err
	}

	if inPlace {
		return moduleLocation{dir: opts.WorkingDir, copied: keepEveryFile}, nil
	}

	if opts.Source == "" && runCfg.Terraform.Source == "" {
		return unitDirectoryModule(l, v, opts, runCfg, impl)
	}

	sourceURL, err := runcfg.GetTerraformSourceURL(
		opts.Source,
		opts.SourceMap,
		opts.OriginalTerragruntConfigPath,
		runCfg,
	)
	if err != nil {
		return moduleLocation{}, err
	}

	moduleDir, err := downloadModule(ctx, l, v, opts, runCfg, sourceURL, impl)
	if err != nil {
		return moduleLocation{}, err
	}

	return moduleLocation{dir: moduleDir, copied: keepEveryFile}, nil
}

// unitDirectoryModule returns the module of a unit without a source: its own directory, less what the run leaves out.
func unitDirectoryModule(
	l log.Logger,
	v *venv.Venv,
	opts *options.TerragruntOptions,
	runCfg *runcfg.RunConfig,
	impl tfimpl.Type,
) (moduleLocation, error) {
	copyOpts := run.ModuleCopyOptions(configbridge.NewRunOptions(opts, impl), runCfg)

	copied, err := util.NewCopyFilter(l, v.FS, opts.WorkingDir, copyOpts...)
	if err != nil {
		return moduleLocation{}, err
	}

	return moduleLocation{dir: opts.WorkingDir, copied: copied}, nil
}

// downloadModule fetches sourceURL as impl and the unit's role do, hooks left out, and returns the module dir.
func downloadModule(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *options.TerragruntOptions,
	runCfg *runcfg.RunConfig,
	sourceURL string,
	impl tfimpl.Type,
) (string, error) {
	v = v.WithEnvCloned()
	getter := creds.NewGetter()

	provider := externalcmd.NewProvider(l, opts.AuthProviderCmd, configbridge.ShellRunOptsFromOpts(v.Exec, v.Env, opts))
	if err := getter.ObtainAndUpdateEnvIfNecessary(ctx, l, v, provider); err != nil {
		return "", err
	}

	downloadOpts := opts.Clone()
	downloadOpts.IAMRoleOptions = iam.MergeRoleOptions(runCfg.GetIAMRoleOptions(), opts.OriginalIAMRoleOptions)

	role := amazonsts.NewProvider(l, downloadOpts.IAMRoleOptions, v.Env)
	if err := getter.ObtainAndUpdateEnvIfNecessary(ctx, l, v, role); err != nil {
		return "", err
	}

	_, defaultDownloadDir := util.DefaultWorkingAndDownloadDirs(opts.TerragruntConfigPath)
	if downloadOpts.DownloadDir == defaultDownloadDir && runCfg.DownloadDir != "" {
		downloadOpts.DownloadDir = runCfg.DownloadDir
	}

	hookless := *runCfg
	hookless.Terraform.BeforeHooks = nil
	hookless.Terraform.AfterHooks = nil
	hookless.Terraform.ErrorHooks = nil

	downloaded, err := run.DownloadTerraformSource(
		ctx,
		l,
		v,
		sourceURL,
		configbridge.NewRunOptions(downloadOpts, impl),
		&hookless,
		report.NewReport(),
	)
	if err != nil {
		return "", err
	}

	return downloaded.CacheDir, nil
}

// keepEveryFile is the copy filter of a module the run reads as it is.
func keepEveryFile(string, bool) bool {
	return true
}

// generateInView writes the generate blocks and the remote_state backend file of runCfg into the module at moduleDir.
func generateInView(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	moduleDir string,
	runCfg *runcfg.RunConfig,
) error {
	errs := make([]error, 0, len(runCfg.GenerateConfigs)+1)

	for _, name := range slices.Sorted(maps.Keys(runCfg.GenerateConfigs)) {
		genCfg := runCfg.GenerateConfigs[name]

		errs = append(errs, codegen.WriteToFile(ctx, l, v, moduleDir, &genCfg))
	}

	if runCfg.RemoteState.Config != nil && runCfg.RemoteState.Generate != nil {
		errs = append(errs, runCfg.RemoteState.GenerateOpenTofuCode(ctx, l, v, moduleDir))
	}

	return errors.Join(errs...)
}

// declarationSubject returns the range of the declaration of name, or the start of a file whose declarations have none.
func declarationSubject(file *hclparse.File, ranges map[string]hcl.Range, name string) *hcl.Range {
	if rng, ok := ranges[name]; ok {
		return &rng
	}

	rng := file.Body.MissingItemRange()

	return &rng
}

// dependencyOutputReferenceDiagnostics reports each reference in file that the selected outputs checks reject.
func dependencyOutputReferenceDiagnostics(
	opts *options.TerragruntOptions,
	cfg *config.TerragruntConfig,
	contracts dependencyContracts,
	file *hclparse.File,
	replaced map[string]struct{},
) (hcl.Diagnostics, error) {
	references, err := config.DependencyOutputReferences(file, cfg.TerragruntDependencies, replaced)
	if err != nil {
		return nil, err
	}

	var diags hcl.Diagnostics

	unread := map[string]error{}

	for _, reference := range references {
		address := reference.Address()

		contract := contracts[address]
		if contract.err != nil {
			unread[address] = contract.err

			continue
		}

		if opts.HCLValidateOutputs && contract.declared != nil && !contract.declared.Declares(reference.Output) {
			diags = append(diags, undeclaredOutputDiagnostic(address, contract.declared, &reference))
		}

		if opts.HCLValidateOutputsMocked && contract.dep != nil && !contract.mocks(reference.Output) {
			diags = append(diags, unmockedOutputDiagnostic(address, &reference))
		}
	}

	errs := make([]error, 0, len(unread))

	for _, address := range slices.Sorted(maps.Keys(unread)) {
		errs = append(errs, unread[address])
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return diags, nil
}

// mockOutputDiagnostics reports each literal mock_outputs key in file that its dependency does not declare.
func mockOutputDiagnostics(
	cfg *config.TerragruntConfig,
	contracts dependencyContracts,
	file *hclparse.File,
	included includedFile,
) hcl.Diagnostics {
	var diags hcl.Diagnostics

	mocks := config.DependencyMockOutputs(file, included.replaced)

	for m := range mocks {
		mock := &mocks[m]
		owned := mock.Expanded && !included.deep && sourcesTracked(cfg.TerragruntDependencies, mock.Dependency)

		for i := range cfg.TerragruntDependencies {
			dep := &cfg.TerragruntDependencies[i]
			if dep.Name != mock.Dependency || owned && !expandedFrom(dep, mock.Block) {
				continue
			}

			if !keepsMockOutput(dep, mock.Output) {
				continue
			}

			diag := mockOutputDiagnostic(dep.Address(), contracts[dep.Address()].declared, mock)
			if diag == nil {
				continue
			}

			diags = append(diags, diag)

			break
		}
	}

	return diags
}

// sourcesTracked reports whether an instance of a dependency block named name records the block it expanded from.
func sourcesTracked(deps config.Dependencies, name string) bool {
	return slices.ContainsFunc(deps, func(dep config.Dependency) bool {
		return dep.Name == name && dep.Expansion != nil && dep.Expansion.Source != nil
	})
}

// expandedFrom reports whether dep is an instance of the expanded block that starts where block starts.
func expandedFrom(dep *config.Dependency, block hcl.Range) bool {
	if dep.Expansion == nil || dep.Expansion.Source == nil {
		return false
	}

	source := dep.Expansion.Source.Range

	return source.Filename == block.Filename && source.Start.Line == block.Start.Line &&
		source.Start.Column == block.Start.Column
}

// mockOutputDiagnostic returns the diagnostic of mock against what the dependency at address declares, nil for none.
func mockOutputDiagnostic(
	address string,
	declared *config.OutputsConfig,
	mock *config.DependencyMockOutput,
) *hcl.Diagnostic {
	if declared == nil || declared.Declares(mock.Output) {
		return nil
	}

	return &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  summaryUndeclaredMockOutput,
		Detail: fmt.Sprintf(
			"dependency %q declares its outputs, and mock_outputs sets %q, which is not one of them. "+
				"Declared outputs: %s. Remove the key or add output %q to the outputs block of the dependency.",
			address,
			mock.Output,
			cmp.Or(strings.Join(declared.Names(), ", "), "none"),
			mock.Output,
		),
		Subject: &mock.Range,
	}
}

type dependencyContract struct {
	declared *config.OutputsConfig
	dep      *config.Dependency
	stack    map[string]struct{}
	err      error
}

// mocks reports whether the dependency of the contract or the outputs block it reads sets a mock value for output.
func (contract dependencyContract) mocks(output string) bool {
	if keepsMockOutput(contract.dep, output) {
		return true
	}

	if _, ok := contract.stack[output]; ok {
		return true
	}

	declaredMocks := contract.declared.MockValues()

	return declaredMocks != nil && declaredMocks.Type().HasAttribute(output)
}

type dependencyContracts map[string]dependencyContract

// bind reports whether a reference can break a contract: one declares outputs or could not be read.
func (contracts dependencyContracts) bind() bool {
	for _, contract := range contracts {
		if contract.err != nil || contract.declared != nil {
			return true
		}
	}

	return false
}

// readDependencyContracts returns what the unit each dependency of cfg reads declares, by dependency address.
func readDependencyContracts(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	opts *options.TerragruntOptions,
	pctx *config.ParsingContext,
	cfg *config.TerragruntConfig,
) dependencyContracts {
	contracts := make(dependencyContracts, len(cfg.TerragruntDependencies))

	for i := range cfg.TerragruntDependencies {
		dep := &cfg.TerragruntDependencies[i]

		address := dep.Address()
		if _, read := contracts[address]; read {
			continue
		}

		declared, err := dep.DeclaredOutputs(ctx, l, v, s, pctx)
		contract := dependencyContract{declared: declared, dep: dep, err: err}

		if opts.HCLValidateOutputsMocked && declared == nil && err == nil {
			contract.stack, contract.err = dep.MockedStackComponents(ctx, l, v, s, pctx)
		}

		contracts[address] = contract
	}

	return contracts
}

// pointAtOutputsErrors turns the outputs contract errors in err into diagnostics and returns the ones it cannot place.
func (p ComponentParser) pointAtOutputsErrors(
	l log.Logger,
	v *venv.Venv,
	pctx *config.ParsingContext,
	err error,
) error {
	if err == nil {
		return nil
	}

	var rest []error

	for _, leaf := range joinedErrors(err) {
		unknownErr, ok := errors.AsType[config.UnknownMockValueError](leaf)
		if !ok {
			rest = append(rest, leaf)

			continue
		}

		if pointErr := p.pointAtUnknownMockValue(l, v, pctx, unknownErr); pointErr != nil {
			rest = append(rest, leaf, pointErr)
		}
	}

	return errors.Join(rest...)
}

// pointAtUnknownMockValue collects a diagnostic at the output block that declares the mock value unknownErr reports.
func (p ComponentParser) pointAtUnknownMockValue(
	l log.Logger,
	v *venv.Venv,
	pctx *config.ParsingContext,
	unknownErr config.UnknownMockValueError,
) error {
	file, err := pctx.NewParser(l, v).ParseFromFile(v.FS, unknownErr.ConfigPath)
	if err != nil {
		return err
	}

	ranges := config.OutputDeclarationRanges(file)

	diag := &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  summaryUnknownMockValue,
		Detail:   unknownErr.Error(),
		Subject:  declarationSubject(file, ranges, unknownErr.Output),
	}

	return p.Collector.keepDistinct(file.File, hcl.Diagnostics{diag})
}

// ErrOutputsExperimentRequired is returned when --outputs is set without the outputs-block experiment enabled.
var ErrOutputsExperimentRequired = errors.New(
	"the '--" + OutputsFlagName + "' flag requires the '" + experiment.OutputsBlock + "' experiment to be enabled" +
		" (set --experiment " + experiment.OutputsBlock + " or TG_EXPERIMENT=" + experiment.OutputsBlock + ")",
)

// ErrOutputsMockedExperimentRequired is returned when --outputs-mocked is set without the outputs-block experiment.
var ErrOutputsMockedExperimentRequired = errors.New(
	"the '--" + OutputsMockedFlagName + "' flag requires the '" + experiment.OutputsBlock + "' experiment to be enabled" +
		" (set --experiment " + experiment.OutputsBlock + " or TG_EXPERIMENT=" + experiment.OutputsBlock + ")",
)

// OutputsContractError reports that checking the outputs contracts of ConfigPath failed with Err.
type OutputsContractError struct {
	Err        error
	ConfigPath string
}

func (err OutputsContractError) Error() string {
	return fmt.Sprintf("checking the outputs contracts of %s: %v", err.ConfigPath, err.Err)
}

func (err OutputsContractError) Unwrap() error {
	return err.Err
}

// outputsExperimentErr returns the error of an outputs flag set without the outputs-block experiment, or nil.
func outputsExperimentErr(opts *options.TerragruntOptions) error {
	if opts.Experiments.Evaluate(experiment.OutputsBlock) {
		return nil
	}

	if opts.HCLValidateOutputs {
		return ErrOutputsExperimentRequired
	}

	if opts.HCLValidateOutputsMocked {
		return ErrOutputsMockedExperimentRequired
	}

	return nil
}

func undeclaredOutputDiagnostic(
	address string,
	declared *config.OutputsConfig,
	reference *config.DependencyOutputReference,
) *hcl.Diagnostic {
	return &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  summaryUndeclaredDependencyOutput,
		Detail: fmt.Sprintf(
			"dependency %q declares its outputs, and %q is not one of them. Declared outputs: %s. "+
				"Fix the reference or add output %q to the outputs block of the dependency.",
			address,
			reference.Output,
			cmp.Or(strings.Join(declared.Names(), ", "), "none"),
			reference.Output,
		),
		Subject: &reference.Range,
	}
}

func unmockedOutputDiagnostic(address string, reference *config.DependencyOutputReference) *hcl.Diagnostic {
	return &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  summaryUnmockedDependencyOutput,
		Detail: fmt.Sprintf(
			"dependency %q sets no mock value for output %q. Add %q to the mock_outputs of the dependency block, "+
				"or set mock_value on output %q in the outputs block of the unit that the dependency reads.",
			address,
			reference.Output,
			reference.Output,
			reference.Output,
		),
		Subject: &reference.Range,
	}
}

// keepsMockOutput reports whether the mock_outputs of dep keep output after the include merge.
func keepsMockOutput(dep *config.Dependency, output string) bool {
	if dep.MockOutputs == nil {
		return false
	}

	mocks, _ := dep.MockOutputs.Unmark()
	if mocks.IsNull() || !mocks.IsKnown() {
		return false
	}

	if mocks.Type().IsObjectType() {
		return mocks.Type().HasAttribute(output)
	}

	return mocks.Type().IsMapType() && mocks.HasIndex(cty.StringVal(output)).True()
}
