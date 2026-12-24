package tf

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io/fs"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/gruntwork-io/terragrunt/pkg/log"

	"github.com/gruntwork-io/terragrunt/internal/detect"
	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/strict"
	"github.com/gruntwork-io/terragrunt/internal/strict/controls"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
)

var (
	forcedRegexp     = regexp.MustCompile(`^([A-Za-z0-9]+)::(.+)$`)
	httpSchemeRegexp = regexp.MustCompile(`(?i)^https?://`)

	// publicGoogleAPIsStorage matches the URL shape pre-v1.0.5 normalizeSourceURL
	// auto-prefixed with `gcs::`: an http(s) URL whose host is
	// www.googleapis.com under the /storage/ path. Hostnames like
	// storage.googleapis.com (the bucket-name-as-subdomain form) are
	// deliberately excluded — they were not handled by the v1 GCSDetector
	// either.
	publicGoogleAPIsStorage = regexp.MustCompile(`(?i)^https?://www\.googleapis\.com/storage/`)
)

const matchCount = 2

// RewriteLegacyGCSPublicSource auto-prefixes plain
// `https://www.googleapis.com/storage/...` source URLs with `gcs::` so they
// route through the credentialed gcs getter. Returns the URL unchanged when
// the `legacy-gcs-public-prefix` strict control is enabled.
//
// The deprecation warning is wired onto the control's Warning field, so
// emission goes through the control's sync.Once. Repeated calls collapse to
// a single warning per process.
//
// A ctrls slice that does not contain the control falls back to applying the
// rewrite silently.
func RewriteLegacyGCSPublicSource(
	ctx context.Context,
	l log.Logger,
	source string,
	ctrls strict.Controls,
) string {
	if !publicGoogleAPIsStorage.MatchString(source) {
		return source
	}

	ctrl := ctrls.Find(controls.LegacyGCSPublicPrefix)
	if ctrl == nil {
		return "gcs::" + source
	}

	if ctrl.GetEnabled() {
		return source
	}

	evalCtx := log.ContextWithLogger(ctx, l)
	if err := ctrl.Evaluate(evalCtx); err != nil {
		l.Warnf("Failed to evaluate strict control %s: %v", controls.LegacyGCSPublicPrefix, err)
	}

	return "gcs::" + source
}

// Source represents information about Terraform source code that needs to be downloaded.
type Source struct {
	// A canonical version of RawSource, in URL format
	CanonicalSourceURL *url.URL

	// The folder where we should download the source to
	DownloadDir string

	// The folder in DownloadDir that should be used as the working directory for Terraform
	WorkingDir string

	// The path to a file in DownloadDir that stores the version number of the code
	VersionFile string

	// WalkDirWithSymlinks controls whether to walk symlinks in the downloaded source
	WalkDirWithSymlinks bool
}

func (src Source) String() string {
	return fmt.Sprintf(
		"Source{CanonicalSourceURL = %v, DownloadDir = %v, WorkingDir = %v, VersionFile = %v}",
		src.CanonicalSourceURL,
		src.DownloadDir,
		src.WorkingDir,
		src.VersionFile,
	)
}

// SubdirOutsideSourceError is returned when the path after "//" in a source resolves outside the downloaded source.
type SubdirOutsideSourceError struct {
	Subdir string
}

func (err SubdirOutsideSourceError) Error() string {
	return fmt.Sprintf(
		"The path '%s' after the double-slash (//) in the source URL resolves outside the downloaded source."+
			" Use a path inside the downloaded source, e.g. '//modules/vpc'.",
		err.Subdir,
	)
}

// EncodeSourceVersion encodes a version number for the given source. When calculating a version number, we take the query
// string of the source URL, calculate its sha1, and base 64 encode it. For remote URLs (e.g. Git URLs), this is
// based on the assumption that the scheme/host/path of the URL (e.g. git::github.com/foo/bar) identifies the module
// name and the query string (e.g. ?ref=v0.0.3) identifies the version. For local file paths, there is no query string,
// so instead the version is a hash of each file's path and modification time, restricted to the files a copy
// configured with copyOpts would deliver (see [util.NewCopyFilter]). Files that never reach the cache — hidden files
// not resurrected by include_in_copy, exclude_from_copy matches — cannot change the version, so they don't force a
// spurious re-download and re-init. See also the encodeSourceName and ProcessTerraformSource methods.
func (src Source) EncodeSourceVersion(
	l log.Logger,
	fsys vfs.FS,
	copyOpts ...util.CopyOption,
) (string, error) {
	if !IsLocalSource(src.CanonicalSourceURL) {
		return util.EncodeBase64Sha1(src.CanonicalSourceURL.Query().Encode()), nil
	}

	version, err := src.encodeLocalSourceVersion(l, fsys, copyOpts...)
	if err != nil {
		l.WithError(err).Warnf("Could not encode version for local source")

		return "", err
	}

	return version, nil
}

