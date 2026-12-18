// Package hclparse parses terragrunt.stack.hcl in four phases: skeleton, locals, includes, unit/stack decode + autoinclude.
package hclparse

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/gruntwork-io/terragrunt/internal/hclhelper"
	"github.com/gruntwork-io/terragrunt/internal/topo"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/valuesblock"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

const (
	// StackDir is the directory name where generated stack components are placed.
	StackDir = ".terragrunt-stack"

	// HCL block type and attribute names.
	blockDependency  = "dependency"
	blockLocals      = "locals"
	blockAutoInclude = "autoinclude"
	blockUnit        = "unit"
	blockStack       = "stack"
	attrConfigPath   = "config_path"

	// HCL variable root names used in eval context.
	varLocal      = "local"
	varValues     = "values"
	varDependency = blockDependency
	varEach       = "each"
	varCount      = "count"
	varPath       = "path"

	// pathAttrInclude names `path.include`, the path of the included stack file.
	pathAttrInclude = "include"
)

const (
	// VarUnit is the eval-context variable root name under which top-level unit path
	// references are exposed (unit.<name>.path). Exported so pkg/config can inject the
	// same variable when decoding terragrunt.stack.hcl values.
	VarUnit = "unit"
	// VarStack is the eval-context variable root name under which top-level stack path
	// references are exposed (stack.<name>.path). Exported so pkg/config can inject the
	// same variable when decoding terragrunt.stack.hcl values.
	VarStack = "stack"
)

// ParseStackFileInput holds the input for ParseStackFile.
type ParseStackFileInput struct {
	// Values is passed as the `values` variable in the parse context.
	Values *cty.Value
	// Variables come from production parsing and are merged for parse.
	Variables map[string]cty.Value
	// Functions are copied from the production parser eval context.
	Functions map[string]function.Function
	// Filename is the basename (not full path) used for parse diagnostics.
	Filename string
	// StackDir is used to resolve include paths.
	StackDir string
	// OverrideFilename names OverrideSrc for diagnostics and expression slicing.
	OverrideFilename string
	// Src is the raw stack file bytes.
	Src []byte
	// OverrideSrc is the optional sibling terragrunt.autoinclude.stack.hcl. Its unit and stack blocks
	// replace same-name base blocks wholesale, including their paths and autoinclude blocks.
	OverrideSrc []byte
}

// ParseResult holds the output of ParseStackFile.
type ParseResult struct {
	AutoIncludes map[string]*AutoIncludeResolved
	Units        []*UnitBlockHCL
	Stacks       []*StackBlockHCL
}

// ParseStackFile runs the phase flow and returns partial results when decode partially succeeds.
func ParseStackFile(
	ctx context.Context,
	fsys vfs.FS,
	input *ParseStackFileInput,
) (*ParseResult, error) {
	validateParseStackFileInput(fsys, input)

	result := &ParseResult{AutoIncludes: map[string]*AutoIncludeResolved{}}

	// Phase 1 parses the skeleton and keeps unit/stack blocks in Remain.
	parsedStackFile, err := parseStackFileRoot(input.Src, input.Filename)
	if err != nil {
		return result, err
	}

	evalCtx := buildBaseEvalContext(input)

	// Phase 2 evaluates locals before includes are merged.
	if parsedStackFile.Locals != nil {
		if err := evaluateLocals(parsedStackFile.Locals.Remain, evalCtx); err != nil {
			return result, err
		}
	}

	// srcByFilename tracks source bytes by filename so the generator can slice expression bytes from the correct file even after include merging.
	srcByFilename := map[string][]byte{input.Filename: input.Src}

	// Phase 3 resolves include blocks and pairs each Remain body with its eval context.
	bodies, err := scopedBodies(
		fsys,
		parsedStackFile,
		input.StackDir,
		evalCtx,
		srcByFilename,
	)
	if err != nil {
		return result, err
	}

	var overrideRemain hcl.Body

	if input.OverrideSrc != nil {
		override, err := parseStackFileRoot(input.OverrideSrc, input.OverrideFilename)
		if err != nil {
			return result, err
		}

		srcByFilename[input.OverrideFilename] = input.OverrideSrc
		overrideRemain = override.Remain
	}

	// Publish unit.<name>.path / stack.<name>.path from a path-only pre-decode so the
	// phase-4 decode can evaluate values expressions that reference sibling component
	// paths, matching the production parse (injectStackComponentRefs in pkg/config).
	if err := publishComponentRefs(ctx, bodies, overrideRemain, evalCtx, input.StackDir); err != nil {
		return result, err
	}

	// Phase 4 decodes unit/stack blocks once per expansion element and resolves autoincludes.
	units, stacks, err := decodeScopedComponents(ctx, bodies)

	// Surface partial Units/Stacks before the error so LSP/IDE callers can inspect them.
	result.Units = units
	result.Stacks = stacks

	if err != nil {
		return result, FileDecodeError{Name: input.Filename, Err: err}
	}

	if err := validateUniqueNames(units, stacks); err != nil {
		return result, err
	}

	resolveUnits, resolveStacks := units, stacks

	if overrideRemain != nil {
		overrideUnits, overrideStacks, err := decodeComponents(ctx, overrideRemain, evalCtx)
		if err != nil {
			return result, FileDecodeError{Name: input.OverrideFilename, Err: err}
		}

		if err := validateUniqueNames(overrideUnits, overrideStacks); err != nil {
			return result, err
		}

		// The override is wholesale, so an overridden base block's autoinclude is never resolved.
		resolveUnits = util.MergeNamed(units, overrideUnits, func(u *UnitBlockHCL) string { return u.Name })
		resolveStacks = util.MergeNamed(stacks, overrideStacks, func(s *StackBlockHCL) string { return s.Name })
	}

	autoIncludes, err := resolveAutoIncludes(ctx, resolveUnits, resolveStacks, srcByFilename)
	if err != nil {
		return result, err
	}

	result.AutoIncludes = autoIncludes

	return result, nil
}

