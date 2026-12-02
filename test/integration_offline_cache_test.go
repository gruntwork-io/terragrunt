//go:build offlinecache && !windows

// These tests run Terragrunt in a child process that has no network at all,
// through .github/scripts/ci/sandbox-exec.sh --no-network, and check what the
// offline cache resolves without one. Each git and HTTP server a test stands
// up stays live and counts its requests while the sandboxed child runs, so a
// leak shows up as a hit as well as a changed result.

package test_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/ociregistry"
)

// TestOfflineCacheChildProcess is the child the other tests start, in or out
// of the sandbox. It skips itself in every other run.
func TestOfflineCacheChildProcess(t *testing.T) {
	t.Parallel()

	command := os.Getenv(offlineCacheChildCommandEnv)
	addr := os.Getenv(offlineCacheChildDialEnv)

	if command == "" && addr == "" {
		t.Skip("not an offline cache child process")
	}

	reportPath := os.Getenv(offlineCacheChildReportEnv)
	require.NotEmpty(t, reportPath, "%s is not set", offlineCacheChildReportEnv)

	var report *offlineCacheReport

	if addr != "" {
		report = dialOfflineCacheAddr(t, addr)
	}

	if command != "" {
		report = runOfflineCacheChildCommand(t, command)
	}

	data, err := json.Marshal(report)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(reportPath, data, 0o644))
}

// TestOfflineCacheSandboxBlocksNetwork is the positive control for the suite.
// A loopback listener answers a dial from an ordinary child and refuses one
// from a sandboxed child; were the sandbox not in force, the second dial would
// connect and this test would fail.
func TestOfflineCacheSandboxBlocksNetwork(t *testing.T) {
	t.Parallel()

	server := newCountingServer(t, http.NotFoundHandler())

	require.Empty(t, dialFromChild(t, unsandboxed, server.Host()).Error, "an ordinary child cannot reach the listener")

	report := dialFromChild(t, noNetwork, server.Host())
	assert.NotEmpty(t, report.Error, "a sandboxed child reached %s", server.Host())
}

// TestOfflineCacheServesGitTag resolves a git source pinned to a tag from the
// store an online run filled.
func TestOfflineCacheServesGitTag(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "tagged")
	source := repo.Source(offlineCacheModuleDir, offlineCacheTag)

	report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	requireNoHitsDuring(t, repo.server, func() {
		report, unitDir := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
		requireOfflineCacheSuccess(t, report)
		assert.Equal(t, "tagged", readDownloadedFile(t, unitDir, offlineCacheModuleMarker))
	})
}

// TestOfflineCacheRunAllServesDependentUnits fills the store through `run --all`
// with one unit depending on another, then resolves both offline.
func TestOfflineCacheRunAllServesDependentUnits(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	first := newOfflineCacheRepo(t, "first")
	second := newOfflineCacheRepo(t, "second")

	root := helpers.TmpDirWOSymlinks(t)
	writeFixtureFile(
		t,
		filepath.Join(root, "first", "terragrunt.hcl"),
		terraformSourceConfig(first.Source(offlineCacheModuleDir, offlineCacheTag)),
	)
	writeFixtureFile(
		t,
		filepath.Join(root, "second", "terragrunt.hcl"),
		terraformSourceConfig(second.Source(offlineCacheModuleDir, offlineCacheTag))+
			"\ndependencies {\n  paths = [\"../first\"]\n}\n",
	)

	report := env.run(t, unsandboxed, env.runCommand(root, "--all", offlineCacheExperimentFlag))
	requireOfflineCacheSuccess(t, report)

	for _, unit := range []string{"first", "second"} {
		require.NoError(t, os.RemoveAll(filepath.Join(root, unit, ".terragrunt-cache")))
	}

	requireNoHitsDuring(t, first.server, func() {
		requireNoHitsDuring(t, second.server, func() {
			report := env.run(
				t, noNetwork, env.runCommand(root, "--all", offlineCacheExperimentFlag, offlineCacheOfflineFlag),
			)
			requireOfflineCacheSuccess(t, report)
		})
	})

	assert.Equal(t, "first", readDownloadedFile(t, filepath.Join(root, "first"), offlineCacheModuleMarker))
	assert.Equal(t, "second", readDownloadedFile(t, filepath.Join(root, "second"), offlineCacheModuleMarker))
}

