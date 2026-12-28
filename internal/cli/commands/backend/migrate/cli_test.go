package migrate_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"path/filepath"
	"sync"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/cli/commands/backend/migrate"
	"github.com/gruntwork-io/terragrunt/internal/cli/flags/shared"
	"github.com/gruntwork-io/terragrunt/internal/clihelper"
	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/internal/vhttp"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// localBackendHCL configures a backend that reports no versioning and migrates without a cloud account.
const localBackendHCL = `
remote_state {
  backend = "local"
  config = {
    path = "terraform.tfstate"
  }
}
`

// envBackendHCL reads its state path from an environment variable the tests never set.
const envBackendHCL = `
remote_state {
  backend = "local"
  config = {
    path = get_env("TG_TEST_MIGRATE_STATE_PATH")
  }
}
`

// httpBackendHCL configures a backend Terragrunt migrates to with the OpenTofu/Terraform CLI.
const httpBackendHCL = `
remote_state {
  backend = "http"
  config = {
    address = "https://state.example.test/unit"
  }
}
`

const gcsBackendHCL = `
remote_state {
  backend = "gcs"
  config = {
    bucket = "example-state-bucket"
    prefix = "unit"
  }
}
`

var memRoot = venvtest.Root("/migrate")

// TestNewCommandExposesTheMigrateFlags pins the flags users pass to `backend migrate`.
func TestNewCommandExposesTheMigrateFlags(t *testing.T) {
	t.Parallel()

	v := venv.MemVenv()
	cmd := migrate.NewCommand(logger.CreateLogger(), newOpts(t, v), v, new(config.Store))

	assert.Equal(t, migrate.CommandName, cmd.Name)

	for _, name := range []string{
		migrate.ForceBackendMigrateFlagName,
		shared.ConfigFlagName,
		shared.DownloadDirFlagName,
		shared.TFPathFlagName,
	} {
		assert.NotNil(t, cmd.Flags.Get(name), name)
	}
}

func TestNewCommandRunsTheConfiguredTFBinary(t *testing.T) {
	t.Parallel()

	const tfPath = "tofu-custom"

	testCases := []struct {
		env                    map[string]string
		name                   string
		unitHCL                string
		args                   []string
		noAutoProviderCacheDir bool
	}{
		{name: "tf-path flag", env: map[string]string{}, args: []string{"--force", "--tf-path", tfPath, "src", "dst"}},
		{name: "TG_TF_PATH", env: map[string]string{"TG_TF_PATH": tfPath}, args: []string{"--force", "src", "dst"}},
		{
			name:                   "unit terraform_binary",
			env:                    map[string]string{},
			unitHCL:                `terraform_binary = "` + tfPath + `"`,
			args:                   []string{"--force", "src", "dst"},
			noAutoProviderCacheDir: true,
		},
		{
			name:    "tf-path flag over unit terraform_binary",
			env:     map[string]string{},
			unitHCL: `terraform_binary = "tofu-unit"`,
			args:    []string{"--force", "--tf-path", tfPath, "src", "dst"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu    sync.Mutex
				calls []vexec.Invocation
			)

			v := venv.MemVenv().
				WithHandler(func(_ context.Context, inv vexec.Invocation) vexec.Result {
					mu.Lock()
					defer mu.Unlock()

					calls = append(calls, inv)

					return vexec.Result{Stdout: []byte("OpenTofu v1.9.0\n")}
				}).
				WithFS(venvtest.NewFS(t, memRoot, map[string]string{
					"src/terragrunt.hcl": tc.unitHCL + localBackendHCL,
					"dst/terragrunt.hcl": tc.unitHCL + httpBackendHCL,
				}))

			opts := newOpts(t, v)
			opts.NoAutoProviderCacheDir = tc.noAutoProviderCacheDir

			cmd := migrate.NewCommand(logger.CreateLogger(), opts, v, new(config.Store))

			require.NoError(t, runCommand(t, tc.env, cmd, tc.args...))

			mu.Lock()
			defer mu.Unlock()

			var (
				versionProbes int
				stateCommands []string
			)

			for _, call := range calls {
				assert.Equal(t, tfPath, call.Name)

				if len(call.Args) == 1 && call.Args[0] == "-version" {
					versionProbes++
				}

				if len(call.Args) > 1 && call.Args[0] == "state" {
					stateCommands = append(stateCommands, call.Args[1])
				}
			}

			assert.Positive(t, versionProbes)
			assert.Equal(t, []string{"pull", "push"}, stateCommands)
		})
	}
}

