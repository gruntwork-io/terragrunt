package shared_test

import (
	"flag"
	"io"
	"testing"
	"time"

	"github.com/gruntwork-io/terragrunt/internal/cli/flags"
	"github.com/gruntwork-io/terragrunt/internal/cli/flags/shared"
	"github.com/gruntwork-io/terragrunt/internal/clihelper"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCASProbeTTLFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    clihelper.Args
		wantTTL time.Duration
		wantErr bool
	}{
		{name: "unset", args: clihelper.Args{}, wantTTL: 0},
		{name: "minutes", args: clihelper.Args{"--cas-probe-ttl", "10m"}, wantTTL: 10 * time.Minute},
		{name: "zero", args: clihelper.Args{"--cas-probe-ttl", "0"}, wantTTL: 0},
		{name: "negative", args: clihelper.Args{"--cas-probe-ttl", "-1h"}, wantErr: true},
		{name: "not a duration", args: clihelper.Args{"--cas-probe-ttl", "soon"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var opts options.TerragruntOptions

			fs := new(flag.FlagSet)
			fs.SetOutput(io.Discard)

			for _, f := range shared.NewCASFlags(&opts, flags.Prefix{}) {
				require.NoError(t, f.Apply(fs, map[string]string{}))
			}

			err := fs.Parse(tt.args)
			if tt.wantErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.wantTTL, opts.CASProbeTTL)
		})
	}
}

// TestCASProbeFlagsApply pins that each flag controlling the persisted probe
// cache, set by argument or environment variable, reaches the options.
func TestCASProbeFlagsApply(t *testing.T) {
	t.Parallel()

	tests := []struct {
		env   map[string]string
		check func(t *testing.T, opts *options.TerragruntOptions)
		name  string
		args  clihelper.Args
	}{
		{
			name: "offline",
			args: clihelper.Args{"--cas-offline"},
			env:  map[string]string{},
			check: func(t *testing.T, opts *options.TerragruntOptions) {
				t.Helper()
				assert.True(t, opts.CASOffline)
			},
		},
		{
			name: "refresh",
			args: clihelper.Args{"--cas-refresh"},
			env:  map[string]string{},
			check: func(t *testing.T, opts *options.TerragruntOptions) {
				t.Helper()
				assert.True(t, opts.CASRefresh)
			},
		},
		{
			name: "probe ttl",
			args: clihelper.Args{"--cas-probe-ttl", "10m"},
			env:  map[string]string{},
			check: func(t *testing.T, opts *options.TerragruntOptions) {
				t.Helper()
				assert.Equal(t, 10*time.Minute, opts.CASProbeTTL)
			},
		},
		{
			name: "offline env var",
			env:  map[string]string{"TG_CAS_OFFLINE": "true"},
			check: func(t *testing.T, opts *options.TerragruntOptions) {
				t.Helper()
				assert.True(t, opts.CASOffline)
			},
		},
		{
			name: "refresh env var",
			env:  map[string]string{"TG_CAS_REFRESH": "true"},
			check: func(t *testing.T, opts *options.TerragruntOptions) {
				t.Helper()
				assert.True(t, opts.CASRefresh)
			},
		},
		{
			name: "probe ttl env var",
			env:  map[string]string{"TG_CAS_PROBE_TTL": "10m"},
			check: func(t *testing.T, opts *options.TerragruntOptions) {
				t.Helper()
				assert.Equal(t, 10*time.Minute, opts.CASProbeTTL)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := options.NewTerragruntOptions()
			casFlags := shared.NewCASFlags(opts, flags.Prefix{})

			require.NoError(t, casFlags.Parse(tt.args, tt.env))
			require.NoError(t, casFlags.RunActions(t.Context(), &clihelper.Context{}))
			tt.check(t, opts)
		})
	}
}

// TestCASOfflineAndRefreshFlagsConflict pins that --cas-offline and --cas-refresh reject each other whichever action runs first.
func TestCASOfflineAndRefreshFlagsConflict(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		order []string
	}{
		{name: "offline action sees refresh", order: []string{shared.CASOfflineFlagName, shared.CASRefreshFlagName}},
		{name: "refresh action sees offline", order: []string{shared.CASRefreshFlagName, shared.CASOfflineFlagName}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := options.NewTerragruntOptions()
			casFlags := shared.NewCASFlags(opts, flags.Prefix{})

			ordered := make(clihelper.Flags, 0, len(tc.order))
			for _, name := range tc.order {
				f := casFlags.Get(name)
				require.NotNil(t, f, "flag %s should be registered", name)

				ordered = append(ordered, f)
			}

			require.NoError(t, ordered.Parse(clihelper.Args{"--cas-offline", "--cas-refresh"}, map[string]string{}))

			err := ordered.RunActions(t.Context(), &clihelper.Context{})

			var conflictErr *shared.CASOfflineRefreshFlagsError
			require.ErrorAs(t, err, &conflictErr)
			assert.Contains(t, conflictErr.Error(), "--"+shared.CASOfflineFlagName, "error should name the --cas-offline flag")
			assert.Contains(t, conflictErr.Error(), "--"+shared.CASRefreshFlagName, "error should name the --cas-refresh flag")
		})
	}
}

// TestCASOfflineAndRefreshFlagsSetFalseDoNotConflict pins that turning both flags off is not a conflict.
func TestCASOfflineAndRefreshFlagsSetFalseDoNotConflict(t *testing.T) {
	t.Parallel()

	opts := options.NewTerragruntOptions()
	casFlags := shared.NewCASFlags(opts, flags.Prefix{})

	require.NoError(t, casFlags.Parse(clihelper.Args{"--cas-offline=false", "--cas-refresh=false"}, map[string]string{}))
	require.NoError(t, casFlags.RunActions(t.Context(), &clihelper.Context{}))
	assert.False(t, opts.CASOffline)
	assert.False(t, opts.CASRefresh)
}