// TestOfflineCacheRunAllKeepsCurrentDownload fills the store and the unit's
// download directory through `run --all`, deletes the store, and checks that
// an offline `run --all` succeeds on the download alone, as a run of the unit
// by itself does, whether the download directory is the default or set by a
// download_dir attribute.
func TestOfflineCacheRunAllKeepsCurrentDownload(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		downloadDir bool
	}{
		{name: "default download directory"},
		{name: "download_dir attribute", downloadDir: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := newOfflineCacheEnv(t)
			repo := newOfflineCacheRepo(t, "tagged")

			root := helpers.TmpDirWOSymlinks(t)
			unitConfig := terraformSourceConfig(repo.Source(offlineCacheModuleDir, offlineCacheTag))

			if tc.downloadDir {
				unitConfig += "\ndownload_dir = \"" + filepath.ToSlash(helpers.TmpDirWOSymlinks(t)) + "\"\n"
			}

			writeFixtureFile(t, filepath.Join(root, "app", "terragrunt.hcl"), unitConfig)

			report := env.run(t, unsandboxed, env.runCommand(root, "--all", offlineCacheExperimentFlag))
			requireOfflineCacheSuccess(t, report)

			require.NoError(t, os.RemoveAll(env.storePath()))

			requireNoHitsDuring(t, repo.server, func() {
				report := env.run(
					t, noNetwork, env.runCommand(root, "--all", offlineCacheExperimentFlag, offlineCacheOfflineFlag),
				)
				requireOfflineCacheSuccess(t, report)
			})

			if tc.downloadDir {
				assert.NoDirExists(t, filepath.Join(root, "app", ".terragrunt-cache"))
			}
		})
	}
}

// TestOfflineCacheServesGitBranchAsRecorded resolves a git branch offline to
// the commit an online run recorded, although the default TTL expired that
// answer the moment it was written and the branch has since moved upstream.
func TestOfflineCacheServesGitBranchAsRecorded(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "recorded")
	source := repo.Source(offlineCacheModuleDir, offlineCacheBranch)

	report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	repo.Commit(t, "upstream")

	requireNoHitsDuring(t, repo.server, func() {
		report, unitDir := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
		requireOfflineCacheSuccess(t, report)
		assert.Equal(t, "recorded", readDownloadedFile(t, unitDir, offlineCacheModuleMarker))
	})
}

// TestOfflineCacheServesGitCommit resolves a git source pinned to a full
// commit hash offline.
func TestOfflineCacheServesGitCommit(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "pinned")
	head := repo.Commit(t, "pinned commit")
	source := repo.Source(offlineCacheModuleDir, head)

	report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	requireNoHitsDuring(t, repo.server, func() {
		report, unitDir := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
		requireOfflineCacheSuccess(t, report)
		assert.Equal(t, "pinned commit", readDownloadedFile(t, unitDir, offlineCacheModuleMarker))
	})
}

// TestOfflineCacheServesHTTPArchive resolves an HTTP archive offline, both one
// an ETag identifies and one a checksum in its URL pins.
func TestOfflineCacheServesHTTPArchive(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		query func(archive *offlineCacheArchive) string
		name  string
	}{
		{
			name:  "etag",
			query: func(*offlineCacheArchive) string { return "" },
		},
		{
			name: "checksum",
			query: func(archive *offlineCacheArchive) string {
				return "checksum=sha256:" + archive.SHA256()
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := newOfflineCacheEnv(t)
			archive := newOfflineCacheArchive(t, "archived", "v1")
			source := archive.Source(tc.query(archive))

			report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
			requireOfflineCacheSuccess(t, report)

			requireNoHitsDuring(t, archive.server, func() {
				report, unitDir := env.runUnit(
					t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag,
				)
				requireOfflineCacheSuccess(t, report)
				assert.Equal(t, "archived", readDownloadedFile(t, unitDir, offlineCacheMarkerFile))
			})
		})
	}
}

