package getter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"errors"

	semver "github.com/gruntwork-io/terragrunt/internal/semver"
	"github.com/gruntwork-io/terragrunt/internal/tf/cache/helpers"
	"github.com/gruntwork-io/terragrunt/internal/tf/cliconfig"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	svchost "github.com/hashicorp/terraform-svchost"
	"golang.org/x/sync/singleflight"
)

const (
	serviceDiscoveryPath = "/.well-known/terraform.json"
	modulesServiceID     = "modules.v1"
	authTokenEnvName     = "TG_TF_REGISTRY_TOKEN"

	// maxRegistryResponseBytes bounds a registry response. The largest of them
	// lists a module's versions: the longest public lists run to several hundred
	// KiB and grow with every release.
	maxRegistryResponseBytes = 32 << 20
)

// RegistryServicePath is the modules service path returned by service discovery.
type RegistryServicePath struct {
	ModulesPath string `json:"modules.v1"`
}

// MalformedRegistryURLErr is returned when the tfr:// URL is malformed.
type MalformedRegistryURLErr struct {
	reason string
}

func (e MalformedRegistryURLErr) Error() string {
	return "tfr getter URL is malformed: " + e.reason
}

// ServiceDiscoveryErr is returned when the service-discovery protocol fails.
type ServiceDiscoveryErr struct {
	reason string
}

func (e ServiceDiscoveryErr) Error() string {
	return "Error identifying module registry API location: " + e.reason
}

// ModuleDownloadErr is returned when downloading the module fails.
type ModuleDownloadErr struct {
	sourceURL string
	details   string
}

func (e ModuleDownloadErr) Error() string {
	return fmt.Sprintf("Error downloading module from %s: %s", e.sourceURL, e.details)
}

// RegistryAPIErr is returned for non-2xx responses from the registry.
type RegistryAPIErr struct {
	url        string
	statusCode int
}

func (e RegistryAPIErr) Error() string {
	return fmt.Sprintf("Failed to fetch url %s: status code %d", e.url, e.statusCode)
}

// ConstraintParseErr is returned when a version constraint cannot be parsed.
type ConstraintParseErr struct {
	err        error
	constraint string
}

func (e ConstraintParseErr) Error() string {
	return fmt.Sprintf("invalid version constraint %q: %s", e.constraint, e.err)
}

func (e ConstraintParseErr) Unwrap() error {
	return e.err
}

// NoMatchingVersionErr is returned when no published module version satisfies
// the requested version constraint.
type NoMatchingVersionErr struct {
	constraint     string
	modulePath     string
	registryDomain string
}

func (e NoMatchingVersionErr) Error() string {
	return fmt.Sprintf(
		"no published version of module %s on registry %s satisfies constraint %q",
		e.modulePath, e.registryDomain, e.constraint,
	)
}

// GetModuleRegistryURLBasePath performs the OpenTofu/Terraform
// service-discovery protocol against `domain` and returns the base path
// under which modules are hosted.
//
// See https://www.terraform.io/docs/internals/remote-service-discovery.html.
func GetModuleRegistryURLBasePath(
	ctx context.Context,
	l log.Logger,
	c vhttp.Client,
	auth RegistryAuth,
	domain string,
) (string, error) {
	// A `host` block in the user's CLI config overrides service discovery for that
	// host, the same way OpenTofu and Terraform treat it.
	if modulesPath, err := auth.configuredModulesService(domain); err != nil {
		return "", err
	} else if modulesPath != "" {
		return modulesPath, nil
	}

	sdURL := url.URL{
		Scheme: SchemeHTTPS,
		Host:   domain,
		Path:   serviceDiscoveryPath,
	}

	bodyData, _, err := httpGETAndGetResponse(ctx, l, c, auth, domain, &sdURL)
	if err != nil {
		return "", err
	}

	var respJSON RegistryServicePath
	if err := json.Unmarshal(bodyData, &respJSON); err != nil {
		return "", ServiceDiscoveryErr{
			reason: fmt.Sprintf("Error parsing response body %s: %s", string(bodyData), err),
		}
	}

	if respJSON.ModulesPath == "" {
		return "", ServiceDiscoveryErr{reason: "modules.v1 missing in discovery response"}
	}

	return respJSON.ModulesPath, nil
}

