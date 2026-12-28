package cas

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/internal/spinner"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

const (
	gitStoreURLHashLen = 16
	// gitStoreURLHashAlgorithm names the per-URL directories under git/.
	gitStoreURLHashAlgorithm = HashSHA256
	// gitStoreLockTimeout bounds how long EnsureRef waits for the per-URL
	// lock before giving up and letting the caller fall back to a temporary
	// clone. Generous enough to outlast a typical fetch, short enough that a
	// hung holder does not stall every concurrent unit indefinitely.
	gitStoreLockTimeout = 5 * time.Minute
	// pinnedCommitDepth is the history depth requested when asking a remote
	// for one commit by its object name. The stored tree is read with
	// ls-tree and cat-file, neither of which needs a parent.
	pinnedCommitDepth = 1
	// allRefsRefspec fetches every branch and tag with full history. It is
	// the fallback for commits a bare object name cannot reach.
	allRefsRefspec = "+refs/*:refs/*"
	// fullHistoryDepth tells [git.GitRunner.Fetch] to omit --depth.
	fullHistoryDepth = 0
	// gitStoreRepoDir names the bare repository under a per-URL directory.
	gitStoreRepoDir = "repo"
	// allRefsPattern makes [git.GitRunner.LsRemote] list every ref.
	allRefsPattern = "*"
)

// commitFetchPath names the fetch that brought a pinned commit into a
// per-URL bare repository. It is set as the git_store_commit_fetch span
// attribute and logged at debug level, so a remote that refuses bare object
// names shows up as full_refs fetches.
type commitFetchPath string

const (
	// commitFetchShallowSHA reports that the remote served the commit on
	// its own at [pinnedCommitDepth].
	commitFetchShallowSHA commitFetchPath = "shallow_sha"

	// commitFetchFullRefs reports that the commit arrived only after
	// fetching every ref with full history.
	commitFetchFullRefs commitFetchPath = "full_refs"
)

// GitStore keeps one bare git repository per remote URL on disk so CAS cache
// misses can issue an incremental fetch instead of a fresh shallow clone.
//
// Git cannot fetch between repositories of different object formats, so the
// repository takes the format of its remote. When the one on disk has another
// format, because the remote was recreated or an earlier Terragrunt chose the
// format without asking, the store adds a second repository beside it (see
// [repoSession.open]). The first stays, as it can hold commits the remote no
// longer serves and lock-free readers may have it open.
//
// Each per-URL directory is gated by an exclusive flock because pack-file
// writes are not safe to interleave with concurrent reads. EnsureRef waits up
// to [gitStoreLockTimeout] before giving up so the caller can fall back to a
// temporary clone rather than block indefinitely on a hung holder.
type GitStore struct {
	rootPath string
}

// GitStoreRepo is a locked handle to a per-URL bare repository. The caller
// has exclusive access until [GitStoreRepo.Unlock] returns; failing to
// release the lock blocks every subsequent fetch against the same URL.
type GitStoreRepo struct {
	unlocker vfs.Unlocker

	// url is the source URL, kept so Release can name it in
	// unlock-failure logs without callers re-threading it.
	url redact.URL

	// Path is the bare repository path, suitable for
	// [git.GitRunner.WithWorkDir].
	Path string

	// Hash is the canonical commit hash resolved by [GitStore.EnsureCommit].
	// Empty for repos returned by [GitStore.EnsureRef], where the caller
	// already knows the hash.
	Hash string
}

// Unlock releases the per-URL flock and returns any unlock error.
func (r *GitStoreRepo) Unlock() error {
	return r.unlocker.Unlock()
}

// Release unlocks and logs any unlock error against the originating URL.
// Intended for `defer repo.Release(l)`; callers that need the error
// directly should use [GitStoreRepo.Unlock].
func (r *GitStoreRepo) Release(l log.Logger) {
	if err := r.unlocker.Unlock(); err != nil {
		l.Warnf("git store: failed to release lock for %s: %v", r.url, err)
	}
}

// GitStoreVenv is a [venv.Venv] the git store can run git against. Only
// [NewGitStoreVenv] builds one, so every [GitStore] method receives a venv
// that passed its checks.
type GitStoreVenv struct {
	v      *venv.Venv
	runner *git.GitRunner
}

