package getter

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"errors"

	getter "github.com/hashicorp/go-getter/v2"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/detect"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// ErrDirectoryNotFound is returned when CASGetter cannot stat a local source.
var ErrDirectoryNotFound = errors.New("directory not found")

// SchemeGit is the forced-getter marker for git sources.
const SchemeGit = "git"

// CASGetter routes git, local and configured non-git sources through the CAS; it serves one request at a time.
type CASGetter struct {
	CAS         *cas.CAS
	Logger      log.Logger
	Opts        *cas.CloneOptions
	Venv        *venv.Venv
	fetchers    map[string]getter.Getter
	resolvers   map[string]cas.SourceResolver
	innerClient InnerClientBuilder

	decompressors map[string]getter.Decompressor

	dispatchVenv *venv.Venv
	innerQuery   innerFetchQuery
	detected     detectedRequest
	treeKey      string
	Detectors    []Detector
}

// InnerClientBuilder builds the per-fetch [getter.Client] that invokes the bare getter for a [SourceFetcher].
type InnerClientBuilder func(bare getter.Getter, scheme string) *getter.Client

// CASGetterOption mutates a CASGetter at construction time.
type CASGetterOption func(*CASGetter)

// WithGenericFetchers registers a scheme→getter map for non-git
// sources. Schemes not in the map fall through to whichever bare
// go-getter the outer client registers next.
func WithGenericFetchers(m map[string]getter.Getter) CASGetterOption {
	return func(g *CASGetter) { g.fetchers = m }
}

// WithGenericResolvers registers a scheme→resolver map for probing
// non-git sources. Schemes not in the map go through the fetch path
// without a probe (download then content-hash).
func WithGenericResolvers(m map[string]cas.SourceResolver) CASGetterOption {
	return func(g *CASGetter) { g.resolvers = m }
}

// WithInnerClientBuilder overrides the per-fetch inner [getter.Client]
// builder. The default builder is sufficient for production wiring;
// tests use this hook to inject a TLS-trusting [getter.HttpGetter] for
// the delegated tfr:// archive download.
func WithInnerClientBuilder(b InnerClientBuilder) CASGetterOption {
	return func(g *CASGetter) { g.innerClient = b }
}

// WithDefaultGenericDispatch is the shorthand for the canonical pairing of
// [WithGenericFetchers]([DefaultGenericFetchers]) and [WithGenericResolvers]
// ([DefaultSourceResolvers]). opts are forwarded to both helpers so HTTP
// auth headers reach the fetcher and tfr config reaches both.
//
// Probes, inner downloads and tfr fetches go through the venv's HTTP client unless
// [WithHTTPClient] overrides it; a venv with no HTTP handle panics with
// [venv.ErrVenvHTTPUnset] at construction.
func WithDefaultGenericDispatch(opts ...GenericFetcherOption) CASGetterOption {
	return func(g *CASGetter) {
		var cfg genericFetcherConfig
		for _, opt := range opts {
			opt(&cfg)
		}

		g.Venv.RequireExec()
		g.Venv.RequireHTTP()

		v := g.Venv
		if cfg.httpClient != nil {
			v = v.WithHTTP(cfg.httpClient)
		}

		g.dispatchVenv = v
		g.fetchers = DefaultGenericFetchers(v, opts...)
		g.resolvers = DefaultSourceResolvers(v, opts...)
	}
}

// NewCASGetter constructs a CASGetter with the standard detector chain for
// git and file canonicalization. Pass [WithDefaultGenericDispatch] (or
// [WithGenericFetchers] + [WithGenericResolvers]) to enable the non-git
// dispatch path.
//
// Requires v.FS and v.Exec: the file-path branch in Detect stats through
// v.FS, and the git-path branch in Get clones through a runner derived
// from v.Exec. Panics with [venv.ErrVenvFSUnset] or [venv.ErrVenvExecUnset]
// respectively when either is nil. Production callers thread the root
// [venv.Venv], which always supplies both.
func NewCASGetter(
	l log.Logger,
	c *cas.CAS,
	v *venv.Venv,
	opts *cas.CloneOptions,
	options ...CASGetterOption,
) *CASGetter {
	v.RequireFS()
	v.RequireExec()

	if opts == nil {
		opts = &cas.CloneOptions{}
	}

	g := &CASGetter{
		Detectors: []Detector{
			new(GitHubDetector),
			new(GitDetector),
			new(detect.BitBucket),
			new(GitLabDetector),
			new(FileDetector),
		},
		CAS:    c,
		Logger: l,
		Opts:   opts,
		Venv:   v,
	}
	g.innerClient = g.defaultInnerClient

	for _, opt := range options {
		opt(g)
	}

	return g
}

