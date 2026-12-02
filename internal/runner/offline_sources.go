package runner

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/configbridge"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/runner/run"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/tf"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
)

// offlineSourceCheck is a remote source that the downloads of units would
// fetch through the CAS, checked once for all of them.
type offlineSourceCheck struct {
	src     *tf.Source
	opts    *run.Options
	units   []string
	mutable bool
}

// checkOfflineSources looks up in the local CAS store every remote source the
// download of a queued unit would fetch, before any unit runs, and returns one
// error per source the store cannot serve, naming the units that fetch it,
// joined. A unit whose download directory already holds the current version
// of its source fetches nothing, so its source is not looked up.
//
// Only failures that unwrap to [cas.ErrCASOffline] or [cas.OfflineRepairError]
// are returned. Any other failure is left for the unit's own run to report.
func (rnr *Runner) checkOfflineSources(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	stackOpts *options.TerragruntOptions,
) error {
	units := make([]*component.Unit, 0, len(rnr.queue.Entries))

	for _, entry := range rnr.queue.Entries {
		if u, ok := entry.Component.(*component.Unit); ok {
			units = append(units, u)
		}
	}

	limit := min(stackOpts.Parallelism, runtime.NumCPU())
	pending := make([]*offlineSourceCheck, len(units))

	var g errgroup.Group

	g.SetLimit(limit)

	for i, u := range units {
		g.Go(func() error {
			check, err := pendingUnitSource(ctx, l, v, s, stackOpts, u)
			if err != nil {
				l.Debugf("Leaving the source of unit %s to its run: %v", u.DisplayPath(), err)

				return nil
			}

			pending[i] = check

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}

	checks := groupOfflineSourceChecks(pending)
	errs := make([]error, len(checks))

	g = errgroup.Group{}
	g.SetLimit(limit)

	for i, check := range checks {
		g.Go(func() error {
			err := run.CheckSourceOffline(ctx, l, v, check.src, check.opts, check.mutable)

			var repairErr *cas.OfflineRepairError
			if errors.Is(err, cas.ErrCASOffline) || errors.As(err, &repairErr) {
				errs[i] = fmt.Errorf("%s: %w", unitsLabel(check.units), err)

				return nil
			}

			if err != nil {
				l.Debugf("Leaving the source of %s to their runs: %v", unitsLabel(check.units), err)
			}

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}

	return errors.Join(errs...)
}

// pendingUnitSource returns the check of the remote source the download of u
// would fetch through the CAS, or nil when the download would fetch nothing:
// u has no source, its cache is skipped, its source is local, or its download
// directory already holds the current version of its source.
func pendingUnitSource(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	stackOpts *options.TerragruntOptions,
	u *component.Unit,
) (*offlineSourceCheck, error) {
	unitOpts, unitLogger, err := BuildUnitOpts(l, stackOpts, u)
	if err != nil {
		return nil, err
	}

	unitOpts.SetTFPathFromConfig(u.Config().TerraformBinary)

	cfg := u.Config().ToRunConfig(unitLogger, v.FS)

	sourceURL, err := runcfg.GetTerraformSourceURL(
		unitOpts.Source,
		unitOpts.SourceMap,
		unitOpts.OriginalTerragruntConfigPath,
		cfg,
	)
	if err != nil {
		return nil, err
	}

	if sourceURL == "" {
		return nil, nil
	}

	skipCache, err := runcfg.ShouldSkipCache(
		unitOpts.Experiments.Evaluate(experiment.NoDotTerragruntCache),
		unitOpts.Source,
		unitOpts.TerragruntConfigPath,
		cfg,
	)
	if err != nil || skipCache {
		return nil, err
	}

	downloadDir, err := s.ResolveRunDownloadDir(ctx, unitLogger, v, configbridge.NewParsingContext(unitOpts))
	if err != nil {
		return nil, err
	}

	unitOpts.DownloadDir = downloadDir

	impl := configbridge.TFImplementation(ctx, unitLogger, v, unitOpts)
	runOpts := configbridge.NewRunOptions(unitOpts, impl)

	src, fetches, err := run.PendingCASSource(ctx, unitLogger, v, sourceURL, runOpts, cfg)
	if err != nil || !fetches {
		return nil, err
	}

	return &offlineSourceCheck{
		src:     src,
		opts:    runOpts,
		units:   []string{u.DisplayPath()},
		mutable: cfg.Terraform.Mutable,
	}, nil
}

// groupOfflineSourceChecks merges the checks of pending that fetch the same
// source into one, in the order the source first appears, skipping nil
// entries.
func groupOfflineSourceChecks(pending []*offlineSourceCheck) []*offlineSourceCheck {
	checks := make([]*offlineSourceCheck, 0, len(pending))
	bySource := make(map[string]*offlineSourceCheck, len(pending))

	for _, check := range pending {
		if check == nil {
			continue
		}

		key := check.src.CanonicalSourceURL.String()

		if first, ok := bySource[key]; ok {
			first.units = append(first.units, check.units...)

			continue
		}

		bySource[key] = check
		checks = append(checks, check)
	}

	return checks
}

// unitsLabel names units in an error, e.g. "unit app" or "units app, vpc".
func unitsLabel(units []string) string {
	if len(units) == 1 {
		return "unit " + units[0]
	}

	return "units " + strings.Join(units, ", ")
}
