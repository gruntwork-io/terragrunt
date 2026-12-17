package vsops_test

import (
	"fmt"
	"os"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/gruntwork-io/terragrunt/internal/vsops"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publishAsync opens a window for env on a new goroutine. The returned channel
// yields the restore function once the window admits the caller.
func publishAsync(env map[string]string) <-chan func() {
	admitted := make(chan func(), 1)

	go func() { admitted <- vsops.PublishEnv(env) }()

	return admitted
}

// requireAdmitted returns the restore function of a caller that has to be
// inside the window by now.
func requireAdmitted(t *testing.T, admitted <-chan func()) func() {
	t.Helper()

	synctest.Wait()

	select {
	case restore := <-admitted:
		return restore
	default:
		require.FailNow(t, "the caller has to be admitted")

		return nil
	}
}

// requireBlocked asserts that a caller is still waiting for the window.
func requireBlocked(t *testing.T, admitted <-chan func()) {
	t.Helper()

	synctest.Wait()

	select {
	case <-admitted:
		require.FailNow(t, "the caller must not share the open window")
	default:
	}
}

// TestPublishEnvSharesWindow pins which callers hold the process environment
// at the same time. See https://github.com/gruntwork-io/terragrunt/issues/7445.
func TestPublishEnvSharesWindow(t *testing.T) {
	const (
		key      = "SOPS_WINDOW_TEST_TOKEN"
		otherKey = "SOPS_WINDOW_TEST_OTHER"
		inherit  = "SOPS_WINDOW_TEST_INHERITED"
	)

	testCases := []struct {
		first  map[string]string
		second map[string]string
		name   string
		shared bool
	}{
		{
			name:   "nothing to publish",
			first:  map[string]string{inherit: "inherited"},
			second: map[string]string{inherit: "inherited"},
			shared: true,
		},
		{
			name:   "same variable published",
			first:  map[string]string{key: "a", inherit: "inherited"},
			second: map[string]string{key: "a", inherit: "inherited"},
			shared: true,
		},
		{
			name:   "different credentials",
			first:  map[string]string{key: "a"},
			second: map[string]string{key: "b"},
		},
		{
			name:   "second does not carry a published variable",
			first:  map[string]string{key: "a"},
			second: map[string]string{},
		},
		{
			name:   "second publishes a further variable",
			first:  map[string]string{key: "a"},
			second: map[string]string{key: "a", otherKey: "b"},
		},
		{
			name:   "second publishes a blank over an unset variable",
			first:  map[string]string{},
			second: map[string]string{key: ""},
		},
		{
			name:   "second publishes a blank over an inherited variable",
			first:  map[string]string{inherit: "inherited"},
			second: map[string]string{inherit: ""},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(inherit, "inherited")

			synctest.Test(t, func(t *testing.T) {
				restoreFirst := vsops.PublishEnv(tc.first)
				second := publishAsync(tc.second)

				if tc.shared {
					restoreSecond := requireAdmitted(t, second)

					restoreFirst()

					for k, v := range tc.second {
						assert.Equal(t, v, os.Getenv(k), "%q has to outlive the first holder", k)
					}

					restoreSecond()
				} else {
					requireBlocked(t, second)
					restoreFirst()

					restoreSecond := requireAdmitted(t, second)

					for k := range tc.first {
						if _, carried := tc.second[k]; carried || k == inherit {
							continue
						}

						_, set := os.LookupEnv(k)
						assert.False(t, set, "%q leaked into the next window", k)
					}

					restoreSecond()
				}
			})

			_, set := os.LookupEnv(key)
			assert.False(t, set, "the window must not outlive its holders")
			assert.Equal(t, "inherited", os.Getenv(inherit))
		})
	}
}

// TestPublishEnvDoesNotStarveWaiters pins that callers that could join the open
// window queue behind one that cannot, and that the queue is served in batches.
func TestPublishEnvDoesNotStarveWaiters(t *testing.T) {
	const key = "SOPS_STARVATION_TEST_TOKEN"

	t.Setenv(key, "original")

	synctest.Test(t, func(t *testing.T) {
		envA, envB := map[string]string{key: "a"}, map[string]string{key: "b"}

		restoreA := vsops.PublishEnv(envA)

		firstB := publishAsync(envB)
		requireBlocked(t, firstB)

		lateA := publishAsync(envA)
		requireBlocked(t, lateA)

		secondB := publishAsync(envB)
		requireBlocked(t, secondB)

		restoreA()

		restoreFirstB := requireAdmitted(t, firstB)
		restoreSecondB := requireAdmitted(t, secondB)

		assert.Equal(t, "b", os.Getenv(key))
		requireBlocked(t, lateA)

		restoreFirstB()
		requireBlocked(t, lateA)
		restoreSecondB()

		restoreLateA := requireAdmitted(t, lateA)

		assert.Equal(t, "a", os.Getenv(key))
		restoreLateA()
	})

	assert.Equal(t, "original", os.Getenv(key))
}

// TestPublishEnvIsolatesMixedCallersWithRacing hammers the window with callers
// of several identities, each of which must only ever see its own.
func TestPublishEnvIsolatesMixedCallersWithRacing(t *testing.T) {
	t.Parallel()

	const (
		key        = "SOPS_MIXED_RACE_TEST_TOKEN"
		identities = 4
		goroutines = 32
		rounds     = 50
	)

	var wg sync.WaitGroup

	for i := range goroutines {
		wg.Go(func() {
			want := fmt.Sprintf("token-%d", i%identities)

			for range rounds {
				restore := vsops.PublishEnv(map[string]string{key: want})

				got := os.Getenv(key)

				restore()

				assert.Equal(t, want, got)
			}
		})
	}

	wg.Wait()

	_, set := os.LookupEnv(key)
	assert.False(t, set)
}
