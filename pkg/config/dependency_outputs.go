package config

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"

	"github.com/zclconf/go-cty/cty"

	"github.com/gruntwork-io/terragrunt/internal/cache"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	inthclparse "github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

type declaredDependency struct {
	dep     *Dependency
	outputs *declaredOutputs
	stack   *declaredStack
}

// declaredStack is a dependency on a stack, as written, with the units of the stack and what they declare.
type declaredStack struct {
	dep        *Dependency
	units      []declaredUnit
	undeclared [][]string
}

// declaredUnit is a unit of a stack that declares outputs, at its address in the outputs of the stack.
type declaredUnit struct {
	outputs *OutputsConfig
	address []string
}

// declaredOutputs is the outputs block a dependency reads, with the mock values that fill state for one command.
type declaredOutputs struct {
	config *OutputsConfig
	merges []stateMerge
}

type stateMerge struct {
	mocks    cty.Value
	strategy MergeStrategyType
}

// withDeclaredOutputs returns dep with the mock values and mock strategy that its unit declares filled in.
func (dep *Dependency) withDeclaredOutputs(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
) (declaredDependency, error) {
	if !pctx.Experiments.Evaluate(experiment.OutputsBlock) {
		return declaredDependency{dep: dep}, nil
	}

	declared, err := dep.DeclaredOutputs(ctx, l, v, s, pctx)
	if err != nil {
		return declaredDependency{}, err
	}

	if declared == nil {
		return dep.withDeclaredStackMocks(ctx, l, v, s, pctx)
	}

	return dep.withDeclared(l, pctx, declared), nil
}

// withDeclared returns dep with the mock values and mock strategy that declared gives the command of pctx.
func (dep *Dependency) withDeclared(l log.Logger, pctx *ParsingContext, declared *OutputsConfig) declaredDependency {
	if declared == nil {
		return declaredDependency{dep: dep}
	}

	effective := *dep
	effective.MockOutputs = mergeDeclaredMockValues(declaredMockValues(pctx, dep, declared), dep.MockOutputs)

	dependentCommands := dep.MockOutputsAllowedTerraformCommands != nil
	dependentMerge := dep.MockOutputsMergeStrategyWithState != nil || dep.MockOutputsMergeWithState != nil

	if strategy := declared.MockStrategy; strategy != nil {
		if !dependentCommands && strategy.AllowedCommands != nil {
			effective.MockOutputsAllowedTerraformCommands = strategy.AllowedCommands
		}

		if !dependentMerge && strategy.MergeWithState != nil {
			effective.MockOutputsMergeStrategyWithState = strategy.MergeWithState
		}
	}

	read := &declaredOutputs{config: declared}

	values, keyed := mockValueMap(effective.MockOutputs)
	if !keyed || len(values) == 0 {
		read.merges = effective.stateMerges(pctx)

		return declaredDependency{dep: &effective, outputs: read}
	}

	fallback := make(map[string]cty.Value, len(values))
	merges := map[MergeStrategyType]map[string]cty.Value{}
	render := isRenderJSONCommand(pctx) || isRenderCommand(pctx)

	for key, value := range values {
		conformed, err := declared.conformedMock(key, value)
		if err != nil {
			l.Debugf(
				"Dependency %q reads mock_outputs key %q as it is, it does not match its declared type: %v",
				dep.Name,
				key,
				err,
			)

			conformed = value
		}

		commands := effective.MockOutputsAllowedTerraformCommands
		merge := effective.getMockOutputsMergeStrategy()
		own := declared.outputStrategy(key)

		if !dependentCommands && own.AllowedCommands != nil {
			commands = own.AllowedCommands
		}

		if !dependentMerge && own.MergeWithState != nil {
			merge = *own.MergeWithState
		}

		allowed := mockCommandAllowed(pctx, commands)
		if allowed || render {
			fallback[key] = conformed
		}

		if !allowed || merge == NoMerge {
			continue
		}

		if merges[merge] == nil {
			merges[merge] = map[string]cty.Value{}
		}

		merges[merge][key] = conformed
	}

	if pctx.SkipOutput && len(fallback) > 0 {
		for key := range values {
			if _, ok := fallback[key]; !ok {
				fallback[key] = cty.DynamicVal
			}
		}
	}

	for _, strategy := range slices.Sorted(maps.Keys(merges)) {
		read.merges = append(read.merges, stateMerge{strategy: strategy, mocks: cty.ObjectVal(merges[strategy])})
	}

	effective.MockOutputsAllowedTerraformCommands = nil
	effective.MockOutputs = keptMockValues(effective.MockOutputs, values, fallback)

	return declaredDependency{dep: &effective, outputs: read}
}

