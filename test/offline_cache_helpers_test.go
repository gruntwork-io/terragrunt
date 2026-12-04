//go:build offlinecache && !windows

package test_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/cli/flags/shared"
	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/test/helpers"
)

const (
	// offlineCacheChildCommandEnv carries the Terragrunt command line a child
	// process runs, and marks the process as that child.
	offlineCacheChildCommandEnv = "OFFLINE_CACHE_CHILD_COMMAND"
	// offlineCacheChildDialEnv carries the address a child process dials
	// instead of running Terragrunt, and marks the process as that child.
	offlineCacheChildDialEnv = "OFFLINE_CACHE_CHILD_DIAL"
	// offlineCacheChildReportEnv carries the file a child process writes its
	// [offlineCacheReport] to.
	offlineCacheChildReportEnv = "OFFLINE_CACHE_CHILD_REPORT"
	// offlineCacheChildCacheDirEnv carries the user cache directory a child
	// process resolves the CAS store under, so every run of one test shares a
	// store.
	offlineCacheChildCacheDirEnv = "OFFLINE_CACHE_CHILD_CACHE_DIR"
	// offlineCacheChildCAFileEnv carries a PEM file of certificates a child
	// process trusts for HTTPS, in place of the system pool.
	offlineCacheChildCAFileEnv = "OFFLINE_CACHE_CHILD_CA_FILE"

	// offlineCacheChildTimeout bounds one child process. A run that needs the
	// network it cannot reach has to fail well inside it rather than hang.
	offlineCacheChildTimeout = 2 * time.Minute
	// offlineCacheDialTimeout bounds the positive control's dial.
	offlineCacheDialTimeout = 5 * time.Second
	// offlineCacheMaxErrorDepth bounds the walk over a child's error tree.
	offlineCacheMaxErrorDepth = 64

	// offlineCacheSandboxScript is the wrapper every sandboxed child runs
	// under, relative to the test package.
	offlineCacheSandboxScript = "../.github/scripts/ci/sandbox-exec.sh"

	offlineCacheExperimentFlag = "--experiment offline-cas"
	offlineCacheOfflineFlag    = "--cas-offline"
	offlineCacheRefreshFlag    = "--cas-refresh"

	offlineCacheMarkerFile = "marker.txt"
	offlineCacheModuleDir  = "modules/app"
	offlineCacheUnitDir    = "units/app"
	offlineCacheTag        = "v1.0.0"
	offlineCacheBranch     = "main"
	// offlineCacheModuleMarker is where a downloaded repository holds the
	// module's marker.
	offlineCacheModuleMarker = offlineCacheModuleDir + "/" + offlineCacheMarkerFile

	// offlineCacheArchiveFile is the path an [offlineCacheArchive] serves its
	// tarball at.
	offlineCacheArchiveFile = "module.tar.gz"
	// offlineCacheChecksumFile is the path an [offlineCacheArchive] serves a
	// checksum file for its tarball at.
	offlineCacheChecksumFile = "SHA256SUMS"
)

// sandboxMode selects how a child process reaches the network.
type sandboxMode int

const (
	// unsandboxed runs the child as an ordinary process, so it reaches the
	// loopback servers a test stands up. Tests populate the store this way.
	unsandboxed sandboxMode = iota
	// noNetwork runs the child under `sandbox-exec.sh --no-network`, which
	// leaves it no interface to send through, loopback included.
	noNetwork
)

// String names the mode for test logs.
func (m sandboxMode) String() string {
	if m == noNetwork {
		return "no network"
	}

	return "unsandboxed"
}

// offlineCacheReport is what a child process records about its run.
type offlineCacheReport struct {
	// Error is the text of the error the command returned, or empty.
	Error string `json:"error"`
	// Stdout is what the command wrote to standard output.
	Stdout string `json:"stdout"`
	// OfflineMisses lists every [cas.OfflineMissError] in the error tree.
	OfflineMisses []offlineCacheMiss `json:"offline_misses"`
	// OfflineRepairs lists the source of every [cas.OfflineRepairError].
	OfflineRepairs []string `json:"offline_repairs"`
	// OfflineUnrecordable lists the source of every
	// [cas.OfflineUnrecordableError].
	OfflineUnrecordable []string `json:"offline_unrecordable"`
	// ExperimentRequired lists the flag of every
	// [shared.CASExperimentRequiredError] in the error tree.
	ExperimentRequired []string `json:"experiment_required"`
	// CASOffline reports whether the error unwraps to [cas.ErrCASOffline].
	CASOffline bool `json:"cas_offline"`
	// OfflineRefreshConflict reports whether the error unwraps to a
	// [shared.CASOfflineRefreshFlagsError].
	OfflineRefreshConflict bool `json:"offline_refresh_conflict"`
}