// encodeLocalSourceVersion hashes the path and modification time of every
// file under the local source directory that a copy configured with copyOpts
// would deliver.
func (src Source) encodeLocalSourceVersion(
	l log.Logger,
	fsys vfs.FS,
	copyOpts ...util.CopyOption,
) (string, error) {
	sourceHash := sha256.New()
	sourceDir := filepath.Clean(src.CanonicalSourceURL.Path)

	copied, err := util.NewCopyFilter(l, fsys, sourceDir, copyOpts...)
	if err != nil {
		return "", err
	}

	walkDir := vfs.WalkDir
	if src.WalkDirWithSymlinks {
		walkDir = vfs.WalkDirWithSymlinks
	}

	err = walkDir(fsys, sourceDir, func(path string, d fs.DirEntry, err error) error {
		return hashSourceEntry(sourceHash, copied, path, d, err)
	})
	if err != nil {
		return "", err
	}

	return hex.EncodeToString(sourceHash.Sum(nil)), nil
}

// hashSourceEntry folds one walked entry into sourceHash, pruning directories
// the copy filter rejects and skipping files it would not deliver.
func hashSourceEntry(
	sourceHash hash.Hash,
	copied util.CopyFilter,
	path string,
	d fs.DirEntry,
	err error,
) error {
	if err != nil {
		// If we've encountered an error while walking the tree, give up
		return err
	}

	if d.IsDir() {
		// We don't use any info from directories to calculate our hash
		if !copied(path, true) {
			return filepath.SkipDir
		}

		return nil
	}
	// avoid checking .terraform.lock.hcl file since contents is auto-generated
	if d.Name() == util.TerraformLockFile {
		return nil
	}

	if !copied(path, false) {
		return nil
	}

	info, err := d.Info()
	if err != nil {
		return err
	}

	fileModified := info.ModTime().UnixMicro()

	hashContents := fmt.Sprintf("%s:%d", path, fileModified)
	sourceHash.Write([]byte(hashContents))

	return nil
}

// WriteVersionFile writes a file into the DownloadDir that contains
// the version number of this source code. The version number is
// calculated using the EncodeSourceVersion method with the same copyOpts.
func (src Source) WriteVersionFile(
	l log.Logger,
	fsys vfs.FS,
	copyOpts ...util.CopyOption,
) error {
	version, err := src.EncodeSourceVersion(l, fsys, copyOpts...)
	if err != nil {
		// If we failed to calculate a SHA of the downloaded source, write a SHA of
		// some random data into the version file.
		//
		// This ensures we attempt to redownload the source next time.
		version, err = util.GenerateRandomSha256()
		if err != nil {
			return err
		}
	}

	const ownerReadWriteGroupReadPerms = 0640

	return vfs.WriteFile(fsys, src.VersionFile, []byte(version), ownerReadWriteGroupReadPerms)
}

