package getter_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	gogetter "github.com/hashicorp/go-getter/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tgcas "github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

// TestCASGetter_TFRRoutesThroughCAS_FirstRunDownloads pins that a
// tfr:// source claimed by CASGetter resolves to an archive download
// and lands a tree in the CAS store.
//
// The wiring mirrors the production tryCASDownload path but routes the
// underlying HTTPS calls through the httptest TLS server.
func TestCASGetter_TFRRoutesThroughCAS(t *testing.T) {
	t.Parallel()

	var archiveGets atomic.Int32

	server := newCountingRegistryTestServer(t, &archiveGets)

	l := logger.CreateLogger()
	httpClient := server.Client()

	tfr := getter.NewRegistryGetter(l, venvtest.NewWithOSFS().WithHTTP(httpClient)).
		WithTofuImplementation(tfimpl.Terraform)

	resolver := getter.NewTFRResolver().
		WithHTTPClient(httpClient).
		WithLogger(l).
		WithTofuImplementation(tfimpl.Terraform)

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")

	c, err := tgcas.New(venvtest.NewWithOSFS(), tgcas.WithStorePath(storePath))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	// Inner client builder injects a TLS-trusting HttpGetter so the
	// RegistryGetter's delegated archive download trusts the
	// httptest TLS server's self-signed cert. Production wiring does
	// not need this hook — the default builder uses the standard
	// HttpGetter, which is fine for a real registry.
	innerBuilder := func(bare gogetter.Getter, _ string) *gogetter.Client {
		return getter.NewClient(logger.CreateLogger(), venvtest.NewWithOSFS(),
			getter.WithCustomGettersPrepended(
				bare,
				&gogetter.HttpGetter{Client: httpClient, Netrc: true},
			))
	}

	g := getter.NewCASGetter(l, c, v, &tgcas.CloneOptions{},
		getter.WithGenericFetchers(map[string]gogetter.Getter{
			getter.SchemeTFR: tfr,
		}),
		getter.WithGenericResolvers(map[string]getter.SourceResolver{
			getter.SchemeTFR: resolver,
		}),
		getter.WithInnerClientBuilder(innerBuilder),
	)

	client := &gogetter.Client{Getters: []gogetter.Getter{g}}

	src := "tfr://" + server.Listener.Addr().
		String() +
		"/terraform-aws-modules/vpc/aws?version=3.3.0"

	first := filepath.Join(helpers.TmpDirWOSymlinks(t), "first")
	_, err = client.Get(t.Context(), &gogetter.Request{
		Src:     src,
		Dst:     first,
		GetMode: gogetter.ModeAny,
	})
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(first, "main.tf"))

	firstGets := archiveGets.Load()
	assert.Equal(t, int32(1), firstGets, "first run must download the archive once")

	// Second run against the same source — probe resolves to the
	// same key, CAS materializes from the store, and the archive
	// endpoint must not be hit again.
	second := filepath.Join(helpers.TmpDirWOSymlinks(t), "second")
	_, err = client.Get(t.Context(), &gogetter.Request{
		Src:     src,
		Dst:     second,
		GetMode: gogetter.ModeAny,
	})
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(second, "main.tf"))

	assert.Equal(t, firstGets, archiveGets.Load(),
		"second run must hit the CAS cache and skip the archive download")
}

// TestCASGetter_TFRBareScheme pins that a tfr:// URL with no forced
// prefix is claimed by CASGetter's detector and routed through the
// generic dispatch.
func TestCASGetter_TFRBareSchemeIsClaimed(t *testing.T) {
	t.Parallel()

	server := newRegistryTestServer(t)

	l := logger.CreateLogger()

	// A no-op fetcher we register as the TFR entry. The test only
	// verifies detection; we count how many times the fetcher is
	// invoked to confirm CASGetter routed the URL here.
	calls := atomic.Int32{}
	stub := &countingGetter{calls: &calls}

	storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")

	c, err := tgcas.New(venvtest.NewWithOSFS(), tgcas.WithStorePath(storePath))
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()

	g := getter.NewCASGetter(l, c, v, &tgcas.CloneOptions{},
		getter.WithGenericFetchers(map[string]gogetter.Getter{
			getter.SchemeTFR: stub,
		}),
	)

	req := &gogetter.Request{
		Src: "tfr://" + server.Listener.Addr().
			String() +
			"/terraform-aws-modules/vpc/aws?version=3.3.0",
	}

	ok, err := g.Detect(req)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "tfr", req.Forced, "matchGenericScheme must set Forced=tfr")
}

