package run_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gruntwork-io/terragrunt/internal/report"
	"github.com/gruntwork-io/terragrunt/internal/tfimpl"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/ociregistry"

	"github.com/gruntwork-io/terragrunt/internal/tf"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/configbridge"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/runner/run"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/spinner"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"oras.land/oras-go/v2/registry/remote/auth"
)

// findGetter scans the slice for the first Getter of type T and returns it.
// Used by tests that need to assert configuration on a specific custom getter
// without relying on the v1 map-by-scheme indexing that v2 dropped.
func findGetter[T any](getters []getter.Getter) (T, bool) {
	i := slices.IndexFunc(getters, func(g getter.Getter) bool {
		_, ok := g.(T)
		return ok
	})

	if i < 0 {
		var zero T
		return zero, false
	}

	return getters[i].(T), true
}

func TestAlreadyHaveLatestCodeLocalFilePathWithNoModifiedFiles(t *testing.T) {
	t.Parallel()

	canonicalURL := "file://" + absPath(
		t,
		"../../../test/fixtures/download-source/hello-world-local-hash",
	)

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(
		t,
		"../../../test/fixtures/download-source/download-dir-version-file-local-hash",
		downloadDir,
	)
	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, false)

	// Write out a version file so we can test a cache hit
	terraformSource, _, _, err := createConfig(t, canonicalURL, downloadDir, false)
	require.NoError(t, err)

	err = terraformSource.WriteVersionFile(logger.CreateLogger(), vfs.NewOSFS())
	require.NoError(t, err)

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, true)
}

func TestAlreadyHaveLatestCodeLocalFilePathHashingFailure(t *testing.T) {
	t.Parallel()

	// Stage the fixture in a temp directory and chmod *that copy* to 0000.
	// Mutating the tracked fixture in place would leave it unreadable on
	// disk if the test crashes between chmod-to-zero and chmod-back, which
	// historically broke `git add` for every subsequent operation.
	const srcFixture = "../../../test/fixtures/download-source/hello-world-local-hash-failed"

	stagedFixture := helpers.TmpDirWOSymlinks(t)
	copyFolder(t, srcFixture, stagedFixture)

	canonicalURL := "file://" + stagedFixture

	downloadDir := helpers.TmpDirWOSymlinks(t)
	copyFolder(t, srcFixture, downloadDir)

	// Restore staged fixture mode so the surrounding t.TempDir cleanup
	// can RemoveAll it. t.Cleanup runs LIFO so this fires before TempDir's
	// own remover.
	t.Cleanup(func() {
		if chmodErr := os.Chmod(stagedFixture, 0o755); chmodErr != nil {
			t.Logf("failed to restore staged fixture mode for %s: %v", stagedFixture, chmodErr)
		}
	})

	require.NoError(t, os.Chmod(stagedFixture, 0o000))

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, false)
}

func TestAlreadyHaveLatestCodeLocalFilePathWithHashChanged(t *testing.T) {
	t.Parallel()

	canonicalURL := "file://" + absPath(
		t,
		"../../../test/fixtures/download-source/hello-world-local-hash",
	)

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(
		t,
		"../../../test/fixtures/download-source/download-dir-version-file-local-hash",
		downloadDir,
	)

	f, err := os.OpenFile(
		downloadDir+"/version-file.txt",
		os.O_APPEND|os.O_CREATE|os.O_WRONLY,
		0644,
	)
	require.NoError(t, err)

	defer f.Close()

	// Modify content of file to simulate change
	fmt.Fprintln(f, "CHANGED")

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, false)
}

func TestAlreadyHaveLatestCodeLocalFilePath(t *testing.T) {
	t.Parallel()

	canonicalURL := "file://" + absPath(t, "../../../test/fixtures/download-source/hello-world")
	downloadDir := absPath(t, "does-not-exist")

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, false)
}

func TestAlreadyHaveLatestCodeRemoteFilePathDownloadDirDoesNotExist(t *testing.T) {
	t.Parallel()

	canonicalURL := "http://www.some-url.com"
	downloadDir := absPath(t, "does-not-exist")

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, false)
}

func TestAlreadyHaveLatestCodeRemoteFilePathDownloadDirExistsNoVersionNoVersionFile(t *testing.T) {
	t.Parallel()

	canonicalURL := "http://www.some-url.com"
	downloadDir := absPath(t, "../../../test/fixtures/download-source/download-dir-empty")

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, false)
}

func TestAlreadyHaveLatestCodeRemoteFilePathDownloadDirExistsNoVersionWithVersionFile(
	t *testing.T,
) {
	t.Parallel()

	canonicalURL := "http://www.some-url.com"
	downloadDir := absPath(
		t,
		"../../../test/fixtures/download-source/download-dir-version-file-no-query",
	)

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, true)
}

func TestAlreadyHaveLatestCodeRemoteFilePathDownloadDirExistsWithVersionNoVersionFile(
	t *testing.T,
) {
	t.Parallel()

	canonicalURL := "http://www.some-url.com?ref=v0.0.1"
	downloadDir := absPath(t, "../../../test/fixtures/download-source/download-dir-empty")

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, false)
}

func TestAlreadyHaveLatestCodeRemoteFilePathDownloadDirExistsWithVersionAndVersionFile(
	t *testing.T,
) {
	t.Parallel()

	canonicalURL := "http://www.some-url.com?ref=v0.0.1"
	downloadDir := absPath(t, "../../../test/fixtures/download-source/download-dir-version-file")

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, false)
}

func TestAlreadyHaveLatestCodeRemoteFilePathDownloadDirExistsWithVersionAndVersionFileAndTfCode(
	t *testing.T,
) {
	t.Parallel()

	canonicalURL := "http://www.some-url.com?ref=v0.0.1"
	downloadDir := absPath(
		t,
		"../../../test/fixtures/download-source/download-dir-version-file-tf-code",
	)

	testAlreadyHaveLatestCode(t, canonicalURL, downloadDir, true)
}

func TestDownloadTerraformSourceIfNecessaryLocalDirToEmptyDir(t *testing.T) {
	t.Parallel()

	canonicalURL := "file://" + absPath(t, "../../../test/fixtures/download-source/hello-world")

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	testDownloadTerraformSourceIfNecessary(
		t,
		canonicalURL,
		downloadDir,
		false,
		"# Hello, World",
		false,
	)
}

func TestDownloadTerraformSourceIfNecessaryLocalDirToAlreadyDownloadedDir(t *testing.T) {
	t.Parallel()

	canonicalURL := "file://" + absPath(t, "../../../test/fixtures/download-source/hello-world")

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(t, "../../../test/fixtures/download-source/hello-world-2", downloadDir)

	testDownloadTerraformSourceIfNecessary(
		t,
		canonicalURL,
		downloadDir,
		false,
		"# Hello, World",
		false,
	)
}

func TestDownloadTerraformSourceIfNecessaryRemoteUrlToEmptyDir(t *testing.T) {
	t.Parallel()

	srv := helpers.NewGitServer(t)
	srv.AddFixtures("test/fixtures/download-source/hello-world")
	canonicalURL := srv.SourceURL("test/fixtures/download-source/hello-world", "")

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	testDownloadTerraformSourceIfNecessary(
		t,
		canonicalURL,
		downloadDir,
		false,
		"# Hello, World",
		false,
	)
}

func TestDownloadTerraformSourceIfNecessaryRemoteUrlToAlreadyDownloadedDir(t *testing.T) {
	t.Parallel()

	srv := helpers.NewGitServer(t)
	srv.AddFixtures("test/fixtures/download-source/hello-world")
	canonicalURL := srv.SourceURL("test/fixtures/download-source/hello-world", "")

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(t, "../../../test/fixtures/download-source/hello-world-2", downloadDir)

	testDownloadTerraformSourceIfNecessary(
		t,
		canonicalURL,
		downloadDir,
		false,
		"# Hello, World 2",
		false,
	)
}