// NewSource takes the given source path and create a Source struct from it, including the folder where the source should
// be downloaded to. Our goal is to reuse the download folder for the same source URL between Terragrunt runs.
// Otherwise, for every Terragrunt command, you'd have to wait for Terragrunt to download your Terraform code, download
// that code's dependencies (terraform get), and configure remote state (terraform remote config), which is very slow.
//
// To maximize reuse, given a working directory w and a source URL s, we download code from S into the folder /T/W/H
// where:
//
//  1. S is the part of s before the double-slash (//). This typically represents the root of the repo (e.g.
//     github.com/foo/infrastructure-modules). We download the entire repo so that relative paths to other files in that
//     repo resolve correctly. If no double-slash is specified, all of s is used.
//  1. T is the OS temp dir (e.g. /tmp).
//  2. W is the base 64 encoded sha1 hash of w. This ensures that if you are running Terragrunt concurrently in
//     multiple folders (e.g. during automated tests), then even if those folders are using the same source URL s, they
//     do not overwrite each other.
//  3. H is the base 64 encoded sha1 of S without its query string. For remote source URLs (e.g. Git
//     URLs), this is based on the assumption that the scheme/host/path of the URL (e.g. git::github.com/foo/bar)
//     identifies the repo, and we always want to download the same repo into the same folder (see the encodeSourceName
//     method). We also assume the version of the module is stored in the query string (e.g. ref=v0.0.3), so we store
//     the base 64 encoded sha1 of the query string in a file called .terragrunt-source-version within /T/W/H.
//
// The downloadTerraformSourceIfNecessary decides when we should download the Terraform code and when not to. It uses
// the following rules:
//
//  1. Always download source URLs pointing to local file paths.
//  2. Only download source URLs pointing to remote paths if /T/W/H doesn't already exist or, if it does exist, if the
//     version number in /T/W/H/.terragrunt-source-version doesn't match the current version.
func NewSource(
	l log.Logger,
	fsys vfs.FS,
	source string,
	downloadDir string,
	workingDir string,
	walkDirWithSymlinks bool,
) (*Source, error) {
	canonicalWorkingDir := filepath.Clean(workingDir)

	canonicalSourceURL, err := ToSourceURL(source, canonicalWorkingDir)
	if err != nil {
		return nil, err
	}

	rootSourceURL, modulePath, err := SplitSourceURL(l, fsys, canonicalSourceURL)
	if err != nil {
		return nil, err
	}

	if IsLocalSource(rootSourceURL) {
		// Always use canonical file paths for local source folders, rather than relative paths, to ensure
		// that the same local folder always maps to the same download folder, no matter how the local folder
		// path is specified
		rootSourceURL.Path = filepath.ToSlash(filepath.Clean(rootSourceURL.Path))
	}

	rootPath, err := encodeSourceName(rootSourceURL)
	if err != nil {
		return nil, err
	}

	encodedWorkingDir := util.EncodeBase64Sha1(canonicalWorkingDir)
	updatedDownloadDir := filepath.Join(downloadDir, encodedWorkingDir, rootPath)
	updatedWorkingDir := filepath.Join(updatedDownloadDir, modulePath)

	if !util.HasPathPrefix(updatedWorkingDir, updatedDownloadDir) {
		return nil, SubdirOutsideSourceError{Subdir: modulePath}
	}

	versionFile := filepath.Join(updatedDownloadDir, ".terragrunt-source-version")

	return &Source{
		CanonicalSourceURL:  rootSourceURL,
		DownloadDir:         updatedDownloadDir,
		WorkingDir:          updatedWorkingDir,
		VersionFile:         versionFile,
		WalkDirWithSymlinks: walkDirWithSymlinks,
	}, nil
}

// ToSourceURL converts the given source into a URL struct.
// This method should be able to handle all source URLs that the terraform
// init command can handle, parsing local file paths, Git paths, and HTTP URLs correctly.
func ToSourceURL(source string, workingDir string) (*url.URL, error) {
	source, err := normalizeSourceURL(source, workingDir)
	if err != nil {
		return nil, err
	}

	// Run the source through Terragrunt's detector chain so it picks up the
	// same canonicalization OpenTofu/Terraform init applies (github/gitlab shorthand,
	// bitbucket, etc.).
	rawSourceURLWithGetter, err := getter.Detect(source, workingDir)
	if err != nil {
		return nil, err
	}

	return parseSourceURL(rawSourceURLWithGetter)
}

// normalizeSourceURL strips the http(s) scheme from `source` so the detector
// chain can canonicalize it, but only if at least one detector recognizes the
// scheme-less form. The detector list deliberately excludes:
//
//   - FileDetector: not a host detector.
//   - S3Detector: stripping `https` from a public S3 URL would force the
//     S3Detector to re-add `s3::https`, which then requires credentials even
//     for a public bucket.
//   - GCSDetector: same reasoning as S3 — a public storage.googleapis.com URL
//     should resolve via the http getter, not the credentialed gcs getter.
func normalizeSourceURL(source string, workingDir string) (string, error) {
	newSource := httpSchemeRegexp.ReplaceAllString(source, "")

	detectors := []getter.Detector{
		new(getter.GitHubDetector),
		new(getter.GitLabDetector),
		new(getter.GitDetector),
		new(detect.BitBucket),
	}

	for _, detector := range detectors {
		_, ok, err := detector.Detect(newSource, workingDir)
		if err != nil {
			return source, err
		}

		if ok {
			return newSource, nil
		}
	}

	return source, nil
}

