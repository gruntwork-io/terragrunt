package runner

import (
	"context"
	"errors"
	"sync"

	"github.com/gruntwork-io/terragrunt/pkg/options"

	"github.com/gruntwork-io/terragrunt/internal/component"

	"github.com/gruntwork-io/terragrunt/pkg/log"

	"github.com/gruntwork-io/terragrunt/internal/queue"
	"github.com/gruntwork-io/terragrunt/internal/telemetry"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// UnitRunnerFunc executes a single [component.Unit].
type UnitRunnerFunc func(ctx context.Context, u *component.Unit) error

// Controller orchestrates concurrent execution over a DAG.
type Controller struct {
	q           *queue.Queue
	runner      UnitRunnerFunc
	readyCh     chan struct{}
	unitsMap    map[string]*component.Unit
	unitErrs    map[string]error
	concurrency int
}

// ControllerOption is a function that modifies a Controller.
type ControllerOption func(*Controller)

// WithRunner sets the UnitRunnerFunc for the Controller.
func WithRunner(runner UnitRunnerFunc) ControllerOption {
	return func(dr *Controller) {
		dr.runner = runner
	}
}

// WithMaxConcurrency sets the concurrency for the Controller.
func WithMaxConcurrency(concurrency int) ControllerOption {
	return func(dr *Controller) {
		if concurrency <= 0 {
			concurrency = 1
		}

		dr.concurrency = concurrency
	}
}

// UnitErr returns the error recorded for the unit at path during [Controller.Run],
// or nil if the unit did not run or succeeded. It must not be called while Run
// is still executing.
func (dr *Controller) UnitErr(path string) error {
	return dr.unitErrs[path]
}

// NewController creates a new Controller with the given options and a pre-built queue, which must not be nil.
func NewController(q *queue.Queue, units []*component.Unit, opts ...ControllerOption) *Controller {
	dr := &Controller{
		q:           q,
		readyCh:     make(chan struct{}, 1), // buffered to avoid blocking
		concurrency: options.DefaultParallelism,
	}
	unitsMap := make(map[string]*component.Unit)

	for _, u := range units {
		if u != nil && u.Path() != "" {
			unitsMap[u.Path()] = u
		}
	}

	dr.unitsMap = unitsMap
	for _, opt := range opts {
		opt(dr)
	}

	return dr
}

// Run drains the queue until ctx is canceled and returns an error summarizing every entry that did not succeed.
func (dr *Controller) Run(ctx context.Context, l log.Logger) error {
	return telemetry.TelemeterFromContext(ctx).
		Collect(ctx, l, "runner_pool_controller", map[string]any{
			"total_tasks":             len(dr.q.Entries),
			"concurrency":             dr.concurrency,
			"fail_fast":               dr.q.FailFast,
			"ignore_dependency_order": dr.q.IgnoreDependencyOrder,
		}, func(childCtx context.Context, l log.Logger) error {
			var (
				wg        sync.WaitGroup
				resultsMu sync.Mutex
				sem       = make(chan struct{}, dr.concurrency)
			)

			// Fresh map per execution, kept on the controller after Run returns:
			// the report sweep must read only this execution's errors, never
			// stale ones from a prior Run on the same controller.
			results := make(map[string]error)
			dr.unitErrs = results

			recordResult := func(path string, err error) {
				resultsMu.Lock()
				defer resultsMu.Unlock()

				results[path] = err
			}

			if dr.runner == nil {
				return ErrRunnerNotSet
			}

			l.Debugf("Runner Pool Controller: starting with %d tasks, concurrency %d",
				len(dr.q.Entries), dr.concurrency)

			// Initial signal to start scheduling
			select {
			case dr.readyCh <- struct{}{}:
			default:
			}

		schedule:
			for {
				readyEntries := dr.q.GetReadyWithDependencies()
				l.Debugf("Runner Pool Controller: found %d readyEntries tasks", len(readyEntries))

				for _, e := range readyEntries {
					if !dr.q.ClaimForRunning(e) {
						l.Debugf(
							"Runner Pool Controller: skipping %s; fail-fast cancelled before dispatch",
							e.Component.Path(),
						)

						continue
					}

					l.Debugf("Runner Pool Controller: running %s", e.Component.Path())

					sem <- struct{}{}

					wg.Add(1)

					go func(ent *queue.Entry) {
						defer func() {
							<-sem
							wg.Done()

							select {
							case dr.readyCh <- struct{}{}:
							default:
							}
						}()

						unit := dr.unitsMap[ent.Component.Path()]
						if unit == nil {
							err := NewUnitNotDiscoveredError(ent.Component.Path())
							l.Errorf(
								"Runner Pool Controller: unit for path %s not found in discovered units, skipping execution",
								ent.Component.Path(),
							)
							dr.q.FailEntry(ent)
							recordResult(ent.Component.Path(), err)

							return
						}

						err := dr.runner(childCtx, unit)
						recordResult(ent.Component.Path(), err)

						if err != nil {
							l.Debugf("Runner Pool Controller: %s failed", ent.Component.Path())
							dr.q.FailEntry(ent)

							return
						}

						l.Debugf("Runner Pool Controller: %s succeeded", ent.Component.Path())
						dr.q.SetEntryStatus(ent, queue.StatusSucceeded)
					}(e)
				}

				if dr.q.Finished() {
					break
				}

				select {
				case <-dr.readyCh:
				case <-childCtx.Done():
					break schedule
				}
			}

			wg.Wait()

			var errCollector []error

			var succeeded, failed, earlyExit int

			for _, entry := range dr.q.Entries {
				switch entry.Status {
				case queue.StatusSucceeded:
					succeeded++
				case queue.StatusFailed:
					failed++
				case queue.StatusEarlyExit:
					earlyExit++
				case queue.StatusPending,
					queue.StatusBlocked,
					queue.StatusReady,
					queue.StatusRunning:
					// Non-terminal states are not counted in the summary.
				}

				if err, ok := results[entry.Component.Path()]; ok {
					if err == nil {
						continue
					}

					errCollector = append(errCollector, err)

					continue
				}

				switch entry.Status {
				case queue.StatusEarlyExit:
					failedDep := findFailedDependency(entry)
					errCollector = append(
						errCollector,
						NewUnitEarlyExitError(entry.Component.Path(), failedDep),
					)
				case queue.StatusFailed:
					errCollector = append(errCollector, NewUnitFailedError(entry.Component.Path()))
				case queue.StatusPending,
					queue.StatusBlocked,
					queue.StatusReady,
					queue.StatusRunning:
					// Only an interrupted run leaves units that never started.
					errCollector = append(errCollector, NewUnitNotStartedError(entry.Component.Path()))
				case queue.StatusSucceeded:
				}
			}

			if span := trace.SpanFromContext(childCtx); span.IsRecording() {
				span.SetAttributes(
					attribute.Int("tasks_succeeded", succeeded),
					attribute.Int("tasks_failed", failed),
					attribute.Int("tasks_early_exit", earlyExit),
				)
			}

			err := errors.Join(errCollector...)
			if err != nil && childCtx.Err() != nil {
				return NewRunInterruptedError(err)
			}

			return err
		})
}
