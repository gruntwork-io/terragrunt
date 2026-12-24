// Package cas implements a content-addressable storage for git content.
//
// Blobs are copied from cloned repositories to a local store, along with trees.
// When the same content is requested again, the content is read from the local store,
// avoiding the need to clone the repository or read from the network.
package cas

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"errors"

	"golang.org/x/sync/errgroup"

	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// DefaultCASCloneDepth is the default shallow clone depth for CAS (git clone --depth).
const DefaultCASCloneDepth = 1

// gitScheme is the [SourceRequest.Scheme] of sources ingested through git.
const gitScheme = "git"

// Option configures the behavior of CAS.
type Option func(*CAS)

// CloneOptions configures the behavior of a specific clone operation.
type CloneOptions struct {
	// Dir specifies the target directory for the clone.
	// If empty, uses the repository name.
	Dir string

	// Branch specifies which branch to clone.
	// If empty, uses HEAD.
	Branch string

	// SSHKey is the base64 private key git connects with. If empty, git
	// uses the SSH identity already available to it.
	SSHKey string

	// IncludedGitFiles names files from the source repository's git
	// directory to write under .git in the target directory. If empty,
	// no .git directory is written. Ingest records each file against the
	// commit on its own, so callers asking for different lists share one
	// tree and each receive only the files they named.
	IncludedGitFiles []string

	// Depth limits the clone history to the given number of commits passed to git clone --depth.
	// If zero, CAS falls back to its configured clone depth (default shallow depth 1).
	// Set to -1 for full history (Terragrunt omits --depth; git rejects --depth 0).
	Depth int

	// Mutable, when true, materializes separate writable files in the target
	// directory instead of hard links to the CAS store. The destination tree
	// becomes safe to edit without corrupting the shared store.
	Mutable bool
}

// CloneOption customizes a single [CAS.Clone] invocation. Each option
// mutates the per-call CloneOptions before the clone runs. Options are
// applied in order, so a later option overwrites fields set by an
// earlier one.
type CloneOption func(*CloneOptions)

// WithDir sets the target directory for the clone. Empty means use the
// repository name.
func WithDir(dir string) CloneOption {
	return func(o *CloneOptions) { o.Dir = dir }
}

// WithBranch sets the branch to clone. Empty means HEAD.
func WithBranch(branch string) CloneOption {
	return func(o *CloneOptions) { o.Branch = branch }
}

// WithIncludedGitFiles preserves the named files from the .git
// directory in the materialized clone.
func WithIncludedGitFiles(files []string) CloneOption {
	return func(o *CloneOptions) { o.IncludedGitFiles = files }
}

// WithDepth sets the `git clone --depth` value for this clone. Positive
// values request a shallow clone; -1 means full history (Terragrunt
// omits --depth; git rejects --depth 0). Zero falls back to the CAS-
// wide default configured via [WithCloneDepth].
func WithDepth(depth int) CloneOption {
	return func(o *CloneOptions) { o.Depth = depth }
}

// WithMutable sets [CloneOptions.Mutable].
func WithMutable(mutable bool) CloneOption {
	return func(o *CloneOptions) { o.Mutable = mutable }
}

// WithSSHKey sets [CloneOptions.SSHKey].
func WithSSHKey(encoded string) CloneOption {
	return func(o *CloneOptions) { o.SSHKey = encoded }
}

// CAS clones a git repository using content-addressable storage.
type CAS struct {
	blobStore    *Store
	treeStore    *Store
	synthStore   *Store
	gitFileStore *Store
	gitStore     *GitStore
	probeCache   *ProbeCache
	storePath    string
	cloneDepth   int
	probeTTL     time.Duration
	probeMode    ProbeMode
}

// WithStorePath specifies a custom path for the content store.
// If not set, defaults to <user cache dir>/terragrunt/cas/store,
// where the user cache dir honors XDG_CACHE_HOME on Linux and the
// platform equivalents on macOS and Windows (see os.UserCacheDir).
func WithStorePath(path string) Option {
	return func(c *CAS) {
		c.storePath = path
	}
}

// WithCloneDepth sets git clone --depth for CAS. Positive values request a
// shallow clone; -1 means full history (no --depth). Zero is invalid for git
// and is rejected by [ValidateCASCloneDepth] before reaching this option.
func WithCloneDepth(depth int) Option {
	return func(c *CAS) {
		c.cloneDepth = depth
	}
}

// WithOffline forbids every call to a remote. Probes answer from the local
// git store and the persisted probe cache regardless of TTL, and content
// the store lacks fails with [OfflineMissError] instead of being fetched.
// A source with no cheap probe, such as an SMB share, has no answer to
// serve and fails with [OfflineUnrecordableError].
// Passing this together with [WithProbeRefresh] is a caller bug that the
// CLI rejects at flag validation; here the later option wins.
func WithOffline() Option {
	return func(c *CAS) {
		c.probeMode = ProbeModeOffline
	}
}

// WithProbeRefresh ignores the persisted probe cache for this process, so
// every probe reaches the network unless it joins one already in flight.
// Answers are still recorded for later runs.
func WithProbeRefresh() Option {
	return func(c *CAS) {
		c.probeMode = ProbeModeRefresh
	}
}

// WithProbeTTL sets how long a persisted probe of a source that can change
// upstream is served without asking the remote again. Zero, the default,
// re-probes in every process so a push followed by a run sees the new
// revision. A pinned source keeps [DefaultImmutableProbeTTL] regardless.
func WithProbeTTL(ttl time.Duration) Option {
	return func(c *CAS) {
		c.probeTTL = ttl
	}
}