// Parse the given source URL into a URL struct. This method can handle source URLs that include go-getter's "forced
// getter" prefixes, such as git::.
func parseSourceURL(source string) (*url.URL, error) {
	forcedGetters := []string{}
	// Continuously strip the forced getters until there is no more. This is to handle complex URL schemes like the
	// git-remote-codecommit style URL.
	forcedGetter, rawSourceURL := getForcedGetter(source)
	for forcedGetter != "" {
		// Prepend like a stack, so that we prepend to the URL scheme in the right order.
		forcedGetters = append([]string{forcedGetter}, forcedGetters...)
		forcedGetter, rawSourceURL = getForcedGetter(rawSourceURL)
	}

	// Parse the URL without the getter prefix
	canonicalSourceURL, err := getter.URLParse(rawSourceURL)
	if err != nil {
		return nil, err
	}

	// Reattach the "getter" prefix as part of the scheme
	for _, forcedGetter := range forcedGetters {
		canonicalSourceURL.Scheme = fmt.Sprintf("%s::%s", forcedGetter, canonicalSourceURL.Scheme)
	}

	return canonicalSourceURL, nil
}

// IsLocalSource returns true if the given URL refers to a path on the local file system
func IsLocalSource(sourceURL *url.URL) bool {
	return sourceURL.Scheme == "file"
}

// SplitSourceURL splits a source URL into the root repo and the path. The root repo is the part of the URL before the double-slash
// (//), which typically represents the root of a modules repo (e.g. github.com/foo/infrastructure-modules) and the
// path is everything after the double slash. If there is no double-slash in the URL, the root repo is the entire
// sourceUrl and the path is an empty string.
//
// A cas:: reference parses as an opaque URL (scheme "cas::sha1", opaque
// "<hash>//modules/foo"), so the "//" is split out of the opaque component
// rather than the path.
func SplitSourceURL(l log.Logger, fsys vfs.FS, sourceURL *url.URL) (*url.URL, string, error) {
	if sourceURL.Opaque != "" {
		if root, subDir, found := strings.Cut(sourceURL.Opaque, "//"); found {
			rootSourceURL := *sourceURL
			rootSourceURL.Opaque = root

			return &rootSourceURL, subDir, nil
		}

		return sourceURL, "", nil
	}

	if root, subDir, found := strings.Cut(sourceURL.Path, "//"); found {
		sourceURLModifiedPath, err := parseSourceURL(sourceURL.String())
		if err != nil {
			return nil, "", err
		}

		sourceURLModifiedPath.Path = root

		return sourceURLModifiedPath, subDir, nil
	}
	// check if path is remote URL
	if sourceURL.Scheme != "" {
		return sourceURL, "", nil
	}
	// check if sourceUrl.Path is a local file path
	_, err := fsys.Stat(sourceURL.Path)
	if err != nil {
		// log warning message to notify user that sourceUrl.Path may not work
		l.Warnf(
			"No double-slash (//) found in source URL %s. "+
				"Relative paths in downloaded OpenTofu/Terraform code may not work.",
			sourceURL.Path,
		)
	}

	return sourceURL, "", nil
}

// Encode a the module name for the given source URL. When calculating a module name, we calculate the base 64 encoded
// sha1 of the entire source URL without the query string. For remote URLs (e.g. Git URLs), this is based on the
// assumption that the scheme/host/path of the URL (e.g. git::github.com/foo/bar) identifies the module name and the
// query string (e.g. ?ref=v0.0.3) identifies the version. For local file paths, there is no query string, so the same
// file path (/foo/bar) is always considered the same version. See also the EncodeSourceVersion and
// ProcessTerraformSource methods.
func encodeSourceName(sourceURL *url.URL) (string, error) {
	sourceURLNoQuery, err := parseSourceURL(sourceURL.String())
	if err != nil {
		return "", err
	}

	sourceURLNoQuery.RawQuery = ""

	return util.EncodeBase64Sha1(sourceURLNoQuery.String()), nil
}

// Terraform source URLs can contain a "getter" prefix that specifies the type of protocol to use to download that URL,
// such as "git::", which means Git should be used to download the URL. This method returns the getter prefix and the
// rest of the URL. This code is copied from the getForcedGetter method of go-getter/get.go, as that method is not
// exported publicly.
func getForcedGetter(sourceURL string) (string, string) {
	if matches := forcedRegexp.FindStringSubmatch(sourceURL); len(matches) > matchCount {
		return matches[1], matches[2]
	}

	return "", sourceURL
}
