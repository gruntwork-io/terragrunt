package config_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vsops"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeDependencyUnits writes one unit per name that decrypts a secret in its
// locals, and an app unit that depends on all of them in order. It returns the
// path of the app's config.
func writeDependencyUnits(t *testing.T, names ...string) string {
	t.Helper()

	dir := t.TempDir()

	var app strings.Builder

	for _, name := range names {
		unitDir := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(unitDir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(unitDir, config.DefaultTerragruntConfigPath),
			[]byte(`locals { secret = sops_decrypt_file("${get_terragrunt_dir()}/secret.yaml") }`),
			0o644,
		))

		fmt.Fprintf(&app, "dependency %q {\n  config_path = \"../%s\"\n}\n", name, name)
	}

	appDir := filepath.Join(dir, "app")
	require.NoError(t, os.MkdirAll(appDir, 0o755))

	appPath := filepath.Join(appDir, config.DefaultTerragruntConfigPath)
	require.NoError(t, os.WriteFile(appPath, []byte(app.String()), 0o644))

	return appPath
}

// resolveWithDecrypter resolves the config at path with h handling decrypts.
func resolveWithDecrypter(t *testing.T, path string, h vsops.Handler) error {
	t.Helper()

	v := venvtest.NewWithOSFS()
	v.Sops = vsops.NewMemDecrypter(h)

	return resolveDependencies(t, path, v)
}

// resolveDependencies resolves the config at path with v.
func resolveDependencies(t *testing.T, path string, v *venv.Venv) error {
	t.Helper()

	ctx, pctx := newTestParsingContext(t, path)
	ctx = config.WithCaches(ctx)
	pctx.OriginalTerragruntConfigPath = path
	pctx.SkipOutput = true

	_, err := new(config.Store).ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, path)

	return err
}

// TestDependencyConfigsAreReadConcurrentlyWithRacing pins that resolving a unit
// does not read its dependencies' configs one after another. Every decrypt
// waits for all of them to have started. See
// https://github.com/gruntwork-io/terragrunt/issues/7445.
func TestDependencyConfigsAreReadConcurrentlyWithRacing(t *testing.T) {
	t.Parallel()

	names := []string{"dep-1", "dep-2", "dep-3", "dep-4"}
	appPath := writeDependencyUnits(t, names...)

	var started atomic.Int64

	allStarted := make(chan struct{})

	err := resolveWithDecrypter(t, appPath, func(_ map[string]string, _, _ string) ([]byte, error) {
		if started.Add(1) == int64(len(names)) {
			close(allStarted)
		}

		select {
		case <-allStarted:
			return []byte("secret: value"), nil
		case <-time.After(10 * time.Second):
			return nil, errors.New("dependency configs were not read concurrently")
		}
	})
	require.NoError(t, err)

	assert.Equal(t, int64(len(names)), started.Load(), "each secret has to be decrypted once")
}

// TestDependencyConfigErrorsFollowDeclarationOrder pins that the reported error
// is the one of the first failing dependency block, whichever read ends first,
// and that a failing config is not read again to report it.
func TestDependencyConfigErrorsFollowDeclarationOrder(t *testing.T) {
	t.Parallel()

	appPath := writeDependencyUnits(t, "first", "second")

	var firstReads atomic.Int64

	secondFailed := make(chan struct{})

	err := resolveWithDecrypter(t, appPath, func(_ map[string]string, path, _ string) ([]byte, error) {
		if filepath.Base(filepath.Dir(path)) == "second" {
			defer close(secondFailed)

			return nil, errors.New("second failed")
		}

		firstReads.Add(1)

		select {
		case <-secondFailed:
		case <-time.After(10 * time.Second):
		}

		return nil, errors.New("first failed")
	})

	var blockErr config.DependencyBlockError

	require.ErrorAs(t, err, &blockErr)
	assert.Equal(t, "first", blockErr.Name)
	assert.Equal(t, int64(1), firstReads.Load())
}

// TestDependencyConfigReadsStopAfterFailure pins that a failed read keeps later
// dependencies from being read at all, since the cycle check ends at the
// failure and reading them only delays its report.
func TestDependencyConfigReadsStopAfterFailure(t *testing.T) {
	t.Parallel()

	const (
		// numDependencies has to exceed how many reads run at once.
		numDependencies = 24
		maxReads        = 8
	)

	names := make([]string, 0, numDependencies)
	for i := range numDependencies {
		names = append(names, fmt.Sprintf("dep-%02d", i))
	}

	appPath := writeDependencyUnits(t, names...)

	var reads atomic.Int64

	firstFailing := make(chan struct{})

	err := resolveWithDecrypter(t, appPath, func(_ map[string]string, path, _ string) ([]byte, error) {
		reads.Add(1)

		if filepath.Base(filepath.Dir(path)) == names[0] {
			close(firstFailing)

			return nil, errors.New("first failed")
		}

		// The other reads hold their slots well past the failure, so a further
		// read can only start on the slot the failed one gives up.
		<-firstFailing
		time.Sleep(500 * time.Millisecond)

		return []byte("secret: value"), nil
	})

	var blockErr config.DependencyBlockError

	require.ErrorAs(t, err, &blockErr)
	assert.Equal(t, names[0], blockErr.Name)
	assert.LessOrEqual(t, reads.Load(), int64(maxReads), "no read may start after one failed")
}

// TestDependencyConfigReadsAreCanceledAfterFailure pins that a failed read
// cancels the reads of later dependencies, and that a canceled dependency the
// cycle check reaches through an earlier one is read again, instead of being
// reported as canceled.
func TestDependencyConfigReadsAreCanceledAfterFailure(t *testing.T) {
	t.Parallel()

	appPath := writeDependencyUnits(t, "parent", "failing", "slow")
	dir := filepath.Dir(filepath.Dir(appPath))

	// parent reaches slow before the cycle check gets to failing.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "parent", config.DefaultTerragruntConfigPath),
		[]byte("dependency \"slow\" {\n  config_path = \"../slow\"\n}\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "slow", config.DefaultTerragruntConfigPath),
		[]byte(`locals { out = run_cmd("--terragrunt-quiet", "slow-command") }`),
		0o644,
	))

	var (
		runs     atomic.Int64
		canceled atomic.Bool
	)

	slowStarted := make(chan struct{})

	v := venvtest.NewWithOSFS()
	v.Exec = vexec.NewMemExec(func(ctx context.Context, _ vexec.Invocation) vexec.Result {
		// Only the first run is slow, so that the second can complete.
		if runs.Add(1) > 1 {
			return vexec.Result{Stdout: []byte("ok")}
		}

		close(slowStarted)

		select {
		case <-ctx.Done():
			canceled.Store(true)

			return vexec.Result{Err: ctx.Err()}
		case <-time.After(10 * time.Second):
			return vexec.Result{Stdout: []byte("ok")}
		}
	})
	v.Sops = vsops.NewMemDecrypter(func(_ map[string]string, _, _ string) ([]byte, error) {
		<-slowStarted

		return nil, errors.New("failing failed")
	})

	err := resolveDependencies(t, appPath, v)

	var blockErr config.DependencyBlockError

	require.ErrorAs(t, err, &blockErr)
	assert.Equal(t, "failing", blockErr.Name)
	require.NotErrorIs(t, err, context.Canceled)
	assert.True(t, canceled.Load(), "the failure has to cancel the read in progress")
	assert.Equal(t, int64(2), runs.Load(), "the canceled read has to be repeated")
}