// offlineCacheMiss is one source an offline run could not resolve.
type offlineCacheMiss struct {
	Source string `json:"source"`
	Ref    string `json:"ref"`
}

// offlineCacheEnv is the state every run of one test shares: the user cache
// directory holding the CAS store, and a stand-in for the OpenTofu binary.
type offlineCacheEnv struct {
	cacheDir string
	tfPath   string
	caFile   string
}

// newOfflineCacheEnv creates the shared state for one test. The stand-in
// binary answers version queries and accepts every other command, so a run
// reaches the download step and nothing it executes needs the network.
//
// Its name avoids `tofu` and `terraform`, which the macOS profile refuses to
// execute.
func newOfflineCacheEnv(t *testing.T) *offlineCacheEnv {
	t.Helper()

	binDir := helpers.TmpDirWOSymlinks(t)
	tfPath := filepath.Join(binDir, "fake-iac")

	script := `#!/usr/bin/env bash
set -euo pipefail

main() {
	case "${1:-}" in
	-version | version | --version)
		if [[ "${2:-}" == "-json" ]]; then
			printf '{"terraform_version":"1.10.0"}\n'
			return
		fi

		printf 'OpenTofu v1.10.0\n'
		;;
	esac
}

main "$@"
`

	require.NoError(t, os.WriteFile(tfPath, []byte(script), 0o755))

	return &offlineCacheEnv{
		cacheDir: helpers.TmpDirWOSymlinks(t),
		tfPath:   tfPath,
	}
}

// trustCertificate makes every later run trust certPEM for HTTPS.
func (e *offlineCacheEnv) trustCertificate(t *testing.T, certPEM []byte) {
	t.Helper()

	e.caFile = filepath.Join(helpers.TmpDirWOSymlinks(t), "ca.pem")
	require.NoError(t, os.WriteFile(e.caFile, certPEM, 0o644))
}

// storePath returns the CAS store every run of the test shares.
func (e *offlineCacheEnv) storePath() string {
	return filepath.Join(e.cacheDir, "terragrunt", "cas", "store")
}

// runUnit runs `plan` against a fresh unit whose terraform block points at
// source, passing flags before the `--`. It returns the child's report and
// the unit directory. A fresh unit means no earlier download can stand in
// for the one under test.
func (e *offlineCacheEnv) runUnit(
	t *testing.T,
	mode sandboxMode,
	source string,
	flags ...string,
) (*offlineCacheReport, string) {
	t.Helper()

	unitDir := helpers.TmpDirWOSymlinks(t)
	writeFixtureFile(t, filepath.Join(unitDir, "terragrunt.hcl"), terraformSourceConfig(source))

	report := e.run(t, mode, e.runCommand(unitDir, flags...))

	return report, unitDir
}

// runCommand returns the `run` command line for the unit at unitDir.
func (e *offlineCacheEnv) runCommand(unitDir string, flags ...string) string {
	args := make([]string, 0, len(flags)+6)
	args = append(args, "terragrunt run --non-interactive")
	args = append(args, flags...)
	args = append(args, "--tf-path", e.tfPath, "--working-dir", unitDir, "-- plan")

	return strings.Join(args, " ")
}

// run executes the Terragrunt command line in a child process under mode and
// returns its report.
func (e *offlineCacheEnv) run(t *testing.T, mode sandboxMode, command string) *offlineCacheReport {
	t.Helper()

	return runOfflineCacheChild(
		t,
		mode,
		offlineCacheChildCommandEnv+"="+command,
		offlineCacheChildCacheDirEnv+"="+e.cacheDir,
		offlineCacheChildCAFileEnv+"="+e.caFile,
	)
}

// dialFromChild dials addr from a child process under mode and returns the
// child's report. The report's Error is empty when the dial connected.
func dialFromChild(t *testing.T, mode sandboxMode, addr string) *offlineCacheReport {
	t.Helper()

	return runOfflineCacheChild(t, mode, offlineCacheChildDialEnv+"="+addr)
}