// TestOfflineCacheServesOCIModule resolves an OCI module offline, and checks
// that a tag the store never fetched fails naming the source. The registry
// serves TLS through a server the suite cannot count requests on, so the
// sandbox alone keeps the offline runs from reaching it.
func TestOfflineCacheServesOCIModule(t *testing.T) {
	t.Parallel()

	registry := ociregistry.Start(t)
	registry.PushModule(t, "modules", "v1", map[string]string{
		"main.tf":              "# module\n",
		offlineCacheMarkerFile: "oci",
	})
	registry.PushModule(t, "modules", "v2", map[string]string{
		"main.tf":              "# module\n",
		offlineCacheMarkerFile: "unfetched",
	})

	env := newOfflineCacheEnv(t)
	env.trustCertificate(t, registry.CertPEM())

	source := "oci://" + registry.Address() + "/modules?tag=v1"

	report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	report, unitDir := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
	requireOfflineCacheSuccess(t, report)
	assert.Equal(t, "oci", readDownloadedFile(t, unitDir, offlineCacheMarkerFile))

	report, _ = env.runUnit(
		t,
		noNetwork,
		"oci://"+registry.Address()+"/modules?tag=v2",
		offlineCacheExperimentFlag,
		offlineCacheOfflineFlag,
	)
	requireOfflineMiss(t, report, registry.Address()+"/modules?tag=v2", "")
}

