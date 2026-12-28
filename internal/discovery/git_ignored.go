package discovery

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/hclparse"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// gitIgnoredPaths are the paths Git ignores around one working directory, as
// [git.GitRunner.LsFilesIgnored] lists them: a directory collapsed to its
// outermost ignored ancestor and spelled with a trailing slash, a file as
// itself. Tracked paths are never listed, so a unit force-added under an
// ignored directory stays discovered. A nil *gitIgnoredPaths skips nothing.
type gitIgnoredPaths struct {
	// The pointer fields come first, which keeps the struct's pointer-bearing prefix short (govet fieldalignment).
	ignored map[string]struct{}
	resolve func(string) string

	// repoRoot is symlink-resolved, like the paths the walk looks up.
	repoRoot string
}

// newGitIgnoredPaths lists the paths Git ignores around workingDir for one
// discovery. The paths are read once, so a run decides the same way however the
// tree changes under it. It returns nil, skipping nothing, when the list cannot
// be read (outside a repository, or when Git fails) or when Git ignores the
// working directory or the walkRoot the walk starts from. A run must not fail
// over missing checkout metadata, so that case only gives up the skipping.
func newGitIgnoredPaths(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	workingDir string,
	walkRoot string,
	paths *vfs.PathResolver,
) *gitIgnoredPaths {
	giveUp := func(err error) *gitIgnoredPaths {
		l.Warnf("Discovery: not skipping Git-ignored paths: %v", err)
		return nil
	}

	runner, err := git.NewGitRunner(v)
	if err != nil {
		return giveUp(err)
	}

	ignored, err := runner.WithWorkDir(workingDir).LsFilesIgnored(ctx, v)
	if err != nil {
		return giveUp(err)
	}

	root, err := git.GoRepoRoot(ctx, v, workingDir)
	if err != nil {
		return giveUp(err)
	}

	skipped := make(map[string]struct{}, len(ignored))

	for path := range ignored {
		// Generated units are discovered wherever Git files them.
		if isStackOutput(path) || besideStackFile(v.FS, root, path) {
			continue
		}

		skipped[path] = struct{}{}
	}

	g := &gitIgnoredPaths{
		repoRoot: paths.Resolve(root),
		ignored:  skipped,
		resolve:  paths.Resolve,
	}

	// Git lists nothing below a collapsed directory, so from inside one the
	// configurations cannot be told apart, and nothing is skipped.
	for _, start := range []string{workingDir, walkRoot} {
		if rel, ok := g.belowRoot(g.resolve(start)); ok && g.ignores(rel) {
			l.Debugf("Discovery: Git ignores %s, so no path is skipped", start)

			return nil
		}
	}

	l.Debugf("Discovery: skipping %d Git-ignored path(s) below %s", len(skipped), root)

	return g
}

// isStackOutput reports whether path is, or sits below, a .terragrunt-stack
// directory. Stack generation writes units there for users to keep out of Git,
// so they are discovered wherever Git files them.
func isStackOutput(path string) bool {
	for segment := range strings.SplitSeq(path, "/") {
		if segment == hclparse.StackDir {
			return true
		}
	}

	return false
}

// besideStackFile reports whether a stack configuration sits in the directory
// of path. A stack with no_dot_terragrunt_stack generates its units beside the
// stack file, into directories users often keep out of Git. Only a directory
// directly below the stack file is kept this way, not one deeper down.
func besideStackFile(fsys vfs.FS, repoRoot, path string) bool {
	dir, _ := strings.CutSuffix(path, "/")

	return vfs.Exists(fsys, filepath.Join(repoRoot, filepath.Dir(dir), config.DefaultStackFile))
}

// skip reports whether the walk should leave path alone: a directory by not
// descending into it, a file by not reading it.
func (g *gitIgnoredPaths) skip(path string) bool {
	if g == nil {
		return false
	}

	rel, ok := g.belowRoot(g.resolve(path))

	return ok && g.ignores(rel)
}

// ignores reports whether rel, a slash-separated path below the repository
// root, is a listed file or sits at or below a listed directory.
func (g *gitIgnoredPaths) ignores(rel string) bool {
	if _, ok := g.ignored[rel]; ok {
		return true
	}

	// Each prefix ending in a slash is a directory on the way down to rel.
	for i := range len(rel) {
		if rel[i] != '/' {
			continue
		}

		if _, ok := g.ignored[rel[:i+1]]; ok {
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