// runOfflineCacheChild starts the test binary as [TestOfflineCacheChildProcess]
// with env added, under mode, and decodes the report it writes. The child
// must finish inside [offlineCacheChildTimeout] and must write a report; a
// child that hangs or crashes fails the test.
func runOfflineCacheChild(t *testing.T, mode sandboxMode, env ...string) *offlineCacheReport {
	t.Helper()

	self, err := os.Executable()
	require.NoError(t, err)

	reportPath := filepath.Join(helpers.TmpDirWOSymlinks(t), "report.json")

	argv := []string{self, "-test.run=^TestOfflineCacheChildProcess$", "-test.count=1"}

	if mode == noNetwork {
		wrapper, err := filepath.Abs(offlineCacheSandboxScript)
		require.NoError(t, err)

		argv = append([]string{wrapper, "--no-network"}, argv...)
	}

	ctx, cancel := context.WithTimeout(t.Context(), offlineCacheChildTimeout)
	defer cancel()

	childEnv := append(offlineCacheChildEnviron(), env...)
	childEnv = append(childEnv, offlineCacheChildReportEnv+"="+reportPath)

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = childEnv
	cmd.WaitDelay = time.Second

	var output bytes.Buffer

	cmd.Stdout = &output
	cmd.Stderr = &output

	runErr := cmd.Run()

	require.NoError(t, ctx.Err(), "child did not finish within %s:\n%s", offlineCacheChildTimeout, output.String())

	data, err := os.ReadFile(reportPath)
	require.NoError(t, err, "child wrote no report (exit: %v):\n%s", runErr, output.String())

	report := &offlineCacheReport{}

	require.NoError(t, json.Unmarshal(data, report))

	t.Logf("%s child reported error %q", mode, report.Error)

	return report
}

// offlineCacheChildEnviron returns the parent's environment without the
// Terragrunt settings it may carry, so a child sees only the flags its test
// passes.
func offlineCacheChildEnviron() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "TG_") || strings.HasPrefix(kv, "TERRAGRUNT_")
	})
}

// runOfflineCacheChildCommand runs command in-process against the cache
// directory the parent passed and returns what it observed.
func runOfflineCacheChildCommand(t *testing.T, command string) *offlineCacheReport {
	t.Helper()

	cacheDir := os.Getenv(offlineCacheChildCacheDirEnv)
	require.NotEmpty(t, cacheDir, "%s is not set", offlineCacheChildCacheDirEnv)

	configDir := t.TempDir()

	var stdout bytes.Buffer

	v := venv.OSVenv().
		WithUserCacheDir(func() (string, error) { return cacheDir, nil }).
		WithUserConfigDir(func() (string, error) { return configDir, nil }).
		WithWriter(&stdout).
		WithErrWriter(os.Stderr)

	if caFile := os.Getenv(offlineCacheChildCAFileEnv); caFile != "" {
		v = v.WithHTTP(httpsClientTrusting(t, caFile))
	}

	err := helpers.RunTerragruntCommandWithVenv(t, t.Context(), v, command)

	report := classifyOfflineCacheError(err)
	report.Stdout = stdout.String()

	return report
}

// httpsClientTrusting returns an HTTP client that trusts the certificates in
// the PEM file at caFile and no others.
func httpsClientTrusting(t *testing.T, caFile string) *http.Client {
	t.Helper()

	certPEM, err := os.ReadFile(caFile)
	require.NoError(t, err)

	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(certPEM), "no certificate in %s", caFile)

	return &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
}

// dialOfflineCacheAddr dials addr and reports whether it connected.
func dialOfflineCacheAddr(t *testing.T, addr string) *offlineCacheReport {
	t.Helper()

	dialer := net.Dialer{Timeout: offlineCacheDialTimeout}

	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		return &offlineCacheReport{Error: err.Error()}
	}

	require.NoError(t, conn.Close())

	return &offlineCacheReport{}
}

