package getter

import (
	"context"
	"net/url"
	"time"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/internal/semver"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

// tfrResolverTimeout caps the registry probe so a slow registry can't
// stall CAS dispatch. On timeout the resolver returns
// [cas.ErrNoVersionMetadata] and CAS falls back to content hashing
// after the fetch.
const tfrResolverTimeout = 10 * time.Second

// TFRResolver is a [cas.SourceResolver] for tfr:// URLs.
//
// Probe resolves the source via the OpenTofu/Terraform registry's module
// download endpoint and returns the resolved X-Terraform-Get URL as a
// content-addressed cache key. That URL encodes the immutable underlying
// archive (a versioned tarball, a git commit SHA, etc.), so two identical
// tfr:// requests share one CAS entry while a republish under the same
// version pins to a new key.
type TFRResolver struct {
	HTTPClient         vhttp.Client
	Logger             log.Logger
	Auth               RegistryAuth
	TofuImplementation tfimpl.Type
}

// NewTFRResolver returns a [TFRResolver] with sensible defaults: a
// [vhttp.NewOSClientWithTimeout] capped at [tfrResolverTimeout],
// [log.Default] for diagnostic output, and [tfimpl.OpenTofu] as the
// default implementation.
func NewTFRResolver() *TFRResolver {
	return &TFRResolver{
		HTTPClient:         vhttp.NewOSClientWithTimeout(tfrResolverTimeout),
		Logger:             log.Default(),
		TofuImplementation: tfimpl.OpenTofu,
	}
}

// WithHTTPClient overrides the HTTP client used for registry-protocol
// requests. Intended for tests that swap in a [vhttp.NewMemClient]
// handler to synthesize registry responses.
func (r *TFRResolver) WithHTTPClient(c vhttp.Client) *TFRResolver {
	r.HTTPClient = c
	return r
}

// WithAuth sets the credentials the registry probe authenticates with.
// Without it the probe sends no Authorization header at all, so a private
// registry answers 401 and the fetch falls back to content hashing.
func (r *TFRResolver) WithAuth(auth RegistryAuth) *TFRResolver {
	r.Auth = auth
	return r
}

// WithLogger overrides the logger used for diagnostic output.
func (r *TFRResolver) WithLogger(l log.Logger) *TFRResolver {
	r.Logger = l
	return r
}

// WithTofuImplementation selects which default registry domain is used
// when a tfr:// URL omits its host, and which implementation's CLI config
// files supply registry credentials. See [tfimpl.DefaultRegistryDomain] and [RegistryAuth.Impl].
func (r *TFRResolver) WithTofuImplementation(impl tfimpl.Type) *TFRResolver {
	r.TofuImplementation = impl
	return r
}

// Scheme returns "tfr".
func (r *TFRResolver) Scheme() string { return SchemeTFR }

// Pinned reports whether source names one exact module version, which a
// registry publishes once. A constraint can start matching a newer
// release.
func (r *TFRResolver) Pinned(source redact.URL) bool {
	u, err := url.Parse(source.Reveal())
	if err != nil {
		return false
	}

	versions, ok := u.Query()[versionQueryKey]
	if !ok || len(versions) != 1 {
		return false
	}

	return semver.IsExact(versions[0])
}

// resolverAuth returns r.Auth carrying the resolver's implementation, so credential
// lookup reads the same implementation's CLI config files as registry-domain selection.
func (r *TFRResolver) resolverAuth() RegistryAuth {
	auth := r.Auth
	auth.Impl = r.TofuImplementation

	return auth
}

// Probe runs the registry's service-discovery + module-download protocol
// against source and returns the resolved X-Terraform-Get URL as a
// content-addressed cache key.
//
// Any failure — malformed URL, missing version query, registry error —
// returns [cas.ErrNoVersionMetadata] so the fetch falls through to the
// download-then-content-hash path. The underlying error surfaces on the
// real fetch attempt.
func (r *TFRResolver) Probe(ctx context.Context, source redact.URL) (string, error) {
	srcURL, err := url.Parse(source.Reveal())
	if err != nil || srcURL.Scheme != SchemeTFR {
		return "", cas.ErrNoVersionMetadata
	}

	registryDomain := srcURL.Host
	if registryDomain == "" {
		registryDomain = tfimpl.DefaultRegistryDomain(r.Auth.registryEnv(), r.TofuImplementation)
	}

	versionList, hasVersion := srcURL.Query()[versionQueryKey]
	if !hasVersion || len(versionList) != 1 || versionList[0] == "" {
		return "", cas.ErrNoVersionMetadata
	}

	version := versionList[0]

	// Strip the //subdir selector so two URLs that only differ in subdir
	// produce the same probe key. The fetcher still sees the original
	// URL and handles subdir extraction itself.
	modulePath, _ := SourceDirSubdir(srcURL.Path)

	ctx, cancel := context.WithTimeout(ctx, tfrResolverTimeout)
	defer cancel()

	moduleRegistryBasePath, err := GetModuleRegistryURLBasePath(
		ctx,
		r.Logger,
		r.HTTPClient,
		r.resolverAuth(),
		registryDomain,
	)
	if err != nil {
		return "", cas.ErrNoVersionMetadata
	}

	moduleURL, err := BuildRequestURL(registryDomain, moduleRegistryBasePath, modulePath, version)
	if err != nil {
		return "", cas.ErrNoVersionMetadata
	}

	terraformGet, err := GetTerraformGetHeader(ctx, r.Logger, r.HTTPClient, r.resolverAuth(), moduleURL)
	if err != nil {
		return "", cas.ErrNoVersionMetadata
	}

	downloadURL, err := GetDownloadURLFromHeader(moduleURL, terraformGet)
	if err != nil {
		return "", cas.ErrNoVersionMetadata
	}

	return tfrDownloadKey(downloadURL), nil
}

// tfrDownloadKey returns the store key of the archive at an X-Terraform-Get download URL.
func tfrDownloadKey(downloadURL string) string {
	return cas.ContentKey("tfr-xtg", downloadURL)
}
