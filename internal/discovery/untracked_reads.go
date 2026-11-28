package discovery

import (
	"cmp"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"github.com/gruntwork-io/terragrunt/internal/tips"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/config/hclparse"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// readSet is the set of reads a tip reports, keyed by position because every element of an
// expanded unit reports the reads of the autoinclude block they share.
type readSet[R any] struct {
	reads map[readKey]R
	mu    sync.Mutex
}

// readKey is the position of a read: its file and byte offset.
type readKey struct {
	file string
	byte int
}

// add records read at key unless a read at key is already recorded.
func (r *readSet[R]) add(key readKey, read R) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.reads == nil {
		r.reads = make(map[readKey]R)
	}

	if _, ok := r.reads[key]; ok {
		return
	}

	r.reads[key] = read
}

// list returns the recorded reads ordered by file, then position.
func (r *readSet[R]) list() []R {
	r.mu.Lock()
	defer r.mu.Unlock()

	keys := slices.SortedFunc(maps.Keys(r.reads), func(a, b readKey) int {
		return cmp.Or(cmp.Compare(a.file, b.file), cmp.Compare(a.byte, b.byte))
	})

	reads := make([]R, 0, len(keys))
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

// recordUnitReads records the reads that Terragrunt does not track in the unit config at cfgPath
// and in every file it includes, skipping each file an earlier call scanned. A file that fails to
// parse is skipped with a debug log.
func (d *Discovery) recordUnitReads(
	l log.Logger,
	fsys vfs.FS,
	cfgPath string,
	cfg *config.TerragruntConfig,
) {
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

		d.recordInputsReads(l, file.Body, file.Bytes, tips.InputsReadInUnit, func(string) string {
			return display
		})
		d.recordMarkReads(l, file, display)
	}
}

// displayPath spells path relative to the working directory when it can, as the tips print it.
func (d *Discovery) displayPath(path string) string {
	rel, err := filepath.Rel(d.workingDir, path)
	if err != nil {
		return path
	}

	return rel
}
