package config_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/strict/controls"
	"github.com/gruntwork-io/terragrunt/internal/tf/cliconfig"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/internal/worker"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
)

// The module address, version and token the in-process registry serves.
const (
	tfrTestModule  = "acme/catalog/null"
	tfrTestVersion = "1.0.0"
	tfrTestToken   = "registry-token"
)

// TestGenerateStackTFRReachesGetter: a tfr:// component reaches the registry getter.
func TestGenerateStackTFRReachesGetter(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		kind   string
		source string
	}{
		{name: "unit", kind: "unit", source: "tfr://" + ociTestRegistry + "/" + tfrTestModule},
		{name: "stack", kind: "stack", source: "tfr://" + ociTestRegistry + "/" + tfrTestModule},
		{name: "upper-case scheme", kind: "unit", source: "TFR://" + ociTestRegistry + "/" + tfrTestModule},
		{name: "forced form", kind: "unit", source: "tfr::https://" + ociTestRegistry + "/" + tfrTestModule},
		{name: "default registry host", kind: "unit", source: "tfr:///" + tfrTestModule},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := venv.MemVenv().
				WithEnv(map[string]string{"HOME": ociTestHome}).
				WithUserHomeDir(func() (string, error) { return ociTestHome, nil })

			stackPath := ociStackFixture(t, v.FS, tc.kind, tc.source+"?version="+tfrTestVersion)

			err := generateTFRStack(t, v, stackPath)
			require.ErrorIs(t, err, vhttp.ErrNoNetwork, "the registry getter must send the service discovery request")
		})
	}
}

// TestGenerateStackTFRBadCredentialsFileFails: a CLI credentials file that does not load fails generation.
func TestGenerateStackTFRBadCredentialsFileFails(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		expected    error
		name        string
		credentials string
	}{
		{
			name:        "unparsable",
			credentials: "credentials \"" + ociTestRegistry + "\" {\n  token = \"x\"\n",
			expected:    cliconfig.ErrUserConfig,
		},
		{
			name:        "invalid hostname",
			credentials: `{"credentials": {"not a host": {"token": "x"}}}`,
			expected:    cliconfig.ErrInvalidUserConfig,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := venv.MemVenv().
				WithEnv(map[string]string{"HOME": ociTestHome, "APPDATA": ociTestHome}).
				WithUserHomeDir(func() (string, error) { return ociTestHome, nil })
			writeTFRCredentials(t, v, tc.credentials)

			stackPath := ociStackFixture(t, v.FS, "unit", "tfr://"+ociTestRegistry+"/"+tfrTestModule+"?version="+tfrTestVersion)

			err := generateTFRStack(t, v, stackPath)
			require.ErrorIs(t, err, tc.expected)
		})
	}
}

