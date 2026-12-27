package cas_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

// BenchmarkProcessStackComponent processes one small unit of a catalog that also
// holds files the unit does not read, as stack generation does once per unit.
// The store already holds every blob of the Git catalog.
func BenchmarkProcessStackComponent(b *testing.B) {
	for _, unrelated := range []int{10, 1000} {
		files := map[string][]byte{
			"units/app/terragrunt.hcl": []byte("terraform {\n  source = \".\"\n}\n"),
			"units/app/main.tf":        []byte("# app\n"),
		}

		for i := range unrelated {
			files[fmt.Sprintf("modules/m%d/f%d.tf", i/4, i)] = fmt.Appendf(nil, "# %d\n", i)
		}

		b.Run(fmt.Sprintf("git/unrelated_files=%d", unrelated), func(b *testing.B) {
			srv, err := git.NewServer()
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, srv.Close()) })

			require.NoError(b, srv.CommitFiles(b.Context(), files, "add catalog"))

			url, err := srv.Start(b.Context())
			require.NoError(b, err)

			benchmarkProcessStackComponent(b, url+"//units/app?ref=main")
		})

		b.Run(fmt.Sprintf("local/unrelated_files=%d", unrelated), func(b *testing.B) {
			root := b.TempDir()

			for name, content := range files {
				path := filepath.Join(root, filepath.FromSlash(name))
				require.NoError(b, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(b, os.WriteFile(path, content, 0o644))
			}

			benchmarkProcessStackComponent(b, root+"//units/app")
		})
	}
}

func benchmarkProcessStackComponent(b *testing.B, source string) {
	b.Helper()

	l := logger.CreateLogger()
	v := venvtest.NewOSWithEmptyEnv()

	c, err := cas.New(venvtest.NewWithOSFS(), cas.WithStorePath(filepath.Join(b.TempDir(), "store")))
	require.NoError(b, err)

	process := func() {
		result, err := c.ProcessStackComponent(b.Context(), l, v, source, "unit")
		require.NoError(b, err)
		result.Cleanup()
	}

	process()

	for b.Loop() {
		process()
	}
}