// TestOfflineCacheChecksumPinNeedsNoRecordedProbe removes every recorded probe
// after an online run and checks that an archive pinned by a literal checksum
// still resolves offline, keyed by the checksum alone, while one an ETag
// identifies no longer does.
func TestOfflineCacheChecksumPinNeedsNoRecordedProbe(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	pinned := newOfflineCacheArchive(t, "pinned", "v1")
	validated := newOfflineCacheArchive(t, "validated", "v1")
	pinnedSource := pinned.Source("checksum=sha256:" + pinned.SHA256())

	report, _ := env.runUnit(t, unsandboxed, pinnedSource, offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	report, _ = env.runUnit(t, unsandboxed, validated.Source(""), offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	require.NoError(t, os.RemoveAll(filepath.Join(env.storePath(), "probes")))

	requireNoHitsDuring(t, pinned.server, func() {
		report, unitDir := env.runUnit(t, noNetwork, pinnedSource, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
		requireOfflineCacheSuccess(t, report)
		assert.Equal(t, "pinned", readDownloadedFile(t, unitDir, offlineCacheMarkerFile))
	})

	requireNoHitsDuring(t, validated.server, func() {
		report, _ := env.runUnit(
			t, noNetwork, validated.Source(""), offlineCacheExperimentFlag, offlineCacheOfflineFlag,
		)
		requireOfflineMiss(t, report, validated.server.Host(), "")
	})
}

// TestOfflineCacheServesLocalSource checks that a local source is copied as
// usual offline.
func TestOfflineCacheServesLocalSource(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	root := helpers.TmpDirWOSymlinks(t)
	unitDir := filepath.Join(root, "unit")

	writeFixtureFile(t, filepath.Join(root, "module", "main.tf"), "# module\n")
	writeFixtureFile(t, filepath.Join(root, "module", offlineCacheMarkerFile), "local")
	writeFixtureFile(t, filepath.Join(unitDir, "terragrunt.hcl"), terraformSourceConfig("../module"))

	report := env.run(t, noNetwork, env.runCommand(unitDir, offlineCacheExperimentFlag, offlineCacheOfflineFlag))
	requireOfflineCacheSuccess(t, report)
	assert.Equal(t, "local", readDownloadedFile(t, filepath.Join(unitDir, ".terragrunt-cache"), offlineCacheMarkerFile))
}

// TestOfflineCacheNoCASIgnoresOffline checks that --cas-offline has no effect
// once --no-cas turns the CAS off: the standard downloader fetches the source
// from its remote.
func TestOfflineCacheNoCASIgnoresOffline(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "fetched")

	report, unitDir := env.runUnit(
		t,
		unsandboxed,
		repo.Source(offlineCacheModuleDir, offlineCacheTag),
		offlineCacheExperimentFlag,
		offlineCacheOfflineFlag,
		"--no-cas",
	)
	requireOfflineCacheSuccess(t, report)
	assert.Equal(t, "fetched", readDownloadedFile(t, unitDir, offlineCacheModuleMarker))
	assert.Positive(t, repo.server.Hits(), "the standard downloader did not reach the repository")
}

// TestOfflineCacheMissFailsNamingSource checks that a source the store cannot
// answer fails offline with an error naming it, rather than reaching for the
// network or succeeding.
func TestOfflineCacheMissFailsNamingSource(t *testing.T) {
	t.Parallel()

	t.Run("git tag never fetched", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		repo := newOfflineCacheRepo(t, "unfetched")

		requireNoHitsDuring(t, repo.server, func() {
			report, _ := env.runUnit(
				t,
				noNetwork,
				repo.Source(offlineCacheModuleDir, offlineCacheTag),
				offlineCacheExperimentFlag,
				offlineCacheOfflineFlag,
			)
			requireOfflineMiss(t, report, repo.server.Host(), offlineCacheTag)
		})
	})

	t.Run("git ref never fetched from a cached repository", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		repo := newOfflineCacheRepo(t, "cached")

		report, _ := env.runUnit(
			t, unsandboxed, repo.Source(offlineCacheModuleDir, offlineCacheTag), offlineCacheExperimentFlag,
		)
		requireOfflineCacheSuccess(t, report)

		requireNoHitsDuring(t, repo.server, func() {
			report, _ := env.runUnit(
				t,
				noNetwork,
				repo.Source(offlineCacheModuleDir, offlineCacheBranch),
				offlineCacheExperimentFlag,
				offlineCacheOfflineFlag,
			)
			requireOfflineMiss(t, report, repo.server.Host(), offlineCacheBranch)
		})
	})

	t.Run("http archive never fetched", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		archive := newOfflineCacheArchive(t, "unfetched", "v1")

		requireNoHitsDuring(t, archive.server, func() {
			report, _ := env.runUnit(
				t, noNetwork, archive.Source(""), offlineCacheExperimentFlag, offlineCacheOfflineFlag,
			)
			requireOfflineMiss(t, report, archive.server.Host(), "")
		})
	})

	t.Run("http archive pinned by a checksum file", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		archive := newOfflineCacheArchive(t, "unrecordable", "")
		source := archive.Source("checksum=file:" + archive.ChecksumFileURL())

		report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
		requireOfflineCacheSuccess(t, report)

		requireNoHitsDuring(t, archive.server, func() {
			report, _ := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
			require.True(t, report.CASOffline, "the error does not unwrap to cas.ErrCASOffline: %s", report.Error)
			require.Len(t, report.OfflineUnrecordable, 1, "got: %s", report.Error)
			assert.Contains(t, report.OfflineUnrecordable[0], archive.server.Host())
		})
	})

	t.Run("http archive with no validator to record", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		archive := newOfflineCacheArchive(t, "unrecorded", "")

		report, _ := env.runUnit(t, unsandboxed, archive.Source(""), offlineCacheExperimentFlag)
		requireOfflineCacheSuccess(t, report)

		requireNoHitsDuring(t, archive.server, func() {
			report, _ := env.runUnit(
				t, noNetwork, archive.Source(""), offlineCacheExperimentFlag, offlineCacheOfflineFlag,
			)
			requireOfflineMiss(t, report, archive.server.Host(), "")
		})
	})
}