// classifyOfflineCacheError records err and every offline cache error in its
// tree.
func classifyOfflineCacheError(err error) *offlineCacheReport {
	if err == nil {
		return &offlineCacheReport{}
	}

	var conflict *shared.CASOfflineRefreshFlagsError

	report := &offlineCacheReport{
		Error:                  err.Error(),
		CASOffline:             errors.Is(err, cas.ErrCASOffline),
		OfflineRefreshConflict: errors.As(err, &conflict),
	}

	walkOfflineCacheErrors(err, 0, func(node error) {
		var (
			miss         *cas.OfflineMissError
			repair       *cas.OfflineRepairError
			unrecordable *cas.OfflineUnrecordableError
			required     *shared.CASExperimentRequiredError
		)

		if errors.As(node, &miss) {
			report.OfflineMisses = appendUnique(
				report.OfflineMisses, offlineCacheMiss{Source: miss.Source.String(), Ref: miss.Ref},
			)
		}

		if errors.As(node, &repair) {
			report.OfflineRepairs = appendUnique(report.OfflineRepairs, repair.Source.String())
		}

		if errors.As(node, &unrecordable) {
			report.OfflineUnrecordable = appendUnique(report.OfflineUnrecordable, unrecordable.Source.String())
		}

		if errors.As(node, &required) {
			report.ExperimentRequired = appendUnique(report.ExperimentRequired, required.FlagName)
		}
	})

	return report
}

// walkOfflineCacheErrors calls visit on err and on every error it wraps,
// following both single and joined wrapping, to [offlineCacheMaxErrorDepth].
func walkOfflineCacheErrors(err error, depth int, visit func(error)) {
	if err == nil || depth > offlineCacheMaxErrorDepth {
		return
	}

	visit(err)

	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, inner := range joined.Unwrap() {
			walkOfflineCacheErrors(inner, depth+1, visit)
		}

		return
	}

	walkOfflineCacheErrors(errors.Unwrap(err), depth+1, visit)
}

// appendUnique appends v to s unless s already holds it.
func appendUnique[T comparable](s []T, v T) []T {
	if slices.Contains(s, v) {
		return s
	}

	return append(s, v)
}

// requireOfflineCacheSuccess fails the test unless the child's command
// succeeded.
func requireOfflineCacheSuccess(t *testing.T, report *offlineCacheReport) {
	t.Helper()

	require.Empty(t, report.Error, "the command failed")
}

// requireOfflineMiss fails the test unless the child's command failed with an
// offline miss whose source contains sourcePart, at ref.
func requireOfflineMiss(t *testing.T, report *offlineCacheReport, sourcePart, ref string) {
	t.Helper()

	require.NotEmpty(t, report.Error, "the command succeeded")
	require.True(t, report.CASOffline, "the error does not unwrap to cas.ErrCASOffline: %s", report.Error)

	for _, miss := range report.OfflineMisses {
		if strings.Contains(miss.Source, sourcePart) && miss.Ref == ref {
			return
		}
	}

	require.Failf(
		t,
		"no offline miss names the source",
		"want %s at ref %q, got %+v",
		sourcePart,
		ref,
		report.OfflineMisses,
	)
}

// readDownloadedFile returns the content of the one file under dir whose
// path ends in rel, a slash-separated path.
func readDownloadedFile(t *testing.T, dir, rel string) string {
	t.Helper()

	suffix := string(filepath.Separator) + filepath.FromSlash(rel)

	var found []string

	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.IsDir() && strings.HasSuffix(path, suffix) {
			found = append(found, path)
		}

		return nil
	}))

	require.Len(t, found, 1, "want exactly one %s under %s", rel, dir)

	data, err := os.ReadFile(found[0])
	require.NoError(t, err)

	return string(data)
}

// terraformSourceConfig returns a unit configuration sourcing source.
func terraformSourceConfig(source string) string {
	return "terraform {\n  source = \"" + source + "\"\n}\n"
}

// countingServer is a loopback HTTP server that counts every request it
// receives.
type countingServer struct {
	srv  *httptest.Server
	hits atomic.Int64
}

// newCountingServer serves h on loopback, counting requests, until the test
// ends.
func newCountingServer(t *testing.T, h http.Handler) *countingServer {
	t.Helper()

	s := &countingServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		h.ServeHTTP(w, r)
	}))

	t.Cleanup(s.srv.Close)

	return s
}

// URL returns the server's base URL.
func (s *countingServer) URL() string {
	return s.srv.URL
}

// Host returns the server's host:port.
func (s *countingServer) Host() string {
	return s.srv.Listener.Addr().String()
}

// Hits returns how many requests the server has received.
func (s *countingServer) Hits() int64 {
	return s.hits.Load()
}

// requireNoHitsDuring fails the test if fn makes the server receive a
// request.
func requireNoHitsDuring(t *testing.T, s *countingServer, fn func()) {
	t.Helper()

	before := s.Hits()

	fn()

	assert.Equal(t, before, s.Hits(), "the server at %s received requests", s.Host())
}