// stackUnitRead returns how dependencyConfig reads the stack unit at unitConfigPath, as it is without an outputs block.
func stackUnitRead(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	dependencyConfig *Dependency,
	unitConfigPath string,
	unitAddress []string,
) (declaredDependency, error) {
	if !pctx.Experiments.Evaluate(experiment.OutputsBlock) {
		return declaredDependency{dep: dependencyConfig}, nil
	}

	unitDep := *dependencyConfig
	unitDep.ConfigPath = cty.StringVal(unitConfigPath)
	unitDep.MockOutputs = nil

	declared, err := unitDep.DeclaredOutputs(ctx, l, v, s, pctx)
	if err != nil {
		return declaredDependency{}, err
	}

	if declared == nil {
		return declaredDependency{dep: dependencyConfig}, nil
	}

	mock, ok, err := stackMockOutput(dependencyConfig, unitAddress)
	if err != nil {
		return declaredDependency{}, err
	}

	if ok {
		unitDep.MockOutputs = &mock
	}

	return unitDep.withDeclared(l, pctx, declared), nil
}

// stackUnitMock returns the mock value of the stack unit at address, false when the command reads none.
func (d declaredDependency) stackUnitMock(
	pctx *ParsingContext,
	dependencyConfig *Dependency,
	address []string,
) (cty.Value, bool, error) {
	if d.outputs == nil {
		return stackMockOutput(dependencyConfig, address)
	}

	if d.dep.MockOutputs == nil || !d.dep.shouldReturnMockOutputs(pctx) {
		return cty.NilVal, false, nil
	}

	return *d.dep.MockOutputs, true, nil
}

// withDeclaredStackMocks returns dep with the mock values that the units of its stack give the command of pctx.
func (dep *Dependency) withDeclaredStackMocks(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
) (declaredDependency, error) {
	stackFile, ok := dep.stackTarget(v.FS, pctx)
	if !ok {
		return declaredDependency{dep: dep}, nil
	}

	stackConfig, err := ReadStackConfigFile(ctx, l, v, s, pctx, stackFile)
	if err != nil {
		return declaredDependency{}, DependencyBlockError{Name: dep.Name, ConfigPath: pctx.TerragruntConfigPath, Err: err}
	}

	stack := &declaredStack{dep: dep}

	mocks, err := stack.mocks(ctx, l, v, s, pctx, 0, filepath.Dir(stackFile), stackConfig, nil)
	if err != nil {
		return declaredDependency{}, err
	}

	if len(stack.units) == 0 {
		return declaredDependency{dep: dep}, nil
	}

	effective := *dep
	effective.MockOutputs = nil

	if len(mocks) > 0 {
		effective.MockOutputs = new(cty.ObjectVal(mocks))
	}

	return declaredDependency{dep: &effective, stack: stack}, nil
}