// NewGitStoreVenv returns v as a [GitStoreVenv].
//
// Returns [ErrGitStoreFSNotOS] when v.FS is not the OS filesystem, because the
// git subprocesses the store runs only see the real disk. Returns the
// [git.NewGitRunner] error when v cannot run git.
func NewGitStoreVenv(v *venv.Venv) (*GitStoreVenv, error) {
	if !vfs.IsOSFS(v.FS) {
		return nil, ErrGitStoreFSNotOS
	}

	runner, err := git.NewGitRunner(v)
	if err != nil {
		return nil, err
	}

	return &GitStoreVenv{v: v, runner: runner}, nil
}

// NewGitStore returns a [GitStore] rooted at rootPath. The directory is
// created lazily on first write.
func NewGitStore(rootPath string) *GitStore {
	return &GitStore{rootPath: rootPath}
}

// EnsureRef ensures the bare repository for u contains the object at
// hash, fetching ref, such as HEAD or refs/tags/v1.2.3, at the requested
// depth on a cache miss. The returned
// handle holds the per-URL flock; the caller must release it via
// [GitStoreRepo.Unlock] or [GitStoreRepo.Release]. On error the lock is
// released before returning.
func (s *GitStore) EnsureRef(
	ctx context.Context,
	l log.Logger,
	gv *GitStoreVenv,
	u redact.URL,
	ref, hash string,
	depth int,
) (*GitStoreRepo, error) {
	session, err := s.acquire(ctx, gv, l, u)
	if err != nil {
		return nil, err
	}

	defer session.cleanup()

	if err := session.open(ctx, DetectHashAlgorithm(hash)); err != nil {
		return nil, err
	}

	has, err := session.runner.HasObject(ctx, hash)
	if err != nil {
		return nil, err
	}

	if !has {
		if err := session.runner.Fetch(ctx, u.Reveal(), ref, depth); err != nil {
			return nil, err
		}

		has, err = session.runner.HasObject(ctx, hash)
		if err != nil {
			return nil, err
		}

		if !has {
			return nil, &GitStoreObjectMissingError{Hash: hash, Ref: ref, URL: u}
		}
	}

	return session.keep(), nil
}

// EnsureCommit ensures the bare repository for u contains a commit
// reachable from rawRef and returns its canonical full hash via
// [GitStoreRepo.Hash]. Any rawRef `git rev-parse` accepts works.
//
// If knownHash is non-empty (typically from [GitStore.ProbeCachedCommit])
// the cache-hit path verifies it with [git.GitRunner.HasObject] and skips
// rev-parse. A cache miss fetches through [fetchPinnedCommit]. An
// unresolvable rawRef after the fetch surfaces as [git.WrappedError]
// wrapping [git.ErrNoMatchingReference] so callers can match it with
// [errors.Is].
//
// Lock contract matches [GitStore.EnsureRef]: callers must release on
// success, the lock is released for them on error.
func (s *GitStore) EnsureCommit(
	ctx context.Context,
	l log.Logger,
	gv *GitStoreVenv,
	u redact.URL,
	rawRef, knownHash string,
) (*GitStoreRepo, error) {
	session, err := s.acquire(ctx, gv, l, u)
	if err != nil {
		return nil, err
	}

	defer session.cleanup()

	if knownHash != "" {
		if err := session.open(ctx, DetectHashAlgorithm(knownHash)); err != nil {
			return nil, err
		}

		return s.ensureKnownCommit(ctx, gv, session, u, rawRef, knownHash)
	}

	repoPaths, err := s.initializedRepos(gv, u)
	if err != nil {
		return nil, err
	}

	for _, repoPath := range repoPaths {
		session.use(repoPath)

		hash, err := session.runner.RevParseCommit(ctx, rawRef)
		if err == nil {
			session.repo.Hash = hash
			return session.keep(), nil
		}

		if !errors.Is(err, git.ErrUnknownRevision) {
			return nil, err
		}
	}

	if err := fetchPinnedCommit(ctx, gv, session, u, rawRef); err != nil {
		return nil, err
	}

	hash, err := session.runner.RevParseCommit(ctx, rawRef)
	if err != nil {
		if errors.Is(err, git.ErrUnknownRevision) {
			return nil, &git.WrappedError{
				Op:      "git_store_resolve",
				Context: fmt.Sprintf("%q in %s", rawRef, u),
				Err:     git.ErrNoMatchingReference,
			}
		}

		return nil, err
	}

	session.repo.Hash = hash

	return session.keep(), nil
}