// IncludeEvalContext returns a child of evalCtx in which `path.include` is includePath, or evalCtx without `path`.
func IncludeEvalContext(evalCtx *hcl.EvalContext, includePath string) *hcl.EvalContext {
	path, found := evalCtx.Variables[varPath]
	if !found || !path.Type().IsObjectType() || !path.IsKnown() || path.IsNull() {
		return evalCtx
	}

	attrs := make(map[string]cty.Value, path.LengthInt()+1)
	maps.Copy(attrs, path.AsValueMap())
	attrs[pathAttrInclude] = cty.StringVal(filepath.Clean(includePath))

	child := evalCtx.NewChild()
	child.Variables = map[string]cty.Value{varPath: cty.ObjectVal(attrs)}

	return child
}

// validateParseStackFileInput panics on malformed parser input.
func validateParseStackFileInput(fsys vfs.FS, input *ParseStackFileInput) {
	if fsys == nil {
		filename := ""
		if input != nil {
			filename = input.Filename
		}

		panic(fmt.Sprintf("hclparse.ParseStackFile: fsys is nil (filename=%q)", filename))
	}

	if input == nil {
		panic("hclparse.ParseStackFile: input is nil")
	}

	if input.StackDir == "" {
		panic(
			fmt.Sprintf(
				"hclparse.ParseStackFile: input.StackDir is empty (filename=%q)",
				input.Filename,
			),
		)
	}
}

// parseStackFileRoot parses only locals/include blocks and leaves units/stacks in Remain.
func parseStackFileRoot(src []byte, filename string) (*StackFileHCL, error) {
	file, diags := hclsyntax.ParseConfig(src, filename, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return nil, FileParseError{FilePath: filename, Err: diags}
	}

	hclhelper.DeferConditionalBranches(file)

	stackFile := &StackFileHCL{}
	if decodeDiags := gohcl.DecodeBody(file.Body, nil, stackFile); decodeDiags.HasErrors() {
		return nil, FileDecodeError{Name: filename, Err: decodeDiags}
	}

	return stackFile, nil
}

// buildBaseEvalContext builds the eval context for phases two to four.
func buildBaseEvalContext(input *ParseStackFileInput) *hcl.EvalContext {
	evalCtx := &hcl.EvalContext{
		Functions: make(map[string]function.Function, len(input.Functions)),
		Variables: make(map[string]cty.Value, len(input.Variables)),
	}

	maps.Copy(evalCtx.Functions, input.Functions)
	maps.Copy(evalCtx.Variables, input.Variables)

	// Strip namespaces the phased parser populates itself so unevaluated refs fail loudly instead of leaking caller values.
	maps.DeleteFunc(evalCtx.Variables, func(name string, _ cty.Value) bool {
		return name == varLocal || name == VarUnit || name == VarStack || name == varValues
	})

	if input.Values != nil {
		evalCtx.Variables[varValues] = *input.Values
	}

	return evalCtx
}