// New creates a new CAS instance with the given options.
func New(v *venv.Venv, opts ...Option) (*CAS, error) {
	c := &CAS{}

	for _, opt := range opts {
		opt(c)
	}

	if c.storePath == "" {
		cacheDir, err := util.EnsureCacheDir(v)
		if err != nil {
			return nil, err
		}

		c.storePath = filepath.Join(cacheDir, "cas", "store")
	}

	c.blobStore = NewStore(filepath.Join(c.storePath, "blobs"))
	c.treeStore = NewStore(filepath.Join(c.storePath, "trees"))
	c.synthStore = NewStore(filepath.Join(c.storePath, "synth", "trees"))
	c.gitFileStore = NewStore(filepath.Join(c.storePath, "gitfiles"))
	c.gitStore = NewGitStore(filepath.Join(c.storePath, "git"))
	c.probeCache = NewProbeCache(filepath.Join(c.storePath, probeCacheDirName))

	return c, nil
}

// BlobStore returns the store for blob content.
func (c *CAS) BlobStore() *Store { return c.blobStore }

// TreeStore returns the store for git-derived tree content.
func (c *CAS) TreeStore() *Store { return c.treeStore }

// SynthStore returns the store for synthetic tree content.
func (c *CAS) SynthStore() *Store { return c.synthStore }

// GitFileStore returns the store with one record per (commit, git file
// name) pair for the files [CloneOptions.IncludedGitFiles] can name. Each
// record is a single tree line pointing at the file's blob; [GitFileKey]
// derives the record key.
func (c *CAS) GitFileStore() *Store { return c.gitFileStore }

// StorePath returns the root directory containing every CAS store.
func (c *CAS) StorePath() string { return c.storePath }

// ensureStorePaths creates the store directory hierarchy on v.FS. Callers
// invoke this from any top-level entry point that may write to a store, so
// the directories appear lazily on first use rather than at construction.
func (c *CAS) ensureStorePaths(l log.Logger, v *venv.Venv) error {
	if !vfs.IsOSFS(v.FS) {
		return ErrGitStoreFSNotOS
	}

	if err := c.ensureStoreRoot(l, v); err != nil {
		return err
	}

	for _, s := range []*Store{c.blobStore, c.treeStore, c.synthStore, c.gitFileStore} {
		if err := v.FS.MkdirAll(s.Path(), storeDirPerms); err != nil {
			return fmt.Errorf("create CAS store subdirectory %s: %w", s.Path(), err)
		}
	}

	return nil
}

// ensureStoreRoot creates the store root and removes group and other access from it.
func (c *CAS) ensureStoreRoot(l log.Logger, v *venv.Venv) error {
	v.RequireGOOS()

	if err := v.FS.MkdirAll(c.storePath, storeDirPerms); err != nil {
		return fmt.Errorf("create CAS store path: %w", err)
	}

	// Windows directories carry no POSIX mode bits.
	if v.Platform.GOOS == WindowsOS {
		return nil
	}

	info, err := v.FS.Stat(c.storePath)
	if err != nil {
		return fmt.Errorf("stat CAS store path: %w", err)
	}

	mode := info.Mode().Perm()
	if mode&^storeDirPerms == 0 {
		return nil
	}

	if err := v.FS.Chmod(c.storePath, mode&storeDirPerms); err != nil {
		warnStoreMode(l, fmt.Sprintf(
			"Failed to restrict CAS store %s to its owner: %v. "+
				"Make the user who runs Terragrunt the owner of the store, on a filesystem that permits chmod, to fix it.",
			c.storePath, err,
		))

		return nil
	}

	info, err = v.FS.Stat(c.storePath)
	if err != nil {
		return fmt.Errorf("stat CAS store path: %w", err)
	}

	if info.Mode().Perm()&^storeDirPerms != 0 {
		warnStoreMode(l, fmt.Sprintf(
			"CAS store %s keeps mode %s because its filesystem ignores chmod. "+
				"Move the user cache directory to a filesystem that applies file modes to fix it.",
			c.storePath, info.Mode().Perm(),
		))
	}

	return nil
}

// storeModeWarnings holds every message [warnStoreMode] logged in this process.
var storeModeWarnings sync.Map

// warnStoreMode logs msg at most once per process.
func warnStoreMode(l log.Logger, msg string) {
	if _, logged := storeModeWarnings.LoadOrStore(msg, struct{}{}); logged {
		return
	}

	l.Warn(msg)
}

// GitResolver is a [SourceResolver] for git URLs.
//
// Branch travels as a field rather than as a URL query parameter so
// SCP-form URLs (`git@host:path`) reach git intact: net/url.Parse
// rejects SCP form, so any encoding scheme that round-trips through
// it silently loses the branch.
type GitResolver struct {
	// Venv supplies the executor Probe derives its git runner from. Required.
	Venv *venv.Venv
	// Logger receives probe-cache diagnostics. Required when Cache is set.
	Logger log.Logger
	// Store enables an offline fast path: a commit-form
	// [GitResolver.Branch] is checked against the local store before
	// reaching ls-remote, in the shapes [GitResolver.storeProbe]
	// accepts. When nil, every Probe runs ls-remote.
	Store *GitStore
	// Cache persists ls-remote answers across processes. When nil no
	// answer is recorded or served; the in-process flight still applies.
	Cache *ProbeCache
	// Branch is the ref to query. Empty means HEAD.
	Branch string
	// SSHKey is the base64 private key ls-remote connects with. Empty
	// means the SSH identity already available to git.
	SSHKey string
	// fetchRef is the full ref name Probe matched, such as
	// refs/tags/v1.2.3. It is empty when Probe answered without one.
	fetchRef string
	// MutableTTL is how long a persisted probe for a branch, HEAD, or a
	// tag that is not a version is served without ls-remote. Zero means
	// every process re-probes. See [ProbeTTL].
	MutableTTL time.Duration
	// Mode selects between the network and the persisted cache.
	Mode ProbeMode
}