// TestOfflineCacheReportsEveryMissInOnePass gives two units sources the store
// cannot answer and checks that one offline run names both, through `run --all`
// and through `stack generate`.
func TestOfflineCacheReportsEveryMissInOnePass(t *testing.T) {
	t.Parallel()

	t.Run("run all", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		first := newOfflineCacheRepo(t, "first")
		second := newOfflineCacheRepo(t, "second")

		root := helpers.TmpDirWOSymlinks(t)
		writeFixtureFile(
			t,
			filepath.Join(root, "first", "terragrunt.hcl"),
			terraformSourceConfig(first.Source(offlineCacheModuleDir, offlineCacheTag)),
		)
		writeFixtureFile(
			t,
			filepath.Join(root, "second", "terragrunt.hcl"),
			terraformSourceConfig(second.Source(offlineCacheModuleDir, offlineCacheTag)),
		)

		report := env.run(
			t, noNetwork, env.runCommand(root, "--all", offlineCacheExperimentFlag, offlineCacheOfflineFlag),
		)

		requireOfflineMiss(t, report, first.server.Host(), offlineCacheTag)
		requireOfflineMiss(t, report, second.server.Host(), offlineCacheTag)
	})

	t.Run("run all with a shared source", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		repo := newOfflineCacheRepo(t, "shared")

		root := helpers.TmpDirWOSymlinks(t)

		for _, unit := range []string{"first", "second"} {
			writeFixtureFile(
				t,
				filepath.Join(root, unit, "terragrunt.hcl"),
				terraformSourceConfig(repo.Source(offlineCacheModuleDir, offlineCacheTag)),
			)
		}

		report := env.run(
			t, noNetwork, env.runCommand(root, "--all", offlineCacheExperimentFlag, offlineCacheOfflineFlag),
		)

		requireOfflineMiss(t, report, repo.server.Host(), offlineCacheTag)
		assert.Contains(t, report.Error, "units first, second: ", "want one error naming both units")
	})

	t.Run("run all with a dependent", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		first := newOfflineCacheRepo(t, "first")
		second := newOfflineCacheRepo(t, "second")

		root := helpers.TmpDirWOSymlinks(t)
		writeFixtureFile(
			t,
			filepath.Join(root, "first", "terragrunt.hcl"),
			terraformSourceConfig(first.Source(offlineCacheModuleDir, offlineCacheTag)),
		)
		writeFixtureFile(
			t,
			filepath.Join(root, "second", "terragrunt.hcl"),
			terraformSourceConfig(second.Source(offlineCacheModuleDir, offlineCacheTag))+
				"\ndependencies {\n  paths = [\"../first\"]\n}\n",
		)

		report := env.run(
			t, noNetwork, env.runCommand(root, "--all", offlineCacheExperimentFlag, offlineCacheOfflineFlag),
		)

		requireOfflineMiss(t, report, first.server.Host(), offlineCacheTag)
		requireOfflineMiss(t, report, second.server.Host(), offlineCacheTag)
	})

	t.Run("stack generate", func(t *testing.T) {
		t.Parallel()

		env := newOfflineCacheEnv(t)
		first := newOfflineCacheRepo(t, "first")
		second := newOfflineCacheRepo(t, "second")

		stackDir := helpers.TmpDirWOSymlinks(t)
		writeFixtureFile(t, filepath.Join(stackDir, "terragrunt.stack.hcl"), `unit "first" {
  source = "`+first.Source(offlineCacheUnitDir, offlineCacheTag)+`"
  path   = "first"
}

unit "second" {
  source = "`+second.Source(offlineCacheUnitDir, offlineCacheTag)+`"
  path   = "second"
}
`)

		report := env.run(
			t,
			noNetwork,
			"terragrunt stack generate --non-interactive "+offlineCacheExperimentFlag+" "+
				offlineCacheOfflineFlag+" --working-dir "+stackDir,
		)

		requireOfflineMiss(t, report, first.server.Host(), offlineCacheTag)
		requireOfflineMiss(t, report, second.server.Host(), offlineCacheTag)
	})
}

// TestOfflineCacheMissingContentFailsWithRepairError removes the content an
// online run stored and checks that an offline run reports the damage instead
// of fetching the source again.
func TestOfflineCacheMissingContentFailsWithRepairError(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "stored")
	source := repo.Source(offlineCacheModuleDir, offlineCacheTag)

	report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	require.NoError(t, os.RemoveAll(filepath.Join(env.storePath(), "blobs")))

	requireNoHitsDuring(t, repo.server, func() {
		report, _ := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
		require.NotEmpty(t, report.Error, "the command succeeded")
		require.Len(t, report.OfflineRepairs, 1, "want one repair error, got: %s", report.Error)
		assert.Contains(t, report.OfflineRepairs[0], repo.server.Host())
	})
}