// decodeComponents decodes every unit and stack block in body once per expansion element. The
// instances that decoded are returned even when others did not.
func decodeComponents(
	ctx context.Context,
	body hcl.Body,
	evalCtx *hcl.EvalContext,
) ([]*UnitBlockHCL, []*StackBlockHCL, error) {
	content, _, diags := body.PartialContent(componentBlocksSchema())
	if diags.HasErrors() {
		return nil, nil, diags
	}

	units, unitErr := expandComponentBlocks[UnitBlockHCL](
		ctx,
		content.Blocks.OfType(blockUnit),
		evalCtx,
	)
	stacks, stackErr := expandComponentBlocks[StackBlockHCL](
		ctx,
		content.Blocks.OfType(blockStack),
		evalCtx,
	)

	return units, stacks, errors.Join(unitErr, stackErr)
}

// validateUniqueNames reports duplicate unit and stack addresses. The elements of one expanded
// block share its label but not its address.
func validateUniqueNames(units []*UnitBlockHCL, stacks []*StackBlockHCL) error {
	var errs []error

	seenUnits := make(map[string]struct{}, len(units))

	for _, u := range units {
		if _, exists := seenUnits[u.Address()]; exists {
			errs = append(errs, DuplicateUnitNameError{Name: u.Name})
			continue
		}

		seenUnits[u.Address()] = struct{}{}
	}

	seenStacks := make(map[string]struct{}, len(stacks))

	for _, s := range stacks {
		if _, exists := seenStacks[s.Address()]; exists {
			errs = append(errs, DuplicateStackNameError{Name: s.Name})
			continue
		}

		seenStacks[s.Address()] = struct{}{}
	}

	return errors.Join(errs...)
}

// publishComponentRefs publishes unit.<name>.path and stack.<name>.path into evalCtx
// from a path-only decode of body (the discovery shapes), leaving source, values, and
// autoinclude content unevaluated. Running it before the phase-4 decode lets values
// expressions reference sibling component paths, matching the production parse
// (injectStackComponentRefs in pkg/config). Blocks of the optional override body replace
// same-name base blocks, so an overridden component's ref reflects the override's path.
//
// A failed path-only decode publishes nothing and reports no error: the phase-4 decode
// evaluates a superset of the same attributes against the same context, so it surfaces
// the identical diagnostics along with partial results.
//
// Returns [ComponentRefCollisionError] when a label names both an unexpanded and an expanded
// block, which the phase-4 decode accepts.
func publishComponentRefs(
	ctx context.Context,
	bodies []scopedBody,
	override hcl.Body,
	evalCtx *hcl.EvalContext,
	stackDir string,
) error {
	headers, decoded := scopedPathOnlyHeaders(ctx, bodies)
	if !decoded {
		return nil
	}

	// Publish the base refs first so an override path referencing a base component resolves.
	if err := setComponentRefVars(evalCtx, headers, stackDir); err != nil {
		return err
	}

	if override == nil {
		return nil
	}

	overrideHeaders, decoded := pathOnlyHeaders(ctx, override, evalCtx)
	if !decoded {
		return nil
	}

	headers.Units = util.MergeNamed(headers.Units, overrideHeaders.Units, unitPathName)
	headers.Stacks = util.MergeNamed(headers.Stacks, overrideHeaders.Stacks, stackPathName)

	return setComponentRefVars(evalCtx, headers, stackDir)
}

// pathOnlyHeaders decodes the path-only shape of every unit and stack block in body, and reports
// whether the whole decode succeeded.
func pathOnlyHeaders(
	ctx context.Context,
	body hcl.Body,
	evalCtx *hcl.EvalContext,
) (*discoveryDecode, bool) {
	content, _, diags := body.PartialContent(componentBlocksSchema())
	if diags.HasErrors() {
		return nil, false
	}

	headers, err := decodeComponentPaths(ctx, content.Blocks, evalCtx)

	return headers, err == nil
}