// mocks returns the mock value of each unit of stackConfig by its address in the outputs of the stack.
func (d *declaredStack) mocks(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	depth int,
	stackDir string,
	stackConfig *StackConfig,
	address []string,
) (map[string]cty.Value, error) {
	if depth > inthclparse.DefaultMaxStackRecursionDepth {
		return nil, inthclparse.StackRecursionDepthExceededError{
			MaxDepth: inthclparse.DefaultMaxStackRecursionDepth,
			StackDir: stackDir,
		}
	}

	outputs := newStackOutputs(stackDir)

	for _, unit := range stackConfig.Units {
		unitConfigPath := filepath.Join(unit.GeneratedPath(stackDir), DefaultTerragruntConfigPath)
		if !unit.IsEnabled() || !vfs.Exists(v.FS, unitConfigPath) {
			continue
		}

		key, expanded := unit.InstanceKey()
		unitAddress := instanceAddress(address, unit.Name, key, expanded)

		read, err := stackUnitRead(ctx, l, v, s, pctx, d.dep, unitConfigPath, unitAddress)
		if err != nil {
			return nil, err
		}

		if read.outputs == nil {
			d.undeclared = append(d.undeclared, unitAddress)
		}

		if read.outputs != nil {
			d.units = append(d.units, declaredUnit{outputs: read.outputs.config, address: unitAddress})
		}

		mock, ok, err := d.unitMock(pctx, read, unitAddress)
		if err != nil {
			return nil, err
		}

		if !ok {
			continue
		}

		if err := outputs.record(unit.Name, key, expanded, mock); err != nil {
			return nil, err
		}
	}

	for _, stack := range stackConfig.Stacks {
		nestedDir := stack.GeneratedPath(stackDir)
		nestedFile := filepath.Join(nestedDir, DefaultStackFile)

		if !stack.IsEnabled() || !vfs.Exists(v.FS, nestedFile) {
			continue
		}

		nestedConfig, err := ReadStackConfigFile(ctx, l, v, s, pctx, nestedFile)
		if err != nil {
			return nil, DependencyBlockError{Name: d.dep.Name, ConfigPath: pctx.TerragruntConfigPath, Err: err}
		}

		key, expanded := stack.InstanceKey()

		nested, err := d.mocks(
			ctx,
			l,
			v,
			s,
			pctx,
			depth+1,
			nestedDir,
			nestedConfig,
			instanceAddress(address, stack.Name, key, expanded),
		)
		if err != nil {
			return nil, err
		}

		if len(nested) == 0 {
			continue
		}

		if err := outputs.record(stack.Name, key, expanded, cty.ObjectVal(nested)); err != nil {
			return nil, err
		}
	}

	return outputs.result()
}

// conformed returns stackOutputs with the outputs of each unit of d converted to the types the unit declares.
func (d *declaredStack) conformed(stackOutputs cty.Value) *cty.Value {
	result := &stackOutputs

	for _, unit := range d.units {
		value, ok := valueAt(result, unit.address)
		if !ok {
			continue
		}

		conformed := unit.outputs.conformedOutputs(value)
		result = withValueAt(result, unit.address, &conformed)
	}

	return result
}

// withUnitMocks returns stackOutputs with the mock value in mocks of each unit without an outputs block that it lacks.
func (d *declaredStack) withUnitMocks(stackOutputs, mocks *cty.Value) *cty.Value {
	for _, address := range d.undeclared {
		mock, ok := valueAt(mocks, address)
		if !ok {
			continue
		}

		if _, ok := valueAt(stackOutputs, address); ok {
			continue
		}

		stackOutputs = withValueAt(stackOutputs, address, &mock)
	}

	return stackOutputs
}

// stackTarget returns the stack file dep reads, false when dep is disabled or reads no stack.
func (dep *Dependency) stackTarget(fsys vfs.FS, pctx *ParsingContext) (string, bool) {
	configPath, ok := dep.configPathString()
	if !ok || dep.isDisabled() {
		return "", false
	}

	targetConfig := getCleanedTargetConfigPath(fsys, configPath, pctx.TerragruntConfigPath)

	stackFile, ok := resolveStackFilePath(configPath, targetConfig)
	if !ok || !vfs.Exists(fsys, stackFile) {
		return "", false
	}

	return stackFile, true
}

// DeclaredOutputs returns the outputs block of the unit dep reads, nil when there is none, or [DependencyBlockError].
func (dep *Dependency) DeclaredOutputs(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
) (*OutputsConfig, error) {
	target, err := dep.readTarget(ctx, l, v, s, pctx)
	if err != nil {
		return nil, DependencyBlockError{Name: dep.Name, ConfigPath: pctx.TerragruntConfigPath, Err: err}
	}

	return target.outputs.Clone(), nil
}

type dependencyTarget struct {
	outputs    *OutputsConfig
	configPath string
}