// TestGenerateStackTFRGeneratesComponent: every tfr:// source form generates its component, with and without the CAS.
func TestGenerateStackTFRGeneratesComponent(t *testing.T) {
	t.Parallel()

	registry := newTFRRegistry(t, "")
	host := registry.Listener.Addr().String()

	testCases := []struct {
		env      map[string]string
		name     string
		kind     string
		source   string
		wantFile string
		attrs    []string
		noCAS    bool
	}{
		{
			name:     "module unit without the CAS",
			kind:     "unit",
			source:   tfrCatalogSource(host, "modules/vpc"),
			attrs:    []string{"no_validation = true"},
			noCAS:    true,
			wantFile: "main.tf",
		},
		{
			name:     "module unit through the CAS",
			kind:     "unit",
			source:   tfrCatalogSource(host, "modules/vpc"),
			attrs:    []string{"no_validation = true"},
			wantFile: "main.tf",
		},
		{
			name:     "catalog unit through the CAS",
			kind:     "unit",
			source:   tfrCatalogSource(host, "units/a"),
			wantFile: config.DefaultTerragruntConfigPath,
		},
		{
			name:     "catalog stack without the CAS",
			kind:     "stack",
			source:   tfrCatalogSource(host, "stacks/svc"),
			noCAS:    true,
			wantFile: config.DefaultStackFile,
		},
		{
			name:     "catalog stack through the CAS",
			kind:     "stack",
			source:   tfrCatalogSource(host, "stacks/svc"),
			wantFile: config.DefaultStackFile,
		},
		{
			name:     "latest version",
			kind:     "unit",
			source:   "tfr://" + host + "/" + tfrTestModule + "//modules/vpc",
			attrs:    []string{"no_validation = true"},
			wantFile: "main.tf",
		},
		{
			name:     "upper-case scheme",
			kind:     "unit",
			source:   "TFR://" + host + "/" + tfrTestModule + "//modules/vpc?version=" + tfrTestVersion,
			attrs:    []string{"no_validation = true"},
			wantFile: "main.tf",
		},
		{
			name:     "forced form",
			kind:     "unit",
			source:   tfrForcedCatalogSource(host, "modules/vpc"),
			attrs:    []string{"no_validation = true"},
			wantFile: "main.tf",
		},
		{
			name:     "default registry host without the CAS",
			kind:     "unit",
			source:   "tfr:///" + tfrTestModule + "//modules/vpc?version=" + tfrTestVersion,
			attrs:    []string{"no_validation = true"},
			env:      map[string]string{"TG_TF_DEFAULT_REGISTRY_HOST": host},
			noCAS:    true,
			wantFile: "main.tf",
		},
		{
			name:     "default registry host through the CAS",
			kind:     "unit",
			source:   "tfr:///" + tfrTestModule + "//modules/vpc?version=" + tfrTestVersion,
			attrs:    []string{"no_validation = true"},
			env:      map[string]string{"TG_TF_DEFAULT_REGISTRY_HOST": host},
			wantFile: "main.tf",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := tfrCatalogVenv(t, registry, tc.env)
			stackPath := catalogLiveStack(t, v, tc.kind, tc.source, tc.attrs...)

			err := generateTFRStack(t, v, stackPath, func(pctx *config.ParsingContext) { pctx.NoCAS = tc.noCAS })
			require.NoError(t, err)

			assert.FileExists(t, filepath.Join(filepath.Dir(stackPath), config.StackDir, "svc", tc.wantFile))
		})
	}
}

// TestGenerateStackTFRCatalogUpdateSourceWithCAS: the CAS rewrites a tfr:// catalog, --no-cas copies it verbatim.
func TestGenerateStackTFRCatalogUpdateSourceWithCAS(t *testing.T) {
	t.Parallel()

	registry := newTFRRegistry(t, "")

	testCases := []struct {
		name      string
		wantMatch string
		noCAS     bool
	}{
		{name: "through the CAS", wantMatch: casStackRefPattern},
		{name: "without the CAS", wantMatch: `"\.\./\.\.//units/a"`, noCAS: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := tfrCatalogVenv(t, registry, nil)
			stackPath := catalogLiveStack(t, v, "stack", tfrCatalogSource(registry.Listener.Addr().String(), "stacks/svc"))

			err := generateTFRStack(t, v, stackPath, func(pctx *config.ParsingContext) { pctx.NoCAS = tc.noCAS })
			require.NoError(t, err)

			content, err := vfs.ReadFile(v.FS, filepath.Join(
				filepath.Dir(stackPath), config.StackDir, "svc", config.DefaultStackFile,
			))
			require.NoError(t, err)

			assert.Regexp(t, tc.wantMatch, string(content))
		})
	}
}

// TestGenerateStackTFRCASOfflineMissFails: --cas-offline refuses to contact the registry for a package the store lacks.
func TestGenerateStackTFRCASOfflineMissFails(t *testing.T) {
	t.Parallel()

	registry := newTFRRegistry(t, "")

	v := tfrCatalogVenv(t, registry, nil)
	stackPath := catalogLiveStack(t, v, "stack", tfrCatalogSource(registry.Listener.Addr().String(), "stacks/svc"))

	err := generateTFRStack(t, v, stackPath, func(pctx *config.ParsingContext) { pctx.CASOffline = true })
	require.ErrorIs(t, err, cas.ErrCASOffline)

	assert.NoFileExists(t, filepath.Join(filepath.Dir(stackPath), config.StackDir, "svc", config.DefaultStackFile))
	assert.Zero(t, registry.downloads.Load(), "the offline run must not download the package")
}

