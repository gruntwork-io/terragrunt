package config

import (
	"context"
	"fmt"
	"hash/maphash"
	"io"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/gruntwork-io/terragrunt/internal/cache"
	"github.com/gruntwork-io/terragrunt/internal/iam"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// readTerragruntConfigResult is a read_terragrunt_config result shared by every config that reads the same target
// with the same [ReadTerragruntConfigKey], as long as none of the files the parse read has changed since.
type readTerragruntConfigResult struct {
	value cty.Value
	// files holds every file the parse read, including the target and the files its includes and nested reads
	// read, with what a stat of each said right after the parse.
	files map[string]fileStamp
}

// fileStamp is the stamp of a file the parse read, or of its absence when exists is false.
type fileStamp struct {
	entryStamp
	exists bool
}

// stampFile stats path, and digests the file when its stamp is racy as of readAt, a time taken before the file was
// read. A file that is missing or unreadable gets the zero stamp.
func stampFile(fsys vfs.FS, path string, readAt time.Time) fileStamp {
	info, err := fsys.Stat(path)
	if err != nil {
		return fileStamp{}
	}

	stamp := statStamp(info)
	if !stamp.racyAt(readAt) {
		return fileStamp{entryStamp: stamp, exists: true}
	}

	digest, err := digestFile(fsys, path)
	if err != nil {
		return fileStamp{}
	}

	stamp.racy = true
	stamp.digest = digest
	stamp.digested = true

	return fileStamp{entryStamp: stamp, exists: true}
}

// matches reports whether the file at path still has stamp, reading the file back when stamp is racy.
func (stamp *fileStamp) matches(fsys vfs.FS, path string) bool {
	info, err := fsys.Stat(path)
	if err != nil {
		return !stamp.exists
	}

	if !stamp.exists || !stamp.sameMetadata(new(statStamp(info))) {
		return false
	}

	return !stamp.racy || stamp.matchesContents(fsys, path)
}

// current reports whether every file the parse read still matches the stamp it had right after the parse.
func (r *readTerragruntConfigResult) current(fsys vfs.FS) bool {
	for path, stamp := range r.files {
		if !stamp.matches(fsys, path) {
			return false
		}
	}

	return true
}

// settled returns r without the digests of the stamps that are no longer racy as of checkedAt, a time taken before
// [readTerragruntConfigResult.current] confirmed r. It returns nil when no digest is dropped.
func (r *readTerragruntConfigResult) settled(checkedAt time.Time) *readTerragruntConfigResult {
	var files map[string]fileStamp

	for path, stamp := range r.files {
		if !stamp.racy || stamp.racyAt(checkedAt) {
			continue
		}

		if files == nil {
			files = maps.Clone(r.files)
		}

		stamp.racy = false
		stamp.digest = 0
		stamp.digested = false
		files[path] = stamp
	}

	if files == nil {
		return nil
	}

	return &readTerragruntConfigResult{value: r.value, files: files}
}

// filesRead returns the paths of the files the parse read, in lexical order.
func (r *readTerragruntConfigResult) filesRead() []string {
	return slices.Sorted(maps.Keys(r.files))
}

// ReadTerragruntConfigKey identifies a read_terragrunt_config target and the inputs its parse takes from the reading
// config's context. Reads with equal keys in one command share one result.
//
// [ParseTerragruntConfig] resets the fields the target has to compute for itself, and the functions that read the
// reading config's path stop the result being shared, so neither appears here. The files the parse reads are not
// inputs either: the result records their stamps, and a read checks them before reusing it.
type ReadTerragruntConfigKey struct {
	TerragruntStackConfigPath string
	ConfigPath                string
	TerraformCommand          string
	OriginalTofuCommand       string
	Source                    string
	DownloadDir               string
	OriginalIAMRoleOptions    iam.RoleOptions
	IAMRoleOptions            iam.RoleOptions
	HaltOnErrorOnlyInBlocks   []string
	TerraformCliArgs          []string
	FeatureFlags              []string
	DecodeList                []PartialDecodeSectionType
	EnvHash                   uint64
	MaxFoldersToCheck         int
	Diagnostics               DiagnosticsOutput
	DiscardOutput             bool
	SkipOutput                bool
	TFPathExplicitlySet       bool
	RewriteBareInclude        bool
	IgnoreDiagnostics         bool
	SkipDefaults              bool
	StubWorkingDirFunc        bool
	CatalogOnly               bool
	SkipAutoIncludeMerge      bool
}

// shareabilityKey is the context key for the flags of the read_terragrunt_config parses in flight on a call path.
type shareabilityKey struct{}

// perCallFunctionNames lists the OpenTofu functions that return a new value on every call.
var perCallFunctionNames = []string{"bcrypt", "timestamp", "uuid"}

// envHashSeed seeds the environment hash in [ReadTerragruntConfigKey]. The hash only has to agree within one process.
var envHashSeed = maphash.MakeSeed()

// NewReadTerragruntConfigKey builds the cache key for reading the target at pctx.TerragruntConfigPath.
func NewReadTerragruntConfigKey(v *venv.Venv, pctx *ParsingContext) ReadTerragruntConfigKey {
	// TerragruntOptions allows a nil TerraformCliArgs (see InsertTerraformCliArgs), configbridge passes it through,
	// and get_terraform_cli_args returns nothing for it.
	var cliArgs []string
	if pctx.TerraformCliArgs != nil {
		cliArgs = pctx.TerraformCliArgs.Slice()
	}

	featureFlags := make([]string, 0, len(pctx.FeatureFlags))
	for _, name := range slices.Sorted(maps.Keys(pctx.FeatureFlags)) {
		featureFlags = append(featureFlags, name+"="+pctx.FeatureFlags[name])
	}

	return ReadTerragruntConfigKey{
		IAMRoleOptions:            pctx.IAMRoleOptions,
		OriginalIAMRoleOptions:    pctx.OriginalIAMRoleOptions,
		ConfigPath:                pctx.TerragruntConfigPath,
		TerraformCommand:          pctx.TerraformCommand,
		OriginalTofuCommand:       pctx.OriginalTofuCommand,
		Source:                    pctx.Source,
		DownloadDir:               pctx.DownloadDir,
		TerragruntStackConfigPath: pctx.TerragruntStackConfigPath,
		TerraformCliArgs:          cliArgs,
		FeatureFlags:              featureFlags,
		DecodeList:                pctx.PartialParseDecodeList,
		HaltOnErrorOnlyInBlocks:   pctx.Parser.HaltOnErrorOnlyInBlocks,
		EnvHash:                   HashEnv(v.Env),
		MaxFoldersToCheck:         pctx.MaxFoldersToCheck,
		Diagnostics:               pctx.Parser.Diagnostics,
		DiscardOutput:             v.Writers.Writer == io.Discard,
		SkipOutput:                pctx.SkipOutput,
		TFPathExplicitlySet:       pctx.TFPathExplicitlySet,
		RewriteBareInclude:        pctx.Parser.RewriteBareInclude,
		IgnoreDiagnostics:         pctx.Parser.IgnoreDiagnostics,
		SkipDefaults:              pctx.Parser.SkipDefaults,
		StubWorkingDirFunc:        pctx.stubWorkingDirFunc,
		CatalogOnly:               pctx.catalogOnly,
		SkipAutoIncludeMerge:      pctx.SkipAutoIncludeMerge,
	}
}

// readTerragruntConfigCached parses the read_terragrunt_config target at pctx.TerragruntConfigPath and converts it to
// a cty value, reusing the value an earlier read produced with the same key in this command while every file that
// parse read is unchanged.
//
// A parse whose value another read with the same key could not reuse marks itself and every parse in flight around it
// as not shareable, and its value is not shared. That covers reading the reading config's path, a target with
// dependency blocks that [skippedOutputsShareable] rejects, run_cmd with --terragrunt-no-cache, and the functions in
// perCallFunctionNames.
//
// The parse records the files it reads whether or not pctx does, so the result knows which files to check.
func readTerragruntConfigCached(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
) (cty.Value, error) {
	if pctx.Parser.DiagnosticsHandler != nil {
		return parseTerragruntConfigAsCty(ctx, l, v, s, pctx)
	}

	key := fmt.Sprintf("%#v", NewReadTerragruntConfigKey(v, pctx))
	results := cache.ContextCache[*readTerragruntConfigResult](ctx, ReadTerragruntConfigCacheContextKey)

	checkedAt := time.Now()

	if result, found := results.Get(ctx, key); found && result.current(v.FS) {
		for _, path := range result.filesRead() {
			pctx.FilesRead.Add(path)
		}

		if settled := result.settled(checkedAt); settled != nil {
			results.Put(ctx, key, settled)
		}

		return result.value, nil
	}

	parseCtx, notShareable := withShareabilityFlag(ctx)

	parsePctx := pctx.Clone()
	parsePctx.FilesRead = NewFilesRead()

	readAt := time.Now()
	value, err := parseTerragruntConfigAsCty(parseCtx, l, v, s, parsePctx)

	files := map[string]fileStamp{pctx.TerragruntConfigPath: stampFile(v.FS, pctx.TerragruntConfigPath, readAt)}

	for _, path := range parsePctx.FilesRead.Paths() {
		pctx.FilesRead.Add(path)

		files[path] = stampFile(v.FS, path, readAt)
	}

	if err != nil {
		return cty.NilVal, err
	}

	if !notShareable.Load() {
		results.Put(ctx, key, &readTerragruntConfigResult{value: value, files: files})
	}

	return value, nil
}

// parseTerragruntConfigAsCty parses the config at pctx.TerragruntConfigPath with its dependency outputs rendered,
// and converts it to a cty value.
func parseTerragruntConfigAsCty(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *Store,
	pctx *ParsingContext,
) (cty.Value, error) {
	config, err := s.ResolveRunConfig(ctx, l, v, pctx, pctx.TerragruntConfigPath)
	if err != nil {
		return cty.NilVal, err
	}

	if !skippedOutputsShareable(v.FS, pctx, config.TerragruntDependencies) {
		markNotShareable(ctx)
	}

	// The parse leaves the rendered outputs off the config, and the cty value needs them. They come from the output
	// cache the parse filled, so no output runs again. Indexing, not range, keeps the set on the slice element.
	for i := range len(config.TerragruntDependencies) {
		err := config.TerragruntDependencies[i].setRenderedOutputs(ctx, l, v, s, pctx)
		if err != nil {
			return cty.NilVal, err
		}
	}

	return TerragruntConfigAsCty(config)
}

// skippedOutputsShareable reports whether every reader of the config at pctx.TerragruntConfigPath gets the same outputs
// for deps, its dependency blocks.
//
// Fetched outputs depend on the reader. With output resolution skipped, only mock outputs are left, and those depend on
// the command, which is in [ReadTerragruntConfigKey], and on the units deps read. The files a parse records do not
// include a unit that is missing, so a dependency on one, or on a stack whose units may not be generated yet, is not
// shareable.
func skippedOutputsShareable(fsys vfs.FS, pctx *ParsingContext, deps Dependencies) bool {
	if len(deps) == 0 {
		return true
	}

	if !pctx.SkipOutput {
		return false
	}

	for i := range deps {
		if deps[i].isDisabled() {
			continue
		}

		if _, ok := deps[i].unitTarget(fsys, pctx); !ok {
			return false
		}
	}

	return true
}

// HashEnv hashes env independently of its iteration order. The hash only agrees within one process.
func HashEnv(env map[string]string) uint64 {
	var sum uint64

	for name, value := range env {
		sum += maphash.Comparable(envHashSeed, [2]string{name, value})
	}

	return sum
}

// withShareabilityFlag returns a context that tracks one more read_terragrunt_config parse, and the flag
// markNotShareable sets for it.
func withShareabilityFlag(ctx context.Context) (context.Context, *atomic.Bool) {
	flag := new(atomic.Bool)
	outer, _ := ctx.Value(shareabilityKey{}).([]*atomic.Bool)

	return context.WithValue(ctx, shareabilityKey{}, append(slices.Clone(outer), flag)), flag
}

// markNotShareable records that the read_terragrunt_config parses in flight on ctx produce a value another read with
// the same key could not reuse. It does nothing outside such a parse.
func markNotShareable(ctx context.Context) {
	flags, _ := ctx.Value(shareabilityKey{}).([]*atomic.Bool)
	for _, flag := range flags {
		flag.Store(true)
	}
}

// markingNotShareable wraps fn so every call marks the read_terragrunt_config parses in flight on ctx as not
// shareable before calling fn.
func markingNotShareable(ctx context.Context, fn function.Function) function.Function {
	return function.New(&function.Spec{
		Description: fn.Description(),
		Params:      fn.Params(),
		VarParam:    fn.VarParam(),
		Type:        fn.ReturnTypeForValues,
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			markNotShareable(ctx)

			return fn.Call(args)
		},
	})
}