// ensureKnownCommit handles the [GitStore.EnsureCommit] path where the
// caller has already canonicalized rawRef. A locked miss (a peer ran
// git-gc between the lock-free probe and this verify) refetches through
// [fetchPinnedCommit] and rechecks.
func (s *GitStore) ensureKnownCommit(
	ctx context.Context,
	gv *GitStoreVenv,
	session *repoSession,
	u redact.URL,
	rawRef, knownHash string,
) (*GitStoreRepo, error) {
	has, err := session.runner.HasObject(ctx, knownHash)
	if err != nil {
		return nil, err
	}

	if has {
		session.repo.Hash = knownHash
		return session.keep(), nil
	}

	if err := fetchPinnedCommit(ctx, gv, session, u, knownHash); err != nil {
		return nil, err
	}

	has, err = session.runner.HasObject(ctx, knownHash)
	if err != nil {
		return nil, err
	}

	if !has {
		return nil, &git.WrappedError{
			Op:      "git_store_resolve",
			Context: fmt.Sprintf("%q in %s", rawRef, u),
			Err:     git.ErrNoMatchingReference,
		}
	}

	session.repo.Hash = knownHash

	return session.keep(), nil
}

// ProbeCachedCommit returns the canonical commit hash when rawRef is a
// prefix of a commit already stored in the per-URL bare repository, and
// ok=false otherwise (no bare repo, unresolvable ref, or a name that
// happened to resolve through ref lookup, such as a hex-named branch).
//
// The probe is lock-free: rev-parse only reads pack indices and refs,
// both updated atomically by git. Acquiring the per-URL flock here would
// queue every probe behind any in-flight fetch and erase the offline
// win.
func (s *GitStore) ProbeCachedCommit(
	ctx context.Context,
	gv *GitStoreVenv,
	u redact.URL,
	rawRef string,
) (string, bool) {
	repoPaths, err := s.initializedRepos(gv, u)
	if err != nil {
		return "", false
	}

	for _, repoPath := range repoPaths {
		hash, err := gv.runner.WithWorkDir(repoPath).RevParseCommit(ctx, rawRef)
		if err != nil {
			continue
		}

		// rev-parse falls back to ref lookup when the input is not an
		// object hash, so a hex-named branch resolves to its tip. Without
		// this prefix check the probe would mistake those branches for
		// cached commits and serve stale data when the branch has moved.
		if strings.HasPrefix(strings.ToLower(hash), strings.ToLower(rawRef)) {
			return hash, true
		}
	}

	return "", false
}

// RootPath returns the directory that contains all per-URL bare repositories.
func (s *GitStore) RootPath() string {
	return s.rootPath
}

// EntryPathForURL returns the directory used for the bare repository
// belonging to url, hashed with alg so a caller that records the algorithm
// in the path above this one derives every component with it. Exported so
// tests can place blocking files at the path.
func EntryPathForURL(rootPath, url string, alg HashAlgorithm) string {
	return filepath.Join(rootPath, alg.Sum([]byte(url))[:gitStoreURLHashLen])
}

// entryDir returns the directory holding the lock and the bare repositories
// for u.
func (s *GitStore) entryDir(u redact.URL) string {
	return EntryPathForURL(s.rootPath, u.Reveal(), gitStoreURLHashAlgorithm)
}

// formatRepoDir names the bare repository in format that sits beside a
// [gitStoreRepoDir] in another format.
func formatRepoDir(format HashAlgorithm) string {
	return gitStoreRepoDir + "-" + string(format)
}

// initializedRepos returns the paths of the bare repositories the store holds
// for u, whatever their object format. It takes no lock.
func (s *GitStore) initializedRepos(gv *GitStoreVenv, u redact.URL) ([]string, error) {
	dir := s.entryDir(u)

	var paths []string

	for _, name := range []string{gitStoreRepoDir, formatRepoDir(HashSHA1), formatRepoDir(HashSHA256)} {
		path := filepath.Join(dir, name)

		initialized, err := bareRepoInitialized(gv.v.FS, path)
		if err != nil {
			return nil, err
		}

		if initialized {
			paths = append(paths, path)
		}
	}

	return paths, nil
}

// remoteObjectFormat returns the object format of u, read from the object
// names u advertises.
func remoteObjectFormat(ctx context.Context, gv *GitStoreVenv, u redact.URL) (_ HashAlgorithm, err error) {
	runner, cleanup, err := gv.runner.OutsideRepo(gv.v)
	if err != nil {
		return "", err
	}

	defer func() {
		err = errors.Join(err, cleanup())
	}()

	refs, err := runner.LsRemote(ctx, u.Reveal(), allRefsPattern)
	if err != nil {
		return "", err
	}

	return DetectHashAlgorithm(refs[0].Hash), nil
}