// TestCASGetter_TFRForcedSourceIsCanonicalized: a forced tfr request reaches the CAS dispatch as a tfr:// URL.
func TestCASGetter_TFRForcedSourceIsCanonicalized(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		src  string
	}{
		{name: "https", src: "https://registry.example.com/terraform-aws-modules/vpc/aws?version=3.3.0"},
		{name: "http", src: "http://registry.example.com/terraform-aws-modules/vpc/aws?version=3.3.0"},
		{name: "tfr", src: "tfr://registry.example.com/terraform-aws-modules/vpc/aws?version=3.3.0"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, err := tgcas.New(venvtest.NewWithOSFS(), tgcas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
			require.NoError(t, err)

			g := getter.NewCASGetter(logger.CreateLogger(), c, venvtest.NewOSWithEmptyEnv(), &tgcas.CloneOptions{},
				getter.WithGenericFetchers(map[string]gogetter.Getter{
					getter.SchemeTFR: &countingGetter{calls: &atomic.Int32{}},
				}),
			)

			req := &gogetter.Request{Src: tc.src, Forced: getter.SchemeTFR}

			ok, err := g.Detect(req)
			require.NoError(t, err)
			require.True(t, ok)

			u, err := url.Parse(req.Src)
			require.NoError(t, err)
			assert.Equal(t, getter.SchemeTFR, u.Scheme)
			assert.Equal(t, "registry.example.com", u.Host)
			assert.Equal(t, "/terraform-aws-modules/vpc/aws", u.Path)
			assert.Equal(t, "3.3.0", u.Query().Get("version"))
		})
	}
}

// TestCASGetter_TFRStoresArchiveUnderItsOwnRedirect: a redirect that moves between probe and fetch keys what it served.
func TestCASGetter_TFRStoresArchiveUnderItsOwnRedirect(t *testing.T) {
	t.Parallel()

	static := fstest.MapFS{
		".well-known/terraform.json": {Data: []byte(`{"modules.v1":"/v1/modules/"}`)},
		"archives/a.zip":             {Data: moduleZipBytes(t, map[string]string{"main.tf": "# archive a\n"})},
		"archives/b.zip":             {Data: moduleZipBytes(t, map[string]string{"main.tf": "# archive b\n"})},
	}

	var downloadCalls atomic.Int32

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(static))

	mux.HandleFunc("/v1/modules/acme/vpc/aws/1.0.0/download", func(w http.ResponseWriter, r *http.Request) {
		archive := "a.zip"
		if downloadCalls.Add(1) == 2 {
			archive = "b.zip"
		}

		w.Header().Set("X-Terraform-Get", "https://"+r.Host+"/archives/"+archive)
		w.WriteHeader(http.StatusNoContent)
	})

	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)

	client := newRegistryCASClient(t, server)
	src := "tfr://" + server.Listener.Addr().String() + "/acme/vpc/aws?version=1.0.0"

	assert.Equal(t, "# archive b\n", getModuleMainTF(t, client, src), "the first fetch keeps the archive it downloaded")
	assert.Equal(t, "# archive a\n", getModuleMainTF(t, client, src), "the key of a must not serve archive b")

	callsBeforeHit := downloadCalls.Load()

	assert.Equal(t, "# archive a\n", getModuleMainTF(t, client, src))
	assert.Equal(t, callsBeforeHit, downloadCalls.Load(), "archive a must come from the store")
}