// probeResult is what one probe flight delivers to every caller that
// joined it.
type probeResult struct {
	key      string
	fetchRef string
	origin   probeOrigin
}

// Scheme returns "git".
func (r *GitResolver) Scheme() string { return gitScheme }

// Pinned always reports false. Git decides immutability after probing,
// from the ref git fetch selects rather than the ref that was asked for
// (see [GitResolver.recordProbe]), so it has no pre-probe answer to give.
// Nothing consults it: [CAS.Clone] asks for [ProbeCachedByResolver].
func (r *GitResolver) Pinned(_ redact.URL) bool { return false }

// Probe returns the commit SHA for r.Branch (HEAD when empty). The
// returned SHA is the cache key verbatim and doubles as the git
// object name the fetcher consumes.
//
// `git ls-remote` is authoritative; ls-remote misses (the caller
// supplied a commit-form ref directly) surface as
// [ErrNoVersionMetadata] so the fetcher canonicalizes via rev-parse.
// When [GitResolver.Store] is set, a commit r.Branch names that the
// store already holds short-circuits ls-remote (see
// [GitResolver.storeProbe]). Concurrent probes of the same (URL, ref)
// anywhere in the process share one ls-remote, and a persisted answer
// within its TTL (see [ProbeTTL]) skips ls-remote entirely.
//
// Returns the [NewGitStoreVenv] error when the store would be consulted and
// r.Venv cannot back it.
func (r *GitResolver) Probe(ctx context.Context, u redact.URL) (string, error) {
	hash, ok, err := r.storeProbe(ctx, u)
	if err != nil {
		return "", err
	}

	if ok {
		recordProbeOrigin(ctx, probeOriginGitStore)

		return hash, nil
	}

	res, err := flights.probe.do(ctx, r.flightKey(u), func(ctx context.Context) (probeResult, error) {
		return r.probeUncoalesced(ctx, u)
	})
	if err != nil {
		return "", err
	}

	recordProbeOrigin(ctx, res.origin)

	r.fetchRef = res.fetchRef

	return res.key, nil
}

// fetchName returns the ref name to fetch for r.Branch. It is the full ref
// Probe matched when Probe recorded one, and the short name otherwise.
func (r *GitResolver) fetchName() string {
	if r.fetchRef != "" {
		return r.fetchRef
	}

	return probeRefName(r.Branch)
}

// storeProbe answers from the local bare repository when it already
// holds the commit r.Branch names.
//
// Online only a full-length SHA is offered to the store, so a hex-named
// branch keeps tracking its remote tip instead of freezing at the first
// commit its name prefixed. Offline there is no tip to track and the
// only other outcome is [OfflineMissError], so an abbreviated SHA is
// offered too; [GitStore.ProbeCachedCommit] rejects a name that resolved
// through ref lookup on its own.
func (r *GitResolver) storeProbe(ctx context.Context, u redact.URL) (string, bool, error) {
	if r.Store == nil {
		return "", false, nil
	}

	if !looksLikeFullSHA(r.Branch) && r.Mode != ProbeModeOffline {
		return "", false, nil
	}

	gv, err := NewGitStoreVenv(r.Venv)
	if err != nil {
		return "", false, err
	}

	hash, ok := r.Store.ProbeCachedCommit(ctx, gv, u, r.Branch)

	return hash, ok, nil
}

// flightKey identifies the probe of u for r.Branch and r.SSHKey within
// the process. See [probeFlightKey] for how the key is built.
func (r *GitResolver) flightKey(u redact.URL) string {
	root := ""
	if r.Cache != nil {
		root = r.Cache.RootPath()
	}

	return probeFlightKey(root, u, r.Branch) + sshKeyFlightScope(r.SSHKey)
}

// probeFlightKey identifies the probe of u for ref within the process.
// It carries the cache root because the flight records its answer there,
// and probes over different stores must each record their own. The URL's
// userinfo is dropped so the flights line up with the partition
// [ProbeCache.EntryPath] records under: two units reaching one source
// through different credentials share an answer here for the same reason
// they share the persisted one.
func probeFlightKey(cacheRoot string, u redact.URL, ref string) string {
	return cacheRoot + "\x00" + u.WithoutUserinfo() + "\x00" + ref
}

// probeUncoalesced answers one probe from the persisted cache or, when
// the mode allows it, from ls-remote, recording a fresh network answer
// for later processes.
func (r *GitResolver) probeUncoalesced(ctx context.Context, u redact.URL) (probeResult, error) {
	if entry, ok := r.cachedProbe(u); ok {
		res := probeResult{key: entry.Key, origin: probeOriginProbeCache}

		if rule, ok := git.ParseFetchRule(entry.FetchRule); ok {
			res.fetchRef = rule.Expand(probeRefName(r.Branch))
		}

		return res, nil
	}

	if r.Mode == ProbeModeOffline {
		return probeResult{}, &OfflineMissError{Source: u, Ref: probeRefName(r.Branch)}
	}

	results, err := withSSHKey(ctx, r.Venv, r.SSHKey, func(v *venv.Venv) (_ []git.LsRemoteResult, err error) {
		runner, err := git.NewGitRunner(v)
		if err != nil {
			return nil, err
		}

		runner, cleanup, err := runner.OutsideRepo(v)
		if err != nil {
			return nil, err
		}

		defer func() {
			err = errors.Join(err, cleanup())
		}()

		return runner.LsRemote(ctx, u.Reveal(), r.Branch)
	})
	if err != nil {
		if errors.Is(err, git.ErrNoMatchingReference) {
			return probeResult{}, ErrNoVersionMetadata
		}

		return probeResult{}, err
	}

	match, rule, ok := git.FetchMatch(results, probeRefName(r.Branch))
	if !ok {
		return probeResult{}, ErrNoVersionMetadata
	}

	r.recordProbe(u, match, rule)

	return probeResult{key: match.Hash, fetchRef: match.Ref, origin: probeOriginLsRemote}, nil
}

