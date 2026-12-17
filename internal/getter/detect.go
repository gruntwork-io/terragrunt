package getter

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/gruntwork-io/terragrunt/internal/detect"
	getter "github.com/hashicorp/go-getter/v2"
	urlhelper "github.com/hashicorp/go-getter/v2/helper/url"
)

// ErrSubdirNotResolved wraps every failure to resolve a subdir glob to one directory.
var ErrSubdirNotResolved = errors.New("subdir glob did not resolve to one directory")

// URLParse wraps go-getter/v2/helper/url.Parse, which delegates to net/url.Parse
// but returns Windows-safe URLs on Windows.
func URLParse(rawURL string) (*url.URL, error) {
	return urlhelper.Parse(rawURL)
}

// FileURL returns the file URL for the absolute path p. A Windows drive path
// gets a slash before its drive letter, so C:\repo becomes file:///C:/repo.
func FileURL(p string) *url.URL {
	p = filepath.ToSlash(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}

	u := &url.URL{Scheme: "file", Path: p}
	if strings.HasPrefix(p, "//") {
		// Protect the UNC prefix from the go-getter subdirectory split.
		u.RawPath = "/%2F" + strings.TrimPrefix(u.EscapedPath(), "//")
	}

	return u
}

// SourceDirSubdir splits a source URL on "//", returning the base URL and the
// optional subdirectory selector.
func SourceDirSubdir(src string) (string, string) {
	if strings.HasPrefix(src, "//") && filepath.VolumeName(src) != "" {
		root, subdir := getter.SourceDirSubdir(strings.TrimPrefix(src, "//"))

		return "//" + root, subdir
	}

	return getter.SourceDirSubdir(src)
}

// IsArchiveURL reports whether the inner fetch would unpack u, by its archive= value or a decompressor extension.
func IsArchiveURL(u *url.URL) bool {
	if archive := u.Query().Get(archiveQueryKey); archive != "" {
		if enabled, err := strconv.ParseBool(archive); err == nil {
			return enabled && hasDecompressorExtension(u.Path)
		}

		return getter.Decompressors[archive] != nil
	}

	return hasDecompressorExtension(u.Path)
}

// hasDecompressorExtension reports whether p ends in an extension go-getter unpacks.
func hasDecompressorExtension(p string) bool {
	for ext := range getter.Decompressors {
		if strings.HasSuffix(p, "."+ext) {
			return true
		}
	}

	return false
}

// SubdirGlob expands a globbed subdirectory path against a directory on disk; returns [ErrSubdirNotResolved] on a miss.
func SubdirGlob(dst, subDir string) (string, error) {
	selected, err := getter.SubdirGlob(dst, subDir)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrSubdirNotResolved, err)
	}

	return selected, nil
}

// Detect runs the default detector chain (the equivalent of v1's
// getter.Detect(src, pwd, getter.Detectors)) and returns the canonicalized
// source. Sources that already carry a valid URL scheme are returned
// unchanged, matching v1's "Valid URL" early-return.
func Detect(source, pwd string) (string, error) {
	return DetectWith(source, pwd, defaultDetectors())
}

// DetectWith is Detect with a caller-supplied detector chain. internal/tf
// uses this to deliberately exclude FileDetector + S3Detector from the
// http-scheme stripping path in normalizeSourceURL.
//
// The procedure mirrors v1's package-level getter.Detect:
//
//  1. Strip any "<getter>::" forced prefix and the "//subdir" selector.
//  2. If the remaining string already parses as a URL with a non-empty
//     scheme, return the original source unchanged. This avoids the
//     S3/GCS detectors mangling already-resolved https:// URLs.
//  3. Otherwise run the detector chain; the first detector that recognizes
//     the source wins, and any detected forced-getter / subdir selector is
//     reattached.
func DetectWith(source, pwd string, detectors []Detector) (string, error) {
	getForce, getSrc := SplitForcedGetter(source)
	srcPath, _, _ := strings.Cut(getSrc, "?")
	escapeDrivePath := filepath.VolumeName(srcPath) != "" &&
		(!filepath.IsAbs(srcPath) || strings.ContainsAny(srcPath, "#%"))
	getSrc, subDir := SourceDirSubdir(getSrc)

	if u, err := URLParse(getSrc); err == nil && u.Scheme != "" && !escapeDrivePath {
		return source, nil
	}

	for _, d := range detectors {
		result, ok, err := d.Detect(getSrc, pwd)
		if err != nil {
			return source, err
		}

		if !ok {
			continue
		}

		detectForce, result := SplitForcedGetter(result)
		result, detectSubdir := SourceDirSubdir(result)

		final, err := rewriteDetectedResult(result, detectForce, detectSubdir, subDir, getForce)
		if err != nil {
			return source, err
		}

		return final, nil
	}

	return source, nil
}

