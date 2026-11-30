package config_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