func TestDownloadTerraformSourceIfNecessaryRemoteUrlToAlreadyDownloadedDirDifferentVersion(
	t *testing.T,
) {
	t.Parallel()

	srv := helpers.NewGitServer(t)
	srv.AddFixtures("test/fixtures/download-source/hello-world")
	canonicalURL := srv.SourceURL("test/fixtures/download-source/hello-world", "v0.83.2")

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(t, "../../../test/fixtures/download-source/hello-world-2", downloadDir)

	testDownloadTerraformSourceIfNecessary(
		t,
		canonicalURL,
		downloadDir,
		false,
		"# Hello, World",
		true,
	)
}

func TestDownloadTerraformSourceIfNecessaryRemoteUrlToAlreadyDownloadedDirSameVersion(
	t *testing.T,
) {
	t.Parallel()

	srv := helpers.NewGitServer(t)
	srv.AddFixtures("test/fixtures/download-source/hello-world-version-remote")
	canonicalURL := srv.SourceURL(
		"test/fixtures/download-source/hello-world-version-remote",
		"v0.83.2",
	)

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(t, "../../../test/fixtures/download-source/hello-world-version-remote", downloadDir)

	terraformSource, opts, cfg, err := createConfig(t, canonicalURL, downloadDir, false)
	require.NoError(t, err)

	// The hello-world-version-remote fixture ships a file literally named
	// "version-file.txt". CAS materializes downloaded sources read-only, so a
	// bookkeeping write to that path would collide with the module's own file.
	// Use the name Terragrunt actually writes in production
	// (.terragrunt-source-version), which never appears in module content.
	terraformSource.VersionFile = filepath.Join(downloadDir, ".terragrunt-source-version")

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		terraformSource,
		configbridge.NewRunOptions(opts, tfimpl.OpenTofu),
		cfg,
		report.NewReport(),
	)
	require.NoError(t, err, "For terraform source %v: %v", terraformSource, err)

	expectedFilePath := filepath.Join(downloadDir, "main.tf")
	if assert.FileExists(
		t,
		expectedFilePath,
		"For terraform source %v",
		terraformSource,
	) {
		actualFileContents := readFile(t, expectedFilePath)
		assert.Equal(
			t,
			"# Hello, World version remote",
			actualFileContents,
			"For terraform source %v",
			terraformSource,
		)
	}
}

func TestDownloadTerraformSourceIfNecessaryRemoteUrlOverrideSource(t *testing.T) {
	t.Parallel()

	srv := helpers.NewGitServer(t)
	srv.AddFixtures("test/fixtures/download-source/hello-world")
	canonicalURL := srv.SourceURL("test/fixtures/download-source/hello-world", "v0.83.2")

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(t, "../../../test/fixtures/download-source/hello-world-version-remote", downloadDir)

	testDownloadTerraformSourceIfNecessary(
		t,
		canonicalURL,
		downloadDir,
		true,
		"# Hello, World",
		false,
	)
}

func TestDownloadTerraformSourceIfNecessaryInvalidTerraformSource(t *testing.T) {
	t.Parallel()

	// v1.2.3 is not among the server's seeded tags, so the clone fails
	// offline and the download is reported as a DownloadingTerraformSourceErr.
	srv := helpers.NewGitServer(t)
	canonicalURL := srv.SourceURL("test/fixtures/download-source/hello-world", "v1.2.3")

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(t, "../../../test/fixtures/download-source/hello-world-version-remote", downloadDir)

	terraformSource, opts, cfg, err := createConfig(t, canonicalURL, downloadDir, false)

	require.NoError(t, err)

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		terraformSource,
		configbridge.NewRunOptions(opts, tfimpl.OpenTofu),
		cfg,
		report.NewReport(),
	)
	require.Error(t, err)

	var downloadingTerraformSourceErr run.DownloadingTerraformSourceErr

	ok := errors.As(err, &downloadingTerraformSourceErr)
	assert.True(t, ok)
}

// TestDownloadTerraformSourceIfNecessaryRedactsSourceCredentials pins that a
// download that fails reports the source without the password its URL carries,
// and with the ref that URL names.
func TestDownloadTerraformSourceIfNecessaryRedactsSourceCredentials(t *testing.T) {
	t.Parallel()

	const password = "not-a-real-password"

	// v1.2.3 is not among the server's seeded tags, so the clone fails and the
	// download is reported as a DownloadingTerraformSourceErr.
	srv := helpers.NewGitServer(t)
	canonicalURL := strings.Replace(
		srv.SourceURL("test/fixtures/download-source/hello-world", "v1.2.3"),
		"http://",
		"http://tester:"+password+"@",
		1,
	)

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(t, "../../../test/fixtures/download-source/hello-world-version-remote", downloadDir)

	terraformSource, opts, cfg, err := createConfig(t, canonicalURL, downloadDir, false)
	require.NoError(t, err)
	require.Contains(
		t,
		terraformSource.CanonicalSourceURL.String(),
		password,
		"the source must reach the download carrying the password",
	)

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		terraformSource,
		configbridge.NewRunOptions(opts, tfimpl.OpenTofu),
		cfg,
		report.NewReport(),
	)
	require.Error(t, err)

	var downloadErr run.DownloadingTerraformSourceErr

	require.ErrorAs(t, err, &downloadErr)
	assert.NotContains(t, downloadErr.URL.String(), password)
	assert.Contains(t, downloadErr.URL.String(), "ref=v1.2.3")
	assert.NotContains(t, err.Error(), password)
}

func TestInvalidModulePath(t *testing.T) {
	t.Parallel()

	canonicalURL := "github.com/gruntwork-io/terragrunt//test/fixtures/" +
		"download-source/hello-world-version-remote/non-existent-path?ref=v0.83.2"

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(t, "../../../test/fixtures/download-source/hello-world-version-remote", downloadDir)

	terraformSource, _, _, err := createConfig(t, canonicalURL, downloadDir, false)
	require.NoError(t, err)

	terraformSource.WorkingDir += "/not-existing-path"

	err = run.ValidateWorkingDir(vfs.NewOSFS(), terraformSource)
	require.Error(t, err)

	var workingDirNotFound run.WorkingDirNotFound

	ok := errors.As(err, &workingDirNotFound)
	assert.True(t, ok)
}

func TestDownloadInvalidPathToFilePath(t *testing.T) {
	t.Parallel()

	canonicalURL := "github.com/gruntwork-io/terragrunt//test/fixtures/download-source/hello-world/main.tf?ref=v0.83.2"

	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.Remove(downloadDir)

	copyFolder(t, "../../../test/fixtures/download-source/hello-world-version-remote", downloadDir)

	terraformSource, _, _, err := createConfig(t, canonicalURL, downloadDir, false)
	require.NoError(t, err)

	terraformSource.WorkingDir += "/main.tf"

	err = run.ValidateWorkingDir(vfs.NewOSFS(), terraformSource)
	require.Error(t, err)

	var workingDirNotDir run.WorkingDirNotDir

	ok := errors.As(err, &workingDirNotDir)
	assert.True(t, ok)
}