// readTarget returns the unit config dep reads and its outputs block, or the zero value when no unit config parses.
func (dep *Dependency) readTarget(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
) (dependencyTarget, error) {
	configPath, ok := dep.unitTarget(v.FS, pctx)
	if !ok {
		return dependencyTarget{}, nil
	}

	single := TerragruntDependency{Dependencies: Dependencies{*dep}}
	if _, err := decodeDependencies(ctx, l, v, s, pctx, single); err != nil {
		return dependencyTarget{}, err
	}

	depCache := cache.ContextCache[*dependencyOutputCache](ctx, DependencyOutputCacheContextKey)

	parsed, found := depCache.Get(ctx, filepath.Join(pctx.WorkingDir, configPath))
	if !found {
		return dependencyTarget{}, nil
	}

	target := dependencyTarget{configPath: configPath, outputs: parsed.Outputs}
	if parsed.Outputs == nil {
		return target, nil
	}

	for _, output := range parsed.Outputs.Outputs {
		if output.MockValue != nil && !output.MockValue.IsWhollyKnown() {
			return dependencyTarget{}, UnknownMockValueError{ConfigPath: configPath, Output: output.Name}
		}
	}

	return target, nil
}

// unitTarget returns the config of the unit dep reads, false when dep is disabled or reads a stack or a missing unit.
func (dep *Dependency) unitTarget(fsys vfs.FS, pctx *ParsingContext) (string, bool) {
	if dep.isDisabled() {
		return "", false
	}

	configPath, ok := dep.configPathString()
	if !ok {
		return "", false
	}

	targetConfig := getCleanedTargetConfigPath(fsys, configPath, pctx.TerragruntConfigPath)
	if !vfs.Exists(fsys, targetConfig) {
		return "", false
	}

	if stackFile, ok := resolveStackFilePath(configPath, targetConfig); ok && vfs.Exists(fsys, stackFile) {
		return "", false
	}

	return targetConfig, true
}

