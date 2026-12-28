package discovery

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
)

// gitIgnoredPaths are the paths Git ignores around one working directory, as
// [git.GitRunner.LsFilesIgnored] lists them: a directory collapsed to its
// outermost ignored ancestor and spelled with a trailing slash, a file as
// itself. Tracked paths are never listed, so a unit force-added under an
// ignored directory stays discovered. A nil *gitIgnoredPaths skips nothing.
type gitIgnoredPaths struct {
	ignored git.TreePaths
	paths   *vfs.PathResolver

	// repoRoot is symlink-resolved, like the paths the walk looks up.
	repoRoot string
}

// newGitIgnoredPaths lists the paths Git ignores around workingDir for one
// discovery. The paths are read once, so a run decides the same way however the
// tree changes under it. It returns nil, skipping nothing, when Git ignores the
// working directory or the walkRoot the walk starts from.
func newGitIgnoredPaths(
	ctx context.Context,
	v *venv.Venv,
	workingDir string,
	walkRoot string,
	paths *vfs.PathResolver,
) (*gitIgnoredPaths, error) {
	runner, err := git.NewGitRunner(v)
	if err != nil {
		return nil, err
	}

	ignored, err := runner.WithWorkDir(workingDir).LsFilesIgnored(ctx, v)
	if err != nil {
		return nil, err
	}

	root, err := git.GoRepoRoot(ctx, v, workingDir)
	if err != nil {
		return nil, err
	}

	// Generated units are discovered wherever Git files them.
	maps.DeleteFunc(ignored, func(path string, _ struct{}) bool {
		return isStackOutput(path) || besideStackFile(v.FS, root, path)
	})

	g := &gitIgnoredPaths{repoRoot: paths.Resolve(root), ignored: ignored, paths: paths}

	// Git lists nothing below a collapsed directory, so from inside one the
	// configurations cannot be told apart, and nothing is skipped.
	if g.skip(workingDir) || g.skip(walkRoot) {
		return nil, nil
	}

	return g, nil
}

// isStackOutput reports whether path is, or sits below, a .terragrunt-stack
// directory. Stack generation writes units there for users to keep out of Git,
// so they are discovered wherever Git files them.
func isStackOutput(path string) bool {
	return slices.Contains(strings.Split(path, "/"), hclparse.StackDir)
}

// besideStackFile reports whether a stack configuration sits in the directory
// of path. A stack with no_dot_terragrunt_stack generates its units beside the
// stack file, into directories users often keep out of Git. Only a directory
// directly below the stack file is kept this way, not one deeper down.
func besideStackFile(fsys vfs.FS, repoRoot, path string) bool {
	return vfs.Exists(fsys, filepath.Join(repoRoot, path, "..", config.DefaultStackFile))
}

// skip reports whether the walk should leave path alone: a directory by not
// descending into it, a file by not reading it.
func (g *gitIgnoredPaths) skip(path string) bool {
	if g == nil {
		return false
	}

	rel, ok := g.belowRoot(g.paths.Resolve(path))

	return ok && g.ignores(rel)
}

// ignores reports whether rel, a slash-separated path below the repository
// root, is a listed file or sits at or below a listed directory.
func (g *gitIgnoredPaths) ignores(rel string) bool {
	// Git spells a directory with a trailing slash, so rel is looked up both ways.
	if g.ignored.Has(rel) || g.ignored.Has(rel+"/") {
		return true
	}

	// Each prefix ending in a slash is a directory on the way down to rel.
	for i := range len(rel) {
		if rel[i] == '/' && g.ignored.Has(rel[:i+1]) {
			return true
		}
	}

	return false
}

// belowRoot returns path below the repository root in the slash-separated form
// Git lists paths in, reporting false for a path outside the repository.
func (g *gitIgnoredPaths) belowRoot(path string) (string, bool) {
	rel, err := filepath.Rel(g.repoRoot, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}

	return filepath.ToSlash(rel), true
}
