package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"sync"

	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	"github.com/kimdre/doco-cd/internal/stages"
)

// dependencyWaiter orders the deployments of one request by their depends_on entries.
// Each deployment calls wait before it starts and finish when it ends.
// A deployment that is not in the request does not block anything.
type dependencyWaiter struct {
	names   []string
	waits   [][]int
	done    []chan struct{}
	once    []sync.Once
	results []error
}

// newDependencyWaiter builds the wait order for configs.
// It saves the configured names because test deployments can change them.
func newDependencyWaiter(configs []*deployConfig.Config) (*dependencyWaiter, error) {
	waits, err := deployConfig.WaitGraph(configs)
	if err != nil {
		return nil, err
	}

	w := &dependencyWaiter{
		names:   make([]string, len(configs)),
		waits:   waits,
		done:    make([]chan struct{}, len(configs)),
		once:    make([]sync.Once, len(configs)),
		results: make([]error, len(configs)),
	}

	for i, config := range configs {
		w.names[i] = config.Name
		w.done[i] = make(chan struct{})
	}

	return w, nil
}

// dependencies returns the names of the deployments that deployment i waits for.
func (w *dependencyWaiter) dependencies(i int) []string {
	names := make([]string, 0, len(w.waits[i]))
	for _, j := range w.waits[i] {
		names = append(names, w.names[j])
	}

	return names
}

// wait blocks until all deployments that deployment i depends on have finished.
// It returns an error that wraps stages.ErrDependencyFailed if one of them failed,
// and the context error if ctx ends first.
func (w *dependencyWaiter) wait(ctx context.Context, i int) error {
	for _, j := range w.waits[i] {
		if err := ctx.Err(); err != nil {
			return err
		}

		select {
		case <-w.done[j]:
		case <-ctx.Done():
			return ctx.Err()
		}

		if !isNonFailureOutcome(w.results[j]) {
			return fmt.Errorf("%w: %s", stages.ErrDependencyFailed, w.names[j])
		}
	}

	return ctx.Err()
}

// finish records the outcome of deployment i and releases its dependents.
// Only the first call for an index has an effect.
func (w *dependencyWaiter) finish(i int, err error) {
	w.once[i].Do(func() {
		w.results[i] = err
		close(w.done[i])
	})
}

// isNonFailureOutcome reports whether err lets dependent deployments continue.
// A skipped, deferred, or unchanged stack keeps its current state, so dependents can deploy.
// A self-update handover is not a failure either.
func isNonFailureOutcome(err error) bool {
	return err == nil || errors.Is(err, stages.ErrSkipDeployment) || errors.Is(err, selfupdate.ErrHandover)
}
