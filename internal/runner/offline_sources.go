package runner

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"golang.org/x/sync/errgroup"

	"github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/configbridge"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/runner/run"
	"github.com/gruntwork-io/terragrunt/internal/runner/runcfg"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
)

// checkOfflineSources fetches the source of every queued unit from the local
// CAS store before any unit runs, and returns every source the store cannot
// serve, joined.
//
// Only failures that unwrap to [cas.ErrCASOffline] or [cas.OfflineRepairError]
// are returned. Any other failure is left for the unit's own run to report,
// since the check works from the config discovery parsed, which skips
// dependency outputs.
func (rnr *Runner) checkOfflineSources(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	stackOpts *options.TerragruntOptions,
) error {
	units := make([]*component.Unit, 0, len(rnr.queue.Entries))

	for _, entry := range rnr.queue.Entries {
		if u, ok := entry.Component.(*component.Unit); ok {
			units = append(units, u)
		}
	}

	errs := make([]error, len(units))

	var g errgroup.Group

	g.SetLimit(min(stackOpts.Parallelism, runtime.NumCPU()))

	for i, u := range units {
		g.Go(func() error {
			err := checkUnitSourceOffline(ctx, l, v, stackOpts, u)

			var repairErr *cas.OfflineRepairError
			if errors.Is(err, cas.ErrCASOffline) || errors.As(err, &repairErr) {
				errs[i] = fmt.Errorf("unit %s: %w", u.DisplayPath(), err)

				return nil
			}

			if err != nil {
				l.Debugf("Leaving the source of unit %s to its run: %v", u.DisplayPath(), err)
			}

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}

	return errors.Join(errs...)
}

// checkUnitSourceOffline fetches the source of u from the local CAS store into
// a scratch directory. A unit with no source, or whose cache is skipped, has
// nothing to check.
func checkUnitSourceOffline(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	stackOpts *options.TerragruntOptions,
	u *component.Unit,
) error {
	unitOpts, unitLogger, err := BuildUnitOpts(l, stackOpts, u)
	if err != nil {
		return err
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
		return err
	}

	if sourceURL == "" {
		return nil
	}

	skipCache, err := runcfg.ShouldSkipCache(
		unitOpts.Experiments.Evaluate(experiment.NoDotTerragruntCache),
		unitOpts.Source,
		unitOpts.TerragruntConfigPath,
		cfg,
	)
	if err != nil || skipCache {
		return err
	}

	impl := configbridge.TFImplementation(ctx, unitLogger, v, unitOpts)

	return run.CheckSourceOffline(ctx, unitLogger, v, sourceURL, configbridge.NewRunOptions(unitOpts, impl), cfg)
}