// TestGenerateStackTFRCASOfflineHitServesStore: --cas-offline generates a tfr:// package that an online run stored.
func TestGenerateStackTFRCASOfflineHitServesStore(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		source func(host, subdir string) string
		name   string
	}{
		{name: "tfr scheme", source: tfrCatalogSource},
		{name: "forced form", source: tfrForcedCatalogSource},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			registry := newTFRRegistry(t, "")
			source := tc.source(registry.Listener.Addr().String(), "stacks/svc")

			v := tfrCatalogVenv(t, registry, nil)
			require.NoError(t, generateTFRStack(t, v, catalogLiveStack(t, v, "stack", source)))

			offline := v.WithHTTP(vhttp.NewNoNetworkClient())
			stackPath := catalogLiveStack(t, offline, "stack", source)

			err := generateTFRStack(t, offline, stackPath, func(pctx *config.ParsingContext) { pctx.CASOffline = true })
			require.NoError(t, err)

			assert.FileExists(t, filepath.Join(filepath.Dir(stackPath), config.StackDir, "svc", config.DefaultStackFile))
		})
	}
}

// TestGenerateStackTFRRepeatGenerationSkipsDownload: a second generation links the stored package, no archive download.
func TestGenerateStackTFRRepeatGenerationSkipsDownload(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		source func(host, subdir string) string
		name   string
	}{
		{name: "tfr scheme", source: tfrCatalogSource},
		{name: "forced form", source: tfrForcedCatalogSource},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			registry := newTFRRegistry(t, "")
			source := tc.source(registry.Listener.Addr().String(), "stacks/svc")

			v := tfrCatalogVenv(t, registry, nil)

			stackPath := catalogLiveStack(t, v, "stack", source)
			require.NoError(t, generateTFRStack(t, v, stackPath))

			downloads := registry.downloads.Load()
			require.Positive(t, downloads, "the first generation must download the package")

			stackPath = catalogLiveStack(t, v, "stack", source)
			require.NoError(t, generateTFRStack(t, v, stackPath))
			assert.Equal(t, downloads, registry.downloads.Load(), "the second generation must link the stored package")
		})
	}
}

// TestGenerateStackTFRDefaultRegistryHostKeysStore: a hostless tfr:/// source follows a changed default registry host.
func TestGenerateStackTFRDefaultRegistryHostKeysStore(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		source string
	}{
		{name: "tfr scheme", source: "tfr:///" + tfrTestModule + "//stacks/svc?version=" + tfrTestVersion},
		{name: "forced form", source: "tfr::tfr:///" + tfrTestModule + "//stacks/svc?version=" + tfrTestVersion},
		{name: "forced https form", source: "tfr::https:///" + tfrTestModule + "//stacks/svc?version=" + tfrTestVersion},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			first := newTFRRegistry(t, "")
			second := newTFRRegistry(t, "")

			v := tfrCatalogVenv(t, first, map[string]string{"TG_TF_DEFAULT_REGISTRY_HOST": first.Listener.Addr().String()})
			require.NoError(t, generateTFRStack(t, v, catalogLiveStack(t, v, "stack", tc.source)))
			require.Positive(t, first.downloads.Load(), "the first registry must serve the first generation")

			env := maps.Clone(v.Env)
			env["TG_TF_DEFAULT_REGISTRY_HOST"] = second.Listener.Addr().String()
			v = v.WithEnv(env)

			stackPath := catalogLiveStack(t, v, "stack", tc.source)
			require.NoError(t, generateTFRStack(t, v, stackPath))

			assert.FileExists(t, filepath.Join(filepath.Dir(stackPath), config.StackDir, "svc", config.DefaultStackFile))
			assert.Positive(t, second.downloads.Load(), "the second registry must serve the second generation")
		})
	}
}