// UnitsWithoutOutputs returns the configs of the units that the dependencies of cfg read and that declare no outputs.
func UnitsWithoutOutputs(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	cfg *TerragruntConfig,
) ([]string, error) {
	if !pctx.Experiments.Evaluate(experiment.OutputsBlock) {
		return nil, nil
	}

	targets := make([]string, 0, len(cfg.TerragruntDependencies))
	errs := make([]error, 0, len(cfg.TerragruntDependencies))

	for i := range cfg.TerragruntDependencies {
		target, err := cfg.TerragruntDependencies[i].readTarget(ctx, l, v, s, pctx)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if target.configPath != "" && target.outputs == nil {
			targets = append(targets, target.configPath)
		}
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	slices.Sort(targets)

	return slices.Compact(targets), nil
}

// checkDeclaredOutputs checks state outputs against declared types, nulls absent nullable ones and reports the rest.
func checkDeclaredOutputs(
	pctx *ParsingContext,
	declared *declaredOutputs,
	targetConfig string,
	stateOutputs map[string]cty.Value,
) error {
	if declared == nil {
		return nil
	}

	filled := declared.filledOutputs()
	errs := make([]error, 0, len(declared.config.Outputs))

	for _, output := range declared.config.Outputs {
		value, inState := stateOutputs[output.Name]
		_, isFilled := filled[output.Name]

		switch {
		case inState:
			if err := output.checkState(targetConfig, value); err != nil {
				errs = append(errs, err)
			}
		case isFilled:
		case output.Nullable != nil && *output.Nullable:
			stateOutputs[output.Name] = cty.NullVal(cty.DynamicPseudoType)
		default:
			errs = append(errs, DeclaredOutputMissingError{TargetConfig: targetConfig, Output: output.Name})
		}
	}

	if isRenderJSONCommand(pctx) || isRenderCommand(pctx) {
		return nil
	}

	return errors.Join(errs...)
}

// mergedWithState returns state with the mock values of d that fill it for the command, converted to declared types.
func (d *declaredOutputs) mergedWithState(state cty.Value) (*cty.Value, error) {
	merged := state

	for _, merge := range d.merges {
		filled, err := mergedKeepingMarks(merge.strategy, merged, merge.mocks)
		if err != nil {
			return nil, err
		}

		merged = filled
	}

	return new(d.config.conformedOutputs(merged)), nil
}

// conformedOutputs returns outputs with each output c declares converted to its type where it converts.
func (c *OutputsConfig) conformedOutputs(outputs cty.Value) cty.Value {
	values, ok := mockValueMap(&outputs)
	if !ok {
		return outputs
	}

	for _, output := range c.Outputs {
		value, ok := values[output.Name]
		if !ok {
			continue
		}

		if conformed, err := output.Conform(value); err == nil {
			values[output.Name] = conformed
		}
	}

	return cty.ObjectVal(values)
}

// filledOutputs returns the names of the outputs whose mock values stand in for outputs the state lacks.
func (d *declaredOutputs) filledOutputs() map[string]struct{} {
	filled := map[string]struct{}{}

	for i := range d.merges {
		values, ok := mockValueMap(&d.merges[i].mocks)
		if !ok {
			continue
		}

		for name := range values {
			filled[name] = struct{}{}
		}
	}

	return filled
}

// stateMerges returns the merge of the mock values of dep with state, none when the command merges nothing.
func (dep *Dependency) stateMerges(pctx *ParsingContext) []stateMerge {
	if dep.MockOutputs == nil || !dep.shouldMergeMockOutputsWithState(pctx) {
		return nil
	}

	return []stateMerge{{strategy: dep.getMockOutputsMergeStrategy(), mocks: *dep.MockOutputs}}
}

// outputStrategy returns the mock_strategy of the output named name, or an empty one when it sets none.
func (c *OutputsConfig) outputStrategy(name string) OutputsMockStrategy {
	declaration := c.Declaration(name)
	if declaration == nil || declaration.MockStrategy == nil {
		return OutputsMockStrategy{}
	}

	return *declaration.MockStrategy
}

// mockCommandAllowed reports whether commands lets the command of pctx read mock values.
func mockCommandAllowed(pctx *ParsingContext, commands *[]string) bool {
	return commands == nil || len(*commands) == 0 || slices.Contains(*commands, pctx.OriginalTofuCommand)
}

// keptMockValues returns mocks when kept holds each of its values as they are, the kept ones otherwise, nil for none.
func keptMockValues(mocks *cty.Value, values, kept map[string]cty.Value) *cty.Value {
	if len(kept) == 0 {
		return nil
	}

	if maps.EqualFunc(values, kept, cty.Value.RawEquals) {
		return mocks
	}

	return new(cty.ObjectVal(kept))
}

// conformedMock returns the mock value of the output named name converted to the type c declares for it.
func (c *OutputsConfig) conformedMock(name string, value cty.Value) (cty.Value, error) {
	declaration := c.Declaration(name)
	if declaration == nil {
		return value, nil
	}

	return declaration.Conform(value)
}

// checkState returns [DeclaredOutputTypeError] when value in the state of targetConfig does not convert to d's type.
func (d *OutputDeclaration) checkState(targetConfig string, value cty.Value) error {
	if _, err := d.Conform(value); err != nil {
		return DeclaredOutputTypeError{
			TargetConfig: targetConfig,
			Output:       d.Name,
			Type:         typeString(d.Type),
			Err:          err,
		}
	}

	return nil
}

// declaredMockValues returns the mock values declared sets, with unknown for the rest when skipped outputs read mocks.
func declaredMockValues(pctx *ParsingContext, dep *Dependency, declared *OutputsConfig) *cty.Value {
	mocks := declared.MockValues()
	if !pctx.SkipOutput || (mocks == nil && dep.MockOutputs == nil) {
		return mocks
	}

	return declared.mockValuesOrUnknown()
}

// mergeDeclaredMockValues returns the mock values a dependent reads, each key of overrides winning over declared.
func mergeDeclaredMockValues(declared, overrides *cty.Value) *cty.Value {
	if overrides == nil {
		return declared
	}

	if declared == nil {
		return overrides
	}

	overrideValues, ok := mockValueMap(overrides)
	if !ok {
		return overrides
	}

	merged := make(map[string]cty.Value, declared.LengthInt()+len(overrideValues))
	maps.Copy(merged, declared.AsValueMap())
	maps.Copy(merged, overrideValues)

	object := cty.ObjectVal(merged)

	return &object
}

// mockValueMap returns the entries of a known object or map by key, each with the marks of mocks, or false otherwise.
func mockValueMap(mocks *cty.Value) (map[string]cty.Value, bool) {
	if mocks == nil || mocks.IsNull() || !mocks.IsKnown() {
		return nil, false
	}

	if mocksType := mocks.Type(); !mocksType.IsObjectType() && !mocksType.IsMapType() {
		return nil, false
	}

	unmarked, marks := mocks.Unmark()
	values := unmarked.AsValueMap()

	if len(marks) == 0 {
		return values, true
	}

	for key, value := range values {
		values[key] = value.WithMarks(marks)
	}

	return values, true
}

// instanceAddress returns address with name, and key for an element of an expanded component.
func instanceAddress(address []string, name, key string, expanded bool) []string {
	if !expanded {
		return slices.Concat(address, []string{name})
	}

	return slices.Concat(address, []string{name, key})
}

// valueAt returns the entry of value at address, false when there is none.
func valueAt(value *cty.Value, address []string) (cty.Value, bool) {
	if value == nil {
		return cty.NilVal, false
	}

	entry := *value

	for _, segment := range address {
		entries, ok := mockValueMap(&entry)
		if !ok {
			return cty.NilVal, false
		}

		entry, ok = entries[segment]
		if !ok {
			return cty.NilVal, false
		}
	}

	return entry, true
}

// mergedKeepingMarks merges mocks into state as strategy says, keeping the marks of state and of the mocks it adds.
func mergedKeepingMarks(strategy MergeStrategyType, state, mocks cty.Value) (cty.Value, error) {
	unmarked, marks := state.UnmarkDeepWithPaths()

	filled, err := mergeMockOutputsWithState(strategy, unmarked, mocks)
	if err != nil {
		return cty.NilVal, err
	}

	return withDeclaredMockMarks(strategy, markedAt(*filled, marks), mocks, state), nil
}

// withValueAt returns mocks with the entry at address set to mock, or removed for a nil mock, nil when none remains.
func withValueAt(mocks *cty.Value, address []string, mock *cty.Value) *cty.Value {
	if len(address) == 0 {
		return mock
	}

	entries, _ := mockValueMap(mocks)
	if entries == nil {
		entries = map[string]cty.Value{}
	}

	var current *cty.Value
	if entry, ok := entries[address[0]]; ok {
		current = &entry
	}

	next := withValueAt(current, address[1:], mock)

	delete(entries, address[0])

	if next != nil {
		entries[address[0]] = *next
	}

	if len(entries) == 0 {
		return nil
	}

	return new(cty.ObjectVal(entries))
}

// unitMock returns the mock value of the stack unit at address, unknown for none when outputs are skipped.
func (d *declaredStack) unitMock(
	pctx *ParsingContext,
	read declaredDependency,
	address []string,
) (cty.Value, bool, error) {
	if read.outputs != nil || d.dep.shouldReturnMockOutputs(pctx) {
		mock, ok, err := read.stackUnitMock(pctx, d.dep, address)
		if err != nil || ok {
			return mock, ok, err
		}
	}

	if !pctx.SkipOutput {
		return cty.NilVal, false, nil
	}

	return cty.DynamicVal, true, nil
}

// markedAt returns value with each of marks at its path, with a map key of the path read as an attribute of an object.
func markedAt(value cty.Value, marks []cty.PathValueMarks) cty.Value {
	placed := make([]cty.PathValueMarks, 0, len(marks))

	for _, mark := range marks {
		placed = append(placed, cty.PathValueMarks{Path: pathIn(value, mark.Path), Marks: mark.Marks})
	}

	return value.MarkWithPaths(placed)
}

// pathIn returns path with each map key step turned into an attribute step where value holds an object.
func pathIn(value cty.Value, path cty.Path) cty.Path {
	result := slices.Clone(path)

	for i, step := range result {
		index, ok := step.(cty.IndexStep)
		if ok && value.Type().IsObjectType() && index.Key.Type().Equals(cty.String) {
			result[i] = cty.GetAttrStep{Name: index.Key.AsString()}
		}

		next, err := result[i].Apply(value)
		if err != nil {
			return result
		}

		value = next
	}

	return result
}