// Get clones (or copies) the source into the CAS store and links it into
// req.Dst. Behavior is selected by req.Forced (the scheme).
func (g *CASGetter) Get(ctx context.Context, req *getter.Request) error {
	if req.Copy {
		// Local directory.
		var linkOpts []cas.LinkTreeOption
		if g.Opts.Mutable {
			linkOpts = append(linkOpts, cas.WithMutableTree())
		}

		return g.CAS.StoreLocalDirectory(ctx, g.Logger, g.Venv, req.Src, req.Dst, linkOpts...)
	}

	if g.isGenericScheme(req.Forced) {
		if err := g.getGeneric(ctx, req); err != nil {
			g.restoreSource(req)

			return err
		}

		return nil
	}

	return g.getGit(ctx, req)
}

// restoreSource puts the source Detect matched back on req for the getters the outer client tries next.
func (g *CASGetter) restoreSource(req *getter.Request) {
	if g.innerQuery.source != "" {
		req.Src = g.innerQuery.source
	}
}

// GetFile is not supported for the CAS getter.
func (g *CASGetter) GetFile(_ context.Context, _ *getter.Request) error {
	return cas.ErrGetFileNotSupported
}

// Mode reports directory mode for all CAS sources.
func (g *CASGetter) Mode(_ context.Context, _ *url.URL) (getter.Mode, error) {
	return getter.ModeDir, nil
}

// Detect canonicalizes the source, marks local sources for copy, and moves archive and checksum values into innerQuery.
func (g *CASGetter) Detect(req *getter.Request) (bool, error) {
	if req.Forced == SchemeGit {
		return true, nil
	}

	if after, ok := strings.CutPrefix(req.Src, "git::"); ok {
		req.Src = after
		req.Forced = SchemeGit

		return true, nil
	}

	if scheme, src, ok := g.matchGenericScheme(req); ok {
		req.Forced = scheme

		if g.detected == (detectedRequest{req: req, src: req.Src}) {
			return true, nil
		}

		req.Src, g.innerQuery = outerFetchURL(src)
		g.detected = detectedRequest{req: req, src: req.Src}

		return true, nil
	}

	for _, detector := range g.Detectors {
		src, ok, err := detector.Detect(req.Src, req.Pwd)
		if err != nil {
			return false, err
		}

		if !ok {
			continue
		}

		if _, isFileDetector := detector.(*getter.FileDetector); isFileDetector {
			// Repeats the NewCASGetter check so a caller that hand-
			// assembles a CASGetter and skips the constructor still
			// gets the typed panic instead of a runtime nil-deref.
			g.Venv.RequireFS()

			info, statErr := g.Venv.FS.Stat(src)
			if statErr != nil {
				return false, fmt.Errorf("%w: %s", ErrDirectoryNotFound, src)
			}

			if !info.IsDir() {
				return false, fmt.Errorf("%w: %s", cas.ErrNotADirectory, src)
			}

			// Indicates a local directory to Get.
			req.Copy = true
		}

		req.Src = src

		return true, nil
	}

	return false, nil
}

// GitCloneURL turns a v2-detected URL string into a clone target the
// underlying git client accepts.
//
// Two normalizations are needed:
//
//  1. Strip a leading "git::". The v2 outer client only splits the
//     forced prefix into req.Forced when the source carried it on
//     entry; when CASGetter.Detect runs its own detector chain (e.g.
//     for github shorthand or git@host:path SCP), the v2 GitDetector
//     reattaches "git::" to its result, and req.URL().String()
//     preserves it. Passing it through to git makes git look up the
//     missing "git-remote-git" helper.
//  2. Convert "ssh://git@host/path" into the SCP-style
//     "git@host:path" git expects for SSH cloning. URLs that carry an
//     explicit port (e.g. "ssh://git@host:2222/path") keep the URL
//     form because git's SCP shorthand has no syntax for a port.
func GitCloneURL(urlStr string) string {
	urlStr = strings.TrimPrefix(urlStr, "git::")

	if !strings.HasPrefix(urlStr, "ssh://") {
		return urlStr
	}

	if u, err := url.Parse(urlStr); err == nil && u.Port() != "" {
		return urlStr
	}

	after := strings.TrimPrefix(urlStr, "ssh://")

	return strings.Replace(after, "/", ":", 1)
}