// TestGenerateStackTFRDefaultRegistryHostFollowsBinary: a hostless tfr:/// source uses the selected binary's registry.
func TestGenerateStackTFRDefaultRegistryHostFollowsBinary(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		version  string
		wantHost string
		noCAS    bool
	}{
		{name: "terraform through the CAS", version: "Terraform v1.5.7\n", wantHost: "registry.terraform.io"},
		{name: "terraform without the CAS", version: "Terraform v1.5.7\n", wantHost: "registry.terraform.io", noCAS: true},
		{name: "opentofu through the CAS", version: "OpenTofu v1.7.2\n", wantHost: "registry.opentofu.org"},
		{name: "opentofu without the CAS", version: "OpenTofu v1.7.2\n", wantHost: "registry.opentofu.org", noCAS: true},
		{name: "no binary", wantHost: "registry.opentofu.org"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			hosts := &hostRecorder{}
			v := venv.MemVenv().
				WithEnv(map[string]string{"HOME": ociTestHome, "APPDATA": ociTestHome}).
				WithUserHomeDir(func() (string, error) { return ociTestHome, nil }).
				WithHTTP(hosts.client())

			if tc.version != "" {
				v = v.WithHandler(func(context.Context, vexec.Invocation) vexec.Result {
					return vexec.Result{Stdout: []byte(tc.version)}
				})
			}

			stackPath := ociStackFixture(t, v.FS, "unit", "tfr:///"+tfrTestModule+"?version="+tfrTestVersion)

			err := generateTFRStack(t, v, stackPath, func(pctx *config.ParsingContext) { pctx.NoCAS = tc.noCAS })
			require.Error(t, err)

			assert.Equal(t, []string{tc.wantHost}, hosts.list())
		})
	}
}

// TestGenerateStackTFRProbeOnlyForRegistrySources: a stack without a tfr source does not run the binary.
func TestGenerateStackTFRProbeOnlyForRegistrySources(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	v := venv.MemVenv().
		WithEnv(map[string]string{"HOME": ociTestHome}).
		WithUserHomeDir(func() (string, error) { return ociTestHome, nil }).
		WithHandler(func(context.Context, vexec.Invocation) vexec.Result {
			calls.Add(1)

			return vexec.Result{Stdout: []byte("Terraform v1.5.7\n")}
		})

	stackPath := ociStackFixture(t, v.FS, "unit", "https://"+ociTestRegistry+"/catalog.zip")

	err := generateTFRStack(t, v, stackPath)
	require.ErrorIs(t, err, vhttp.ErrNoNetwork)

	assert.Zero(t, calls.Load())
}

// TestGenerateStackTFRRegistryCredentials: a private registry accepts the token from each credential source.
func TestGenerateStackTFRRegistryCredentials(t *testing.T) {
	t.Parallel()

	registry := newTFRRegistry(t, tfrTestToken)
	host := registry.Listener.Addr().String()

	testCases := []struct {
		env         map[string]string
		name        string
		credentials string
		noCAS       bool
	}{
		{name: "credentials file through the CAS", credentials: tfrCredentialsFile(host, tfrTestToken)},
		{name: "credentials file without the CAS", credentials: tfrCredentialsFile(host, tfrTestToken), noCAS: true},
		{name: "token env var through the CAS", env: map[string]string{"TG_TF_REGISTRY_TOKEN": tfrTestToken}},
		{name: "token env var without the CAS", env: map[string]string{"TG_TF_REGISTRY_TOKEN": tfrTestToken}, noCAS: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := tfrCatalogVenv(t, registry, tc.env)
			writeTFRCredentials(t, v, tc.credentials)

			stackPath := catalogLiveStack(t, v, "unit", tfrCatalogSource(host, "modules/vpc"), "no_validation = true")

			err := generateTFRStack(t, v, stackPath, func(pctx *config.ParsingContext) { pctx.NoCAS = tc.noCAS })
			require.NoError(t, err)

			assert.FileExists(t, filepath.Join(filepath.Dir(stackPath), config.StackDir, "svc", "main.tf"))
		})
	}
}