// GetTerraformGetHeader makes a GET against `url` and returns the value of
// the X-Terraform-Get header (or the body's `location` field as a fallback).
// registryDomain is the module's registry host, whose credentials are tried
// before those of the host `url` points at.
func GetTerraformGetHeader(
	ctx context.Context,
	l log.Logger,
	c vhttp.Client,
	auth RegistryAuth,
	registryDomain string,
	url *url.URL,
) (string, error) {
	body, header, err := httpGETAndGetResponse(ctx, l, c, auth, registryDomain, url)
	if err != nil {
		return "", ModuleDownloadErr{sourceURL: url.String(), details: "error receiving HTTP data"}
	}

	terraformGet := header.Get("X-Terraform-Get")
	if terraformGet != "" {
		return terraformGet, nil
	}

	var responseJSON map[string]string
	if err := json.Unmarshal(body, &responseJSON); err != nil {
		return "", ModuleDownloadErr{
			sourceURL: url.String(),
			details:   fmt.Sprintf("Error parsing response body %s: %s", string(body), err),
		}
	}

	terraformGet = responseJSON["location"]
	if terraformGet != "" {
		return terraformGet, nil
	}

	return "", ModuleDownloadErr{
		sourceURL: url.String(),
		details:   "no source URL was returned in header X-Terraform-Get and in location response from download URL",
	}
}

// GetDownloadURLFromHeader resolves a relative X-Terraform-Get value
// against the module URL.
func GetDownloadURLFromHeader(moduleURL *url.URL, terraformGet string) (string, error) {
	if strings.HasPrefix(terraformGet, "/") || strings.HasPrefix(terraformGet, "./") ||
		strings.HasPrefix(terraformGet, "../") {
		relativePathURL, err := url.Parse(terraformGet)
		if err != nil {
			return "", fmt.Errorf("parsing X-Terraform-Get value %q: %w", terraformGet, err)
		}

		terraformGet = moduleURL.ResolveReference(relativePathURL).String()
	}

	return terraformGet, nil
}

// BuildRequestURL constructs the registry download URL for the given module.
func BuildRequestURL(
	registryDomain, moduleRegistryBasePath, modulePath, version string,
) (*url.URL, error) {
	return moduleEndpointURL(registryDomain, moduleRegistryBasePath, modulePath, version, "download")
}

// moduleEndpointURL joins a module's endpoint path onto the modules.v1 base URL
// the way OpenTofu does: the base is parsed as a URL and the endpoint path is
// resolved against its path with [url.URL.ResolveReference], so a query string
// or fragment on the base is dropped instead of swallowing the module path. A
// base without a scheme lives on registryDomain. Unlike plain ResolveReference,
// a base path without a trailing slash is treated as a directory, as Terragrunt
// always has.
func moduleEndpointURL(registryDomain, moduleRegistryBasePath string, elems ...string) (*url.URL, error) {
	base, err := url.Parse(moduleRegistryBasePath)
	if err != nil {
		return nil, err
	}

	if !base.IsAbs() {
		registryRoot := &url.URL{Scheme: SchemeHTTPS, Host: registryDomain, Path: "/"}
		base = registryRoot.ResolveReference(base)
	}

	if !strings.HasSuffix(base.Path, "/") {
		base.Path += "/"

		if base.RawPath != "" {
			base.RawPath += "/"
		}
	}

	parts := make([]string, 0, len(elems))
	for _, elem := range elems {
		if elem = strings.Trim(elem, "/"); elem != "" {
			parts = append(parts, elem)
		}
	}

	return base.ResolveReference(&url.URL{Path: strings.Join(parts, "/")}), nil
}