// matchGenericScheme reports whether req should route through the non-git
// generic path and returns the scheme plus the (possibly canonicalized)
// source URL. req.Forced (set by the outer client when it stripped a
// "<scheme>::" prefix) wins; otherwise the URL scheme is consulted.
//
// URL-scheme claiming is restricted to http, https, tfr, and oci. The
// bare go-getter v2 protocol getters for s3, gcs, hg, smb reject
// `<scheme>://...` URLs (they expect canonical HTTPS forms or the
// forced-prefix syntax), so claiming those schemes here would set up a
// doomed inner fetch on every cache miss. The tfr ([RegistryGetter]) and
// oci ([OCIGetter]) fetchers accept their scheme URLs natively.
//
// HTTPS URLs against AWS S3 hosts are an exception: virtual-host forms
// (`<bucket>.s3.amazonaws.com/<key>`) would route through the HTTPS
// fetcher and bypass S3 auth, so the matcher rewrites them to the path-
// style form the bare s3 getter accepts and claims the s3 scheme.
func (g *CASGetter) matchGenericScheme(req *getter.Request) (string, string, bool) {
	if g.fetchers == nil {
		return "", req.Src, false
	}

	if scheme, ok := g.lookupFetcher(strings.ToLower(req.Forced)); ok {
		src := req.Src

		// A forced s3 prefix with an AWS virtual-host URL still needs
		// the rewrite, since the bare s3 getter rejects virtual-host
		// hosts regardless of how the scheme was claimed.
		if scheme == SchemeS3 {
			if u, perr := url.Parse(req.Src); perr == nil {
				if canonical, cok := canonicalAWSS3HTTPSURL(u); cok {
					src = canonical
				}
			}
		}

		if scheme == SchemeOCI {
			if u, perr := url.Parse(req.Src); perr == nil && (u.Scheme == SchemeHTTP || u.Scheme == SchemeHTTPS) {
				u.Scheme = SchemeOCI
				src = u.String()
			}
		}

		return scheme, src, true
	}

	u, err := url.Parse(req.Src)
	if err != nil || u.Scheme == "" {
		return "", req.Src, false
	}

	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case SchemeHTTP, SchemeHTTPS, SchemeTFR, SchemeOCI:
		if canonical, ok := canonicalAWSS3HTTPSURL(u); ok {
			if _, fok := g.fetchers[SchemeS3]; fok {
				return SchemeS3, canonical, true
			}
		}

		if _, ok := g.fetchers[scheme]; ok {
			return scheme, req.Src, true
		}
	}

	return "", req.Src, false
}

// isGenericScheme reports whether the forced scheme corresponds to a
// fetcher registered for the generic (non-git) dispatch path.
func (g *CASGetter) isGenericScheme(forced string) bool {
	if g.fetchers == nil {
		return false
	}

	_, ok := g.lookupFetcher(strings.ToLower(forced))

	return ok
}

// lookupFetcher resolves scheme (or an alias of it) to a fetcher entry
// and returns the registry key on a hit. "gs" maps to "gcs"; all other
// inputs are taken as the registry key directly.
func (g *CASGetter) lookupFetcher(scheme string) (string, bool) {
	if scheme == "gs" {
		scheme = SchemeGCS
	}

	if _, ok := g.fetchers[scheme]; ok {
		return scheme, true
	}

	return "", false
}

const (
	archiveQueryKey  = "archive"
	checksumQueryKey = "checksum"
)

// innerFetchQuery holds the source as written plus the archive and checksum values the inner fetch applies.
type innerFetchQuery struct {
	source   string
	archive  string
	checksum string
}

// detectedRequest identifies a request whose source Detect already rewrote to src.
type detectedRequest struct {
	req *getter.Request
	src string
}

// outerFetchURL sets archive=false on rawURL, drops its checksum, and returns the values the inner fetch applies.
func outerFetchURL(rawURL string) (string, innerFetchQuery) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL, innerFetchQuery{source: rawURL}
	}

	q := u.Query()
	inner := innerFetchQuery{
		source:   rawURL,
		archive:  q.Get(archiveQueryKey),
		checksum: q.Get(checksumQueryKey),
	}

	if enabled, perr := strconv.ParseBool(inner.archive); perr == nil && enabled {
		inner.archive = ""
	}

	q.Set(archiveQueryKey, "false")
	q.Del(checksumQueryKey)
	u.RawQuery = q.Encode()

	return u.String(), inner
}

