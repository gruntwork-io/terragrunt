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

// readSet is the set of reads a tip reports, keyed by position because every unit that includes
// the same root file reports that file's reads again, and every element of an expanded unit
// shares one autoinclude block.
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

// recordUnitReads records the reads that Terragrunt does not track in the inputs attribute and in
// the generate blocks and attribute of the unit config at cfgPath and of every file it includes.
// A file that fails to parse is skipped with a debug log.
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
		file, err := hclparse.NewParser(hclparse.WithLogger(l)).ParseFromFile(fsys, path)
		if err != nil {
			l.Debugf("Discovery: skipping untracked read scan of %s: %v", path, err)

			continue
		}

		display := d.displayPath(path)

		d.recordInputsReads(l, file.Body, file.Bytes, tips.InputsReadInUnit, func(string) string {
			return display
		})
		d.recordGenerateReads(l, file, display)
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