// bareRepoInitialized reports whether repoPath already holds a bare git
// repository. Checking for HEAD is enough: `git init --bare` writes it as
// part of repository setup, so its presence lets [repoSession.open] skip
// the per-call init spawn once a store entry exists.
func bareRepoInitialized(fsys vfs.FS, repoPath string) (bool, error) {
	initialized, err := vfs.FileExists(fsys, filepath.Join(repoPath, "HEAD"))
	if err != nil {
		return false, fmt.Errorf("inspect bare repo %s: %w", repoPath, errors.Join(ErrGitStorePath, err))
	}

	return initialized, nil
}

// fetchPinnedCommit brings the commit named by ref into the bare repository
// in the object format of u, and leaves session open on it.
//
// A full object name is asked for on its own at [pinnedCommitDepth]
// first, which transfers one commit instead of every ref with its whole
// history. Protocol v2 always answers a want line naming an object the
// server never advertised; older servers answer only with
// uploadpack.allowAnySHA1InWant or uploadpack.allowReachableSHA1InWant
// set, and no server can answer for a commit it does not hold. Those
// cases fall through to [allRefsRefspec], as does an abbreviated SHA or
// a ref name, which git resolves from the ref advertisement rather than
// from a want line.
//
// The length of ref picks the repository for the first fetch only. A SHA-256
// abbreviated to 40 digits looks like a full SHA-1, so the fallback asks u for
// its object format, and discards a repository created in the other one.
//
// The bare repository is left shallow when the remote serves the commit by
// name. ls-tree and cat-file, the only readers CAS ingest uses, work at a
// shallow boundary, and [fetchAllRefs] crosses it for the later ref that
// needs the history behind it.
func fetchPinnedCommit(
	ctx context.Context,
	gv *GitStoreVenv,
	session *repoSession,
	u redact.URL,
	ref string,
) error {
	if looksLikeFullSHA(ref) {
		if err := session.open(ctx, DetectHashAlgorithm(ref)); err != nil {
			return err
		}

		served, err := fetchBareObject(ctx, session, u, ref)
		if err != nil {
			return err
		}

		if served {
			recordCommitFetchPath(ctx, session.l, u, ref, commitFetchShallowSHA)

			return nil
		}
	}

	format, err := remoteObjectFormat(ctx, gv, u)
	if err != nil {
		return err
	}

	if session.created != "" && session.created != format {
		if err := session.discard(); err != nil {
			return err
		}
	}

	if err := session.open(ctx, format); err != nil {
		return err
	}

	if err := fetchAllRefs(ctx, session, u); err != nil {
		return err
	}

	recordCommitFetchPath(ctx, session.l, u, ref, commitFetchFullRefs)

	return nil
}

// fetchAllRefs brings every ref into session's bare repository with its
// whole history.
//
// The per-URL repository is shared by every source naming that URL, and an
// earlier depth-limited fetch leaves a boundary a plain fetch only grafts
// onto: history behind it stays unreachable, and a ref that needs it, such
// as an abbreviated SHA or a rev expression, resolves nowhere. Unshallowing
// reaches that history, so this fetch serves every ref the object-name fetch
// cannot.
func fetchAllRefs(ctx context.Context, session *repoSession, u redact.URL) error {
	shallow, err := session.runner.IsShallow(ctx)
	if err != nil {
		return err
	}

	if shallow {
		return session.runner.FetchUnshallow(ctx, u.Reveal(), allRefsRefspec)
	}

	return session.runner.Fetch(ctx, u.Reveal(), allRefsRefspec, fullHistoryDepth)
}

// fetchBareObject asks u for ref, a full object name, and reports
// whether the object arrived. A false return means the remote did not serve
// ref by object name; only an unreadable local repository surfaces as an
// error.
func fetchBareObject(ctx context.Context, session *repoSession, u redact.URL, ref string) (bool, error) {
	if err := session.runner.Fetch(ctx, u.Reveal(), ref, pinnedCommitDepth); err != nil {
		// The error includes git's stderr, which can repeat the URL.
		session.l.Debugf(
			"git store: %s did not serve %s by object name, falling back to full history: %s",
			u,
			ref,
			strings.ReplaceAll(err.Error(), u.Reveal(), u.String()),
		)

		return false, nil
	}

	return session.runner.HasObject(ctx, ref)
}

// recordCommitFetchPath reports which fetch served a pinned commit at
// debug level and as an attribute on the active span.
func recordCommitFetchPath(
	ctx context.Context,
	l log.Logger,
	u redact.URL,
	ref string,
	path commitFetchPath,
) {
	l.Debugf("git store: fetched %s from %s via %s", ref, u, path)

	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}

	span.SetAttributes(attribute.String("git_store_commit_fetch", string(path)))
}

