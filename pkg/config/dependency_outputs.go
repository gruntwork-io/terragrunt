package config

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/gruntwork-io/terragrunt/internal/cache"
	inthclparse "github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

type declaredDependency struct {
	dep     *Dependency
	outputs *declaredOutputs
	stack   *declaredStack

	// outputsParseFailed is set when the unit config exists but fails to parse, so whether it
	// declares outputs is unknown rather than known to declare none.
	outputsParseFailed bool
}

// declaredStack is a dependency on a stack, as written, with what the walk of its units found and its walk errors.
type declaredStack struct {
	dep        *Dependency
	mocked     map[string]struct{}
	unitErr    error
	mockErr    error
	undeclared []stackOutputAddress
	declares   bool
}

// stackOutputAddress is where a component sits in the outputs of a stack, one step for each level.
type stackOutputAddress []stackOutputStep

// stackOutputStep is the name of a component and, for an element of an expanded component, its key.
type stackOutputStep struct {
	name     string
	key      string
	expanded bool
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
	declared, err := dep.DeclaredOutputs(ctx, l, v, s, pctx)
	if err != nil {
		return declaredDependency{}, err
	}

	if declared == nil {
		return dep.withDeclaredStackMocks(ctx, l, v, s, pctx)
	}

	return dep.withDeclared(pctx, declared), nil
}

// withDeclared returns dep with the mock values and mock strategy that declared gives the command of pctx.
func (dep *Dependency) withDeclared(pctx *ParsingContext, declared *OutputsConfig) declaredDependency {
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
			fallback[key] = value
		}

		if !allowed || merge == NoMerge {
			continue
		}

		if merges[merge] == nil {
			merges[merge] = map[string]cty.Value{}
		}

		merges[merge][key] = value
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
	unitAddress stackOutputAddress,
) (declaredDependency, error) {
	unitDep := *dependencyConfig
	unitDep.ConfigPath = cty.StringVal(unitConfigPath)
	unitDep.MockOutputs = nil

	declared, parseFailed, err := unitDep.declaredOutputs(ctx, l, v, s, pctx)
	if err != nil {
		return declaredDependency{}, err
	}

	if declared == nil {
		return declaredDependency{dep: dependencyConfig, outputsParseFailed: parseFailed}, nil
	}

	mock, ok, err := unitAddress.mock(dependencyConfig)
	if err != nil {
		return declaredDependency{}, err
	}

	if ok {
		unitDep.MockOutputs = &mock
	}

	read := unitDep.withDeclared(pctx, declared)
	read.outputsParseFailed = parseFailed

	return read, nil
}

// declaresNoOutputs reports whether the unit d reads is known to declare no output: its config
// parsed and has no outputs block, or an outputs block declaring no output. A config that failed
// to parse declares an unknown set of outputs, so it reports false.
func (d declaredDependency) declaresNoOutputs() bool {
	if d.outputsParseFailed {
		return false
	}

	return d.outputs == nil || d.outputs.config == nil || len(d.outputs.config.Outputs) == 0
}