// evaluateLocals evaluates the attributes of a locals block in dependency order and publishes them to evalCtx under
// local. Each attribute evaluates once, after every sibling it references.
//
// A bare reference to local waits for every other sibling. A local that indexes local with a computed key, as in
// local[local.key], waits for the siblings it names statically, then evaluates once no other local can, and again
// each time more locals evaluate, until it succeeds.
//
// Returns [LocalEvalError] for the first local, by name, whose expression fails to evaluate. Returns
// [LocalsCycleError] naming every local left unevaluated when the rest wait on one another in a cycle.
func evaluateLocals(body hcl.Body, evalCtx *hcl.EvalContext) error {
	// In production the caller parses with hclsyntax.ParseConfig, so the body is always *hclsyntax.Body; surface the impossible-state assertion as an error rather than silently swallowing locals.
	syntaxBody, ok := body.(*hclsyntax.Body)
	if !ok {
		return UnexpectedBodyTypeError{FilePath: "locals"}
	}

	attrs := syntaxBody.Attributes
	evaluated := make(map[string]cty.Value, len(attrs))
	evalCtx.Variables[varLocal] = localObject(evaluated)

	computedIndexes, diags := computedLocalIndexes(syntaxBody)
	if diags.HasErrors() {
		return diags
	}

	graph := topo.New[string](len(attrs))
	computedIndex := map[string]struct{}{}

	for name, attr := range attrs {
		deps, indexesComputed := localDependencies(name, attr, attrs, computedIndexes)
		graph.Add(name, deps...)

		if indexesComputed {
			computedIndex[name] = struct{}{}
		}
	}

	failures := map[string]hcl.Diagnostics{}

	var held []string

	for ready := graph.Roots(); len(ready) > 0; {
		slices.Sort(ready)

		var next []string

		for _, name := range ready {
			if _, ok := computedIndex[name]; ok {
				held = append(held, name)
				continue
			}

			val, diags := attrs[name].Expr.Value(evalCtx)
			if diags.HasErrors() {
				failures[name] = diags
				continue
			}

			evaluated[name] = val
			next = append(next, graph.Done(name)...)
		}

		evalCtx.Variables[varLocal] = localObject(evaluated)

		if len(next) == 0 && len(held) > 0 {
			var heldFailures map[string]hcl.Diagnostics

			next, held, heldFailures = evaluateHeldLocals(held, attrs, evaluated, evalCtx, graph)
			if len(next) == 0 {
				maps.Copy(failures, heldFailures)
			}
		}

		ready = next
	}

	if len(failures) > 0 {
		name := slices.Min(slices.Collect(maps.Keys(failures)))

		return LocalEvalError{Name: name, Err: failures[name]}
	}

	if len(evaluated) < len(attrs) {
		var remaining []string

		for name := range attrs {
			if _, ok := evaluated[name]; !ok {
				remaining = append(remaining, name)
			}
		}

		slices.Sort(remaining)

		return LocalsCycleError{Names: remaining}
	}

	return nil
}

// evaluateHeldLocals evaluates held in passes until a pass evaluates none of them, publishing each local to evalCtx as
// it evaluates.
//
// Returns the locals that the evaluated ones release in graph, the held locals that still fail to evaluate, and
// their diagnostics from the last pass.
func evaluateHeldLocals(
	held []string,
	attrs map[string]*hclsyntax.Attribute,
	evaluated map[string]cty.Value,
	evalCtx *hcl.EvalContext,
	graph *topo.Graph[string],
) (next, stillHeld []string, failures map[string]hcl.Diagnostics) {
	slices.Sort(held)

	for progress := true; progress; {
		progress = false
		stillHeld = held[:0]
		failures = map[string]hcl.Diagnostics{}

		for _, name := range held {
			val, diags := attrs[name].Expr.Value(evalCtx)
			if diags.HasErrors() {
				stillHeld = append(stillHeld, name)
				failures[name] = diags

				continue
			}

			evaluated[name] = val
			evalCtx.Variables[varLocal] = localObject(evaluated)

			next = append(next, graph.Done(name)...)
			progress = true
		}

		held = stillHeld
	}

	return next, stillHeld, failures
}