// innerFetchURL puts the recorded archive value and checksum back on the URL the inner client downloads with.
func innerFetchURL(u *url.URL, inner innerFetchQuery) string {
	if u == nil {
		return ""
	}

	clone := *u
	q := clone.Query()
	q.Del(archiveQueryKey)

	if inner.archive != "" {
		q.Set(archiveQueryKey, inner.archive)
	}

	if inner.checksum != "" {
		q.Set(checksumQueryKey, inner.checksum)
	}

	clone.RawQuery = q.Encode()

	return clone.String()
}

// getGit clones via [cas.CAS.Clone] after lifting the go-getter ref, depth and
// sshkey query parameters out of the URL (see [cas.StripGitURLParams]).
func (g *CASGetter) getGit(ctx context.Context, req *getter.Request) error {
	u, params := cas.StripGitURLParams(req.URL())

	return g.CAS.Clone(ctx, g.Logger, g.Venv, redact.NewURL(GitCloneURL(u.String())),
		cas.WithDir(req.Dst),
		cas.WithBranch(params.Ref),
		cas.WithSSHKey(params.SSHKey),
		cas.WithDepth(g.Opts.Depth),
		cas.WithMutable(g.Opts.Mutable),
		cas.WithIncludedGitFiles(g.Opts.IncludedGitFiles))
}

// getGeneric downloads a non-git source through the inner client, which extracts and verifies, and ingests it into CAS.
func (g *CASGetter) getGeneric(ctx context.Context, req *getter.Request) error {
	scheme, ok := g.lookupFetcher(strings.ToLower(req.Forced))
	if !ok {
		return fmt.Errorf(
			"CASGetter: no fetcher registered for scheme %q",
			strings.ToLower(req.Forced),
		)
	}

	bare := g.fetchers[scheme]

	inner := g.innerQuery
	if u, err := url.Parse(innerFetchURL(req.URL(), inner)); err == nil && skipsExtraction(u, g.decompressors) {
		inner.archive = "false"
	}

	innerURL := redact.NewURL(innerFetchURL(req.URL(), inner))

	opts := *g.Opts
	opts.Dir = req.Dst
	// A non-git source has no git directory to draw the files from, and
	// leaving the list set would make every probe hit look like a miss.
	opts.IncludedGitFiles = nil

	treeKey, err := g.CAS.FetchSource(ctx, g.Logger, g.Venv, &opts, cas.SourceRequest{
		Scheme:   scheme,
		URL:      innerURL,
		Resolver: g.resolverFor(scheme),
		Fetch:    g.buildInnerFetch(bare, scheme, innerURL),
	})
	if err != nil {
		return err
	}

	g.treeKey = treeKey

	return nil
}

// TreeKey returns the store key of the tree the last non-git request linked, or empty before one.
func (g *CASGetter) TreeKey() string {
	return g.treeKey
}

// resolverFor returns the probe resolver for scheme, or one keyed by the checksum when the request pins one.
func (g *CASGetter) resolverFor(scheme string) cas.SourceResolver {
	if g.innerQuery.checksum != "" {
		return NewChecksumResolver(scheme, g.innerQuery.checksum)
	}

	return g.resolvers[scheme]
}

// buildInnerFetch returns a SourceFetcher that downloads source into a
// fresh temp directory through an inner [getter.Client] built by
// [InnerClientBuilder] and ingests the result via
// [cas.CAS.IngestDirectory]. The inner client uses the default
// decompressor map so `.tar.gz`/`.zip` URLs extract before ingest.
//
// scheme is set on the inner request's Forced field so the bare
// scheme-specific getter still claims the request. The bare go-getter v2
// s3 and gcs getters reject `http://`/`gs://` URLs unless Forced matches
// their validScheme; without this the inner client falls through with a
// generic "error downloading".
//
// The ingest mode is ignored: this shape downloads and re-ingests every
// time it runs, and ingesting content already writes each object the
// store lacks, so a repair pass needs nothing extra from it.
func (g *CASGetter) buildInnerFetch(bare getter.Getter, scheme string, source redact.URL) cas.SourceFetcher {
	return func(
		ctx context.Context,
		l log.Logger,
		v *venv.Venv,
		suggestedKey string,
		_ cas.IngestMode,
	) (string, error) {
		tempDir, cleanup, err := g.CAS.MakeFetchTempDir(l, v)
		if err != nil {
			return "", err
		}

		defer cleanup()

		inner := g.innerClient(bare, scheme)

		fetchURL, treeKey := g.pinOCIDigest(ctx, scheme, source, suggestedKey)

		if _, err := inner.Get(ctx, &getter.Request{
			Src:     fetchURL.Reveal(),
			Dst:     tempDir,
			Forced:  scheme,
			GetMode: getter.ModeAny,
		}); err != nil {
			return "", err
		}

		return g.CAS.IngestDirectory(l, v, tempDir, treeKey)
	}
}