//nolint:tparallel // the subtests build on each other and run in sequence
func TestDownloadTerraformSourceFromLocalFolderWithManifest(t *testing.T) {
	t.Parallel()

	downloadDir := helpers.TmpDirWOSymlinks(t)
	t.Cleanup(func() {
		os.RemoveAll(downloadDir)
	})

	// used to test if an empty folder gets copied
	testDir := helpers.TmpDirWOSymlinks(t)
	require.NoError(t, os.Mkdir(path.Join(testDir, "sub2"), 0700))
	t.Cleanup(func() {
		os.Remove(testDir)
	})

	testCases := []struct {
		comp      assert.Comparison
		name      string
		sourceURL string
	}{
		{
			name:      "test-stale-file-exists",
			sourceURL: "../../../test/fixtures/manifest/version-1",
			comp: func() bool {
				return vfs.Exists(vfs.NewOSFS(), filepath.Join(downloadDir, "stale.tf"))
			},
		},
		{
			name:      "test-stale-file-doesnt-exist-after-source-update",
			sourceURL: "../../../test/fixtures/manifest/version-2",
			comp: func() bool {
				return !vfs.Exists(vfs.NewOSFS(), filepath.Join(downloadDir, "stale.tf"))
			},
		},
		{
			name:      "test-tffile-exists-in-subfolder",
			sourceURL: "../../../test/fixtures/manifest/version-3-subfolder",
			comp: func() bool {
				return vfs.Exists(vfs.NewOSFS(), filepath.Join(downloadDir, "sub", "main.tf"))
			},
		},
		{
			name:      "test-tffile-doesnt-exist-in-subfolder",
			sourceURL: "../../../test/fixtures/manifest/version-4-subfolder-empty",
			comp: func() bool {
				return !vfs.Exists(vfs.NewOSFS(), filepath.Join(downloadDir, "sub", "main.tf"))
			},
		},
		{
			name:      "test-empty-folder-gets-copied",
			sourceURL: testDir,
			comp: func() bool {
				return vfs.Exists(vfs.NewOSFS(), filepath.Join(downloadDir, "sub2"))
			},
		},
		{
			name:      "test-empty-folder-gets-populated",
			sourceURL: "../../../test/fixtures/manifest/version-5-not-empty-subfolder",
			comp: func() bool {
				return vfs.Exists(vfs.NewOSFS(), filepath.Join(downloadDir, "sub2", "main.tf"))
			},
		},
	}

	//nolint:paralleltest // the subtests build on each other and run in sequence
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			copyFolder(t, tc.sourceURL, downloadDir)
			assert.Condition(t, tc.comp)
		})
	}
}

func testDownloadTerraformSourceIfNecessary(
	t *testing.T,
	canonicalURL string,
	downloadDir string,
	sourceUpdate bool,
	expectedFileContents string,
	requireInitFile bool,
) {
	t.Helper()

	terraformSource, opts, cfg, err := createConfig(
		t,
		canonicalURL,
		downloadDir,
		sourceUpdate,
	)

	require.NoError(t, err)

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		terraformSource,
		configbridge.NewRunOptions(opts, tfimpl.OpenTofu),
		cfg,
		report.NewReport(),
	)
	require.NoError(t, err, "For terraform source %v: %v", terraformSource, err)

	expectedFilePath := filepath.Join(downloadDir, "main.tf")
	if assert.FileExists(
		t,
		expectedFilePath,
		"For terraform source %v",
		terraformSource,
	) {
		actualFileContents := readFile(t, expectedFilePath)
		assert.Equal(
			t,
			expectedFileContents,
			actualFileContents,
			"For terraform source %v",
			terraformSource,
		)
	}

	if requireInitFile {
		require.FileExists(
			t,
			filepath.Join(terraformSource.WorkingDir, run.ModuleInitRequiredFile),
		)
	}
}