// localDependencies returns, sorted, the siblings in attrs that the attribute called name references, and whether it
// indexes local with a computed key, which it does when a bare local it references appears in computedIndexes. A
// reference to a local absent from attrs is not a dependency, so evaluation reports it.
func localDependencies(
	name string,
	attr *hclsyntax.Attribute,
	attrs map[string]*hclsyntax.Attribute,
	computedIndexes map[hcl.Range]struct{},
) ([]string, bool) {
	var (
		deps            []string
		indexesComputed bool
	)

	for _, t := range attr.Expr.Variables() {
		if t.RootName() != varLocal {
			continue
		}

		if dep, ok := localTraversalName(t); ok {
			if _, sibling := attrs[dep]; sibling {
				deps = append(deps, dep)
			}

			continue
		}

		if _, ok := computedIndexes[t.SourceRange()]; !ok {
			return allSiblings(name, attrs), false
		}

		indexesComputed = true
	}

	slices.Sort(deps)

	return slices.Compact(deps), indexesComputed
}

// computedLocalIndexes returns the source ranges of every bare local in body that is indexed with a computed key, as
// in local[local.key].
func computedLocalIndexes(body *hclsyntax.Body) (map[hcl.Range]struct{}, hcl.Diagnostics) {
	ranges := map[hcl.Range]struct{}{}

	diags := hclsyntax.VisitAll(body, func(n hclsyntax.Node) hcl.Diagnostics {
		index, ok := n.(*hclsyntax.IndexExpr)
		if !ok {
			return nil
		}

		collection, ok := index.Collection.(*hclsyntax.ScopeTraversalExpr)
		if ok && len(collection.Traversal) == 1 && collection.Traversal.RootName() == varLocal {
			ranges[collection.Traversal.SourceRange()] = struct{}{}
		}

		return nil
	})

	return ranges, diags
}

// allSiblings returns, sorted, every name in attrs other than name.
func allSiblings(name string, attrs map[string]*hclsyntax.Attribute) []string {
	siblings := make([]string, 0, len(attrs))

	for sibling := range attrs {
		if sibling != name {
			siblings = append(siblings, sibling)
		}
	}

	slices.Sort(siblings)

	return siblings
}

// localTraversalName returns the name of the local that t reads, when its first step names one statically, as in
// local.name or local["name"].
func localTraversalName(t hcl.Traversal) (string, bool) {
	parts := t.SimpleSplit()
	if len(parts.Rel) == 0 {
		return "", false
	}

	switch step := parts.Rel[0].(type) {
	case hcl.TraverseAttr:
		return step.Name, true
	case hcl.TraverseIndex:
		if step.Key.Type() == cty.String {
			return step.Key.AsString(), true
		}
	}

	return "", false
}

// diagAt builds a single-diagnostic slice anchored at rng so callers using errors.As(err, &hcl.Diagnostics{}) get the offending expression's source position.
func diagAt(rng hcl.Range, summary string) hcl.Diagnostics {
	return hcl.Diagnostics{{
		Severity: hcl.DiagError,
		Summary:  summary,
		Subject:  rng.Ptr(),
	}}
}

// localObject builds the parsed local namespace value.
func localObject(evaluated map[string]cty.Value) cty.Value {
	if len(evaluated) == 0 {
		return cty.EmptyObjectVal
	}

	return cty.ObjectVal(evaluated)
}

// resolvedInclude is the result of parsing one include block: the included file's Remain body, its raw source bytes, and the absolute path used in HCL diagnostics.
type resolvedInclude struct {
	Remain hcl.Body
	Path   string
	Src    []byte
}

// scopedBody is a Remain body with the eval context that its blocks decode in.
type scopedBody struct {
	body    hcl.Body
	evalCtx *hcl.EvalContext
}

// scopedBodies returns the Remain body of the stack file and of each included file, each with its eval context.
func scopedBodies(
	fsys vfs.FS,
	parsedFile *StackFileHCL,
	stackDir string,
	evalCtx *hcl.EvalContext,
	srcByFilename map[string][]byte,
) ([]scopedBody, error) {
	bodies := make([]scopedBody, 0, 1+len(parsedFile.Includes))
	bodies = append(bodies, scopedBody{body: parsedFile.Remain, evalCtx: evalCtx})

	for _, inc := range parsedFile.Includes {
		resolved, err := mergeOneInclude(fsys, inc, stackDir, evalCtx)
		if err != nil {
			return nil, err
		}

		srcByFilename[resolved.Path] = resolved.Src

		bodies = append(bodies, scopedBody{
			body:    resolved.Remain,
			evalCtx: IncludeEvalContext(evalCtx, resolved.Path),
		})
	}

	return bodies, nil
}