// stackUnitMock returns the mock value of the stack unit at address, false when the command reads none.
func (d declaredDependency) stackUnitMock(
	pctx *ParsingContext,
	dependencyConfig *Dependency,
	address stackOutputAddress,
) (cty.Value, bool, error) {
	if d.outputs == nil {
		return address.mock(dependencyConfig)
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

	stack := &declaredStack{dep: dep, mocked: map[string]struct{}{}}
	mocks := stack.mocks(ctx, l, v, s, pctx, 0, stackFile, nil)

	if stack.unitErr != nil {
		return declaredDependency{}, stack.unitErr
	}

	if !stack.declares {
		if stack.mockErr != nil {
			l.Debugf("Dependency %q reads mock_outputs as written: %v", dep.Name, stack.mockErr)
		}

		return declaredDependency{dep: dep}, nil
	}

	if stack.mockErr != nil {
		return declaredDependency{}, stack.mockErr
	}

	effective := *dep
	effective.MockOutputs = nil

	if len(mocks) > 0 {
		effective.MockOutputs = new(cty.ObjectVal(mocks))
	}

	return declaredDependency{dep: &effective, stack: stack}, nil
}

// mocks returns the mock value of each unit of the stack in stackFile by its address in the outputs of the stack.
func (d *declaredStack) mocks(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
	depth int,
	stackFile string,
	address stackOutputAddress,
) map[string]cty.Value {
	if depth > inthclparse.DefaultMaxStackRecursionDepth {
		d.fail(inthclparse.StackRecursionDepthExceededError{
			MaxDepth: inthclparse.DefaultMaxStackRecursionDepth,
			StackDir: filepath.Dir(stackFile),
		})

		return nil
	}

	stackConfig, err := ReadStackConfigFile(ctx, l, v, s, pctx, stackFile)
	if err != nil {
		d.fail(DependencyBlockError{Name: d.dep.Name, ConfigPath: pctx.TerragruntConfigPath, Err: err})

		return nil
	}

	stackDir := filepath.Dir(stackFile)
	outputs := newStackOutputs(stackDir)

	for _, unit := range stackConfig.Units {
		unitConfigPath := filepath.Join(unit.GeneratedPath(stackDir), DefaultTerragruntConfigPath)
		if !unit.IsEnabled() || !vfs.Exists(v.FS, unitConfigPath) {
			continue
		}

		key, expanded := unit.InstanceKey()
		unitAddress := address.child(unit.Name, key, expanded)

		read, err := stackUnitRead(ctx, l, v, s, pctx, d.dep, unitConfigPath, unitAddress)
		if err != nil {
			d.unitErr = cmp.Or(d.unitErr, err)

			continue
		}

		if read.outputs == nil {
			d.undeclared = append(d.undeclared, unitAddress)
		}

		d.declares = d.declares || read.outputs != nil

		if read.outputs != nil && read.outputs.config.MockValues() != nil {
			d.mocked[unitAddress[0].name] = struct{}{}
		}

		mock, ok, err := d.unitMock(pctx, read, unitAddress)
		if err != nil {
			d.fail(err)

			continue
		}

		if ok {
			d.fail(outputs.record(unit.Name, key, expanded, mock))
		}
	}

	for _, stack := range stackConfig.Stacks {
		nestedFile := filepath.Join(stack.GeneratedPath(stackDir), DefaultStackFile)
		if !stack.IsEnabled() || !vfs.Exists(v.FS, nestedFile) {
			continue
		}

		key, expanded := stack.InstanceKey()

		nested := d.mocks(ctx, l, v, s, pctx, depth+1, nestedFile, address.child(stack.Name, key, expanded))
		if len(nested) > 0 {
			d.fail(outputs.record(stack.Name, key, expanded, cty.ObjectVal(nested)))
		}
	}

	result, err := outputs.result()
	d.fail(err)

	return result
}

// fail keeps err when the mock build of d has no error yet.
func (d *declaredStack) fail(err error) {
	d.mockErr = cmp.Or(d.mockErr, err)
}

// withUnitMocks returns stackOutputs with the mock value in mocks of each unit without an outputs block that it lacks.
func (d *declaredStack) withUnitMocks(stackOutputs, mocks *cty.Value) *cty.Value {
	for _, address := range d.undeclared {
		mock, ok := valueAt(mocks, address.keyed())
		if !ok {
			continue
		}

		if _, ok := valueAt(stackOutputs, address.keyed()); ok {
			continue
		}

		stackOutputs = withValueAt(stackOutputs, address.keyed(), &mock)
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
	declared, _, err := dep.declaredOutputs(ctx, l, v, s, pctx)

	return declared, err
}

// declaredOutputs is DeclaredOutputs, also reporting whether the unit config exists but fails to
// parse, in which case a nil outputs block means the declared outputs are unknown, not none.
func (dep *Dependency) declaredOutputs(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
) (*OutputsConfig, bool, error) {
	target, err := dep.readTarget(ctx, l, v, s, pctx)
	if err != nil {
		return nil, false, DependencyBlockError{Name: dep.Name, ConfigPath: pctx.TerragruntConfigPath, Err: err}
	}

	return target.outputs.Clone(), target.parseFailed, nil
}

// MockedStackComponents returns the components of the stack dep reads with a unit that sets a mock_value, nil for none.
func (dep *Dependency) MockedStackComponents(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
) (map[string]struct{}, error) {
	declared, err := dep.withDeclaredStackMocks(ctx, l, v, s, pctx)
	if err != nil || declared.stack == nil {
		return nil, err
	}

	return declared.stack.mocked, nil
}

type dependencyTarget struct {
	outputs    *OutputsConfig
	configPath string

	// parseFailed is set when the unit config exists but fails to parse, so outputs is unknown.
	parseFailed bool
}

// readTarget returns the unit config dep reads and its outputs block, the zero value when dep
// reads no unit config, and a parseFailed target when the unit config fails to parse.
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
		// decodeDependencies leaves no cache entry when the unit config fails to parse, so a
		// miss here means the declared outputs are unknown, not that there are none.
		return dependencyTarget{parseFailed: true}, nil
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

// checkDeclaredOutputs reports each declared output that stateOutputs lacks and no mock value fills.
func checkDeclaredOutputs(
	pctx *ParsingContext,
	declared *declaredOutputs,
	targetConfig string,
	stateOutputs map[string]cty.Value,
) error {
	if declared == nil || isRenderJSONCommand(pctx) || isRenderCommand(pctx) {
		return nil
	}

	filled := declared.filledOutputs()
	errs := make([]error, 0, len(declared.config.Outputs))

	for _, output := range declared.config.Outputs {
		_, inState := stateOutputs[output.Name]
		_, isFilled := filled[output.Name]

		if inState || isFilled {
			continue
		}

		errs = append(errs, DeclaredOutputMissingError{TargetConfig: targetConfig, Output: output.Name})
	}

	return errors.Join(errs...)
}

// mergedWithState returns state with the mock values of d that fill it for the command.
func (d *declaredOutputs) mergedWithState(state cty.Value) (*cty.Value, error) {
	merged := state

	for _, merge := range d.merges {
		filled, err := mergedKeepingMarks(merge.strategy, merged, merge.mocks)
		if err != nil {
			return nil, err
		}

		merged = filled
	}

	return &merged, nil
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

// child returns the address of the component name in the stack at a, with key for an element of an expanded component.
func (a stackOutputAddress) child(name, key string, expanded bool) stackOutputAddress {
	return append(slices.Clone(a), stackOutputStep{name: name, key: key, expanded: expanded})
}

// keyed returns the address as the names of its components, each element followed by its key.
func (a stackOutputAddress) keyed() []string {
	keyed := make([]string, 0, len(a))

	for _, step := range a {
		keyed = append(keyed, step.name)

		if step.expanded {
			keyed = append(keyed, step.key)
		}
	}

	return keyed
}

// plain returns the address as the names of its components, without the keys of elements.
func (a stackOutputAddress) plain() []string {
	plain := make([]string, 0, len(a))

	for _, step := range a {
		plain = append(plain, step.name)
	}

	return plain
}

// mock returns the mock_outputs entry of dep for the component, at the address with the most element keys first.
func (a stackOutputAddress) mock(dep *Dependency) (cty.Value, bool, error) {
	if dep.MockOutputs != nil {
		if mock, ok := elementMock(*dep.MockOutputs, a); ok {
			return mock, true, nil
		}
	}

	return stackMockOutput(dep, a.plain())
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
	address stackOutputAddress,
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

// elementMock returns the object or map in mocks at steps, with the key of each element where mocks has one.
func elementMock(mocks cty.Value, steps stackOutputAddress) (cty.Value, bool) {
	search := elementSearch{failed: map[string]struct{}{}}

	return search.find(mocks, steps, nil)
}

// elementSearch is one lookup of an element mock, with each state that found nothing.
type elementSearch struct {
	failed map[string]struct{}
}

// find returns the object or map at steps in mocks, the entry of the mock_outputs at path.
func (e elementSearch) find(mocks cty.Value, steps stackOutputAddress, path []string) (cty.Value, bool) {
	if len(steps) == 0 {
		return mocks, mocks.Type().IsObjectType() || mocks.Type().IsMapType()
	}

	quoted := make([]string, 0, len(path)+1)
	quoted = append(quoted, strconv.Itoa(len(steps)))

	for _, key := range path {
		quoted = append(quoted, strconv.Quote(key))
	}

	state := strings.Join(quoted, "\x00")
	if _, failed := e.failed[state]; failed {
		return cty.NilVal, false
	}

	if mock, found := e.findAt(mocks, steps, path); found {
		return mock, true
	}

	e.failed[state] = struct{}{}

	return cty.NilVal, false
}

// findAt returns the object or map at steps in mocks, with the key of the first step first, then without it.
func (e elementSearch) findAt(mocks cty.Value, steps stackOutputAddress, path []string) (cty.Value, bool) {
	step := steps[0]

	entry, ok := valueAt(&mocks, []string{step.name})
	if !ok {
		return cty.NilVal, false
	}

	if step.expanded {
		if element, found := valueAt(&entry, []string{step.key}); found {
			if mock, found := e.find(element, steps[1:], slices.Concat(path, []string{step.name, step.key})); found {
				return mock, true
			}
		}
	}

	return e.find(entry, steps[1:], slices.Concat(path, []string{step.name}))
}