// GetLatestModuleVersion queries the OpenTofu/Terraform module registry to
// list available versions for the given module and returns the latest stable
// (non-prerelease) version. Prereleases are excluded to match OpenTofu and
// Terraform's default behavior when resolving an unconstrained module
// version; if a user wants a prerelease, they must pin it explicitly via
// `?version=`.
func GetLatestModuleVersion(
	ctx context.Context,
	l log.Logger,
	c vhttp.Client,
	auth RegistryAuth,
	registryDomain, moduleRegistryBasePath, modulePath string,
) (string, error) {
	versions, err := listModuleVersions(
		ctx,
		l,
		c,
		auth,
		registryDomain,
		moduleRegistryBasePath,
		modulePath,
	)
	if err != nil {
		return "", err
	}

	stable := make([]*semver.Version, 0, len(versions))

	for _, v := range versions {
		if v.Prerelease() != "" {
			l.Debugf("Skipping prerelease version %q for module %s", v.Original(), modulePath)
			continue
		}

		stable = append(stable, v)
	}

	if len(stable) == 0 {
		return "", fmt.Errorf(
			"no stable versions found for module %s on registry %s; pin a version explicitly with ?version=",
			modulePath,
			registryDomain,
		)
	}

	latest := slices.MaxFunc(stable, func(a, b *semver.Version) int { return a.Compare(b) })

	return latest.Original(), nil
}

// GetMatchingModuleVersion queries the OpenTofu/Terraform module registry
// and returns the highest published version of the module that satisfies
// constraint (for example "~> 3.3" or ">= 1.0.0, < 2.0.0").
//
// Prerelease eligibility follows OpenTofu and Terraform: a prerelease version
// is a candidate only when the constraint operand itself names a prerelease
// with the same base version. hashicorp/go-version enforces this in
// Constraints.Check, so every published version is passed through unfiltered.
func GetMatchingModuleVersion(
	ctx context.Context,
	l log.Logger,
	c vhttp.Client,
	auth RegistryAuth,
	registryDomain, moduleRegistryBasePath, modulePath, constraint string,
) (string, error) {
	constraints, err := semver.ParseConstraint(constraint)
	if err != nil {
		return "", ConstraintParseErr{constraint: constraint, err: err}
	}

	versions, err := listModuleVersions(
		ctx,
		l,
		c,
		auth,
		registryDomain,
		moduleRegistryBasePath,
		modulePath,
	)
	if err != nil {
		return "", err
	}

	matching := make([]*semver.Version, 0, len(versions))

	for _, v := range versions {
		if constraints.Check(v) {
			matching = append(matching, v)
		}
	}

	if len(matching) == 0 {
		return "", NoMatchingVersionErr{
			constraint:     constraint,
			modulePath:     modulePath,
			registryDomain: registryDomain,
		}
	}

	match := slices.MaxFunc(matching, func(a, b *semver.Version) int { return a.Compare(b) })

	return match.Original(), nil
}

// PinModuleVersion resolves constraint against the OpenTofu/Terraform module
// registry addressed by the tfr:// source and returns the source URL rewritten
// to pin the exact version that satisfies the constraint. tofuImpl selects the
// default registry host when the source omits it, and which implementation's
// CLI config files supply registry credentials. See [RegistryAuth.Impl].
func PinModuleVersion(
	ctx context.Context,
	l log.Logger,
	c vhttp.Client,
	auth RegistryAuth,
	tofuImpl tfimpl.Type,
	source, constraint string,
) (string, error) {
	// Credential lookup must read the same implementation's CLI config files as domain selection.
	auth.Impl = tofuImpl

	sourceURL, err := url.Parse(source)
	if err != nil {
		return "", err
	}

	registryDomain := sourceURL.Host
	if registryDomain == "" {
		registryDomain = tfimpl.DefaultRegistryDomain(auth.registryEnv(), tofuImpl)
	}

	moduleRegistryBasePath, err := GetModuleRegistryURLBasePath(ctx, l, c, auth, registryDomain)
	if err != nil {
		return "", err
	}

	modulePath, _ := SourceDirSubdir(sourceURL.Path)

	version, err := GetMatchingModuleVersion(
		ctx,
		l,
		c,
		auth,
		registryDomain,
		moduleRegistryBasePath,
		modulePath,
		constraint,
	)
	if err != nil {
		return "", err
	}

	query := sourceURL.Query()
	query.Set("version", version)
	sourceURL.RawQuery = query.Encode()

	return sourceURL.String(), nil
}

// SourceHasVersionConstraint reports whether source is a tfr:// URL whose
// ?version= query holds a version constraint rather than an exact version.
func SourceHasVersionConstraint(source string) bool {
	sourceURL, err := url.Parse(source)
	if err != nil || sourceURL.Scheme != SchemeTFR {
		return false
	}

	version := sourceURL.Query().Get("version")
	if version == "" {
		return false
	}

	_, err = semver.Parse(version)

	return err != nil
}