func createConfig(
	t *testing.T,
	canonicalURL string,
	downloadDir string,
	sourceUpdate bool,
) (*tf.Source, *options.TerragruntOptions, *runcfg.RunConfig, error) {
	t.Helper()

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	terraformSource := &tf.Source{
		CanonicalSourceURL: parseURL(t, canonicalURL),
		DownloadDir:        downloadDir,
		WorkingDir:         downloadDir,
		VersionFile:        filepath.Join(downloadDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	opts.SourceUpdate = sourceUpdate

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	return terraformSource, opts, cfg, err
}

func testAlreadyHaveLatestCode(
	t *testing.T,
	canonicalURL string,
	downloadDir string,
	expected bool,
) {
	t.Helper()

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	terraformSource := &tf.Source{
		CanonicalSourceURL: parseURL(t, canonicalURL),
		DownloadDir:        downloadDir,
		WorkingDir:         downloadDir,
		VersionFile:        filepath.Join(downloadDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	actual, err := run.AlreadyHaveLatestCode(
		l,
		venvtest.NewOSWithEmptyEnv(),
		terraformSource,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
	)
	require.NoError(t, err)
	assert.Equal(t, expected, actual, "For terraform source %v", terraformSource)
}

func absPath(t *testing.T, path string) string {
	t.Helper()

	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}

	absPath, err := filepath.Abs(path)
	require.NoError(t, err)

	return filepath.Clean(absPath)
}

func parseURL(t *testing.T, str string) *url.URL {
	t.Helper()

	// URLs should have only forward slashes, whereas on Windows, the file paths may be backslashes
	rawURL := strings.Join(strings.Split(str, string(filepath.Separator)), "/")

	parsed, err := url.Parse(rawURL)
	require.NoError(t, err)

	return parsed
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	contents, err := vfs.ReadFileAsString(vfs.NewOSFS(), path)
	require.NoError(t, err)

	return contents
}

func copyFolder(t *testing.T, src string, dest string) {
	t.Helper()

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	err := util.CopyFolderContents(
		l,
		vfs.NewOSFS(),
		absPath(t, filepath.FromSlash(src)),
		absPath(t, filepath.FromSlash(dest)),
		".terragrunt-test",
	)
	require.NoError(t, err)
}

// TestUpdateGettersExcludeFromCopy verifies the correct behavior of updateGetters with ExcludeFromCopy configuration
func TestUpdateGettersExcludeFromCopy(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                 string
		cfg                  *runcfg.RunConfig
		expectedExcludeFiles []string
	}{
		{
			name: "Nil ExcludeFromCopy",
			cfg: &runcfg.RunConfig{
				Terraform: runcfg.TerraformConfig{
					ExcludeFromCopy: []string{},
				},
			},
			expectedExcludeFiles: []string{},
		},
		{
			name: "Non-Nil ExcludeFromCopy",
			cfg: &runcfg.RunConfig{
				Terraform: runcfg.TerraformConfig{
					ExcludeFromCopy: []string{"*.tfstate", "excluded_dir/"},
				},
			},
			expectedExcludeFiles: []string{"*.tfstate", "excluded_dir/"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			terragruntOptions, err := options.NewTerragruntOptionsForTest("./test")
			require.NoError(t, err)

			client, err := run.BuildDownloadClient(
				logger.CreateLogger(),
				venvtest.NewOSWithEmptyEnv(),
				configbridge.NewRunOptions(terragruntOptions, tfimpl.Unknown),
				tc.cfg,
			)
			require.NoError(t, err)

			fileGetter, ok := findGetter[*getter.FileCopyGetter](client.Getters)
			require.True(t, ok, "client should register a FileCopyGetter")

			assert.Equal(
				t,
				tc.expectedExcludeFiles,
				fileGetter.ExcludeFromCopy,
				"ExcludeFromCopy should match expected value",
			)
		})
	}
}

// TestBuildDownloadClientHTTPNetrc verifies that HTTP/HTTPS getters have Netrc enabled
// for authentication via ~/.netrc files.
func TestBuildDownloadClientHTTPNetrc(t *testing.T) {
	t.Parallel()

	terragruntOptions, err := options.NewTerragruntOptionsForTest("./test")
	require.NoError(t, err)

	client, err := run.BuildDownloadClient(
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		configbridge.NewRunOptions(terragruntOptions, tfimpl.Unknown),
		&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
	)
	require.NoError(t, err)

	wrapped, ok := findGetter[*getter.HTTPSchemeGetter](client.Getters)
	require.True(t, ok, "client should register an HttpGetter")
	require.NotNil(t, wrapped.Inner)
	assert.True(
		t,
		wrapped.Inner.Netrc,
		"HttpGetter must have Netrc enabled for ~/.netrc authentication",
	)
}

// TestBuildDownloadClientCoversDefaultSchemes verifies that the canonical
// Terragrunt protocol set is registered: file (via FileCopyGetter), git (via
// the symlink-preserving GitGetter), http(s), s3, gcs, hg, smb, and tfr (via
// RegistryGetter).
func TestBuildDownloadClientCoversDefaultSchemes(t *testing.T) {
	t.Parallel()

	terragruntOptions, err := options.NewTerragruntOptionsForTest("./test")
	require.NoError(t, err)

	client, err := run.BuildDownloadClient(
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		configbridge.NewRunOptions(terragruntOptions, tfimpl.Unknown),
		&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
	)
	require.NoError(t, err)

	_, ok := findGetter[*getter.FileCopyGetter](client.Getters)
	assert.True(t, ok, "FileCopyGetter (file scheme)")

	_, ok = findGetter[*getter.GitGetter](client.Getters)
	assert.True(t, ok, "GitGetter (git scheme)")

	_, ok = findGetter[*getter.RegistryGetter](client.Getters)
	assert.True(t, ok, "RegistryGetter (tfr scheme)")

	_, ok = findGetter[*getter.HTTPSchemeGetter](client.Getters)
	assert.True(t, ok, "HttpGetter (http/https schemes)")

	_, ok = findGetter[*getter.HgGetter](client.Getters)
	assert.True(t, ok, "HgGetter (hg scheme)")

	_, ok = findGetter[*getter.SmbClientGetter](client.Getters)
	assert.True(t, ok, "SmbClientGetter (smb scheme)")
}

// TestDownloadWithNoSourceCreatesCache tests that when sourceURL is "." (no source specified),
// DownloadTerraformSource creates cache and copies files from the working directory.
// This tests the behavior when terragrunt.hcl doesn't have a terraform { source = "..." } block.
func TestDownloadWithNoSourceCreatesCache(t *testing.T) {
	t.Parallel()

	// Create a temp directory to act as the source/working directory
	sourceDir := helpers.TmpDirWOSymlinks(t)
	defer os.RemoveAll(sourceDir)

	// Create a simple terraform file in the source directory
	mainTfContent := "# Test file for no-source cache creation\n"
	err := os.WriteFile(filepath.Join(sourceDir, "main.tf"), []byte(mainTfContent), 0644)
	require.NoError(t, err)

	// Create the download directory where cache will be created
	downloadDir := helpers.TmpDirWOSymlinks(t)
	defer os.RemoveAll(downloadDir)

	opts, err := options.NewTerragruntOptionsForTest(filepath.Join(sourceDir, "terragrunt.hcl"))
	require.NoError(t, err)

	opts.WorkingDir = sourceDir
	opts.DownloadDir = downloadDir
	opts.Experiments = experiment.NewExperiments()

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	r := report.NewReport()

	// sourceURL "." represents the current directory (no terraform.source specified)
	updatedOpts, err := run.DownloadTerraformSource(
		config.WithCaches(t.Context()),
		l,
		venvtest.NewOSWithEmptyEnv(),
		".",
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		r,
	)
	require.NoError(t, err)

	// Verify that the working directory was changed to the cache directory (inside downloadDir)
	assert.NotEqual(t, sourceDir, updatedOpts.CacheDir, "Working dir should be changed to cache")
	assert.True(
		t,
		strings.HasPrefix(updatedOpts.CacheDir, downloadDir),
		"Working dir should be under download dir",
	)

	// Verify that the main.tf file was copied to the cache
	cachedMainTf := filepath.Join(updatedOpts.CacheDir, "main.tf")
	assert.FileExists(t, cachedMainTf, "main.tf should exist in cache directory")

	// Verify the contents were copied correctly
	cachedContent, err := os.ReadFile(cachedMainTf)
	require.NoError(t, err)
	assert.Equal(t, mainTfContent, string(cachedContent), "File contents should match")
}

// TestDownloadTerraformSourceLockWaitProgress checks that the download dir lock wait is logged only with a reporter.
func TestDownloadTerraformSourceLockWaitProgress(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		unitDir       string
		wantInfoLines int
		reported      bool
	}{
		{name: "run with a reporter", unitDir: venvtest.Root("/virtual/reported"), reported: true, wantInfoLines: 4},
		{name: "run without a reporter", unitDir: venvtest.Root("/virtual/unreported"), wantInfoLines: 1},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := venv.MemVenv()

			require.NoError(t, v.FS.MkdirAll(tc.unitDir, 0o755))
			require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(tc.unitDir, "main.tf"), []byte("# unit\n"), 0o644))

			opts, err := options.NewTerragruntOptionsForTest(filepath.Join(tc.unitDir, "terragrunt.hcl"))
			require.NoError(t, err)

			opts.DownloadDir = filepath.Join(tc.unitDir, ".terragrunt-cache")
			opts.LogShowAbsPaths = true

			ctx := t.Context()
			if tc.reported {
				ctx = spinner.ContextWithReporter(ctx, spinner.New(venv.MemVenv(), spinner.Options{}))
			}

			logs := new(bytes.Buffer)
			l := logger.CreateLogger()
			l.SetOptions(log.WithOutput(util.NewSyncWriter(logs)), log.WithLevel(log.InfoLevel))

			updatedOpts, err := run.DownloadTerraformSource(
				ctx,
				l,
				v,
				".",
				configbridge.NewRunOptions(opts, tfimpl.Unknown),
				&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
				report.NewReport(),
			)
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(updatedOpts.CacheDir, opts.DownloadDir), updatedOpts.CacheDir)
			assert.True(t, vfs.Exists(v.FS, filepath.Join(updatedOpts.CacheDir, "main.tf")))

			assert.Equal(t, tc.wantInfoLines, strings.Count(logs.String(), "level=info"), logs)
		})
	}
}

// TestDownloadTerraformSourceProgressRelativePath checks that the source download is logged without its absolute path.
func TestDownloadTerraformSourceProgressRelativePath(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/virtual/live")
	unitDir := filepath.Join(root, "app")
	moduleDir := filepath.Join(root, "modules", "vpc")

	v := venv.MemVenv()

	require.NoError(t, v.FS.MkdirAll(unitDir, 0o755))
	require.NoError(t, v.FS.MkdirAll(moduleDir, 0o755))
	require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(moduleDir, "main.tf"), []byte("# module\n"), 0o644))

	opts, err := options.NewTerragruntOptionsForTest(filepath.Join(unitDir, "terragrunt.hcl"))
	require.NoError(t, err)

	opts.RootWorkingDir = root
	opts.DownloadDir = filepath.Join(unitDir, ".terragrunt-cache")

	logs := new(bytes.Buffer)
	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(util.NewSyncWriter(logs)), log.WithLevel(log.InfoLevel))

	ctx := spinner.ContextWithReporter(t.Context(), spinner.New(venv.MemVenv(), spinner.Options{}))

	updatedOpts, err := run.DownloadTerraformSource(
		ctx,
		l,
		v,
		"../modules/vpc",
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
		report.NewReport(),
	)
	require.NoError(t, err)
	require.True(t, vfs.Exists(v.FS, filepath.Join(updatedOpts.CacheDir, "main.tf")))

	require.Equal(t, 4, strings.Count(logs.String(), "level=info"), logs)
	assert.NotContains(t, logs.String(), moduleDir, logs)
}

