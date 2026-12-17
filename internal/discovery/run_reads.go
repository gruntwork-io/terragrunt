package discovery

import (
	"cmp"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	inthclparse "github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/tips"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/hashicorp/hcl/v2"
)

// RunReads returns the calls to file-reading functions that parsing found in the parts of a config
// only a run evaluates, ordered by file then position, which [Discovery.Discover] reports with the
// read-not-tracked tip. It is empty unless reads were tracked.
func (d *Discovery) RunReads() []tips.UntrackedRead {
	return d.runReads.list()
}

// readSet is the set of reads the tip reports, keyed by position because every element of an
// expanded unit reports the reads of the autoinclude block they share.
type readSet struct {
	reads map[readKey]tips.UntrackedRead
	mu    sync.Mutex
}

// readKey is the position of a read: its file and byte offset.
type readKey struct {
	file string
	byte int
}

// add records read unless a read at its position is already recorded.
func (r *readSet) add(read *tips.UntrackedRead) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.reads == nil {
		r.reads = make(map[readKey]tips.UntrackedRead)
	}

	key := readKey{file: read.File, byte: read.Range.Start.Byte}
	if _, ok := r.reads[key]; ok {
		return
	}

	r.reads[key] = *read
}

// list returns the recorded reads ordered by file, then position.
func (r *readSet) list() []tips.UntrackedRead {
	r.mu.Lock()
	defer r.mu.Unlock()

	keys := slices.SortedFunc(maps.Keys(r.reads), func(a, b readKey) int {
		return cmp.Or(cmp.Compare(a.file, b.file), cmp.Compare(a.byte, b.byte))
	})

	reads := make([]tips.UntrackedRead, 0, len(keys))
	for _, key := range keys {
		reads = append(reads, r.reads[key])
	}

	return reads
}

// fileSet is a set of file paths that concurrent parses share.
type fileSet struct {
	paths map[string]struct{}
	mu    sync.Mutex
}

// claim adds path to the set and reports whether it was absent.
func (f *fileSet) claim(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.paths == nil {
		f.paths = make(map[string]struct{})
	}

	if _, ok := f.paths[path]; ok {
		return false
	}

	f.paths[path] = struct{}{}

	return true
}

// recordUnitReads records the untracked reads in the unit config at cfgPath, which parsed into
// cfg, and in every file it includes, skipping each file an earlier call scanned. A file that fails
// to parse is skipped with a debug log.
func (d *Discovery) recordUnitReads(l log.Logger, fsys vfs.FS, cfgPath string, cfg *config.TerragruntConfig) {
	paths := make([]string, 0, 1+len(cfg.ProcessedIncludes))
	paths = append(paths, cfgPath)

	for _, include := range cfg.ProcessedIncludes {
		paths = append(paths, include.Path)
	}

	for _, path := range paths {
		if !d.scannedFiles.claim(path) {
			continue
		}

		file, err := hclparse.NewParser(hclparse.WithLogger(l)).ParseFromFile(fsys, path)
		if err != nil {
			l.Debugf("Discovery: skipping untracked read scan of %s: %v", path, err)

			continue
		}

		display := d.displayPath(path)

		d.recordReads(l, file.Body, file.Bytes, tips.ReadInUnit, func(string) string {
			return display
		})
	}
}

// recordAutoIncludeReads records the untracked reads in each autoinclude block in autoIncludes,
// as [config.StackAutoIncludes] resolved them for the stack file at stackFilePath. The stack parser
// names the stack file by its basename in ranges, so a relative range filename is resolved against
// the stack directory.
func (d *Discovery) recordAutoIncludeReads(
	l log.Logger,
	stackFilePath string,
	autoIncludes map[string]*inthclparse.AutoIncludeResolved,
) {
	stackDir := filepath.Dir(stackFilePath)

	for _, key := range slices.Sorted(maps.Keys(autoIncludes)) {
		resolved := autoIncludes[key]

		d.recordReads(l, resolved.RawBody, resolved.SourceBytes, tips.ReadInAutoInclude, func(rangeFilename string) string {
			if filepath.IsAbs(rangeFilename) {
				return d.displayPath(rangeFilename)
			}

			return d.displayPath(filepath.Join(stackDir, rangeFilename))
		})
	}
}

// recordReads records the untracked reads in body, which was parsed from source. fileOf spells
// the file a read's range names as the tip prints it.
func (d *Discovery) recordReads(
	l log.Logger,
	body hcl.Body,
	source []byte,
	place tips.ReadPlace,
	fileOf func(rangeFilename string) string,
) {
	reads, diags := config.FindRunReads(body)
	if diags.HasErrors() {
		l.Debugf("Discovery: untracked read scan reported: %v", diags)
	}

	for _, read := range reads {
		file := fileOf(read.Range.Filename)

		rng := read.Range
		rng.Filename = file

		d.runReads.add(&tips.UntrackedRead{
			File:     file,
			Function: read.Function,
			Part:     read.Part,
			Source:   source,
			Range:    rng,
			Place:    place,
		})
	}
}

// displayPath spells path relative to the working directory when it can, as the tip prints it.
func (d *Discovery) displayPath(path string) string {
	rel, err := filepath.Rel(d.workingDir, path)
	if err != nil {
		return path
	}

	return rel
}