// rewriteDetectedResult re-attaches the subdir selector and forced-getter
// prefix onto a detector's result. The detector's own subdir composes ahead
// of the caller's so chained "//" segments retain their order, and a
// caller-supplied getForce wins over the detector's.
func rewriteDetectedResult(
	result, detectForce, detectSubdir, subDir, getForce string,
) (string, error) {
	if detectSubdir != "" {
		subDir = path.Join(detectSubdir, subDir)
	}

	if subDir != "" {
		u, err := URLParse(result)
		if err != nil {
			return "", err
		}

		u.Path += "//" + subDir
		if u.Scheme == "file" {
			u.RawPath = FileURL(u.Path).RawPath
		}

		result = u.String()
	}

	if getForce == "" {
		getForce = detectForce
	}

	if getForce != "" {
		result = getForce + "::" + result
	}

	return result, nil
}

const cloudHostLabel = `[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?`

var cloudHost = regexp.MustCompile(`^` + cloudHostLabel + `(\.` + cloudHostLabel + `)*$`)

// prefixedDetector decorates a Detector so its successful matches are
// wrapped with a "<prefix>::" forced-getter marker, matching v1 detector
// output. Used for the GCS and S3 detectors since v2 dropped their inline
// prefixing in favor of Request.Forced.
type prefixedDetector struct {
	Detector
	prefix string
	domain string
}

func (d prefixedDetector) Detect(src, pwd string) (string, bool, error) {
	host, _, _ := strings.Cut(src, "/")
	if (host != d.domain && !strings.HasSuffix(host, "."+d.domain)) || !cloudHost.MatchString(host) {
		return "", false, nil
	}

	out, ok, err := d.Detector.Detect(src, pwd)
	if !ok || err != nil {
		return out, ok, err
	}

	return d.prefix + "::" + out, true, nil
}

// fileSchemeDetector decorates a FileDetector so its successful matches are
// returned with a "file://" scheme prefix, matching v1 FileDetector output.
// v2 returns the raw filesystem path; downstream parseSourceURL needs the
// scheme so IsLocalSource can recognize it.
type fileSchemeDetector struct {
	Detector
}

func (d fileSchemeDetector) Detect(src, pwd string) (string, bool, error) {
	srcPath, query, hasQuery := strings.Cut(src, "?")
	if volume := filepath.VolumeName(srcPath); volume != "" && !filepath.IsAbs(srcPath) {
		if !strings.EqualFold(volume, filepath.VolumeName(pwd)) {
			dir, err := filepath.Abs(volume + ".")
			if err != nil {
				return "", false, err
			}

			pwd = dir
		}

		srcPath = filepath.Join(pwd, srcPath[len(volume):])
	}

	if hasQuery && srcPath == "" {
		srcPath = "."
	}

	out, ok, err := d.Detector.Detect(srcPath, pwd)
	if !ok || err != nil {
		return out, ok, err
	}

	u := FileURL(out)
	u.RawQuery = query
	u.ForceQuery = hasQuery

	return u.String(), true, nil
}

// defaultDetectors is the detector chain Detect runs against by default.
// It mirrors the v1 default (GitHub, GitLab, Git, BitBucket, GCS, S3, File)
// so callers preserve the canonicalization they had before the v1 to v2
// migration. The GCS, S3, and File detectors are wrapped so their output
// retains the v1 textual conventions (forced-getter "gcs::"/"s3::" prefix
// and "file://" scheme respectively); v2 dropped those because the
// forced-getter signal moved onto Request.Forced.
func defaultDetectors() []Detector {
	return []Detector{
		new(GitHubDetector),
		new(GitDetector),
		new(detect.BitBucket),
		new(GitLabDetector),
		prefixedDetector{Detector: new(GCSDetector), prefix: "gcs", domain: "googleapis.com"},
		prefixedDetector{Detector: new(S3Detector), prefix: "s3", domain: "amazonaws.com"},
		fileSchemeDetector{Detector: new(FileDetector)},
	}
}

// SplitForcedGetter splits "<getter>::<rest>" into its prefix and remainder.
// It returns ("", src) when src has no forced-getter prefix, matching the
// behavior of go-getter v1's getForcedGetter.
func SplitForcedGetter(src string) (string, string) {
	prefix, rest, ok := strings.Cut(src, "::")
	if !ok || prefix == "" || !isASCIIAlnum(prefix) {
		return "", src
	}

	return prefix, rest
}

// isASCIIAlnum reports whether s consists entirely of ASCII letters and digits.
//
// The unicode.IsLetter and unicode.IsDigit helpers are not used here because
// go-getter v1's getForcedGetter accepts only [A-Za-z0-9]. Accepting non-ASCII
// letters would widen the set of strings treated as forced-getter prefixes.
func isASCIIAlnum(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}

	return true
}