// cachedProbe returns the persisted answer for u when the mode and
// TTL allow serving it.
func (r *GitResolver) cachedProbe(u redact.URL) (ProbeEntry, bool) {
	if r.Cache == nil || r.Mode == ProbeModeRefresh {
		return ProbeEntry{}, false
	}

	entry, ok := r.Cache.Lookup(r.Venv.FS, u, r.Branch)
	if !ok || !looksLikeFullSHA(entry.Key) {
		return ProbeEntry{}, false
	}

	if r.Mode == ProbeModeOffline {
		return entry, true
	}

	ttl := ProbeTTL(&entry, r.MutableTTL)
	if ttl <= 0 || time.Since(entry.ProbedAt) >= ttl {
		return ProbeEntry{}, false
	}

	return entry, true
}

// recordProbe persists a network answer. A failed write costs only the
// next process a probe, so it is logged rather than failing a probe that
// already succeeded.
func (r *GitResolver) recordProbe(u redact.URL, res git.LsRemoteResult, rule git.FetchRule) {
	if r.Cache == nil {
		return
	}

	// Immutability follows the ref git fetch selects, not the name asked
	// for: v1.2.3 can name a branch when no tag of that name exists, and
	// that branch must keep re-probing like any other.
	entry := ProbeEntry{
		ProbedAt:  time.Now(),
		Key:       res.Hash,
		Immutable: IsSemverTag(res.Ref),
		FetchRule: string(rule),
	}

	if err := r.Cache.Store(r.Venv.FS, u, r.Branch, &entry); err != nil {
		r.Logger.Debugf("cas: probe cache write for %s failed: %v", u, err)
	}
}

// newGitResolver builds the [GitResolver] for branch and sshKey with this
// CAS's stores, probe cache, and mode.
func (c *CAS) newGitResolver(l log.Logger, v *venv.Venv, branch, sshKey string) *GitResolver {
	return &GitResolver{
		Venv:       v,
		Logger:     l,
		Store:      c.gitStore,
		Cache:      c.probeCache,
		Branch:     branch,
		SSHKey:     sshKey,
		MutableTTL: c.probeTTL,
		Mode:       c.probeMode,
	}
}

// Clone fetches u into the target directory through the CAS, using a
// [GitResolver] for the probe and ingesting via `git ls-tree -r` /
// `git cat-file` so the native git blob and tree formats reach the
// stores intact. Callers customize the clone by passing options such as
// [WithDir], [WithBranch], or [WithDepth]; calling Clone with no
// options runs against the zero CloneOptions.
//
// Requires v.FS for store I/O and v.Exec for the git runner the
// underlying clone derives. Panics with [venv.ErrVenvFSUnset] or
// [venv.ErrVenvExecUnset] if either is unset.
// Panics with [venv.ErrVenvGOOSUnset] if v.Platform.GOOS is unset.
func (c *CAS) Clone(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	u redact.URL,
	options ...CloneOption,
) error {
	v.RequireFS()
	v.RequireExec()

	opts := CloneOptions{}
	for _, opt := range options {
		opt(&opts)
	}

	clonedOpts := opts
	clonedOpts.Dir = c.prepareTargetDirectory(opts.Dir, u)

	resolver := c.newGitResolver(l, v, opts.Branch, opts.SSHKey)

	_, err := c.FetchSource(ctx, l, v, &clonedOpts, SourceRequest{
		Scheme:       gitScheme,
		URL:          u,
		Resolver:     resolver,
		Fetch:        c.gitFetcher(u, &opts, resolver),
		Attrs:        map[string]any{"branch": opts.Branch},
		ProbeCaching: ProbeCachedByResolver,
	})

	return err
}

// EnsureBlob stores the blob named by hash unless the store already has
// it, streaming its content straight from batch into a temp file in the
// store instead of going through [Content.Store]. The stored blob takes the
// git tree mode with the write bits cleared, so the default-link path can
// hardlink it without changing whether it is executable.
func (c *CAS) EnsureBlob(
	v *venv.Venv,
	batch *git.CatFileBatch,
	hash string,
	gitPerm os.FileMode,
) error {
	v.RequireGOOS()

	needsWrite, unlock := c.blobStore.EnsureWithWait(v, hash)
	defer unlock()

	if !needsWrite {
		return nil
	}

	// Symlink entries (git mode 120000) have no permission bits, but the blob
	// stores the link target string and must stay readable so linkTree can
	// resolve the symlink at materialization time.
	storedPerm := gitPerm.Perm() &^ WriteBitMask
	if storedPerm == 0 {
		storedPerm = StoredFilePerms
	}

	return NewContent(c.blobStore).writeObject(v, hash, storedPerm, func(f vfs.File) error {
		if err := batch.ReadBlob(hash, f); err != nil {
			return err
		}

		if v.Platform.GOOS == WindowsOS {
			return f.Sync()
		}

		return nil
	})
}