func TestSourceMapPreservesLocalPaths(t *testing.T) {
	t.Parallel()

	configPath := venvtest.Root("/units/terragrunt.hcl")
	sourceMap := map[string]string{
		"https://example.com/a": "/mirror",
		"../100%/modules":       "/local",
		"../C#/50%41":           "/local",
		"../ref":                "/tmp/50%41?ref=v1",
		"../percent":            "/tmp/100%?ref=v1",
		"../hash":               "/tmp/C#?ref=v1",
		"../archive":            "/tmp/path?archive=false",
		"file:///src":           "../local",
		"../raw":                "file:///local",
		"../src":                "https://example.com/repo?ref=v1",
		"../git":                "git::https://example.com/repo.git",
		"https://example.com/b": "https://example.com/repo?ref=v1",
	}

	for _, tc := range []struct {
		source string
		want   string
	}{
		{source: "//server/share/100%/x//app?ref=v1", want: "//server/share/100%/x//app?ref=v1"},
		{source: "../100%/x", want: "../100%/x"},
		{source: "../100%/modules//app?ref=v1", want: "/local//app"},
		{source: "../C#/50%41//app?ref=v1", want: "/local//app"},
		{source: "https://example.com/a//app?ref=v1", want: "/mirror//app"},
		{source: "../ref//app", want: "/tmp/50%41//app?ref=v1"},
		{source: "../percent//app", want: "/tmp/100%//app?ref=v1"},
		{source: "../hash//app", want: "/tmp/C#//app?ref=v1"},
		{source: "../archive//app", want: "/tmp/path//app?archive=false"},
		{source: "file:///src//a%23b", want: "../local//a#b"},
		{source: "file:///src//a%3Fb", want: getter.FileURL(venvtest.Root("/local")).String() + "//a%3Fb"},
		{source: "../raw//a#b", want: "file:///local//a%23b"},
		{source: "../raw//50%41", want: "file:///local//50%2541"},
		{source: "../src//a#b", want: "https://example.com/repo//a%23b?ref=v1"},
		{source: "../src//50%41", want: "https://example.com/repo//50%2541?ref=v1"},
		{source: "../git//a b/c#d", want: "git::https://example.com/repo.git//a%20b/c%23d"},
		{source: "https://example.com/b//a%23b?ref=old", want: "https://example.com/repo//a%23b?ref=v1"},
	} {
		t.Run("run/"+tc.source, func(t *testing.T) {
			t.Parallel()

			cfg := &runcfg.RunConfig{Terraform: runcfg.TerraformConfig{Source: tc.source}}
			got, err := runcfg.GetTerraformSourceURL("", sourceMap, configPath, cfg)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
		t.Run("config/"+tc.source, func(t *testing.T) {
			t.Parallel()

			cfg := &config.TerragruntConfig{Terraform: &config.TerraformConfig{Source: &tc.source}}
			got, err := config.GetTerraformSourceURL("", sourceMap, configPath, cfg)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDownloadFileURLWithAlternateEscapes(t *testing.T) {
	t.Parallel()

	v := venv.MemVenv()
	l := logger.CreateLogger()
	root := venvtest.Root("/virtual")
	dir := filepath.Join(root, "my_app")
	require.NoError(t, v.FS.MkdirAll(dir, 0o755))
	require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(dir, "main.tf"), []byte("# source\n"), 0o644))

	source := getter.FileURL(root).String() + "/my%5f%61pp"
	dst := filepath.Join(root, "copy")
	_, err := getter.GetAny(t.Context(), l, v, dst, source)
	require.NoError(t, err)
	require.True(t, vfs.Exists(v.FS, filepath.Join(dst, "main.tf")))

	file := filepath.Join(root, "copy.tf")
	_, err = getter.GetFile(t.Context(), l, v, file, source+"/main.tf")
	require.NoError(t, err)
	require.True(t, vfs.Exists(v.FS, file))
}

func TestDownloadTerraformSourceIfNecessaryURLCharactersInPath(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		parent    string
		source    string
		sourceDir string
	}{
		{name: "hash in the unit path", parent: "C#", source: ".", sourceDir: "app"},
		{name: "percent sign in the unit path", parent: "100%", source: ".", sourceDir: "app"},
		{name: "percent escape in the unit path", parent: "50%41", source: ".", sourceDir: "app"},
		{name: "relative source with a query", parent: "C#", source: "../modules/vpc?ref=v1", sourceDir: "modules/vpc"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			checkDownload := func(v *venv.Venv, root string) {
				t.Helper()

				unitDir := filepath.Join(root, "app")
				sourceDir := filepath.Join(root, filepath.FromSlash(tc.sourceDir))

				require.NoError(t, v.FS.MkdirAll(unitDir, 0o755))
				require.NoError(t, v.FS.MkdirAll(sourceDir, 0o755))
				require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(sourceDir, "main.tf"), []byte("# source\n"), 0o644))

				opts, err := options.NewTerragruntOptionsForTest(filepath.Join(unitDir, "terragrunt.hcl"))
				require.NoError(t, err)

				opts.DownloadDir = filepath.Join(unitDir, ".terragrunt-cache")

				l := logger.CreateLogger()
				l.SetOptions(log.WithOutput(io.Discard))

				updatedOpts, err := run.DownloadTerraformSource(
					t.Context(),
					l,
					v,
					tc.source,
					configbridge.NewRunOptions(opts, tfimpl.Unknown),
					&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
					report.NewReport(),
				)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(updatedOpts.CacheDir, opts.DownloadDir), updatedOpts.CacheDir)
				require.True(t, vfs.Exists(v.FS, filepath.Join(updatedOpts.CacheDir, "main.tf")))
			}

			checkDownload(venv.MemVenv(), venvtest.Root("/virtual/"+tc.parent))
			checkDownload(venvtest.NewOSWithEmptyEnv(), filepath.Join(t.TempDir(), tc.parent))
		})
	}
}

// TestDownloadTerraformSourceCancelled checks that a cancelled run stops at the download dir lock without downloading.
func TestDownloadTerraformSourceCancelled(t *testing.T) {
	t.Parallel()

	unitDir := venvtest.Root("/virtual/cancelled")
	v := venv.MemVenv()

	require.NoError(t, v.FS.MkdirAll(unitDir, 0o755))
	require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(unitDir, "main.tf"), []byte("# unit\n"), 0o644))

	opts, err := options.NewTerragruntOptionsForTest(filepath.Join(unitDir, "terragrunt.hcl"))
	require.NoError(t, err)

	opts.DownloadDir = filepath.Join(unitDir, ".terragrunt-cache")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = run.DownloadTerraformSource(
		ctx,
		logger.CreateLogger(),
		v,
		".",
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
		report.NewReport(),
	)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, vfs.Exists(v.FS, opts.DownloadDir))
}

// TestDownloadSourceWithCASExperimentDisabled tests that CAS is not used when the experiment is disabled
func TestDownloadSourceWithCASExperimentDisabled(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	localSourcePath := absPath(t, "../../../test/fixtures/download-source/hello-world")
	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, "file://"+localSourcePath),
		DownloadDir:        tmpDir,
		WorkingDir:         tmpDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	// Ensure CAS experiment is not enabled
	opts.Experiments = experiment.NewExperiments()

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	// Mock the download source function call
	r := report.NewReport()

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		l,
		venvtest.NewOSWithEmptyEnv(),
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		r,
	)

	require.NoError(t, err)

	// Verify the file was downloaded
	expectedFilePath := filepath.Join(tmpDir, "main.tf")
	assert.FileExists(t, expectedFilePath)
}

// TestDownloadSourceWithCASExperimentEnabled tests that CAS is attempted when the experiment is enabled
func TestDownloadSourceWithCASExperimentEnabled(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	localSourcePath := absPath(t, "../../../test/fixtures/download-source/hello-world")
	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, "file://"+localSourcePath),
		DownloadDir:        tmpDir,
		WorkingDir:         tmpDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	// Create options with CAS experiment enabled
	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	opts.Experiments = experiment.NewExperiments()

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	r := report.NewReport()

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		l,
		venvtest.NewOSWithEmptyEnv(),
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		r,
	)
	require.NoError(t, err)

	expectedFilePath := filepath.Join(tmpDir, "main.tf")
	assert.FileExists(t, expectedFilePath)
}