// decodeScopedComponents decodes the unit and stack blocks of each body in the eval context of that body.
func decodeScopedComponents(ctx context.Context, bodies []scopedBody) ([]*UnitBlockHCL, []*StackBlockHCL, error) {
	var (
		units  []*UnitBlockHCL
		stacks []*StackBlockHCL
	)

	errs := make([]error, 0, len(bodies))

	for _, scoped := range bodies {
		bodyUnits, bodyStacks, err := decodeComponents(ctx, scoped.body, scoped.evalCtx)

		units = append(units, bodyUnits...)
		stacks = append(stacks, bodyStacks...)
		errs = append(errs, err)
	}

	return units, stacks, errors.Join(errs...)
}

// scopedPathOnlyHeaders decodes the path-only shape of the components of bodies, and reports whether it succeeded.
func scopedPathOnlyHeaders(ctx context.Context, bodies []scopedBody) (*discoveryDecode, bool) {
	headers, err := decodeScopedPaths(ctx, bodies)

	return headers, err == nil
}

// decodeScopedPaths decodes the path-only shape of the components of each body in the eval context of that body.
func decodeScopedPaths(ctx context.Context, bodies []scopedBody) (*discoveryDecode, error) {
	decoded := &discoveryDecode{}

	for _, scoped := range bodies {
		content, _, diags := scoped.body.PartialContent(componentBlocksSchema())
		if diags.HasErrors() {
			return nil, diags
		}

		paths, err := decodeComponentPaths(ctx, content.Blocks, scoped.evalCtx)
		if err != nil {
			return nil, err
		}

		decoded.Units = append(decoded.Units, paths.Units...)
		decoded.Stacks = append(decoded.Stacks, paths.Stacks...)
	}

	return decoded, nil
}

// mergeOneInclude reads and parses one included file.
func mergeOneInclude(
	fsys vfs.FS,
	inc *StackIncludeHCL,
	stackDir string,
	evalCtx *hcl.EvalContext,
) (resolvedInclude, error) {
	pathVal, diags := inc.Path.Value(evalCtx)
	if diags.HasErrors() {
		return resolvedInclude{}, IncludeValidationError{
			IncludeName: inc.Name,
			Reason:      "could not evaluate include path: " + diags.Error(),
			Err:         diags,
		}
	}

	pathRange := inc.Path.Range()

	switch {
	case pathVal.IsNull():
		return resolvedInclude{}, IncludeValidationError{
			IncludeName: inc.Name,
			Reason:      "include path must not be null",
			Err:         diagAt(pathRange, "include path must not be null"),
		}
	case !pathVal.IsKnown():
		return resolvedInclude{}, IncludeValidationError{
			IncludeName: inc.Name,
			Reason:      "include path is unknown",
			Err:         diagAt(pathRange, "include path is unknown"),
		}
	case pathVal.Type() != cty.String:
		reason := "include path must be a string, got " + pathVal.Type().FriendlyName()

		return resolvedInclude{}, IncludeValidationError{
			IncludeName: inc.Name,
			Reason:      reason,
			Err:         diagAt(pathRange, reason),
		}
	}

	includePath := pathVal.AsString()
	if includePath == "" {
		reason := "include path must evaluate to a non-empty string"

		return resolvedInclude{}, IncludeValidationError{
			IncludeName: inc.Name,
			Reason:      reason,
			Err:         diagAt(pathRange, reason),
		}
	}

	if !filepath.IsAbs(includePath) {
		includePath = filepath.Join(stackDir, includePath)
	}

	data, err := vfs.ReadFile(fsys, includePath)
	if err != nil {
		return resolvedInclude{}, FileReadError{FilePath: includePath, Err: err}
	}

	included, err := parseStackFileRoot(data, includePath)
	if err != nil {
		return resolvedInclude{}, err
	}

	if included.Locals != nil {
		return resolvedInclude{}, IncludeValidationError{
			IncludeName: inc.Name,
			Reason:      "must not define locals",
		}
	}

	if len(included.Includes) > 0 {
		return resolvedInclude{}, IncludeValidationError{
			IncludeName: inc.Name,
			Reason:      "must not define nested includes",
		}
	}

	decls, diags := valuesblock.Decode(included.Remain)
	if decls != nil {
		return resolvedInclude{}, IncludeValidationError{
			IncludeName: inc.Name,
			Reason:      "must not define a values block",
		}
	}

	if diags.HasErrors() {
		return resolvedInclude{}, FileDecodeError{Name: includePath, Err: diags}
	}

	return resolvedInclude{Remain: included.Remain, Src: data, Path: includePath}, nil
}