// gitFetcher returns a SourceFetcher that ingests through the git-native
// path (cat-file + ls-tree). A non-empty suggestedKey is the canonical
// commit SHA from ls-remote; empty means ls-remote produced no match and
// rev-parse against the central GitStore canonicalizes the user ref after
// fetching. A fetch of a probed ref asks for the ref name resolver matched.
func (c *CAS) gitFetcher(u redact.URL, opts *CloneOptions, resolver *GitResolver) SourceFetcher {
	return func(
		ctx context.Context,
		l log.Logger,
		v *venv.Venv,
		suggestedKey string,
		mode IngestMode,
	) (string, error) {
		var ref resolvedRef
		if suggestedKey != "" {
			ref = &symbolicRef{URL: u, Branch: opts.Branch, FetchRef: resolver.fetchName(), Hash: suggestedKey}
		} else {
			ref = &commitRef{URL: u, RawRef: opts.Branch}
		}

		return c.populateTreeFromRef(ctx, l, v, opts, ref, mode)
	}
}

// populateTreeFromRef returns the canonical commit hash for ref, ingesting
// its tree and opts.IncludedGitFiles when the store lacks either.
// Concurrent ingests of the same ref and list anywhere in the process
// share one flight; the flight runs with the first caller's logger, venv,
// and clone options, and later callers only wait for what it stores.
//
// Under [IngestRepair] the store hit is passed over, so the tree is
// ingested again and the objects it names are written back.
func (c *CAS) populateTreeFromRef(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *CloneOptions,
	ref resolvedRef,
	mode IngestMode,
) (string, error) {
	if hash := ref.knownHash(); mode.trustsStoreHits() && hash != "" && !c.needsIngest(v, hash, opts) {
		return hash, nil
	}

	if c.probeMode == ProbeModeOffline {
		url, requested := ref.origin()

		return "", &OfflineMissError{Source: url, Ref: probeRefName(requested)}
	}

	return flights.ingest.do(ctx, c.ingestFlightKey(ref, mode, opts), func(ctx context.Context) (string, error) {
		return withSSHKey(ctx, v, opts.SSHKey, func(v *venv.Venv) (string, error) {
			return c.ingestRef(ctx, l, v, opts, ref, mode)
		})
	})
}

// ingestFlightKey identifies what an ingest writes into this store: the
// tree for the commit hash when it is already known, otherwise for the
// (URL, ref) pair that will resolve to it, plus the records for
// opts.IncludedGitFiles. The list is part of the key because a caller
// joining a flight only waits for it, so a flight run with another
// caller's list would leave the joiner's .git files unrecorded.
//
// The mode is part of the key because a repair that joined a cached
// ingest would get back an ingest that trusted the store hit the repair
// was started to correct.
//
// opts.SSHKey is part of the key because the flight fetches as the caller
// that started it, and a joiner must not fail on someone else's credentials.
func (c *CAS) ingestFlightKey(ref resolvedRef, mode IngestMode, opts *CloneOptions) string {
	scope := c.storePath + "\x00" + strconv.Itoa(int(mode)) + sshKeyFlightScope(opts.SSHKey)
	files := "\x00files\x00" + strings.Join(opts.IncludedGitFiles, "\x00")

	if hash := ref.knownHash(); hash != "" {
		return scope + "\x00commit\x00" + hash + files
	}

	url, requested := ref.origin()

	return scope + "\x00ref\x00" + url.Reveal() + "\x00" + requested + files
}

// ingestRef dispatches by ref kind to the populate that fills the store.
// Returns the canonical commit hash.
func (c *CAS) ingestRef(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *CloneOptions,
	ref resolvedRef,
	mode IngestMode,
) (string, error) {
	switch ref := ref.(type) {
	case *symbolicRef:
		if err := c.populateTreeFromSymbolicRef(ctx, l, v, opts, ref, mode); err != nil {
			return "", err
		}

		return ref.Hash, nil

	case *commitRef:
		return c.populateTreeFromCommitRef(ctx, l, v, opts, ref, mode)

	default:
		return "", fmt.Errorf("unsupported resolved ref type %T", ref)
	}
}

// populateTreeFromSymbolicRef stores the tree and reachable blobs
// for ref.Hash in the CAS. Tries the central [GitStore] first; on
// any error from it, logs a warning and falls back to fetching
// ref.FetchRef into a temporary bare repository.
func (c *CAS) populateTreeFromSymbolicRef(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *CloneOptions,
	ref *symbolicRef,
	mode IngestMode,
) error {
	gv, err := NewGitStoreVenv(v)
	if err != nil {
		return err
	}

	depth := resolveCloneDepth(opts.Depth, c.cloneDepth)

	repo, err := c.gitStore.EnsureRef(ctx, l, gv, ref.URL, ref.FetchRef, ref.Hash, depth)
	if err == nil {
		defer repo.Release(l)

		runner := gv.runner.WithWorkDir(repo.Path)

		return c.storeRootTreeFrom(ctx, l, v, runner, ref.URL, ref.Hash, opts, mode)
	}

	l.Warnf(
		"central git store unavailable for %s, falling back to temporary clone: %v",
		ref.URL,
		err,
	)
	RecordFallback(ctx, l, FallbackReasonGitStoreUnavailable, map[string]any{"url": ref.URL})

	tempDir, cleanup, err := c.makeFallbackCloneDir(l, v)
	if err != nil {
		return err
	}

	defer cleanup()

	runner := gv.runner.WithWorkDir(tempDir)

	if err := runner.InitBare(ctx); err != nil {
		return err
	}

	if err := runner.Fetch(ctx, ref.URL.Reveal(), ref.FetchRef, depth); err != nil {
		return err
	}

	return c.storeRootTreeFrom(ctx, l, v, runner, ref.URL, ref.Hash, opts, mode)
}