func TestNewCommandRefusesAMissingSourceBucket(t *testing.T) {
	t.Parallel()

	v := newVenv().
		WithEnv(map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": "fake-access-token"}).
		WithHTTP(vhttp.NewMemClient(func(context.Context, *http.Request) (*http.Response, error) {
			return vhttp.Respond(
				http.StatusNotFound,
				[]byte(`{"error":{"code":404,"message":"Not Found"}}`),
				http.Header{"Content-Type": []string{"application/json"}},
			), nil
		})).
		WithFS(venvtest.NewFS(t, memRoot, map[string]string{
			"src/terragrunt.hcl": gcsBackendHCL,
			"dst/terragrunt.hcl": gcsBackendHCL,
		}))

	cmd := migrate.NewCommand(logger.CreateLogger(), newOpts(t, v), v, new(config.Store))

	var missing *backend.BucketDoesNotExistError

	require.ErrorAs(t, runCommand(t, map[string]string{}, cmd, "src", "dst"), &missing)
}

// TestNewCommandMigratesBetweenUnits pins when a migration between two units is refused and when it proceeds.
func TestNewCommandMigratesBetweenUnits(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		files     map[string]string
		args      []string
		wantErr   bool
		wantDiags bool
	}{
		{
			name:  "force migrates an unversioned backend",
			files: map[string]string{"src/terragrunt.hcl": localBackendHCL, "dst/terragrunt.hcl": localBackendHCL},
			args:  []string{"--force", "src", "dst"},
		},
		{
			name:    "unversioned source is refused without force",
			files:   map[string]string{"src/terragrunt.hcl": localBackendHCL, "dst/terragrunt.hcl": localBackendHCL},
			args:    []string{"src", "dst"},
			wantErr: true,
		},
		{
			name:    "source without remote state is refused",
			files:   map[string]string{"src/terragrunt.hcl": "", "dst/terragrunt.hcl": localBackendHCL},
			args:    []string{"--force", "src", "dst"},
			wantErr: true,
		},
		{
			name:    "destination without remote state is refused",
			files:   map[string]string{"src/terragrunt.hcl": localBackendHCL, "dst/terragrunt.hcl": ""},
			args:    []string{"--force", "src", "dst"},
			wantErr: true,
		},
		{
			name:      "source remote state that fails to parse is refused",
			files:     map[string]string{"src/terragrunt.hcl": envBackendHCL, "dst/terragrunt.hcl": localBackendHCL},
			args:      []string{"--force", "src", "dst"},
			wantErr:   true,
			wantDiags: true,
		},
		{
			name:      "destination remote state that fails to parse is refused",
			files:     map[string]string{"src/terragrunt.hcl": localBackendHCL, "dst/terragrunt.hcl": envBackendHCL},
			args:      []string{"--force", "src", "dst"},
			wantErr:   true,
			wantDiags: true,
		},
		{
			name:    "unknown source unit is refused",
			files:   map[string]string{"dst/terragrunt.hcl": localBackendHCL},
			args:    []string{"--force", "src", "dst"},
			wantErr: true,
		},
		{
			name:    "unknown destination unit is refused",
			files:   map[string]string{"src/terragrunt.hcl": localBackendHCL},
			args:    []string{"--force", "src", "dst"},
			wantErr: true,
		},
		{
			name:    "missing destination argument is refused",
			files:   map[string]string{"src/terragrunt.hcl": localBackendHCL},
			args:    []string{"src"},
			wantErr: true,
		},
		{
			name:    "missing source argument is refused",
			files:   map[string]string{"src/terragrunt.hcl": localBackendHCL},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := newVenv().WithFS(venvtest.NewFS(t, memRoot, tc.files))

			cmd := migrate.NewCommand(logger.CreateLogger(), newOpts(t, v), v, new(config.Store))

			err := runCommand(t, map[string]string{}, cmd, tc.args...)
			if tc.wantErr {
				require.Error(t, err)

				var diags hcl.Diagnostics

				assert.Equal(t, tc.wantDiags, errors.As(err, &diags), "only the unset variable fails to parse")

				return
			}

			require.NoError(t, err)
		})
	}
}

// TestRunFailsOnAMissingWorkingDir pins that the discovery failure behind the stack reaches the caller.
func TestRunFailsOnAMissingWorkingDir(t *testing.T) {
	t.Parallel()

	v := newVenv()
	opts := newOpts(t, v)
	opts.WorkingDir = filepath.Join(memRoot, "missing")

	err := migrate.Run(config.WithCaches(t.Context()), logger.CreateLogger(), v, new(config.Store), "src", "dst", opts)

	require.ErrorIs(t, err, fs.ErrNotExist)
}

// newVenv returns an in-memory venv whose binary reports an OpenTofu version, so the stack builds.
func newVenv() *venv.Venv {
	return venv.MemVenv().WithHandler(func(_ context.Context, _ vexec.Invocation) vexec.Result {
		return vexec.Result{Stdout: []byte("OpenTofu v1.9.0\n")}
	})
}

// newOpts returns options whose working directory is the in-memory fixture root.
func newOpts(t *testing.T, v *venv.Venv) *options.TerragruntOptions {
	t.Helper()

	opts, err := options.NewTerragruntOptionsWithConfigPath(filepath.Join(memRoot, "terragrunt.hcl"))
	require.NoError(t, err)

	opts.NonInteractive = true

	return opts
}

// runCommand runs cmd with args and env the way the app does and returns its error.
func runCommand(t *testing.T, env map[string]string, cmd *clihelper.Command, args ...string) error {
	t.Helper()

	app := clihelper.NewApp(env)
	app.Writer = new(bytes.Buffer)
	app.ExitErrHandler = func(_ *clihelper.Context, err error) error { return err }

	return cmd.Run(config.WithCaches(t.Context()), clihelper.NewAppContext(app, args), args)
}