// TestGenerateStackTFRRegistryRejectsCredentials: a missing or wrong token surfaces the registry's API error.
func TestGenerateStackTFRRegistryRejectsCredentials(t *testing.T) {
	t.Parallel()

	registry := newTFRRegistry(t, tfrTestToken)
	host := registry.Listener.Addr().String()

	testCases := []struct {
		name        string
		credentials string
		noCAS       bool
	}{
		{name: "no credentials through the CAS"},
		{name: "no credentials without the CAS", noCAS: true},
		{name: "wrong token through the CAS", credentials: tfrCredentialsFile(host, "wrong-token")},
		{name: "wrong token without the CAS", credentials: tfrCredentialsFile(host, "wrong-token"), noCAS: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := tfrCatalogVenv(t, registry, nil)
			writeTFRCredentials(t, v, tc.credentials)

			stackPath := catalogLiveStack(t, v, "unit", tfrCatalogSource(host, "modules/vpc"), "no_validation = true")

			err := generateTFRStack(t, v, stackPath, func(pctx *config.ParsingContext) { pctx.NoCAS = tc.noCAS })

			var apiErr getter.RegistryAPIErr
			require.ErrorAs(t, err, &apiErr)

			assert.NoFileExists(t, filepath.Join(filepath.Dir(stackPath), config.StackDir, "svc", "main.tf"))
		})
	}
}

// TestGenerateStackTFRParallelUnitsWithRacing: units of one stack file generate in parallel from a private registry.
func TestGenerateStackTFRParallelUnitsWithRacing(t *testing.T) {
	t.Parallel()

	registry := newTFRRegistry(t, tfrTestToken)
	source := tfrCatalogSource(registry.Listener.Addr().String(), "modules/vpc")
	units := []string{"a", "b", "c", "d"}

	testCases := []struct {
		name  string
		noCAS bool
	}{
		{name: "through the CAS"},
		{name: "without the CAS", noCAS: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := tfrCatalogVenv(t, registry, map[string]string{"TG_TF_REGISTRY_TOKEN": tfrTestToken})

			var body strings.Builder
			for _, unit := range units {
				body.WriteString("unit \"" + unit + "\" {\n  source        = \"" + source + "\"\n  path          = \"" +
					unit + "\"\n  no_validation = true\n}\n\n")
			}

			stackPath := filepath.Join(helpers.TmpDirWOSymlinks(t), "live", config.DefaultStackFile)
			require.NoError(t, v.FS.MkdirAll(filepath.Dir(stackPath), 0o755))
			require.NoError(t, vfs.WriteFile(v.FS, stackPath, []byte(body.String()), 0o644))

			err := generateTFRStack(t, v, stackPath, func(pctx *config.ParsingContext) { pctx.NoCAS = tc.noCAS })
			require.NoError(t, err)

			for _, unit := range units {
				assert.FileExists(t, filepath.Join(filepath.Dir(stackPath), config.StackDir, unit, "main.tf"))
			}
		})
	}
}

// hostRecorder is an HTTP client that answers 404 and records the hosts it is asked for.
type hostRecorder struct {
	hosts map[string]bool
	mu    sync.Mutex
}

// client returns the vhttp client that records into r.
func (r *hostRecorder) client() vhttp.Client {
	return vhttp.NewMemClient(func(_ context.Context, req *http.Request) (*http.Response, error) {
		r.mu.Lock()
		defer r.mu.Unlock()

		if r.hosts == nil {
			r.hosts = map[string]bool{}
		}

		r.hosts[req.URL.Host] = true

		return vhttp.Respond(http.StatusNotFound, nil, nil), nil
	})
}

// list returns the recorded hosts in sorted order.
func (r *hostRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Sorted(maps.Keys(r.hosts))
}

// tfrRegistry is an in-process module registry serving casCatalogFiles as one module version.
type tfrRegistry struct {
	*httptest.Server
	token     string
	downloads atomic.Int32
}

// newTFRRegistry starts a [tfrRegistry] that requires token on its API when token is set.
func newTFRRegistry(t *testing.T, token string) *tfrRegistry {
	t.Helper()

	archive := catalogZip(t, casCatalogFiles)
	r := &tfrRegistry{token: token}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/terraform.json", r.authorized(func(w http.ResponseWriter, req *http.Request) {
		http.ServeContent(w, req, "terraform.json", time.Time{}, strings.NewReader(`{"modules.v1":"/v1/modules/"}`))
	}))
	mux.HandleFunc(
		"GET /v1/modules/"+tfrTestModule+"/versions",
		r.authorized(func(w http.ResponseWriter, req *http.Request) {
			versions := `{"modules":[{"versions":[{"version":"` + tfrTestVersion + `"}]}]}`
			http.ServeContent(w, req, "versions.json", time.Time{}, strings.NewReader(versions))
		}),
	)
	mux.HandleFunc("GET /v1/modules/"+tfrTestModule+"/"+tfrTestVersion+"/download",
		r.authorized(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-Terraform-Get", "https://"+req.Host+"/archive/catalog.zip")
			w.WriteHeader(http.StatusNoContent)
		}),
	)
	mux.HandleFunc("/archive/catalog.zip", func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet {
			r.downloads.Add(1)
		}

		http.ServeContent(w, req, "catalog.zip", time.Time{}, bytes.NewReader(archive))
	})

	r.Server = httptest.NewTLSServer(mux)
	t.Cleanup(r.Close)

	return r
}