// TestDownloadSourceOCIEntersCASPath: an oci source enters the CAS path
// (observed via the CAS attempt log) and reaches the real getter, with no
// experiment enabled.
func TestDownloadSourceOCIEntersCASPath(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	// A TLS server the test owns: the client rejects its self-signed
	// cert deterministically, with no assumptions about closed ports.
	registry := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(registry.Close)

	registryAddr := registry.Listener.Addr().String()
	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, "oci://"+registryAddr+"/terraform-modules/vpc?tag=1.0.0"),
		DownloadDir:        tmpDir,
		WorkingDir:         tmpDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	// Defaults only: the oci experiment is completed, so nothing is enabled here.
	opts.Experiments = experiment.NewExperiments()

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	var logBuf bytes.Buffer

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(&logBuf), log.WithLevel(log.DebugLevel))

	// Hermetic env and home so a developer's local Docker or tofu
	// credentials cannot change how the source authenticates.
	hermeticHome := t.TempDir()
	v := venvtest.NewOSWithEmptyEnv().
		WithEnv(map[string]string{"HOME": hermeticHome}).
		WithUserHomeDir(func() (string, error) { return hermeticHome, nil })

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		l,
		v,
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		report.NewReport(),
	)
	require.Error(t, err, "the fake registry's cert is untrusted, so every fetch fails")

	var resolutionErr getter.OCIReferenceResolutionError

	require.ErrorAs(t, err, &resolutionErr, "the oci getter must run with stock defaults")
	assert.Contains(
		t,
		logBuf.String(),
		"CAS enabled: attempting to use Content Addressable Storage",
		"an oci source must enter the CAS path",
	)
}

// TestDownloadSourceOCIAgainstLocalRegistry downloads a published module end to end with the experiment on.
func TestDownloadSourceOCIAgainstLocalRegistry(t *testing.T) {
	t.Parallel()

	registry := ociregistry.Start(t)
	registry.PushModule(t, "terraform-modules/vpc", "1.0.0", map[string]string{
		"main.tf": "output \"root\" {\n  value = \"root\"\n}\n",
	})

	tmpDir := helpers.TmpDirWOSymlinks(t)
	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, "oci://"+registry.Address()+"/terraform-modules/vpc?tag=1.0.0"),
		DownloadDir:        tmpDir,
		WorkingDir:         tmpDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	opts.Experiments = experiment.NewExperiments()

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	// Hermetic home so a developer's own credentials cannot authenticate the pull.
	hermeticHome := t.TempDir()
	v := venvtest.NewOSWithEmptyEnv().
		WithEnv(map[string]string{"HOME": hermeticHome}).
		WithUserHomeDir(func() (string, error) { return hermeticHome, nil })
	v.HTTP = registry.Client()

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		l,
		v,
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		report.NewReport(),
	)
	require.NoError(t, err)

	assert.FileExists(t, filepath.Join(tmpDir, "main.tf"))
}

// TestDownloadSourceWithCASGitSource tests CAS functionality with a Git source
func TestDownloadSourceWithCASGitSource(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	srv := helpers.NewGitServer(t)
	srv.AddFixtures("test/fixtures/download/hello-world")

	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, srv.SourceURL("test/fixtures/download/hello-world", "")),
		DownloadDir:        tmpDir,
		WorkingDir:         tmpDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	opts.Experiments = experiment.NewExperiments()

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	r := report.NewReport()

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		l,
		venvtest.NewOSWithEmptyEnv(),
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		r,
	)
	require.NoError(t, err)

	// Verify the file was downloaded
	expectedFilePath := filepath.Join(tmpDir, "main.tf")
	assert.FileExists(t, expectedFilePath)
}

// TestDownloadSourceWithCASOfflineDamagedStoreFails pins the same rule for a
// store that answers the probe but cannot produce the content: the recorded
// probe and the tree survive, the file content behind them does not, and the
// run fails instead of quietly cloning from the remote.
func TestDownloadSourceWithCASOfflineDamagedStoreFails(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)
	cacheDir := filepath.Join(tmpDir, "cache")

	srv := helpers.NewGitServer(t)
	srv.AddFixtures("test/fixtures/download/hello-world")

	sourceURL := parseURL(t, srv.SourceURL("test/fixtures/download/hello-world", ""))

	newSource := func(name string) *tf.Source {
		dir := filepath.Join(tmpDir, name)

		return &tf.Source{
			CanonicalSourceURL: sourceURL,
			DownloadDir:        dir,
			WorkingDir:         dir,
			VersionFile:        filepath.Join(dir, "version-file.txt"),
		}
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	opts.Experiments = experiment.NewExperiments()

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	// The store is this test's own, so the online run below is what fills it.
	v := venvtest.NewOSWithEmptyEnv()
	platform := *v.Platform
	platform.UserCacheDir = func() (string, error) { return cacheDir, nil }
	v.Platform = &platform

	online := newSource("online")
	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(
			t.Context(),
		),
		l,
		v,
		online,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		report.NewReport(),
	)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(online.DownloadDir, "main.tf"))

	require.NoError(t, v.FS.RemoveAll(filepath.Join(cacheDir, "terragrunt", "cas", "store", "blobs")))

	opts.CASOffline = true

	offline := newSource("offline")
	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(
			t.Context(),
		),
		l,
		v,
		offline,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		report.NewReport(),
	)
	require.Error(t, err)
	require.NotErrorIs(t, err, cas.ErrCASOffline, "the probe is answered; the store fails on the content behind it")

	var refused *cas.OfflineRepairError

	require.ErrorAs(t, err, &refused, "the flag forbids the re-ingest that would repair the store")

	assert.NoFileExists(
		t,
		filepath.Join(offline.DownloadDir, "main.tf"),
		"the standard getter must not have fetched the source",
	)
}

// TestDownloadSourceWithCASOfflineMissFails pins that --cas-offline turns a
// source the store lacks into the run's error rather than a fallback to the
// standard getter, which would clone over the network the flag forbids.
func TestDownloadSourceWithCASOfflineMissFails(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)
	downloadDir := filepath.Join(tmpDir, "download")

	srv := helpers.NewGitServer(t)
	srv.AddFixtures("test/fixtures/download/hello-world")

	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, srv.SourceURL("test/fixtures/download/hello-world", "")),
		DownloadDir:        downloadDir,
		WorkingDir:         downloadDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	opts.Experiments = experiment.NewExperiments()
	opts.CASOffline = true

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	// The store must be empty for the miss, so the CAS is pointed at a
	// cache directory of this test's own rather than the machine's.
	v := venvtest.NewOSWithEmptyEnv()
	platform := *v.Platform
	platform.UserCacheDir = func() (string, error) { return filepath.Join(tmpDir, "cache"), nil }
	v.Platform = &platform

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		l,
		v,
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		report.NewReport(),
	)
	require.ErrorIs(t, err, cas.ErrCASOffline)

	assert.NoFileExists(t, filepath.Join(downloadDir, "main.tf"), "the standard getter must not have fetched the source")
}

// TestDownloadSourceWithCASOfflineInitFailureFails pins that --cas-offline
// keeps a Git source out of the standard getter even when the CAS cannot be
// built at all. Falling back would clone from the remote the flag forbids,
// so the setup failure is the run's error.
func TestDownloadSourceWithCASOfflineInitFailureFails(t *testing.T) {
	t.Parallel()

	errNoCacheDir := errors.New("no cache dir")

	tmpDir := helpers.TmpDirWOSymlinks(t)
	downloadDir := filepath.Join(tmpDir, "download")

	srv := helpers.NewGitServer(t)
	srv.AddFixtures("test/fixtures/download/hello-world")

	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, srv.SourceURL("test/fixtures/download/hello-world", "")),
		DownloadDir:        downloadDir,
		WorkingDir:         downloadDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	opts.Experiments = experiment.NewExperiments()
	opts.CASOffline = true

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	// A cache directory that cannot be resolved is what makes cas.New fail.
	v := venvtest.NewOSWithEmptyEnv()
	platform := *v.Platform
	platform.UserCacheDir = func() (string, error) { return "", errNoCacheDir }
	v.Platform = &platform

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		l,
		v,
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		report.NewReport(),
	)
	require.ErrorIs(t, err, errNoCacheDir)

	assert.NoFileExists(t, filepath.Join(downloadDir, "main.tf"), "the standard getter must not have fetched the source")
}