// VersionResolver memoizes constraint resolution so that repeated or concurrent
// requests for the same module and constraint query the registry once instead
// of once each, over a single shared connection pool. It is safe for concurrent
// use; construct one with NewVersionResolver and share it for the lifetime of
// a run.
type VersionResolver struct {
	httpClient vhttp.Client
	cache      map[string]string
	flight     singleflight.Group
	auth       RegistryAuth
	mu         sync.Mutex
}

// NewVersionResolver returns a VersionResolver with an empty cache that
// issues registry-protocol requests through c.
func NewVersionResolver(c vhttp.Client) *VersionResolver {
	return &VersionResolver{
		httpClient: c,
		cache:      make(map[string]string),
	}
}

// WithAuth sets the credentials the registry protocol authenticates with.
// Without it the resolver sends no Authorization header at all.
func (r *VersionResolver) WithAuth(auth RegistryAuth) *VersionResolver {
	r.auth = auth
	return r
}

// Pin resolves constraint for the tfr:// source and returns the source URL
// rewritten with an exact ?version= pin, memoizing the result. Concurrent calls
// for the same source, constraint, and tofuImpl share a single registry query;
// later calls are served from the cache. See [PinModuleVersion].
func (r *VersionResolver) Pin(
	ctx context.Context,
	l log.Logger,
	tofuImpl tfimpl.Type,
	source, constraint string,
) (string, error) {
	key := source + "\x00" + constraint + "\x00" + string(tofuImpl)

	if pinned, ok := r.load(key); ok {
		return pinned, nil
	}

	pinned, err, _ := r.flight.Do(key, func() (any, error) {
		if pinned, ok := r.load(key); ok {
			return pinned, nil
		}

		pinned, err := PinModuleVersion(ctx, l, r.httpClient, r.auth, tofuImpl, source, constraint)
		if err != nil {
			return nil, err
		}

		r.store(key, pinned)

		return pinned, nil
	})
	if err != nil {
		return "", err
	}

	return pinned.(string), nil
}

func (r *VersionResolver) load(key string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	pinned, ok := r.cache[key]

	return pinned, ok
}

func (r *VersionResolver) store(key, pinned string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.cache[key] = pinned
}

// listModuleVersions queries the registry's list-versions endpoint for the
// module and returns every published version that parses as semver, preserving
// the order the registry returned. Unparsable entries are skipped with a debug
// log so a single malformed row cannot block resolution; prereleases are kept,
// leaving the prerelease policy to the caller. This implements the "List
// Available Versions for a Specific Module" endpoint of the Terraform Module
// Registry Protocol.
// See: https://developer.hashicorp.com/terraform/registry/api-docs#list-available-versions-for-a-specific-module
func listModuleVersions(
	ctx context.Context,
	l log.Logger,
	c vhttp.Client,
	auth RegistryAuth,
	registryDomain, moduleRegistryBasePath, modulePath string,
) ([]*semver.Version, error) {
	versionsURL, err := moduleEndpointURL(registryDomain, moduleRegistryBasePath, modulePath, "versions")
	if err != nil {
		return nil, fmt.Errorf("failed to parse versions URL for %s: %w", modulePath, err)
	}

	bodyData, _, err := httpGETAndGetResponse(ctx, l, c, auth, registryDomain, versionsURL)
	if err != nil {
		return nil, fmt.Errorf("failed to query module versions for %s: %w", modulePath, err)
	}

	var versionsResp moduleVersionsResponse
	if err := json.Unmarshal(bodyData, &versionsResp); err != nil {
		return nil, fmt.Errorf(
			"failed to parse module versions response for %s: %w",
			modulePath,
			err,
		)
	}

	if len(versionsResp.Modules) == 0 || len(versionsResp.Modules[0].Versions) == 0 {
		return nil, fmt.Errorf(
			"no versions found for module %s on registry %s",
			modulePath,
			registryDomain,
		)
	}

	parsed := make([]*semver.Version, 0, len(versionsResp.Modules[0].Versions))

	for _, v := range versionsResp.Modules[0].Versions {
		pv, err := semver.Parse(v.Version)
		if err != nil {
			l.Debugf("Skipping unparsable version %q for module %s: %v", v.Version, modulePath, err)
			continue
		}

		parsed = append(parsed, pv)
	}

	return parsed, nil
}

