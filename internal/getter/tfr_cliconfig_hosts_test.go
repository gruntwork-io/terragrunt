package getter_test

import (
	"net/http"
	"net/http/httptest"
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

	var discoveryHits atomic.Int64

	server := newRegistryTestServerWithRequestHook(t, func(r *http.Request) {
		if r.URL.Path == "/.well-known/terraform.json" {
			discoveryHits.Add(1)
		}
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