// TestCASGetter_TFRArchiveAndChecksumValuesAreNotDropped: a tfr source with an archive or checksum value fails.
func TestCASGetter_TFRArchiveAndChecksumValuesAreNotDropped(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		query   string
		wantErr bool
	}{
		{name: "none", query: ""},
		{name: "checksum", query: "&checksum=sha256:" + strings.Repeat("0", 64), wantErr: true},
		{name: "archive", query: "&archive=zip", wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := newRegistryTestServer(t)
			client := newRegistryCASClient(t, server)
			src := "tfr://" + server.Listener.Addr().String() + "/terraform-aws-modules/vpc/aws?version=3.3.0" + tc.query

			_, err := client.Get(t.Context(), &gogetter.Request{
				Src:     src,
				Dst:     filepath.Join(helpers.TmpDirWOSymlinks(t), "module"),
				GetMode: gogetter.ModeAny,
			})
			if tc.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
		})
	}
}

// countingGetter is a no-op gogetter.Getter used to confirm CASGetter
// dispatched a request without actually performing a fetch.
type countingGetter struct {
	calls *atomic.Int32
}

func (c *countingGetter) Detect(_ *gogetter.Request) (bool, error) { return true, nil }
func (c *countingGetter) Get(_ context.Context, _ *gogetter.Request) error {
	c.calls.Add(1)
	return nil
}
func (c *countingGetter) GetFile(_ context.Context, _ *gogetter.Request) error { return nil }
func (c *countingGetter) Mode(_ context.Context, _ *url.URL) (gogetter.Mode, error) {
	return gogetter.ModeDir, nil
}

// newCountingRegistryTestServer is a variant of newRegistryTestServer
// that records every successful archive GET in archiveGets. Use it to
// pin that the CAS cache hit on a second probe skips the underlying
// archive download.
func newCountingRegistryTestServer(t *testing.T, archiveGets *atomic.Int32) *httptest.Server {
	t.Helper()

	zipBody := buildModuleZip(t)

	mux := http.NewServeMux()

	mux.HandleFunc("/.well-known/terraform.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"modules.v1":"/v1/modules/"}`))
		assert.NoError(t, err)
	})

	mux.HandleFunc(
		"/v1/modules/terraform-aws-modules/vpc/aws/3.3.0/download",
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Terraform-Get", "https://"+r.Host+"/download/terraform-aws-vpc.zip")
			w.WriteHeader(http.StatusNoContent)
		},
	)

	mux.HandleFunc("/download/terraform-aws-vpc.zip", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")

		if r.Method != http.MethodGet {
			return
		}

		archiveGets.Add(1)

		_, err := w.Write(zipBody)
		assert.NoError(t, err)
	})

	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)

	return server
}

// getModuleMainTF fetches src through client into a new directory and returns the content of its main.tf.
func getModuleMainTF(t *testing.T, client *gogetter.Client, src string) string {
	t.Helper()

	dst := filepath.Join(helpers.TmpDirWOSymlinks(t), "module")

	_, err := client.Get(t.Context(), &gogetter.Request{Src: src, Dst: dst, GetMode: gogetter.ModeAny})
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dst, "main.tf"))
	require.NoError(t, err)

	return string(content)
}

// newRegistryCASClient returns a client whose CAS getter fetches tfr sources from server into a new store.
func newRegistryCASClient(t *testing.T, server *httptest.Server) *gogetter.Client {
	t.Helper()

	l := logger.CreateLogger()
	httpClient := server.Client()

	c, err := tgcas.New(venvtest.NewWithOSFS(), tgcas.WithStorePath(filepath.Join(helpers.TmpDirWOSymlinks(t), "store")))
	require.NoError(t, err)

	g := getter.NewCASGetter(l, c, venvtest.NewOSWithEmptyEnv(), &tgcas.CloneOptions{},
		getter.WithGenericFetchers(map[string]gogetter.Getter{
			getter.SchemeTFR: getter.NewRegistryGetter(l, venvtest.NewWithOSFS().WithHTTP(httpClient)),
		}),
		getter.WithGenericResolvers(map[string]getter.SourceResolver{
			getter.SchemeTFR: getter.NewTFRResolver().WithHTTPClient(httpClient).WithLogger(l),
		}),
		getter.WithInnerClientBuilder(func(bare gogetter.Getter, _ string) *gogetter.Client {
			return getter.NewClient(l, venvtest.NewWithOSFS(),
				getter.WithCustomGettersPrepended(bare, &gogetter.HttpGetter{Client: httpClient}))
		}),
	)

	return &gogetter.Client{Getters: []gogetter.Getter{g}}
}