// moduleVersionsResponse is the registry API response for the list-versions endpoint.
type moduleVersionsResponse struct {
	Modules []moduleVersionsEntry `json:"modules"`
}

// moduleVersionsEntry holds the versions list for a single module.
type moduleVersionsEntry struct {
	Versions []moduleVersion `json:"versions"`
}

// moduleVersion is a single version record in the registry response.
type moduleVersion struct {
	Version string `json:"version"`
}

// RegistryAuth carries the virtualized environment the registry protocol authenticates
// through, so nothing on the path reaches for process state of its own. Build one with
// [NewRegistryAuth]; the zero value carries no venv and cannot authenticate.
type RegistryAuth struct {
	Venv *venv.Venv

	cache *registryAuthCache

	// Impl selects which implementation's CLI config files supply credentials; the zero value reads OpenTofu's locations.
	Impl tfimpl.Type
}

// NewRegistryAuth returns the credentials the registry protocol authenticates with, memoizing
// the user's CLI config so a run parses it once rather than once per registry request.
func NewRegistryAuth(v *venv.Venv) RegistryAuth {
	if v == nil {
		panic(ErrNilVenv)
	}

	return RegistryAuth{Venv: v, Impl: tfimpl.OpenTofu, cache: &registryAuthCache{}}
}

// registryAuthCache memoizes the user's CLI config per implementation for the lifetime of the
// [RegistryAuth] holding it, so mixed OpenTofu/Terraform runs never share the wrong credentials.
type registryAuthCache struct {
	entries map[tfimpl.Type]*registryAuthCacheEntry
	mu      sync.Mutex
}

// registryAuthCacheEntry is one implementation's parsed credentials source and host
// blocks, or the error parsing produced.
type registryAuthCacheEntry struct {
	credentialsSource *cliconfig.CredentialsSource
	err               error
	hosts             []cliconfig.ConfigHost
}

// applyHostToken adds an Authorization header to req based on the user's
// OpenTofu/Terraform CLI config or the TG_TF_REGISTRY_TOKEN env var.
//
// OpenTofu authenticates every registry request with the credentials of the
// module's registry host, even when a `host` block points modules.v1 at a
// mirror, so registryHost's credentials are checked first. The request host's
// credentials follow, which keeps configurations keyed on the mirror working.
func applyHostToken(req *http.Request, auth RegistryAuth, registryHost string) (*http.Request, error) {
	userConfig, err := auth.loadUserConfig()
	if err != nil {
		return nil, err
	}

	if credentialsSource := userConfig.credentialsSource; credentialsSource != nil {
		if registryHost != "" {
			if host, err := svchost.ForComparison(registryHost); err == nil {
				if creds := credentialsSource.ForHost(host); creds != nil {
					creds.PrepareRequest(req)
					return req, nil
				}
			}
		}

		if creds := credentialsSource.
			ForHost(svchost.Hostname(req.URL.Hostname())); creds != nil {
			creds.PrepareRequest(req)
			return req, nil
		}
	}

	if authToken := auth.registryEnv()[authTokenEnvName]; authToken != "" {
		req.Header.Add("Authorization", "Bearer "+authToken)
	}

	return req, nil
}

// configuredModulesService returns the modules.v1 URL that a `host` block in the
// user's CLI config sets for domain, or "" when no such block sets one, in which
// case the caller falls back to service discovery.
func (auth RegistryAuth) configuredModulesService(domain string) (string, error) {
	userConfig, err := auth.loadUserConfig()
	if err != nil {
		return "", err
	}

	if len(userConfig.hosts) == 0 {
		return "", nil
	}

	want, err := svchost.ForComparison(domain)
	if err != nil {
		return "", nil //nolint:nilerr // no host block matches a name svchost rejects; use discovery
	}

	for _, host := range userConfig.hosts {
		got, err := svchost.ForComparison(host.Name)
		if err != nil || got != want {
			continue
		}

		if modulesPath := host.Services[modulesServiceID]; modulesPath != "" {
			// Resolve against the discovery URL, as OpenTofu and Terraform do, so a
			// host-relative ("/v1/modules/") or scheme-relative ("//host/v1/modules/")
			// value is not later glued onto the registry host as a path.
			ref, err := url.Parse(modulesPath)
			if err != nil {
				return "", fmt.Errorf(
					"invalid %s URL %q in CLI config host block %q: %w",
					modulesServiceID, modulesPath, host.Name, err,
				)
			}

			discoveryURL := &url.URL{Scheme: SchemeHTTPS, Host: domain, Path: serviceDiscoveryPath}

			return discoveryURL.ResolveReference(ref).String(), nil
		}
	}

	return "", nil
}