// repoSession bundles the locked repo handle, the runner pointed at it,
// and a deferred-cleanup helper. Callers `defer session.cleanup()` to
// release the lock on error and call `session.keep()` to promote the
// handle on success. The handle names no repository until
// [repoSession.open] or [repoSession.use] picks one.
type repoSession struct {
	l      log.Logger
	fs     vfs.FS
	repo   *GitStoreRepo
	runner *git.GitRunner
	dir    string
	// created is the format of the current repository when this session
	// initialized it, and empty when the repository was there before.
	created HashAlgorithm
	kept    bool
}

// use points the session at the bare repository at repoPath.
func (s *repoSession) use(repoPath string) {
	s.repo.Path = repoPath
	s.runner = s.runner.WithWorkDir(repoPath)
	s.created = ""
}

// open points the session at the bare repository in format: [gitStoreRepoDir],
// or [formatRepoDir] when the one there has another format. `git init --bare`
// runs only on first use of a repository; subsequent calls detect HEAD and
// skip the spawn.
func (s *repoSession) open(ctx context.Context, format HashAlgorithm) error {
	s.use(filepath.Join(s.dir, gitStoreRepoDir))

	initialized, err := bareRepoInitialized(s.fs, s.repo.Path)
	if err != nil {
		return err
	}

	if initialized {
		onDisk, err := s.runner.ObjectFormat(ctx)
		if err != nil {
			return err
		}

		if onDisk == string(format) {
			return nil
		}

		s.use(filepath.Join(s.dir, formatRepoDir(format)))

		initialized, err = bareRepoInitialized(s.fs, s.repo.Path)
		if err != nil || initialized {
			return err
		}
	}

	if err := s.fs.MkdirAll(s.repo.Path, DefaultDirPerms); err != nil {
		return fmt.Errorf("create bare repo dir %s: %w", s.repo.Path, errors.Join(ErrGitStorePath, err))
	}

	if err := s.runner.InitBare(ctx, string(format)); err != nil {
		return err
	}

	s.created = format

	return nil
}

// discard removes the current repository. Call it only for one this session
// created and fetched nothing into: the store keeps every other repository, as
// it may hold commits the remote no longer has.
func (s *repoSession) discard() error {
	if err := s.fs.RemoveAll(s.repo.Path); err != nil {
		return fmt.Errorf("remove bare repo %s: %w", s.repo.Path, errors.Join(ErrGitStorePath, err))
	}

	return nil
}

// keep promotes the handle so cleanup is a no-op and the caller owns
// the lock until [GitStoreRepo.Unlock] or [GitStoreRepo.Release].
func (s *repoSession) keep() *GitStoreRepo {
	s.kept = true
	return s.repo
}

// cleanup releases the lock unless keep was called.
func (s *repoSession) cleanup() {
	if s.kept {
		return
	}

	s.repo.Release(s.l)
}

// acquire claims the per-URL flock and returns a [repoSession] carrying
// the locked handle.
func (s *GitStore) acquire(
	ctx context.Context,
	gv *GitStoreVenv,
	l log.Logger,
	u redact.URL,
) (*repoSession, error) {
	v := gv.v

	if err := v.FS.MkdirAll(s.rootPath, DefaultDirPerms); err != nil {
		return nil, fmt.Errorf(
			"create git store at %s: %w",
			s.rootPath,
			errors.Join(ErrGitStorePath, err),
		)
	}

	dir := s.entryDir(u)

	if err := v.FS.MkdirAll(dir, DefaultDirPerms); err != nil {
		return nil, fmt.Errorf(
			"create git store entry %s: %w",
			dir,
			errors.Join(ErrGitStorePath, err),
		)
	}

	lockCtx, cancel := context.WithTimeout(ctx, gitStoreLockTimeout)
	defer cancel()

	var unlocker vfs.Unlocker

	err := spinner.ShowAfter(ctx, l, spinner.Messages{
		Working: "Acquiring lock on Git store for " + u.String() + "...",
		Done:    "Acquired lock on Git store for " + u.String(),
	}, func() error {
		var lockErr error

		unlocker, lockErr = vfs.LockContext(lockCtx, v.FS, filepath.Join(dir, "lock"))

		return lockErr
	})
	if err != nil {
		return nil, fmt.Errorf("lock git store for %s: %w", u, errors.Join(ErrGitStoreLock, err))
	}

	return &repoSession{
		l:      l,
		fs:     v.FS,
		repo:   &GitStoreRepo{unlocker: unlocker, url: u},
		runner: gv.runner,
		dir:    dir,
	}, nil
}