// authorized answers 401 to a registry API request that does not carry the registry's token.
func (r *tfrRegistry) authorized(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if r.token != "" && req.Header.Get("Authorization") != "Bearer "+r.token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		next(w, req)
	}
}

// tfrCatalogSource builds the tfr:// source selecting subdir from the registry's module.
func tfrCatalogSource(host, subdir string) string {
	return "tfr://" + host + "/" + tfrTestModule + "//" + subdir + "?version=" + tfrTestVersion
}

// tfrForcedCatalogSource is tfrCatalogSource in go-getter's tfr:: forced form.
func tfrForcedCatalogSource(host, subdir string) string {
	return "tfr::https://" + host + "/" + tfrTestModule + "//" + subdir + "?version=" + tfrTestVersion
}

// tfrCatalogVenv is casCatalogVenv trusting the registry, with APPDATA at its home, env added and an OpenTofu binary.
func tfrCatalogVenv(t *testing.T, registry *tfrRegistry, env map[string]string) *venv.Venv {
	t.Helper()

	v := casCatalogVenv(t)
	merged := maps.Clone(v.Env)
	merged["APPDATA"] = merged["HOME"]
	maps.Copy(merged, env)

	return v.WithEnv(merged).WithHTTP(registry.Client()).
		WithHandler(func(context.Context, vexec.Invocation) vexec.Result {
			return vexec.Result{Stdout: []byte("OpenTofu v1.7.2\n")}
		})
}

// tfrCredentialsFile renders the credentials.tfrc.json that `tofu login` writes for host.
func tfrCredentialsFile(host, token string) string {
	hostname, _, _ := strings.Cut(host, ":")

	return `{"credentials": {"` + hostname + `": {"token": "` + token + `"}}}`
}

// writeTFRCredentials writes content as the credentials.tfrc.json in the venv's home, or nothing when it is empty.
func writeTFRCredentials(t *testing.T, v *venv.Venv, content string) {
	t.Helper()

	if content == "" {
		return
	}

	dir, err := cliconfig.UserConfigDir(v, tfimpl.OpenTofu)
	require.NoError(t, err)
	require.NotEmpty(t, dir)

	path := filepath.Join(dir, "credentials.tfrc.json")
	require.NoError(t, v.FS.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, vfs.WriteFile(v.FS, path, []byte(content), 0o600))
}

// generateTFRStack is generateCatalogStack with the run caches on the context.
func generateTFRStack(
	t *testing.T,
	v *venv.Venv,
	stackPath string,
	configure ...func(pctx *config.ParsingContext),
) error {
	t.Helper()

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	pctx := config.NewParsingContext(config.WithStrictControls(controls.New()))
	pctx.TerragruntStackConfigPath = stackPath
	pctx.RootWorkingDir = filepath.Dir(stackPath)
	pctx.WorkingDir = filepath.Dir(stackPath)
	pctx.TerragruntConfigPath = stackPath
	pctx.CASCloneDepth = 1
	pctx.Experiments = experiment.NewExperiments()

	for _, c := range configure {
		c(pctx)
	}

	pool := worker.NewWorkerPool(options.DefaultParallelism)
	pool.Start()

	defer pool.Stop()

	genErr := config.GenerateStackFile(
		config.WithCaches(t.Context()),
		l,
		v,
		new(config.Store),
		pctx,
		pool,
		stackPath,
		func(config.TryDefault) {},
	)
	waitErr := pool.Wait()

	return errors.Join(genErr, waitErr)
}