// loadUserConfig returns the memoized parts of the user's CLI config for auth.Impl.
// The entry is empty (never nil) when no user CLI config is reachable.
func (auth RegistryAuth) loadUserConfig() (*registryAuthCacheEntry, error) {
	if !auth.canLoadUserConfig() {
		return &registryAuthCacheEntry{}, nil
	}

	if auth.cache == nil {
		entry := auth.readUserConfig()

		return entry, entry.err
	}

	// Every non-Terraform implementation reads the same tofu-order files, so share one entry.
	impl := tfimpl.OpenTofu
	if auth.Impl == tfimpl.Terraform {
		impl = tfimpl.Terraform
	}

	auth.cache.mu.Lock()
	defer auth.cache.mu.Unlock()

	entry, ok := auth.cache.entries[impl]
	if !ok {
		entry = auth.readUserConfig()

		if auth.cache.entries == nil {
			auth.cache.entries = make(map[tfimpl.Type]*registryAuthCacheEntry)
		}

		auth.cache.entries[impl] = entry
	}

	return entry, entry.err
}

// readUserConfig parses the user's CLI config through the injected venv.
func (auth RegistryAuth) readUserConfig() *registryAuthCacheEntry {
	cliCfg, err := cliconfig.LoadUserConfig(auth.Venv, auth.Impl)
	if err != nil {
		return &registryAuthCacheEntry{err: err}
	}

	return &registryAuthCacheEntry{
		credentialsSource: cliCfg.CredentialsSource(auth.Venv.Env),
		hosts:             cliCfg.Hosts,
	}
}

// registryEnv returns the environment the registry token is read from. The zero-value
// RegistryAuth carries no venv, which is how [NewTFRResolver] spells an anonymous probe
// before a caller supplies credentials, so it reads as an empty environment.
func (auth RegistryAuth) registryEnv() map[string]string {
	if auth.Venv == nil {
		return nil
	}

	return auth.Venv.Env
}

// canLoadUserConfig reports whether the carried venv supplies every handle
// [cliconfig.LoadUserConfig] asserts, so a venv missing one reads as "no user config"
// rather than panicking deep inside a module download.
func (auth RegistryAuth) canLoadUserConfig() bool {
	return auth.Venv != nil &&
		auth.Venv.Env != nil &&
		auth.Venv.FS != nil &&
		auth.Venv.Platform != nil &&
		auth.Venv.Platform.UserHomeDir != nil
}

// httpGETAndGetResponse performs a GET against getURL and returns its body and headers.
// registryHost is the module's registry host, used to pick credentials.
func httpGETAndGetResponse(
	ctx context.Context,
	l log.Logger,
	c vhttp.Client,
	auth RegistryAuth,
	registryHost string,
	getURL *url.URL,
) ([]byte, *http.Header, error) {
	if getURL == nil {
		return nil, nil, errors.New("httpGETAndGetResponse received nil getURL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, getURL.String(), nil)
	if err != nil {
		return nil, nil, fmt.Errorf("building registry HTTP request for %s: %w", getURL, err)
	}

	req, err = applyHostToken(req, auth, registryHost)
	if err != nil {
		return nil, nil, fmt.Errorf("applying registry auth token for %s: %w", getURL, err)
	}

	resp, err := c.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("executing registry HTTP request to %s: %w", getURL, err)
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			l.Warnf("Error closing response body: %v", err)
		}
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, RegistryAPIErr{url: getURL.String(), statusCode: resp.StatusCode}
	}

	bodyData, err := helpers.ReadBody(resp.Body, resp.ContentLength, maxRegistryResponseBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("reading registry response body from %s: %w", getURL, err)
	}

	return bodyData, &resp.Header, nil
}