// TestDownloadSourceCASInitializationFailure tests the fallback behavior when CAS initialization fails
func TestDownloadSourceCASInitializationFailure(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	localSourcePath := absPath(t, "../../../test/fixtures/download-source/hello-world")
	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, "file://"+localSourcePath),
		DownloadDir:        tmpDir,
		WorkingDir:         tmpDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	opts.Experiments = experiment.NewExperiments()

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	r := report.NewReport()

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		l,
		venvtest.NewOSWithEmptyEnv(),
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		r,
	)
	require.NoError(t, err)

	expectedFilePath := filepath.Join(tmpDir, "main.tf")
	assert.FileExists(t, expectedFilePath)
}

// TestDownloadSourceUpdateSourceWithCASRequiresCAS verifies that setting
// update_source_with_cas = true on a terraform block errors when CAS is
// disabled via --no-cas.
func TestDownloadSourceUpdateSourceWithCASRequiresCAS(t *testing.T) {
	t.Parallel()

	tmpDir := helpers.TmpDirWOSymlinks(t)

	localSourcePath := absPath(t, "../../../test/fixtures/download-source/hello-world")
	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, "file://"+localSourcePath),
		DownloadDir:        tmpDir,
		WorkingDir:         tmpDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	opts.NoCAS = true
	opts.TerragruntConfigPath = "/tmp/terragrunt.hcl"

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			UpdateSourceWithCAS: true,
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()), l, venvtest.NewOSWithEmptyEnv(), src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg, report.NewReport(),
	)
	require.Error(t, err)

	var target *cas.UpdateSourceWithCASRequiresCASError
	require.ErrorAs(t, err, &target)
	assert.Equal(t, "terraform", target.BlockType)
	assert.Equal(t, opts.TerragruntConfigPath, target.Path)
}

// TestDownloadSourceWithCASMultipleSources tests that CAS works with multiple different sources
func TestDownloadSourceWithCASMultipleSources(t *testing.T) {
	t.Parallel()

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	// Enable CAS experiment
	opts.Experiments = experiment.NewExperiments()

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	r := report.NewReport()

	testCases := []struct {
		name      string
		sourceURL string
		expectCAS bool
	}{
		{
			name:      "Local file source",
			sourceURL: "file://" + absPath(t, "../../../test/fixtures/download-source/hello-world"),
			expectCAS: false, // CAS doesn't handle file:// URLs
		},
		{
			name:      "HTTP source",
			sourceURL: "https://example.com/repo.tar.gz",
			expectCAS: false, // CAS doesn't handle HTTP sources
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmpDir := helpers.TmpDirWOSymlinks(t)

			src := &tf.Source{
				CanonicalSourceURL: parseURL(t, tc.sourceURL),
				DownloadDir:        tmpDir,
				WorkingDir:         tmpDir,
				VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
			}

			_, err = run.DownloadTerraformSourceIfNecessary(
				config.WithCaches(t.Context()),
				l,
				venvtest.NewOSWithEmptyEnv(),
				src,
				configbridge.NewRunOptions(opts, tfimpl.Unknown),
				cfg,
				r,
			)

			if tc.name == "Local file source" {
				require.NoError(t, err)

				expectedFilePath := filepath.Join(tmpDir, "main.tf")
				assert.FileExists(t, expectedFilePath)
			} else {
				t.Logf("Source %s result: %v", tc.sourceURL, err)
			}
		})
	}
}

// TestHTTPGetterNetrcAuthentication verifies that HTTP/HTTPS getters correctly authenticate
// using ~/.netrc credentials when downloading OpenTofu/Terraform sources.
//
// Does not use `t.Parallel()` because we need to set the `NETRC` environment variable
// to point to a temporary `~/.netrc` file for the test to pass.
func TestHTTPGetterNetrcAuthentication(t *testing.T) {
	expectedUser := "testuser"
	expectedPass := "testpassword"
	fileContent := "# test tofu content"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != expectedUser || pass != expectedPass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		w.Write([]byte(fileContent))
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	netrcContent := fmt.Sprintf("machine %s\nlogin %s\npassword %s\n",
		serverURL.Host, expectedUser, expectedPass)

	netrcFile := filepath.Join(t.TempDir(), ".netrc")
	require.NoError(t, os.WriteFile(netrcFile, []byte(netrcContent), 0600))

	t.Setenv("NETRC", netrcFile)

	opts, err := options.NewTerragruntOptionsForTest("./test")
	require.NoError(t, err)

	cfg := &runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}}

	dst := filepath.Join(t.TempDir(), "module.tf")

	client, err := run.BuildDownloadClient(
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
	)
	require.NoError(t, err)

	_, err = client.Get(config.WithCaches(t.Context()), &getter.Request{
		Src:     server.URL + "/module.tf",
		Dst:     dst,
		GetMode: getter.ModeFile,
	})
	require.NoError(t, err)

	downloaded, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, fileContent, string(downloaded))
}

// TestDownloadTerraformSourceRejectsNonOSFilesystemPerSource pins that the
// entry gate rejects only the sources whose getter would escape the venv
// filesystem. A source the file or oci getter can serve gets past the gate and
// fails later on its own terms, if at all.
func TestDownloadTerraformSourceRejectsNonOSFilesystemPerSource(t *testing.T) {
	t.Parallel()

	// The venv carries a no-network HTTP client, so a source the gate admits
	// reaches the download step and fails there on the same error every run,
	// with no DNS lookup of the reserved .invalid hosts below.
	testCases := []struct {
		name            string
		source          string
		rejected        bool
		reachesDownload bool
	}{
		{
			name:     "git source needs the real disk",
			source:   "git::https://github.invalid/gruntwork-io/terragrunt.git//foo",
			rejected: true,
		},
		{
			name:     "https source needs the real disk",
			source:   "https://example.invalid/module.zip",
			rejected: true,
		},
		{
			name:     "local source stays on the venv filesystem",
			source:   ".",
			rejected: false,
		},
		{
			name:     "cas source needs the real disk",
			source:   "cas::sha256:0000000000000000000000000000000000000000000000000000000000000000//foo",
			rejected: true,
		},
		{
			name:     "tfr source needs the real disk",
			source:   "tfr://registry.invalid/foo/bar/baz?version=1.0.0",
			rejected: true,
		},
		{
			name:            "oci source stays on the venv filesystem",
			source:          "oci://registry.invalid/foo/bar?tag=1.0.0",
			rejected:        false,
			reachesDownload: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts, err := options.NewTerragruntOptionsForTest("./test")
			require.NoError(t, err)

			v := venvtest.NewOSWithEmptyEnv()
			v.FS = vfs.NewMemMapFS()
			v.HTTP = vhttp.NewNoNetworkClient()

			l := logger.CreateLogger()
			l.SetOptions(log.WithOutput(io.Discard))

			_, err = run.DownloadTerraformSource(
				config.WithCaches(t.Context()),
				l,
				v,
				tc.source,
				configbridge.NewRunOptions(opts, tfimpl.Unknown),
				&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
				report.NewReport(),
			)
			assert.Equal(t, tc.rejected, errors.Is(err, run.ErrNonOSFilesystem))

			if tc.reachesDownload {
				var downloadErr run.DownloadingTerraformSourceErr

				require.ErrorAs(t, err, &downloadErr,
					"the gate must admit this source and let it fail at the download step")
			}
		})
	}
}

