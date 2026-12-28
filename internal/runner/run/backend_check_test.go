package run_test

import (
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/remotestate"
	"github.com/gruntwork-io/terragrunt/internal/runner/run"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateConfigRequiresBackendBlockWithoutGenerate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		files       map[string]string
		name        string
		backendType string
		wantDefined bool
	}{
		{
			name:        "hcl backend in .tf",
			files:       map[string]string{"main.tf": "terraform {\n  backend \"s3\" {}\n}\n"},
			backendType: "s3",
			wantDefined: true,
		},
		{
			name:        "hcl backend in .tofu",
			files:       map[string]string{"main.tofu": "terraform {\n  backend \"s3\" {}\n}\n"},
			backendType: "s3",
			wantDefined: true,
		},
		{
			name:        "tab between backend and type",
			files:       map[string]string{"main.tf": "terraform {\n  backend\t\"gcs\" {}\n}\n"},
			backendType: "gcs",
			wantDefined: true,
		},
		{
			name: "backend in .tf beside resources in .tofu",
			files: map[string]string{
				"backend.tf":     "terraform {\n  backend \"s3\" {}\n}\n",
				"resources.tofu": "resource \"null_resource\" \"a\" {}\n",
			},
			backendType: "s3",
			wantDefined: true,
		},
		{
			name:        "json backend in .tf.json",
			files:       map[string]string{"main.tf.json": `{"terraform":{"backend":{"s3":{}}}}`},
			backendType: "s3",
			wantDefined: true,
		},
		{
			name:        "json backend with whitespace and newline",
			files:       map[string]string{"main.tf.json": "{\"terraform\": {\"backend\": {\n  \"s3\": {}\n}}}"},
			backendType: "s3",
			wantDefined: true,
		},
		{
			name:        "no backend",
			files:       map[string]string{"main.tofu": "resource \"null_resource\" \"a\" {}\n"},
			backendType: "s3",
		},
		{
			name:        "other backend type in hcl",
			files:       map[string]string{"main.tofu": "terraform {\n  backend \"s3\" {}\n}\n"},
			backendType: "gcs",
		},
		{
			name:        "other backend type in json",
			files:       map[string]string{"main.tf.json": `{"terraform":{"backend":{"s3":{}}}}`},
			backendType: "gcs",
		},
		{
			name:        "backend text in a file that is not OpenTofu code",
			files:       map[string]string{"README.md": "terraform {\n  backend \"s3\" {}\n}\n"},
			backendType: "s3",
		},
		{
			name:        "json backend in a plain .json file",
			files:       map[string]string{"backend.json": `{"terraform":{"backend":{"s3":{}}}}`},
			backendType: "s3",
		},
		{
			name:        "empty directory",
			files:       map[string]string{},
			backendType: "s3",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			unitDir := filepath.Join(string(filepath.Separator), "unit")
			cacheDir := filepath.Join(unitDir, ".terragrunt-cache", "src")
			configPath := filepath.Join(unitDir, "terragrunt.hcl")

			v := venv.MemVenv()
			require.NoError(t, v.FS.MkdirAll(cacheDir, 0o755))

			for name, contents := range tc.files {
				require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(cacheDir, name), []byte(contents), 0o644))
			}

			opts := &run.Options{
				TerragruntConfigPath: configPath,
				CacheDir:             cacheDir,
				DownloadDir:          filepath.Join(unitDir, ".terragrunt-cache"),
				NoCAS:                true,
			}
			cfg := &runcfg.RunConfig{
				RemoteState: *remotestate.New(&remotestate.Config{BackendName: tc.backendType}),
			}

			err := run.GenerateConfig(t.Context(), logger.CreateLogger(), v, opts, cfg)

			if tc.wantDefined {
				require.NoError(t, err)

				return
			}

			var notDefined run.BackendNotDefined

			require.ErrorAs(t, err, &notDefined)
			assert.Equal(t, run.BackendNotDefined{
				ConfigPath:  configPath,
				WorkingDir:  cacheDir,
				BackendType: tc.backendType,
			}, notDefined)
		})
	}
}