// populateTreeFromCommitRef resolves ref via [GitStore.EnsureCommit]
// (a cache miss fetches through [fetchPinnedCommit]) and stores its tree
// in the CAS. Returns the canonical commit hash. Falls back to a
// temporary bare clone if the central [GitStore] is unavailable.
func (c *CAS) populateTreeFromCommitRef(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *CloneOptions,
	ref *commitRef,
	mode IngestMode,
) (string, error) {
	gv, err := NewGitStoreVenv(v)
	if err != nil {
		return "", err
	}

	repo, err := c.gitStore.EnsureCommit(ctx, l, gv, ref.URL, ref.RawRef, ref.Hash)
	if err == nil {
		defer repo.Release(l)

		if mode.trustsStoreHits() && !c.needsIngest(v, repo.Hash, opts) {
			return repo.Hash, nil
		}

		runner := gv.runner.WithWorkDir(repo.Path)

		if err := c.storeRootTreeFrom(ctx, l, v, runner, ref.URL, repo.Hash, opts, mode); err != nil {
			return "", err
		}

		return repo.Hash, nil
	}

	if errors.Is(err, git.ErrNoMatchingReference) {
		return "", err
	}

	l.Warnf(
		"central git store unavailable for %s, falling back to temporary clone: %v",
		ref.URL,
		err,
	)
	RecordFallback(ctx, l, FallbackReasonGitStoreUnavailable, map[string]any{"url": ref.URL})

	tempDir, cleanup, err := c.makeFallbackCloneDir(l, v)
	if err != nil {
		return "", err
	}

	defer cleanup()

	runner := gv.runner.WithWorkDir(tempDir)

	if err := runner.Clone(ctx, ref.URL.Reveal(), true, 0, ""); err != nil {
		return "", err
	}

	canonicalHash, err := runner.RevParseCommit(ctx, ref.RawRef)
	if err != nil {
		if errors.Is(err, git.ErrUnknownRevision) {
			return "", &git.WrappedError{
				Op:      "git_clone_resolve",
				Context: fmt.Sprintf("%q in %s", ref.RawRef, ref.URL),
				Err:     git.ErrNoMatchingReference,
			}
		}

		return "", err
	}

	if mode.trustsStoreHits() && !c.needsIngest(v, canonicalHash, opts) {
		return canonicalHash, nil
	}

	if err := c.storeRootTreeFrom(ctx, l, v, runner, ref.URL, canonicalHash, opts, mode); err != nil {
		return "", err
	}

	return canonicalHash, nil
}

// makeFallbackCloneDir creates a temporary directory for a bare clone
// fallback and returns a cleanup function that removes it.
func (c *CAS) makeFallbackCloneDir(l log.Logger, v *venv.Venv) (string, func(), error) {
	tempDir, err := vfs.MkdirTemp(v.FS, "", "terragrunt-cas-fallback-")
	if err != nil {
		return "", nil, fmt.Errorf(
			"create fallback clone dir: %w",
			errors.Join(ErrFallbackCloneDir, err),
		)
	}

	cleanup := func() {
		if rmErr := v.FS.RemoveAll(tempDir); rmErr != nil {
			l.Warnf("cleanup error: %v", rmErr)
		}
	}

	return tempDir, cleanup, nil
}

func resolveCloneDepth(optDepth, casDepth int) int {
	depth := optDepth
	if depth == 0 {
		depth = casDepth
	}

	if depth == 0 {
		depth = DefaultCASCloneDepth
	}

	if depth < 0 {
		depth = 0
	}

	return depth
}

func (c *CAS) prepareTargetDirectory(dir string, u redact.URL) string {
	targetDir := dir
	if targetDir == "" {
		targetDir = git.ExtractRepoName(u.Reveal())
	}

	return filepath.Clean(targetDir)
}

// resolvedRef is a sealed sum type returned by [CAS.resolveReference]:
// [symbolicRef] when ls-remote canonicalized the input, [commitRef]
// otherwise.
type resolvedRef interface {
	CommitHash() string
	// knownHash returns the canonical commit hash when resolution already
	// produced one, and "" when only a fetch can produce it.
	knownHash() string
	// origin returns the remote URL and the ref the caller asked for.
	origin() (url redact.URL, ref string)
}

// symbolicRef carries an ls-remote-resolved branch, tag, or HEAD.
type symbolicRef struct {
	URL      redact.URL
	Branch   string // ref name the caller asked for
	FetchRef string // ref name handed to git fetch
	Hash     string // canonical commit hash
}

// CommitHash returns the canonical commit hash ls-remote resolved.
func (r *symbolicRef) CommitHash() string { return r.Hash }

func (r *symbolicRef) knownHash() string { return r.Hash }

func (r *symbolicRef) origin() (redact.URL, string) { return r.URL, r.Branch }

// commitRef carries a ref ls-remote did not canonicalize. The central git
// store resolves it later via rev-parse, fetching through
// [fetchPinnedCommit] on a cache miss.
type commitRef struct {
	// URL is the remote repository URL.
	URL redact.URL
	// RawRef is the user-supplied ref. Any form `git rev-parse` accepts
	// works (full SHA, abbreviated SHA, name ls-remote did not match).
	RawRef string
	// Hash is the canonical SHA when [GitStore.ProbeCachedCommit]
	// resolved RawRef locally before reaching ls-remote; empty
	// otherwise. Lets downstream code skip a redundant rev-parse.
	Hash string
}

// CommitHash returns the user-supplied ref, not r.Hash. Stacks key the
// CAS on this value, and the key must not depend on whether the central
// git store happened to have the commit cached.
func (r *commitRef) CommitHash() string { return r.RawRef }

func (r *commitRef) knownHash() string { return r.Hash }

func (r *commitRef) origin() (redact.URL, string) { return r.URL, r.RawRef }