// TestOfflineCachePinnedSourceServedWithoutNetwork checks that a run without
// --cas-offline resolves a tag from its recorded answer, which stays fresh for
// a day, so it needs no network either.
func TestOfflineCachePinnedSourceServedWithoutNetwork(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "tagged")
	source := repo.Source(offlineCacheModuleDir, offlineCacheTag)

	report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	requireNoHitsDuring(t, repo.server, func() {
		report, unitDir := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag)
		requireOfflineCacheSuccess(t, report)
		assert.Equal(t, "tagged", readDownloadedFile(t, unitDir, offlineCacheModuleMarker))
	})
}

// TestOfflineCacheProbeTTLServesBranchWithoutNetwork checks that
// --cas-probe-ttl lets a run without --cas-offline resolve a branch from its
// recorded answer, and that without it the same run needs the network.
func TestOfflineCacheProbeTTLServesBranchWithoutNetwork(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "branch")
	source := repo.Source(offlineCacheModuleDir, offlineCacheBranch)

	report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	requireNoHitsDuring(t, repo.server, func() {
		report, unitDir := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, "--cas-probe-ttl 1h")
		requireOfflineCacheSuccess(t, report)
		assert.Equal(t, "branch", readDownloadedFile(t, unitDir, offlineCacheModuleMarker))

		report, _ = env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag)
		assert.NotEmpty(t, report.Error, "a branch resolved without the network at the default TTL")
	})
}

// TestOfflineCacheRefreshAsksTheRemote checks that --cas-refresh passes over
// a recorded answer that is still fresh, and that what it learns is what a
// later offline run serves.
func TestOfflineCacheRefreshAsksTheRemote(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "before")
	source := repo.Source(offlineCacheModuleDir, offlineCacheBranch)

	report, _ := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag)
	requireOfflineCacheSuccess(t, report)

	repo.Commit(t, "after")

	requireNoHitsDuring(t, repo.server, func() {
		report, unitDir := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, "--cas-probe-ttl 1h")
		requireOfflineCacheSuccess(t, report)
		assert.Equal(t, "before", readDownloadedFile(t, unitDir, offlineCacheModuleMarker))

		report, _ = env.runUnit(
			t, noNetwork, source, offlineCacheExperimentFlag, "--cas-probe-ttl 1h", offlineCacheRefreshFlag,
		)
		assert.NotEmpty(t, report.Error, "--cas-refresh resolved a branch without the network")
	})

	report, unitDir := env.runUnit(t, unsandboxed, source, offlineCacheExperimentFlag, offlineCacheRefreshFlag)
	requireOfflineCacheSuccess(t, report)
	assert.Equal(t, "after", readDownloadedFile(t, unitDir, offlineCacheModuleMarker))

	requireNoHitsDuring(t, repo.server, func() {
		report, unitDir := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
		requireOfflineCacheSuccess(t, report)
		assert.Equal(t, "after", readDownloadedFile(t, unitDir, offlineCacheModuleMarker))
	})
}

// TestOfflineCacheRecordsNothingWithoutExperiment fills the store with the
// experiment off and checks that an offline run has no answer to serve.
func TestOfflineCacheRecordsNothingWithoutExperiment(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "unrecorded")
	source := repo.Source(offlineCacheModuleDir, offlineCacheTag)

	report, _ := env.runUnit(t, unsandboxed, source)
	requireOfflineCacheSuccess(t, report)

	requireNoHitsDuring(t, repo.server, func() {
		report, _ := env.runUnit(t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag)
		requireOfflineMiss(t, report, repo.server.Host(), offlineCacheTag)
	})
}

// TestOfflineCacheStackGenerate generates a stack offline from a unit source an
// online run stored, and checks that a unit source it never stored fails.
func TestOfflineCacheStackGenerate(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "stacked")
	unfetched := newOfflineCacheRepo(t, "unfetched")
	source := repo.Source(offlineCacheUnitDir, offlineCacheTag)

	report := env.run(t, unsandboxed, stackGenerateCommand(t, source, offlineCacheExperimentFlag))
	requireOfflineCacheSuccess(t, report)

	requireNoHitsDuring(t, repo.server, func() {
		stackDir := writeOfflineCacheStack(t, source)

		report := env.run(
			t,
			noNetwork,
			"terragrunt stack generate --non-interactive "+offlineCacheExperimentFlag+" "+
				offlineCacheOfflineFlag+" --working-dir "+stackDir,
		)
		requireOfflineCacheSuccess(t, report)
		assert.Equal(t, "stacked", readDownloadedFile(t, stackDir, ".terragrunt-stack/app/"+offlineCacheMarkerFile))
	})

	requireNoHitsDuring(t, unfetched.server, func() {
		report := env.run(
			t,
			noNetwork,
			stackGenerateCommand(
				t,
				unfetched.Source(offlineCacheUnitDir, offlineCacheTag),
				offlineCacheExperimentFlag,
				offlineCacheOfflineFlag,
			),
		)
		requireOfflineMiss(t, report, unfetched.server.Host(), offlineCacheTag)
	})
}

