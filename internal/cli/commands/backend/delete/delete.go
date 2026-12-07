// Package delete provides the ability to remove remote state files/buckets.
package delete

import (
	"context"
	"errors"
	"fmt"

	"github.com/gruntwork-io/terragrunt/internal/cli/commands/discoverysetup"
	"github.com/gruntwork-io/terragrunt/internal/configbridge"
	"github.com/gruntwork-io/terragrunt/internal/remotestate"
	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
)

// Run deletes the state that the remote_state block of the unit at
// opts.TerragruntConfigPath points to, or of every discovered unit when
// opts.RunAll is set. A unit without a remote_state block is skipped.
//
// Returns an error when the bucket has versioning disabled and
// opts.ForceBackendDelete is unset, or when opts.DeleteBucket is set.
func Run(ctx context.Context, l log.Logger, v *venv.Venv, s *config.Store, opts *options.TerragruntOptions) error {
	if opts.RunAll {
		return runAll(ctx, l, v, s, opts)
	}

	return runDelete(ctx, l, v, s, opts)
}

func runDelete(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	opts *options.TerragruntOptions,
) error {
	pctx := configbridge.NewParsingContext(opts)

	remoteState, err := config.ParseRemoteState(ctx, l, v, s, pctx)
	if err != nil || remoteState == nil {
		return err
	}

	return deleteRemoteState(ctx, l, v, opts, remoteState)
}

type remoteStateDeleter interface {
	IsVersionControlEnabled(ctx context.Context, l log.Logger, v *venv.Venv, opts *remotestate.Options) (bool, error)
	Delete(ctx context.Context, l log.Logger, v *venv.Venv, opts *remotestate.Options) error
}

func deleteRemoteState(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	opts *options.TerragruntOptions,
	remoteState remoteStateDeleter,
) error {
	if !opts.ForceBackendDelete {
		enabled, err := remoteState.IsVersionControlEnabled(
			ctx,
			l,
			v,
			configbridge.RemoteStateOptsFromOpts(v.Exec, v.Env, opts),
		)
		if err != nil {
			var bucketDoesNotExistErr *backend.BucketDoesNotExistError
			if errors.As(err, &bucketDoesNotExistErr) {
				l.Warnf("%s, nothing to delete", bucketDoesNotExistErr)

				return nil
			}

			return err
		}

		if !enabled {
			return fmt.Errorf(
				"bucket is not versioned, refusing to delete backend state."+
					" If you are sure you want to delete the backend state anyways, use the --%s flag",
				ForceBackendDeleteFlagName)
		}
	}

	if opts.DeleteBucket {
		// TODO: Do an extra check before commenting out the code. //return remoteState.DeleteBucket(ctx, opts)
		return fmt.Errorf("flag -%s is not supported yet", BucketFlagName)
	}

	return remoteState.Delete(ctx, l, v, configbridge.RemoteStateOptsFromOpts(v.Exec, v.Env, opts))
}

func runAll(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	s *config.Store,
	opts *options.TerragruntOptions,
) error {
	units, cleanupWorktrees, err := discoverysetup.Units(ctx, l, v, s, opts)

	defer cleanupWorktrees(ctx)

	if err != nil {
		return err
	}

	var errs []error

	for _, unit := range units {
		unitOpts := opts.Clone()
		discoverysetup.ScopeToUnit(unitOpts, unit)

		// Parsing can write obtained credentials into the env, so each
		// unit gets its own clone to keep them from leaking to siblings.
		unitV := v.WithEnvCloned()
		if err := runDelete(ctx, l, unitV, s, unitOpts); err != nil {
			if opts.FailFast {
				return err
			}

			errs = append(
				errs,
				fmt.Errorf(
					"backend delete for unit %s failed: %w",
					unit.Path(),
					err,
				),
			)
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}