// ociDigestResolver binds a mutable oci reference to the digest it resolves
// to at download time.
type ociDigestResolver interface {
	ResolveDigest(ctx context.Context, source redact.URL) (string, error)
}

// pinOCIDigest rewrites a mutable oci reference to the digest it resolves to
// right now, so the download and the cache key name one immutable manifest
// and a tag moving mid-fetch can never be stored under a stale key.
func (g *CASGetter) pinOCIDigest(
	ctx context.Context,
	scheme string,
	source redact.URL,
	suggestedKey string,
) (redact.URL, string) {
	if scheme != SchemeOCI {
		return source, suggestedKey
	}

	resolver, ok := g.resolvers[scheme].(ociDigestResolver)
	if !ok {
		// No digest contract: content-hash rather than trust a mutable probe key.
		return source, ""
	}

	digestValue, err := resolver.ResolveDigest(ctx, source)
	if err != nil {
		// Unresolvable right now: content-hash instead of trusting the probe key.
		g.Logger.Debugf("OCI digest pin of %q failed, content-hashing instead: %v", source, err)

		return source, ""
	}

	return redact.NewURL(pinnedOCIURL(source.Reveal(), digestValue)), cas.ContentKey(ociManifestKeyAlg, digestValue)
}

// pinnedOCIURL swaps a tag reference for the resolved digest pin.
func pinnedOCIURL(rawURL, digestValue string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}

	q := u.Query()
	q.Del(ociTagQueryKey)
	q.Set(ociDigestQueryKey, digestValue)
	u.RawQuery = q.Encode()

	return u.String()
}

// defaultInnerClient gives dispatch fetchers the default set minus the stock getter for scheme; custom ones run alone.
func (g *CASGetter) defaultInnerClient(bare getter.Getter, scheme string) *getter.Client {
	l, v := g.Logger, g.dispatchVenv

	// The bare tfr getter carries the logger and venv its delegated archive
	// download needs; the fallback client builds s3 and gcs getters that
	// require the venv.
	if tfr, ok := bare.(*RegistryGetter); ok && scheme == SchemeTFR {
		l, v = tfr.Logger, tfr.Venv
	}

	if v == nil {
		return &getter.Client{Decompressors: g.innerDecompressors(), Getters: []getter.Getter{bare}}
	}

	c := NewClient(l, v, WithCustomGettersPrepended(bare), WithDecompressors(g.decompressors))
	c.Getters = slices.DeleteFunc(c.Getters, func(d getter.Getter) bool {
		return d != bare && claimsScheme(d, scheme)
	})

	return c
}

// innerDecompressors returns the decompressors of the client that built g, or the bounded defaults.
func (g *CASGetter) innerDecompressors() map[string]getter.Decompressor {
	if g.decompressors != nil {
		return g.decompressors
	}

	return defaultDecompressors(g.Venv.FS)
}

// skipsExtraction reports whether d has no decompressor for an archive u that the default decompressors unpack.
func skipsExtraction(u *url.URL, d map[string]getter.Decompressor) bool {
	if d == nil || !IsArchiveURL(u) {
		return false
	}

	if archive := u.Query().Get(archiveQueryKey); archive != "" {
		return d[archive] == nil
	}

	for ext := range d {
		if strings.HasSuffix(u.Path, "."+ext) {
			return false
		}
	}

	return true
}

// claimsScheme reports whether a default getter built by [NewClient] accepts requests forced to scheme.
func claimsScheme(d getter.Getter, scheme string) bool {
	switch t := d.(type) {
	case *HTTPSchemeGetter:
		return t.Scheme == scheme
	case *S3Getter:
		return scheme == SchemeS3
	case *GCSGetter:
		return scheme == SchemeGCS
	case *HgGetter:
		return scheme == SchemeHg
	case *SmbClientGetter, *SmbMountGetter:
		return scheme == SchemeSMB
	case *RegistryGetter:
		return scheme == SchemeTFR
	case *OCIGetter:
		return scheme == SchemeOCI
	}

	return false
}