// TestOfflineCacheCatalog lists a catalog offline from a repository an online
// run stored.
func TestOfflineCacheCatalog(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "catalogued")

	report := env.run(t, unsandboxed, catalogCommand(t, repo, offlineCacheExperimentFlag))
	requireOfflineCacheSuccess(t, report)

	requireNoHitsDuring(t, repo.server, func() {
		report := env.run(t, noNetwork, catalogCommand(t, repo, offlineCacheExperimentFlag, offlineCacheOfflineFlag))
		requireOfflineCacheSuccess(t, report)
		assert.Contains(t, parseCatalogJSONL(t, report.Stdout), offlineCacheModuleDir)
	})
}

// TestOfflineCacheFlagValidation checks the flag rules the experiment page
// documents. Both are settled before any source is resolved.
func TestOfflineCacheFlagValidation(t *testing.T) {
	t.Parallel()

	env := newOfflineCacheEnv(t)
	repo := newOfflineCacheRepo(t, "validated")
	source := repo.Source(offlineCacheModuleDir, offlineCacheTag)

	t.Run("offline and refresh together", func(t *testing.T) {
		t.Parallel()

		report, _ := env.runUnit(
			t, noNetwork, source, offlineCacheExperimentFlag, offlineCacheOfflineFlag, offlineCacheRefreshFlag,
		)
		assert.True(t, report.OfflineRefreshConflict, "want the flag conflict, got: %s", report.Error)
	})

	t.Cleanup(func() {
		assert.Zero(t, repo.server.Hits(), "flag validation reached the repository")
	})

	for _, flag := range []string{offlineCacheOfflineFlag, offlineCacheRefreshFlag, "--cas-probe-ttl 1h"} {
		name := strings.TrimPrefix(strings.Fields(flag)[0], "--")

		t.Run(name+" without the experiment", func(t *testing.T) {
			t.Parallel()

			report, _ := env.runUnit(t, noNetwork, source, flag)
			assert.Equal(t, []string{name}, report.ExperimentRequired, "got: %s", report.Error)
		})
	}
}

// stackGenerateCommand writes a stack with one unit sourcing source and
// returns the command line that generates it.
func stackGenerateCommand(t *testing.T, source string, flags ...string) string {
	t.Helper()

	stackDir := writeOfflineCacheStack(t, source)

	return "terragrunt stack generate --non-interactive " + strings.Join(flags, " ") + " --working-dir " + stackDir
}

// writeOfflineCacheStack writes a stack with one unit, app, sourcing source,
// and returns its directory.
func writeOfflineCacheStack(t *testing.T, source string) string {
	t.Helper()

	stackDir := helpers.TmpDirWOSymlinks(t)
	writeFixtureFile(t, filepath.Join(stackDir, "terragrunt.stack.hcl"), `unit "app" {
  source = "`+source+`"
  path   = "app"
}
`)

	return stackDir
}

// catalogCommand writes a catalog configuration listing repo at
// [offlineCacheTag] and returns the command line that lists it.
func catalogCommand(t *testing.T, repo *offlineCacheRepo, flags ...string) string {
	t.Helper()

	workDir := helpers.TmpDirWOSymlinks(t)
	writeFixtureFile(t, filepath.Join(workDir, "terragrunt.hcl"), `catalog {
  urls = ["git::`+repo.repoURL+`?ref=`+offlineCacheTag+`"]
}
`)

	return "terragrunt catalog --format jsonl " + strings.Join(flags, " ") + " --working-dir " + workDir
}
