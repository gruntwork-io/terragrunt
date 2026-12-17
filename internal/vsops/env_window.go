package vsops

import (
	"fmt"
	"os"
	"sync"

	"github.com/gruntwork-io/terragrunt/internal/locks"
)

// processEnv is the window every [PublishEnv] call goes through. The process
// has one environment, so it has one window.
var processEnv envWindow

// envWindow shares the process environment between the callers that need it in
// the same state, and keeps every other caller out until they are done.
//
// The zero value is a closed window.
type envWindow struct {
	// displaced is what the open window replaced, by variable name.
	displaced map[string]displacedVar
	// waiting is the callers that cannot join the open window, in arrival order.
	waiting []*envWaiter
	// holders counts the callers inside the window. The window is open, and
	// holds [locks.EnvLock], while it is above zero.
	holders int
	mu      sync.Mutex
}

// displacedVar is the state of a variable before a window published over it.
type displacedVar struct {
	value string
	set   bool
}

// envWaiter is a caller waiting for a window.
type envWaiter struct {
	env      map[string]string
	admitted chan struct{}
}

// acquire returns once the process environment mirrors env, and will keep doing
// so until the matching release.
//
// A caller queues behind any caller already waiting, even when it could join
// the open window, so a steady stream of joiners cannot starve the queue.
func (w *envWindow) acquire(env map[string]string) {
	w.mu.Lock()

	if w.holders == 0 {
		w.open(env)
		w.mu.Unlock()

		return
	}

	if len(w.waiting) == 0 && w.joinable(env) {
		w.holders++
		w.mu.Unlock()

		return
	}

	waiter := &envWaiter{env: env, admitted: make(chan struct{})}
	w.waiting = append(w.waiting, waiter)
	w.mu.Unlock()

	<-waiter.admitted
}

// release gives up one caller's hold. The last one out restores the environment
// and admits the next batch of waiters.
//
// Panics with [ErrEnvRestore] when the environment cannot be restored.
func (w *envWindow) release() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.holders--
	if w.holders > 0 {
		return
	}

	// Deferred so that waiters are not left blocked when restoring panics.
	defer w.admitNext()

	w.close()
}

// admitNext opens the window for the longest-waiting caller, along with every
// other waiter that can join it. The caller must hold w.mu.
func (w *envWindow) admitNext() {
	if len(w.waiting) == 0 {
		return
	}

	queue := w.waiting
	w.waiting = nil

	w.open(queue[0].env)
	close(queue[0].admitted)

	for _, waiter := range queue[1:] {
		if !w.joinable(waiter.env) {
			w.waiting = append(w.waiting, waiter)

			continue
		}

		w.holders++

		close(waiter.admitted)
	}
}

// open publishes env for a first holder. The caller must hold w.mu, and the
// window must be closed.
func (w *envWindow) open(env map[string]string) {
	locks.EnvLock.Lock()

	w.holders = 1
	w.displaced = make(map[string]displacedVar)

	for k, v := range env {
		old, ok := os.LookupEnv(k)
		if ok && old == v {
			continue
		}

		if err := os.Setenv(k, v); err != nil {
			continue
		}

		w.displaced[k] = displacedVar{value: old, set: ok}
	}
}

// close puts back what the window displaced. The caller must hold w.mu.
func (w *envWindow) close() {
	defer locks.EnvLock.Unlock()

	displaced := w.displaced
	w.displaced = nil

	for k, d := range displaced {
		if err := restore(k, d.value, d.set); err != nil {
			panic(fmt.Errorf("%w: %q: %w", ErrEnvRestore, k, err))
		}
	}
}

// joinable reports whether a window opened for env would hold the process
// environment in the state it is in now. The caller must hold w.mu.
//
// Matching every variable of env is not enough: a variable the open window
// published that env does not carry belongs to another unit, and env's caller
// must not see it.
func (w *envWindow) joinable(env map[string]string) bool {
	for k := range w.displaced {
		if _, ok := env[k]; !ok {
			return false
		}
	}

	for k, v := range env {
		if current, ok := os.LookupEnv(k); !ok || current != v {
			return false
		}
	}

	return true
}