// TestDownloadTerraformSourceIfNecessaryPanicsOnNilSource pins the contract on
// the exported helper. Every source is built by tf.NewSource, whose error the
// caller checks, so a nil one is a mistake in the calling code.
func TestDownloadTerraformSourceIfNecessaryPanicsOnNilSource(t *testing.T) {
	t.Parallel()

	opts, err := options.NewTerragruntOptionsForTest("./test")
	require.NoError(t, err)

	require.PanicsWithValue(t, run.ErrNilSource, func() {
		run.DownloadTerraformSourceIfNecessary(
			config.WithCaches(t.Context()),
			logger.CreateLogger(),
			venvtest.NewOSWithEmptyEnv(),
			nil,
			configbridge.NewRunOptions(opts, tfimpl.Unknown),
			&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
			report.NewReport(),
		)
	})
}

// TestDownloadTerraformSourceIfNecessaryRejectsNonOSFilesystem pins the gate
// on the exported helper so external callers cannot bypass it.
func TestDownloadTerraformSourceIfNecessaryRejectsNonOSFilesystem(t *testing.T) {
	t.Parallel()

	opts, err := options.NewTerragruntOptionsForTest("./test")
	require.NoError(t, err)

	v := venvtest.NewOSWithEmptyEnv()
	v.FS = vfs.NewMemMapFS()

	src, err := tf.NewSource(
		logger.CreateLogger(),
		v.FS,
		"git::https://github.com/gruntwork-io/terragrunt.git//foo",
		t.TempDir(),
		opts.WorkingDir,
		false,
	)
	require.NoError(t, err)

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		logger.CreateLogger(),
		v,
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
		report.NewReport(),
	)
	require.ErrorIs(t, err, run.ErrNonOSFilesystem)
}

// TestBuildDownloadClientRegistersOCIGetter verifies that the oci getter is
// registered with stock defaults: the typed OCI validation error proves the
// getter runs rather than go-getter rejecting the scheme.
func TestBuildDownloadClientRegistersOCIGetter(t *testing.T) {
	t.Parallel()

	terragruntOptions, err := options.NewTerragruntOptionsForTest("./test")
	require.NoError(t, err)

	client, err := run.BuildDownloadClient(
		logger.CreateLogger(),
		venvtest.NewOSWithEmptyEnv(),
		configbridge.NewRunOptions(terragruntOptions, tfimpl.Unknown),
		&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
	)
	require.NoError(t, err)

	_, found := findGetter[*getter.OCIGetter](client.Getters)
	assert.True(t, found, "the oci getter must be registered without any experiment")

	dst := filepath.Join(t.TempDir(), "module")

	_, err = client.Get(config.WithCaches(t.Context()), &getter.Request{
		Src:     "oci://127.0.0.1:5000/terraform-modules/vpc?bogus=1",
		Dst:     dst,
		GetMode: getter.ModeDir,
	})
	require.Error(t, err)
	require.ErrorIs(t, err, getter.OCIUnsupportedQueryParamError{Param: "bogus"},
		"the oci getter must validate the source rather than go-getter rejecting the scheme")
}

// TestBuildDownloadClientThreadsVenvToOCIStore: the run's venv reaches the OCI credential store.
func TestBuildDownloadClientThreadsVenvToOCIStore(t *testing.T) {
	t.Parallel()

	terragruntOptions, err := options.NewTerragruntOptionsForTest("./test")
	require.NoError(t, err)

	// A CLI config reachable only through this venv's home lookup. Windows reads it as
	// tofu.rc under %APPDATA%, every other platform as ~/.tofurc.
	home := t.TempDir()
	configName := ".tofurc"

	if helpers.IsWindows() {
		configName = "tofu.rc"
	}

	require.NoError(t, os.WriteFile(
		filepath.Join(home, configName),
		[]byte(fmt.Sprintf(
			"\noci_credentials %q {\n  %s = %q\n  %s = %q\n}\n",
			"registry.example.com", "username", "wired", "password", "fake-secret-wired",
		)),
		0o600,
	))

	v := venvtest.NewOSWithEmptyEnv().
		WithEnv(map[string]string{"HOME": home, "APPDATA": home}).
		WithUserHomeDir(func() (string, error) { return home, nil })

	client, err := run.BuildDownloadClient(
		logger.CreateLogger(),
		v,
		configbridge.NewRunOptions(terragruntOptions, tfimpl.Unknown),
		&runcfg.RunConfig{Terraform: runcfg.TerraformConfig{}},
	)
	require.NoError(t, err)

	ociGetter, found := findGetter[*getter.OCIGetter](client.Getters)
	require.True(t, found, "the oci getter must be registered when the experiment is on")

	store, err := ociGetter.NewStore(config.WithCaches(t.Context()), "registry.example.com", "modules/vpc")
	require.NoError(t, err)

	remoteStore, castOK := store.(getter.OCIRemoteStore)
	require.True(t, castOK)

	authClient, castOK := remoteStore.Repo.Client.(*auth.Client)
	require.True(t, castOK)

	cred, err := authClient.Credential(config.WithCaches(t.Context()), "registry.example.com")
	require.NoError(t, err)
	assert.Equal(t, "wired", cred.Username,
		"BuildDownloadClient must thread the run's venv into the OCI credential store")
}

// TestDownloadSourceWithCASChecksumMismatchFailsOnce: a wrong terraform.source checksum is downloaded once.
func TestDownloadSourceWithCASChecksumMismatchFailsOnce(t *testing.T) {
	t.Parallel()

	archive := zipOf(t, map[string]string{"main.tf": "# hello\n"})

	var downloads atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			downloads.Add(1)
		}

		http.ServeContent(w, r, "mod.zip", time.Time{}, bytes.NewReader(archive))
	}))
	t.Cleanup(srv.Close)

	tmpDir := helpers.TmpDirWOSymlinks(t)
	downloadDir := filepath.Join(tmpDir, "download")

	src := &tf.Source{
		CanonicalSourceURL: parseURL(t, srv.URL+"/mod.zip?checksum=sha256:"+strings.Repeat("0", 64)),
		DownloadDir:        downloadDir,
		WorkingDir:         downloadDir,
		VersionFile:        filepath.Join(tmpDir, "version-file.txt"),
	}

	opts, err := options.NewTerragruntOptionsForTest("./should-not-be-used")
	require.NoError(t, err)

	cfg := &runcfg.RunConfig{
		Terraform: runcfg.TerraformConfig{
			ExtraArgs: []runcfg.TerraformExtraArguments{},
		},
	}

	l := logger.CreateLogger()
	l.SetOptions(log.WithOutput(io.Discard))

	v := venvtest.NewOSWithEmptyEnv()
	v.HTTP = srv.Client()
	platform := *v.Platform
	platform.UserCacheDir = func() (string, error) { return filepath.Join(tmpDir, "cache"), nil }
	v.Platform = &platform

	_, err = run.DownloadTerraformSourceIfNecessary(
		config.WithCaches(t.Context()),
		l,
		v,
		src,
		configbridge.NewRunOptions(opts, tfimpl.Unknown),
		cfg,
		report.NewReport(),
	)

	var checksumErr *getter.ChecksumError
	require.ErrorAs(t, err, &checksumErr)
	assert.Equal(t, int32(1), downloads.Load(), "the standard getter must not repeat the failed download")
}

// zipOf packs files into a zip archive in name order.
func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer

	w := zip.NewWriter(&buf)

	for _, name := range slices.Sorted(maps.Keys(files)) {
		f, err := w.Create(name)
		require.NoError(t, err)

		_, err = f.Write([]byte(files[name]))
		require.NoError(t, err)
	}

	require.NoError(t, w.Close())

	return buf.Bytes()
}
