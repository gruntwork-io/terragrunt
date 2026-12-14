package getter_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newCLIConfigHostsFixture returns a registry test server that counts service
// discovery requests, and a RegistryAuth whose ~/.tofurc holds tofurc.
func newCLIConfigHostsFixture(
	t *testing.T,
	tofurc func(server *httptest.Server) string,
) (*httptest.Server, getter.RegistryAuth, *atomic.Int64) {
	t.Helper()

	return newCLIConfigHostsFixtureWithRequestHook(t, func(*http.Request) {}, tofurc)
}

// newCLIConfigHostsFixtureWithRequestHook is newCLIConfigHostsFixture with a hook
// that sees every request the registry test server receives.
func newCLIConfigHostsFixtureWithRequestHook(
	t *testing.T,
	requestHook func(*http.Request),
	tofurc func(server *httptest.Server) string,
) (*httptest.Server, getter.RegistryAuth, *atomic.Int64) {
	t.Helper()

	var discoveryHits atomic.Int64

	server := newRegistryTestServerWithRequestHook(t, func(r *http.Request) {
		if r.URL.Path == "/.well-known/terraform.json" {
			discoveryHits.Add(1)
		}

		requestHook(r)
	})

	const home = "/virtual/home"

	v := venv.MemVenv().
		WithGOOS("linux").
		WithHTTP(server.Client()).
		WithUserHomeDir(func() (string, error) { return home, nil })

	require.NoError(t, v.FS.MkdirAll(home, 0o755))
	require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(home, ".tofurc"), []byte(tofurc(server)), 0o600))

	return server, getter.NewRegistryAuth(v), &discoveryHits
}

// TestPinModuleVersionHonorsCLIConfigHostServices pins that a `host` block for the
// default registry sends a host-less tfr:/// source to the configured modules.v1
// URL instead of running service discovery against the public registry
// (https://github.com/gruntwork-io/terragrunt/issues/7558).
func TestPinModuleVersionHonorsCLIConfigHostServices(t *testing.T) {
	t.Parallel()

	server, auth, discoveryHits := newCLIConfigHostsFixture(t, func(server *httptest.Server) string {
		return `
host "registry.opentofu.org" {
  services = {
    "modules.v1" = "` + server.URL + `/v1/modules/"
  }
}
`
	})

	source := "tfr:///terraform-aws-modules/vpc/aws"

	pinned, err := getter.PinModuleVersion(
		t.Context(), logger.CreateLogger(), server.Client(), auth, tfimpl.OpenTofu, source, "~> 3.0",
	)
	require.NoError(t, err)
	assert.Equal(t, source+"?version=3.4.0", pinned)
	assert.Zero(t, discoveryHits.Load(), "service discovery must be skipped for a host with configured services")
}

// TestGetModuleRegistryURLBasePathHonorsCLIConfigHostServices pins that an explicit
// tfr:// host with its own `host` block uses the configured modules.v1 URL.
func TestGetModuleRegistryURLBasePathHonorsCLIConfigHostServices(t *testing.T) {
	t.Parallel()

	server, auth, discoveryHits := newCLIConfigHostsFixture(t, func(server *httptest.Server) string {
		return `
host "` + server.Listener.Addr().String() + `" {
  services = {
    "modules.v1" = "https://private.example.com/terraform/tf/v1/modules/"
  }
}
`
	})

	basePath, err := getter.GetModuleRegistryURLBasePath(
		t.Context(), logger.CreateLogger(), server.Client(), auth, server.Listener.Addr().String(),
	)
	require.NoError(t, err)
	assert.Equal(t, "https://private.example.com/terraform/tf/v1/modules/", basePath)
	assert.Zero(t, discoveryHits.Load())
}

// TestGetModuleRegistryURLBasePathFallsBackToDiscovery pins that `host` blocks for
// other hosts, or without a modules.v1 entry, leave service discovery in charge.
func TestGetModuleRegistryURLBasePathFallsBackToDiscovery(t *testing.T) {
	t.Parallel()

	server, auth, discoveryHits := newCLIConfigHostsFixture(t, func(server *httptest.Server) string {
		return `
host "registry.opentofu.org" {
  services = {
    "modules.v1" = "https://private.example.com/terraform/tf/v1/modules/"
  }
}

host "` + server.Listener.Addr().String() + `" {
  services = {
    "providers.v1" = "/v1/providers/"
  }
}
`
	})

	basePath, err := getter.GetModuleRegistryURLBasePath(
		t.Context(), logger.CreateLogger(), server.Client(), auth, server.Listener.Addr().String(),
	)
	require.NoError(t, err)
	assert.Equal(t, "/v1/modules/", basePath)
	assert.Equal(t, int64(1), discoveryHits.Load())
}