// resolveReference resolves branch into a [resolvedRef] via [GitResolver].
//
// Full-length SHAs (40 or 64 hex chars) are checked against the local git
// store first so previously-cloned commits resolve offline; online an
// abbreviated SHA skips that check to avoid mistaking a hex-named branch
// tip for the SHA prefix and freezing the branch at its first-fetched tip
// (see [looksLikeFullSHA]). Offline there is no moving tip to track and
// the alternative is a failed run, so the store answers an abbreviated
// SHA too, still as a [commitRef] so the stack key stays the ref the user
// wrote.
func (c *CAS) resolveReference(
	ctx context.Context,
	l log.Logger,
	gv *GitStoreVenv,
	u redact.URL,
	branch, sshKey string,
) (resolvedRef, error) {
	if looksLikeFullSHA(branch) || c.probeMode == ProbeModeOffline {
		if hash, ok := c.gitStore.ProbeCachedCommit(ctx, gv, u, branch); ok {
			return &commitRef{URL: u, RawRef: branch, Hash: hash}, nil
		}
	}

	resolver := c.newGitResolver(l, gv.v, branch, sshKey)

	key, err := resolver.Probe(ctx, u)
	if err != nil {
		if errors.Is(err, ErrNoVersionMetadata) {
			return &commitRef{URL: u, RawRef: branch}, nil
		}

		return nil, err
	}

	return &symbolicRef{URL: u, Branch: branch, FetchRef: resolver.fetchName(), Hash: key}, nil
}

// looksLikeFullSHA reports whether s is exactly 40 or 64 hex characters,
// the canonical lengths for SHA-1 and SHA-256 commit hashes. Abbreviations
// are intentionally rejected; see the offline-probe rationale on
// [CAS.resolveReference].
func looksLikeFullSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}

	_, err := hex.DecodeString(s)

	return err == nil
}

// storeRootTreeFrom reads the recursive tree at hash from the supplied
// runner's working repository and stores its tree and reachable blobs in
// the CAS, then records each of opts.IncludedGitFiles against hash. The
// runner must already have its WorkDir pointed at a bare repo (or
// worktree) that contains the requested object. u is the remote the
// repository came from; submodule ingestion resolves relative .gitmodules
// URLs against it.
func (c *CAS) storeRootTreeFrom(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	runner *git.GitRunner,
	u redact.URL,
	hash string,
	opts *CloneOptions,
	mode IngestMode,
) error {
	tree, err := runner.LsTreeRecursive(ctx, hash)
	if err != nil {
		return err
	}

	if err = c.storeTreeRecursive(ctx, l, v, runner, u, hash, tree, mode); err != nil {
		return err
	}

	return c.storeIncludedGitFiles(l, v, runner.WorkDir, hash, opts.IncludedGitFiles)
}

// needsIngest reports whether the store lacks the tree at hash or a
// record for any of opts.IncludedGitFiles against it. Checking the tree
// alone would let an earlier ingest with a shorter list short-circuit a
// later caller out of the .git files it asked for.
func (c *CAS) needsIngest(v *venv.Venv, hash string, opts *CloneOptions) bool {
	if c.treeStore.NeedsWrite(v, hash) {
		return true
	}

	for _, name := range opts.IncludedGitFiles {
		if c.gitFileStore.NeedsWrite(v, GitFileKey(hash, name)) {
			return true
		}
	}

	return false
}

// storeIncludedGitFiles copies each named file from the git directory
// at repoDir into the blob store and records it against hash. Names
// already recorded are skipped, so a later caller with a longer list
// only adds the files the earlier ingest did not cover. The record is
// written after the blob so a record hit implies the blob is present.
func (c *CAS) storeIncludedGitFiles(
	l log.Logger,
	v *venv.Venv,
	repoDir, hash string,
	names []string,
) error {
	blobContent := NewContent(c.blobStore)
	recordContent := NewContent(c.gitFileStore)

	for _, name := range names {
		key := GitFileKey(hash, name)
		if !c.gitFileStore.NeedsWrite(v, key) {
			continue
		}

		srcPath := filepath.Join(repoDir, name)

		info, err := v.FS.Stat(srcPath)
		if err != nil {
			return err
		}

		if info.IsDir() {
			return &WrappedError{Op: "store_git_file", Path: srcPath, Err: ErrIncludedGitFileIsDir}
		}

		blobHash, err := hashFileAlg(v.FS, srcPath, HashSHA1)
		if err != nil {
			return err
		}

		if err := blobContent.EnsureCopy(l, v, blobHash, srcPath); err != nil {
			return err
		}

		record := fmt.Appendf(nil, "%06o blob %s\t%s\n", info.Mode().Perm(), blobHash, name)

		if err := recordContent.EnsureWithWait(l, v, key, record, StoredFilePerms); err != nil {
			return err
		}
	}

	return nil
}

// GitFileKey returns the [CAS.GitFileStore] key for the git directory
// file name recorded against the commit at hash.
func GitFileKey(hash, name string) string {
	h := sha256.New()
	h.Write([]byte("gitfile\x00"))
	h.Write([]byte(hash))
	h.Write([]byte{0})
	h.Write([]byte(name))

	return hex.EncodeToString(h.Sum(nil))
}

// storeTreeRecursive stores a tree fetched from git ls-tree -r. The tree
// object is written last so a tree-store hit implies every blob and
// submodule tree it references is already present.
//
// [IngestRepair] is what to pass once that implication has been shown
// false. The listing is walked again and every object it names that the
// store lacks is written, so a store missing one blob is read back out of
// the repository one blob at a time, not wholesale.
func (c *CAS) storeTreeRecursive(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	runner *git.GitRunner,
	u redact.URL,
	hash string,
	tree *git.Tree,
	mode IngestMode,
) error {
	if mode.trustsStoreHits() && !c.treeStore.NeedsWrite(v, hash) {
		return nil
	}

	if err := c.storeBlobs(ctx, v, runner, tree.Entries()); err != nil {
		return err
	}

	if err := c.storeSubmodules(ctx, l, v, runner, u, tree, mode); err != nil {
		return err
	}

	treeContent := NewContent(c.treeStore)
	if err := treeContent.EnsureWithWait(l, v, hash, tree.Data(), StoredFilePerms); err != nil {
		return err
	}

	return nil
}