// autoIncludeSourceBytes returns the source bytes of the file an AutoIncludeHCL originated from.
func autoIncludeSourceBytes(srcByFilename map[string][]byte, autoInclude *AutoIncludeHCL) []byte {
	if autoInclude == nil || autoInclude.Remain == nil {
		return nil
	}

	syntaxBody, ok := autoInclude.Remain.(*hclsyntax.Body)
	if !ok {
		return nil
	}

	return srcByFilename[syntaxBody.Range().Filename]
}

// AutoIncludeKey returns the map key for the autoinclude of the component at address (see
// [UnitBlockHCL.Address]), namespaced by component kind to prevent collisions between same-name
// units and stacks.
func AutoIncludeKey(kind AutoIncludeKind, address string) string {
	return string(kind) + ":" + address
}

// resolveAutoIncludes resolves autoinclude blocks for all units and stacks, keyed by
// [AutoIncludeKey]. Each autoinclude resolves in the eval context its component instance decoded
// in, so it sees the same each.* or count.index as the rest of the block.
func resolveAutoIncludes(
	ctx context.Context,
	units []*UnitBlockHCL,
	stacks []*StackBlockHCL,
	srcByFilename map[string][]byte,
) (map[string]*AutoIncludeResolved, error) {
	autoIncludes := make(map[string]*AutoIncludeResolved)

	for _, unit := range units {
		if unit.AutoInclude == nil {
			continue
		}

		resolved, err := resolveAutoInclude(
			ctx,
			unit.AutoInclude,
			unit.evalCtx,
			KindUnit,
			unit.Name,
			autoIncludeSourceBytes(srcByFilename, unit.AutoInclude),
		)
		if err != nil {
			return nil, err
		}

		if resolved != nil {
			autoIncludes[AutoIncludeKey(KindUnit, unit.Address())] = resolved
		}
	}

	for _, stack := range stacks {
		if stack.AutoInclude == nil {
			continue
		}

		resolved, err := resolveAutoInclude(
			ctx,
			stack.AutoInclude,
			stack.evalCtx,
			KindStack,
			stack.Name,
			autoIncludeSourceBytes(srcByFilename, stack.AutoInclude),
		)
		if err != nil {
			return nil, err
		}

		if resolved != nil {
			autoIncludes[AutoIncludeKey(KindStack, stack.Address())] = resolved
		}
	}

	return autoIncludes, nil
}

// resolveAutoInclude resolves a single autoinclude block, attaches the eval context, tags it with the component kind so the generator picks the right filename, and records the originating file's bytes for include-aware expression slicing.
func resolveAutoInclude(
	ctx context.Context,
	autoInclude *AutoIncludeHCL,
	evalCtx *hcl.EvalContext,
	kind AutoIncludeKind,
	name string,
	sourceBytes []byte,
) (*AutoIncludeResolved, error) {
	resolved, diags := autoInclude.ResolveForKind(ctx, evalCtx, kind, name)
	if diags.HasErrors() {
		if typed := autoIncludeTypedErr(diags); typed != nil {
			return nil, typed
		}

		return nil, diags
	}

	if resolved != nil {
		resolved.EvalCtx = evalCtx
		resolved.Kind = kind
		resolved.SourceBytes = sourceBytes
	}

	return resolved, nil
}

// autoIncludeTypedErr extracts the first known typed autoinclude error carried in a diagnostic's Extra field, or nil when none is present.
func autoIncludeTypedErr(diags hcl.Diagnostics) error {
	for _, diag := range diags {
		switch typed := diag.Extra.(type) {
		case StackAutoIncludeDependencyValuesError:
			return typed
		case AutoIncludeLocalsBlockError:
			return typed
		case AutoIncludeNestedError:
			return typed
		}
	}

	return nil
}