// TestGetModuleRegistryURLBasePathResolvesRelativeCLIConfigHostServices pins that a
// host-relative or scheme-relative modules.v1 value is resolved against the
// discovery URL, so a scheme-relative value routes to its own host.
func TestGetModuleRegistryURLBasePathResolvesRelativeCLIConfigHostServices(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		expected func(host string) string
		name     string
		modules  string
	}{
		{
			name:     "scheme-relative",
			modules:  "//private.example.com/v1/modules/",
			expected: func(string) string { return "https://private.example.com/v1/modules/" },
		},
		{
			name:     "host-relative",
			modules:  "/custom/v1/modules/",
			expected: func(host string) string { return "https://" + host + "/custom/v1/modules/" },
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server, auth, discoveryHits := newCLIConfigHostsFixture(t, func(server *httptest.Server) string {
				return `
host "` + server.Listener.Addr().String() + `" {
  services = {
    "modules.v1" = "` + tc.modules + `"
  }
}
`
			})

			host := server.Listener.Addr().String()

			basePath, err := getter.GetModuleRegistryURLBasePath(
				t.Context(), logger.CreateLogger(), server.Client(), auth, host,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.expected(host), basePath)
			assert.Zero(t, discoveryHits.Load())

			moduleURL, err := getter.BuildRequestURL(host, basePath, "acme/vpc/aws", "1.0.0")
			require.NoError(t, err)
			assert.Equal(t, tc.expected(host)+"acme/vpc/aws/1.0.0/download", moduleURL.String())
		})
	}
}

// TestPinModuleVersionCLIConfigHostCredentials pins that requests sent to a mirror
// named by a `host` block carry the registry host's credentials first, as OpenTofu
// does, and fall back to the mirror host's own credentials.
func TestPinModuleVersionCLIConfigHostCredentials(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		credentials func(mirrorHost string) string
		name        string
		expected    string
	}{
		{
			name: "registry host credentials",
			credentials: func(string) string {
				return `
credentials "registry.opentofu.org" {
  token = "registry-token"
}
`
			},
			expected: "Bearer registry-token",
		},
		{
			name: "registry host credentials before mirror host credentials",
			credentials: func(mirrorHost string) string {
				return `
credentials "` + mirrorHost + `" {
  token = "mirror-token"
}

credentials "registry.opentofu.org" {
  token = "registry-token"
}
`
			},
			expected: "Bearer registry-token",
		},
		{
			name: "mirror host credentials without registry host credentials",
			credentials: func(mirrorHost string) string {
				return `
credentials "` + mirrorHost + `" {
  token = "mirror-token"
}
`
			},
			expected: "Bearer mirror-token",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int64

			server, auth, discoveryHits := newCLIConfigHostsFixtureWithRequestHook(t, func(r *http.Request) {
				requests.Add(1)
				assert.Equal(t, tc.expected, r.Header.Get("Authorization"))
			}, func(server *httptest.Server) string {
				serverURL, err := url.Parse(server.URL)
				require.NoError(t, err)

				return `
host "registry.opentofu.org" {
  services = {
    "modules.v1" = "` + server.URL + `/v1/modules/"
  }
}
` + tc.credentials(serverURL.Hostname())
			})

			source := "tfr:///terraform-aws-modules/vpc/aws"

			pinned, err := getter.PinModuleVersion(
				t.Context(), logger.CreateLogger(), server.Client(), auth, tfimpl.OpenTofu, source, "~> 3.0",
			)
			require.NoError(t, err)
			assert.Equal(t, source+"?version=3.4.0", pinned)
			assert.Zero(t, discoveryHits.Load())
			assert.Positive(t, requests.Load(), "the mirror must receive the versions request")

			moduleURL, err := getter.BuildRequestURL(
				"registry.opentofu.org", server.URL+"/v1/modules/", "terraform-aws-modules/vpc/aws", "3.4.0",
			)
			require.NoError(t, err)

			_, err = getter.GetTerraformGetHeader(
				t.Context(), logger.CreateLogger(), server.Client(), auth, "registry.opentofu.org", moduleURL,
			)
			require.NoError(t, err)
		})
	}
}

// TestPinModuleVersionCLIConfigHostServicesWithQuery pins that a query string on a
// configured modules.v1 URL does not swallow the module path: the path is joined
// onto the URL path, as OpenTofu's ResolveReference-based join does.
func TestPinModuleVersionCLIConfigHostServicesWithQuery(t *testing.T) {
	t.Parallel()

	server, auth, discoveryHits := newCLIConfigHostsFixtureWithRequestHook(t, func(r *http.Request) {
		assert.Equal(t, "/v1/modules/terraform-aws-modules/vpc/aws/versions", r.URL.Path)
	}, func(server *httptest.Server) string {
		return `
host "registry.opentofu.org" {
  services = {
    "modules.v1" = "` + server.URL + `/v1/modules/?x=1"
  }
}
`
	})

	source := "tfr:///terraform-aws-modules/vpc/aws"

	pinned, err := getter.PinModuleVersion(
		t.Context(), logger.CreateLogger(), server.Client(), auth, tfimpl.OpenTofu, source, "~> 3.0",
	)
	require.NoError(t, err)
	assert.Equal(t, source+"?version=3.4.0", pinned)
	assert.Zero(t, discoveryHits.Load())
}

// TestBuildRequestURLQueryOnBasePath pins that a query or fragment on the modules.v1
// base URL never ends up holding the module path.
func TestBuildRequestURLQueryOnBasePath(t *testing.T) {
	t.Parallel()

	for _, basePath := range []string{
		"https://mirror.example.com/v1/modules/?x=1",
		"https://mirror.example.com/v1/modules?x=1",
		"https://mirror.example.com/v1/modules/#frag",
	} {
		moduleURL, err := getter.BuildRequestURL("registry.opentofu.org", basePath, "acme/vpc/aws", "1.0.0")
		require.NoError(t, err)
		assert.Equal(t, "https://mirror.example.com/v1/modules/acme/vpc/aws/1.0.0/download", moduleURL.String(), basePath)
	}
}