// storeBlobs stores blobs in the CAS. Gitlink entries (type "commit")
// name objects that live in another repository entirely, so only blob
// entries are written. Submodule contents arrive via
// [CAS.storeSubmodules]. Every blob the store lacks is read through a
// `git cat-file --batch` process, started only when there is something to
// read.
//
// The pending blobs are split across [BlobShards] shards, which overlaps
// the store's own writes. Shards never outnumber the blobs they serve,
// so a small tree still starts a single git process.
func (c *CAS) storeBlobs(
	ctx context.Context,
	v *venv.Venv,
	runner *git.GitRunner,
	entries []git.TreeEntry,
) error {
	pending := c.blobsNeedingWrite(v, entries)
	if len(pending) == 0 {
		return nil
	}

	shards := BlobShards(v.FS, c.storePath, len(pending))

	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(shards)

	for shard := range shards {
		g.Go(func() error {
			return c.storeBlobShard(ctx, v, runner, pending, shard, shards)
		})
	}

	return g.Wait()
}

// overlayIngestShards is what ingest peaks at on overlayfs, well under
// the sixteen concurrent writers that filesystem absorbs for a walk.
//
// ext4 runs this same subprocess-per-shard workload fastest
// at 16 shards on 2, 4, 8 and 16 cores, and overlayfs stays at
// four across the same range.
const overlayIngestShards = 4

// BlobShards reports how many shards ingest should split pending blobs
// across when the store lives at storePath on fsys, never more than
// there are blobs to serve.
func BlobShards(fsys vfs.FS, storePath string, pending int) int {
	kind := vfs.DetectFSKind(fsys, storePath)

	shards := vfs.FSWorkersForKind(kind)
	if kind == vfs.FSOverlay {
		shards = overlayIngestShards
	}

	return min(shards, pending)
}

// storeBlobShard stores the pending blobs at every index congruent to
// shard modulo shards. A batch answers requests in order on one pair of
// pipes, so it serves a single goroutine. Each shard therefore starts and
// closes its own.
func (c *CAS) storeBlobShard(
	ctx context.Context,
	v *venv.Venv,
	runner *git.GitRunner,
	pending []git.TreeEntry,
	shard int,
	shards int,
) (err error) {
	batch, err := runner.StartCatFileBatch(ctx)
	if err != nil {
		return err
	}

	defer func() {
		err = errors.Join(err, batch.Close())
	}()

	for i := shard; i < len(pending); i += shards {
		entry := pending[i]
		if err := c.EnsureBlob(v, batch, entry.Hash, gitFilePerm(entry.Mode)); err != nil {
			return err
		}
	}

	return nil
}

// blobsNeedingWrite filters entries down to the blobs the store lacks.
func (c *CAS) blobsNeedingWrite(v *venv.Venv, entries []git.TreeEntry) []git.TreeEntry {
	var pending []git.TreeEntry

	for _, entry := range entries {
		if entry.Type != git.EntryTypeBlob {
			continue
		}

		if !c.blobStore.NeedsWrite(v, entry.Hash) {
			continue
		}

		pending = append(pending, entry)
	}

	return pending
}

// storeSubmodules ingests the repositories behind gitlink entries so the
// materializer can later link each submodule's tree by its pinned commit
// hash, which is exactly the key the recursive ingest stores it under.
// Submodule URLs come from the tree's .gitmodules blob, with relative
// URLs resolved against u. Recursion bottoms out naturally: nested
// gitlinks pin commits by hash, and a hash cycle cannot be constructed.
//
// Gitlinks without a .gitmodules entry (the shape left behind by
// accidentally committing a nested repository) are skipped, and
// materialization leaves an empty directory for them, matching
// `git clone`.
func (c *CAS) storeSubmodules(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	runner *git.GitRunner,
	u redact.URL,
	tree *git.Tree,
	mode IngestMode,
) error {
	var gitlinks []git.TreeEntry

	for _, entry := range tree.Entries() {
		if entry.Type == git.EntryTypeCommit {
			gitlinks = append(gitlinks, entry)
		}
	}

	if len(gitlinks) == 0 {
		return nil
	}

	urls, err := submoduleURLs(ctx, runner, tree)
	if err != nil {
		return err
	}

	for _, entry := range gitlinks {
		subURL, ok := urls[entry.Path]
		if !ok {
			l.Debugf(
				"cas: gitlink %s has no .gitmodules entry, leaving an empty directory",
				entry.Path,
			)

			continue
		}

		resolvedURL := redact.NewURL(git.ResolveSubmoduleURL(u.Reveal(), subURL))

		ref := &commitRef{URL: resolvedURL, RawRef: entry.Hash, Hash: entry.Hash}
		if _, err := c.populateTreeFromRef(ctx, l, v, &CloneOptions{}, ref, mode); err != nil {
			return fmt.Errorf("fetch submodule %s from %s: %w", entry.Path, resolvedURL, err)
		}
	}

	return nil
}

// submoduleURLs reads the submodule path → URL table from the tree's
// .gitmodules blob. A tree without one yields an empty table.
func submoduleURLs(
	ctx context.Context,
	runner *git.GitRunner,
	tree *git.Tree,
) (map[string]string, error) {
	for _, entry := range tree.Entries() {
		if entry.Path == git.GitmodulesPath && entry.Type == git.EntryTypeBlob {
			return runner.SubmoduleURLs(ctx, entry.Hash)
		}
	}

	return nil, nil
}