// offlineCacheRepo is a git repository served over loopback HTTP behind a
// [countingServer]. It holds a module at [offlineCacheModuleDir] and a unit at
// [offlineCacheUnitDir], each with a [offlineCacheMarkerFile].
type offlineCacheRepo struct {
	server  *countingServer
	git     *git.Server
	repoURL string
}

// newOfflineCacheRepo serves a repository whose markers hold marker, tagged
// [offlineCacheTag] and on branch [offlineCacheBranch].
func newOfflineCacheRepo(t *testing.T, marker string) *offlineCacheRepo {
	t.Helper()

	srv, err := git.NewServer()
	require.NoError(t, err)

	t.Cleanup(func() {
		assert.NoError(t, srv.Close())
	})

	base, err := srv.Start(t.Context())
	require.NoError(t, err)

	target, err := url.Parse(base)
	require.NoError(t, err)

	target.Path = ""

	repo := &offlineCacheRepo{
		git:    srv,
		server: newCountingServer(t, httputil.NewSingleHostReverseProxy(target)),
	}
	repo.repoURL = repo.server.URL() + "/repo.git"

	repo.Commit(t, marker)
	require.NoError(t, srv.Tag(t.Context(), offlineCacheTag))

	return repo
}

// Commit commits marker into both markers on [offlineCacheBranch] and returns
// the new commit.
func (r *offlineCacheRepo) Commit(t *testing.T, marker string) string {
	t.Helper()

	require.NoError(t, r.git.CommitFiles(t.Context(), map[string][]byte{
		offlineCacheModuleDir + "/main.tf":                   []byte("# module\n"),
		offlineCacheModuleDir + "/" + offlineCacheMarkerFile: []byte(marker),
		offlineCacheUnitDir + "/terragrunt.hcl":              []byte("# unit\n"),
		offlineCacheUnitDir + "/" + offlineCacheMarkerFile:   []byte(marker),
	}, "commit "+marker))

	head, err := r.git.Head(t.Context())
	require.NoError(t, err)

	return head
}

// Source returns the go-getter source for subdir at ref.
func (r *offlineCacheRepo) Source(subdir, ref string) string {
	return "git::" + r.repoURL + "//" + subdir + "?ref=" + ref
}

// offlineCacheArchive serves a module as a gzipped tarball over loopback HTTP
// behind a [countingServer].
type offlineCacheArchive struct {
	server *countingServer
	etag   string
	data   []byte
}

// newOfflineCacheArchive serves a module whose marker holds marker. A
// non-empty etag is sent as the archive's ETag; an empty one sends no
// validator at all, so a probe has nothing to record.
func newOfflineCacheArchive(t *testing.T, marker, etag string) *offlineCacheArchive {
	t.Helper()

	a := &offlineCacheArchive{
		data: gzippedTar(t, map[string]string{
			"main.tf":              "# module\n",
			offlineCacheMarkerFile: marker,
		}),
		etag: etag,
	}

	a.server = newCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+offlineCacheChecksumFile {
			_, err := w.Write([]byte(a.SHA256() + "  " + offlineCacheArchiveFile + "\n"))
			assert.NoError(t, err)

			return
		}

		if a.etag != "" {
			w.Header().Set("ETag", `"`+a.etag+`"`)
		}

		w.Header().Set("Content-Type", "application/gzip")

		if r.Method == http.MethodHead {
			return
		}

		_, err := w.Write(a.data)
		assert.NoError(t, err)
	}))

	return a
}

// SHA256 returns the hex SHA-256 of the archive's bytes.
func (a *offlineCacheArchive) SHA256() string {
	sum := sha256.Sum256(a.data)

	return hex.EncodeToString(sum[:])
}

// ChecksumFileURL returns the URL of a SHA256SUMS file listing the archive.
func (a *offlineCacheArchive) ChecksumFileURL() string {
	return a.server.URL() + "/" + offlineCacheChecksumFile
}

// Source returns the archive's URL with query appended when non-empty.
func (a *offlineCacheArchive) Source(query string) string {
	src := a.server.URL() + "/" + offlineCacheArchiveFile
	if query == "" {
		return src
	}

	return src + "?" + query
}

// gzippedTar returns a gzipped tarball holding files.
func gzippedTar(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for _, name := range slices.Sorted(maps.Keys(files)) {
		content := files[name]

		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}))

		_, err := tw.Write([]byte(content))
		require.NoError(t, err)
	}

	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	return buf.Bytes()
}
