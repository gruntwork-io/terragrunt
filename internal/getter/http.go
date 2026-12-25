package getter

import (
	"context"
	"io/fs"
	"net/url"
	"path/filepath"
	"strings"

	"errors"

	"github.com/gruntwork-io/terragrunt/internal/vfs"
	getter "github.com/hashicorp/go-getter/v2"
)

// HTTPSchemeGetter wraps a [getter.HttpGetter] so its Detect only matches
// one scheme. The upstream HttpGetter.Detect claims both http and https,
// so registering two HttpGetters for per-scheme auth would have the first
// shadow the second; the wrapper is what makes [WithHTTPAuth] and
// [WithHTTPSAuth] route to their intended slots.
type HTTPSchemeGetter struct {
	Inner *getter.HttpGetter
	// linkFS is set when a redirect target with a symlink that leads out of it is refused.
	linkFS vfs.FS
	Scheme string
}

// Get delegates to the inner getter.
func (g *HTTPSchemeGetter) Get(ctx context.Context, req *getter.Request) error {
	if g.linkFS != nil {
		ctx = withLinkChecks(ctx, g.linkFS)
	}

	return g.Inner.Get(ctx, req)
}

// GetFile delegates to the inner getter.
func (g *HTTPSchemeGetter) GetFile(ctx context.Context, req *getter.Request) error {
	return g.Inner.GetFile(ctx, req)
}

// Mode delegates to the inner getter.
func (g *HTTPSchemeGetter) Mode(ctx context.Context, u *url.URL) (getter.Mode, error) {
	return g.Inner.Mode(ctx, u)
}

// Detect claims only requests whose scheme (or forced-getter prefix)
// equals [HTTPSchemeGetter.Scheme]. URLs are canonical lowercase by the
// time they reach this getter, so the comparison is case-sensitive.
func (g *HTTPSchemeGetter) Detect(req *getter.Request) (bool, error) {
	if req.Forced != "" {
		return req.Forced == g.Scheme, nil
	}

	return strings.HasPrefix(req.Src, g.Scheme+"://"), nil
}

// linkCheckGetter refuses a directory its getter downloads when a symlink in it leads out of it.
type linkCheckGetter struct {
	getter.Getter
	fsys vfs.FS
}

// Get downloads req and then checks the symlinks in the destination.
func (g linkCheckGetter) Get(ctx context.Context, req *getter.Request) error {
	if err := g.Getter.Get(ctx, req); err != nil {
		return err
	}

	return refuseEscapingLinksUnder(g.fsys, req.Dst)
}

// withLinkChecks returns ctx with a client that checks each directory a redirect downloads.
func withLinkChecks(ctx context.Context, fsys vfs.FS) context.Context {
	client := getter.ClientFromContext(ctx)
	if client == nil {
		return ctx
	}

	checked := *client
	checked.Getters = make([]getter.Getter, len(client.Getters))

	for i, g := range client.Getters {
		if _, ok := g.(linkCheckGetter); !ok {
			g = linkCheckGetter{Getter: g, fsys: fsys}
		}

		checked.Getters[i] = g
	}

	return getter.NewContextWithClient(ctx, &checked)
}

func refuseEscapingLinksUnder(fsys vfs.FS, dir string) error {
	root, err := vfs.EvalSymlinks(fsys, dir)
	if err != nil {
		return err
	}

	return vfs.WalkDir(fsys, root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}

		target, err := vfs.Readlink(fsys, path)
		if err != nil {
			return err
		}

		if vfs.ValidateSymlinkTarget(root, path, target) == nil &&
			!errors.Is(vfs.ValidateResolvedSymlinkTarget(fsys, root, path), vfs.ErrSymlinkEscapes) {
			return nil
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}

		return SymlinkEscapesSourceError{Path: filepath.ToSlash(rel)}
	})
}
