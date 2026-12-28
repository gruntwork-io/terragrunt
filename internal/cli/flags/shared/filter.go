package shared

import (
	"context"
	"errors"

	"github.com/gruntwork-io/terragrunt/internal/cli/flags"
	"github.com/gruntwork-io/terragrunt/internal/clihelper"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/filter"
	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
)

const (
	// FilterFlagName is the flag name for `--filter`, a query that selects the components to run on.
	FilterFlagName = "filter"
	// FilterAffectedFlagName is the flag name for `--filter-affected`, which selects components changed
	// between the default branch and HEAD.
	FilterAffectedFlagName = "filter-affected"
	// FilterAllowDestroyFlagName is the flag name for `--filter-allow-destroy`, which permits destroy runs
	// under Git-based filters.
	FilterAllowDestroyFlagName = "filter-allow-destroy"
	// DiscoveryBoundaryFlagName is the flag name for `--discovery-boundary`, the directory that bounds
	// `--filter` discovery in place of the Git root.
	DiscoveryBoundaryFlagName = "discovery-boundary"
	// NoGitIgnoredFlagName is the flag name for `--no-git-ignored`, which leaves Git-ignored paths out of discovery.
	NoGitIgnoredFlagName = "no-git-ignored"
	// FilterFileFlagName is the flag name for `--filters-file`, a file of filter queries, one per line.
	FilterFileFlagName = "filters-file"
	// NoFilterFileFlagName is the flag name for `--no-filters-file`, which skips reading the filters file.
	NoFilterFileFlagName = "no-filters-file"
)

// ErrNoGitIgnoredRequiresExperiment is returned when --no-git-ignored is set
// without the git-ignored-discovery experiment enabled.
var ErrNoGitIgnoredRequiresExperiment = errors.New(
	"the '" + NoGitIgnoredFlagName + "' flag requires the '" + experiment.GitIgnoredDiscovery + "' experiment to be enabled" +
		" (set --experiment " + experiment.GitIgnoredDiscovery + " or TG_EXPERIMENT=" + experiment.GitIgnoredDiscovery + ")",
)

// NewFilterFlags creates flags for specifying filter queries.
func NewFilterFlags(l log.Logger, opts *options.TerragruntOptions, v *venv.Venv) clihelper.Flags {
	tgPrefix := flags.Prefix{flags.TgPrefix}

	return clihelper.Flags{
		flags.NewFlag(
			&clihelper.SliceFlag[string]{
				Name:    FilterFlagName,
				EnvVars: tgPrefix.EnvVars(FilterFlagName),
				Usage:   "Filter components using filter syntax. Can be specified multiple times for union (OR) semantics.",
				Action: func(_ context.Context, _ *clihelper.Context, val []string) error {
					if len(val) == 0 {
						return nil
					}

					parsed, err := filter.ParseFilterQueries(l, val)
					if err != nil {
						return err
					}

					opts.Filters = append(opts.Filters, parsed...)
					opts.RunAll = true

					return nil
				},
			},
		),
		flags.NewFlag(
			&clihelper.BoolFlag{
				Name:    FilterAffectedFlagName,
				EnvVars: tgPrefix.EnvVars(FilterAffectedFlagName),
				Usage:   "Filter components affected by changes between main and HEAD. Equivalent to --filter=[main...HEAD].",
				Action: func(ctx context.Context, _ *clihelper.Context, val bool) error {
					if !val {
						return nil
					}

					// Get working directory
					workDir := opts.WorkingDir
					if workDir == "" {
						workDir = opts.RootWorkingDir
					}

					if workDir == "" {
						// Fallback to current directory if neither is set
						workDir = "."
					}

					// Check for uncommitted changes
					gitRunner, err := git.NewGitRunner(v)
					if err != nil {
						return clihelper.NewExitError(err, clihelper.ExitCodeGeneralError)
					}

					gitRunner = gitRunner.WithWorkDir(workDir)

					if gitRunner.HasUncommittedChanges(ctx) {
						l.Warnf(
							"Warning: You have uncommitted changes. The --filter-affected flag may not include all your local modifications.",
						)
					}

					defaultBranch := gitRunner.GetDefaultBranch(ctx, l)

					gitExpr := filter.NewGitExpression(defaultBranch, "HEAD")
					opts.Filters = append(opts.Filters, filter.NewFilter(gitExpr, gitExpr.String()))

					return nil
				},
			},
		),
		flags.NewFlag(
			&clihelper.BoolFlag{
				Name:        FilterAllowDestroyFlagName,
				EnvVars:     tgPrefix.EnvVars(FilterAllowDestroyFlagName),
				Destination: &opts.FilterAllowDestroy,
				Usage:       "Allow destroy runs when using Git-based filters.",
			},
		),
		flags.NewFlag(
			&clihelper.GenericFlag[string]{
				Name:        DiscoveryBoundaryFlagName,
				EnvVars:     tgPrefix.EnvVars(DiscoveryBoundaryFlagName),
				Destination: &opts.DiscoveryBoundary,
				Usage:       "Bound --filter discovery to a directory, not git root.",
			},
		),
		flags.NewFlag(
			&clihelper.BoolFlag{
				Name:        NoGitIgnoredFlagName,
				EnvVars:     tgPrefix.EnvVars(NoGitIgnoredFlagName),
				Destination: &opts.NoGitIgnored,
				Usage: "Leave the configurations in paths Git ignores out of discovery. " +
					"Requires the '" + experiment.GitIgnoredDiscovery + "' experiment.",
				Action: func(_ context.Context, _ *clihelper.Context, val bool) error {
					if !val || opts.Experiments.Evaluate(experiment.GitIgnoredDiscovery) {
						return nil
					}

					return ErrNoGitIgnoredRequiresExperiment
				},
			},
		),
		flags.NewFlag(
			&clihelper.GenericFlag[string]{
				Name:        FilterFileFlagName,
				EnvVars:     tgPrefix.EnvVars(FilterFileFlagName),
				Destination: &opts.FiltersFile,
				Usage:       "Path to a file containing filter queries, one per line. Default is .terragrunt-filters.",
			},
		),
		flags.NewFlag(
			&clihelper.BoolFlag{
				Name:        NoFilterFileFlagName,
				EnvVars:     tgPrefix.EnvVars(NoFilterFileFlagName),
				Destination: &opts.NoFiltersFile,
				Usage:       "Disable automatic reading of .terragrunt-filters file.",
			},
		),
	}
}
