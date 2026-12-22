package queue_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/queue"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNoDependenciesMaintainsAlphabeticalOrder(t *testing.T) {
	t.Parallel()

	// Create configs with no dependencies - should maintain alphabetical order at front
	configs := component.Components{
		component.NewUnit("c"),
		component.NewUnit("a"),
		component.NewUnit("b"),
	}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	entries := q.Entries

	// Should be sorted alphabetically at front since none have dependencies
	assert.Equal(t, "a", entries[0].Component.Path())
	assert.Equal(t, "b", entries[1].Component.Path())
	assert.Equal(t, "c", entries[2].Component.Path())
}

func TestDependenciesOrderedByDependencyLevel(t *testing.T) {
	t.Parallel()

	// Create configs with dependencies - should order by dependency level
	aCfg := component.NewUnit("a")
	bCfg := component.NewUnit("b")
	bCfg.AddDependency(aCfg)

	cCfg := component.NewUnit("c")
	cCfg.AddDependency(bCfg)

	configs := component.Components{aCfg, bCfg, cCfg}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	entries := q.Entries

	// 'a' has no deps so should be at front
	// 'b' depends on 'a' so should be after
	// 'c' depends on 'b' so should be at back
	assert.Equal(t, "a", entries[0].Component.Path())
	assert.Equal(t, "b", entries[1].Component.Path())
	assert.Equal(t, "c", entries[2].Component.Path())
}

func TestComplexDagOrderedByDependencyLevelAndAlphabetically(t *testing.T) {
	t.Parallel()

	// Create a more complex dependency graph:
	// Create a more complex dependency graph:
	//   A (no deps)
	//   B (no deps)
	//   C -> A
	//   D -> A,B
	//   E -> C
	//   F -> C
	A := component.NewUnit("A")
	B := component.NewUnit("B")
	C := component.NewUnit("C")
	C.AddDependency(A)

	D := component.NewUnit("D")
	D.AddDependency(A)
	D.AddDependency(B)

	E := component.NewUnit("E")
	E.AddDependency(C)

	F := component.NewUnit("F")
	F.AddDependency(C)

	configs := component.Components{F, E, D, C, B, A}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	entries := q.Entries

	// Verify ordering by dependency level and alphabetically within levels:
	// Level 0 (no deps): A, B
	// Level 1 (depends on level 0): C, D
	// Level 2 (depends on level 1): E, F
	assert.Equal(t, "A", entries[0].Component.Path())
	assert.Equal(t, "B", entries[1].Component.Path())
	assert.Equal(t, "C", entries[2].Component.Path())
	assert.Equal(t, "D", entries[3].Component.Path())
	assert.Equal(t, "E", entries[4].Component.Path())
	assert.Equal(t, "F", entries[5].Component.Path())

	// Also verify relative ordering
	aIndex := findIndex(entries, "A")
	bIndex := findIndex(entries, "B")
	cIndex := findIndex(entries, "C")
	dIndex := findIndex(entries, "D")
	eIndex := findIndex(entries, "E")
	fIndex := findIndex(entries, "F")

	// Level 0 items should be before their dependents
	assert.Less(t, aIndex, cIndex, "A should come before C")
	assert.Less(t, aIndex, dIndex, "A should come before D")
	assert.Less(t, bIndex, dIndex, "B should come before D")

	// Level 1 items should be before their dependents
	assert.Less(t, cIndex, eIndex, "C should come before E")
	assert.Less(t, cIndex, fIndex, "C should come before F")
}

func TestDeterministicOrderingOfParallelDependencies(t *testing.T) {
	t.Parallel()

	// Create a graph with parallel dependencies that could be ordered multiple ways:
	// Create a graph with parallel dependencies that could be ordered multiple ways:
	//   A (no deps)
	//   B -> A
	//   C -> A
	//   D -> A
	A := component.NewUnit("A")
	B := component.NewUnit("B")
	B.AddDependency(A)

	C := component.NewUnit("C")
	C.AddDependency(A)

	D := component.NewUnit("D")
	D.AddDependency(A)
	configs := component.Components{D, C, B, A}

	// Run multiple times to verify deterministic ordering
	for range 5 {
		q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
		require.NoError(t, err)

		entries := q.Entries

		// A should be first (no deps)
		assert.Equal(t, "A", entries[0].Component.Path())

		// B, C, D should maintain alphabetical order since they're all at the same level
		assert.Equal(t, "B", entries[1].Component.Path())
		assert.Equal(t, "C", entries[2].Component.Path())
		assert.Equal(t, "D", entries[3].Component.Path())
	}
}

func TestDepthBasedOrderingVerification(t *testing.T) {
	t.Parallel()

	// Create a graph where depth matters:
	// Create a graph where depth matters:
	//   A (no deps, depth 0)
	//   B (no deps, depth 0)
	//   C -> A (depth 1)
	//   D -> B (depth 1)
	//   E -> C,D (depth 2)
	A := component.NewUnit("A")
	B := component.NewUnit("B")
	C := component.NewUnit("C")
	C.AddDependency(A)

	D := component.NewUnit("D")
	D.AddDependency(B)

	E := component.NewUnit("E")
	E.AddDependency(C)
	E.AddDependency(D)
	configs := component.Components{E, D, C, B, A}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	entries := q.Entries

	// Verify that items are grouped by their depth levels
	// Level 0: A,B (no deps)
	// Level 1: C,D (depend on level 0)
	// Level 2: E (depends on level 1)

	// First verify the basic ordering
	assert.Len(t, entries, 5, "Should have all 5 entries")

	// Find indices
	aIndex := findIndex(entries, "A")
	bIndex := findIndex(entries, "B")
	cIndex := findIndex(entries, "C")
	dIndex := findIndex(entries, "D")
	eIndex := findIndex(entries, "E")

	// Level 0 items should be at the start (indices 0 or 1)
	assert.LessOrEqual(t, aIndex, 1, "A should be in first two positions")
	assert.LessOrEqual(t, bIndex, 1, "B should be in first two positions")

	// Level 1 items should be in the middle (indices 2 or 3)
	assert.True(t, cIndex >= 2 && cIndex <= 3, "C should be in middle positions")
	assert.True(t, dIndex >= 2 && dIndex <= 3, "D should be in middle positions")

	// Level 2 item should be at the end (index 4)
	assert.Equal(t, 4, eIndex, "E should be in last position")
}

func TestErrorHandlingCycle(t *testing.T) {
	t.Parallel()

	// Create a cycle: A -> B -> C -> A
	// Create a cycle: A -> B -> C -> A
	A := component.NewUnit("A")
	B := component.NewUnit("B")
	C := component.NewUnit("C")
	C.AddDependency(B)
	B.AddDependency(A)
	A.AddDependency(C) // Creates the cycle
	configs := component.Components{C, B, A}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.Error(t, err)
	assert.NotNil(t, q)
}

func TestErrorHandlingEmptyConfigList(t *testing.T) {
	t.Parallel()

	// Create an empty config list
	configs := component.Components{}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)
	assert.Empty(t, q.Entries)
}

// findIndex returns the index of the config with the given path in the slice
func findIndex(entries queue.Entries, path string) int {
	for i, cfg := range entries {
		if cfg.Component.Path() == path {
			return i
		}
	}

	return -1
}

func TestQueue_LinearDependencyExecution(t *testing.T) {
	t.Parallel()
	// A -> B -> C
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgB)
	configs := component.Components{cfgA, cfgB, cfgC}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	// Initially, not all are terminal
	assert.False(t, q.Finished(), "Finished should be false at start")

	// Check that all entries are ready initially and in order A, B, C
	readyEntries := q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "Initially only A should be ready")
	assert.Equal(t, queue.StatusReady, readyEntries[0].Status,
		"Entry %s should have StatusReady", readyEntries[0].Component.Path())
	assert.Equal(t, "A", readyEntries[0].Component.Path(), "First ready entry should be A")

	// Mark A as running and complete it
	entryA := readyEntries[0]
	entryA.Status = queue.StatusSucceeded

	assert.False(t, q.Finished(), "Finished should be false after A is done")

	readyEntries = q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "After A is done, only B should be ready")
	assert.Equal(t, "B", readyEntries[0].Component.Path(), "Second ready entry should be B")

	// Mark B as running and complete it
	entryB := readyEntries[0]
	entryB.Status = queue.StatusSucceeded

	assert.False(t, q.Finished(), "Finished should be false after B is done")

	readyEntries = q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "After B is done, only C should be ready")
	assert.Equal(t, "C", readyEntries[0].Component.Path(), "Third ready entry should be C")

	// Mark C as running and complete it
	entryC := readyEntries[0]
	entryC.Status = queue.StatusSucceeded

	// Now all should be terminal
	assert.True(t, q.Finished(), "Finished should be true after all succeeded")

	readyEntries = q.GetReadyWithDependencies()
	assert.Empty(t, readyEntries, "After C is done, no entries should be ready")
}

func TestQueue_ParallelExecution(t *testing.T) {
	t.Parallel()
	//   A
	//  / \
	// B   C
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgA)
	configs := component.Components{cfgA, cfgB, cfgC}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	// 1. Initially, only A should be ready
	readyEntries := q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "Initially only A should be ready")
	assert.Equal(t, queue.StatusReady, readyEntries[0].Status,
		"Entry %s should have StatusReady", readyEntries[0].Component.Path())
	assert.Equal(t, "A", readyEntries[0].Component.Path(), "First ready entry should be A")

	// Mark A as running and complete it
	entryA := readyEntries[0]
	entryA.Status = queue.StatusSucceeded

	// 2. After A is done, both B and C should be ready (order doesn't matter)
	readyEntries = q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 2, "After A is done, B and C should be ready")
	paths := []string{readyEntries[0].Component.Path(), readyEntries[1].Component.Path()}
	assert.Contains(t, paths, "B")
	assert.Contains(t, paths, "C")

	for _, entry := range readyEntries {
		assert.Equal(
			t,
			queue.StatusReady,
			entry.Status,
			"Entry %s should have StatusReady",
			entry.Component.Path(),
		)
	}

	// Mark B as running and complete it
	var entryB, entryC *queue.Entry

	for _, entry := range readyEntries {
		if entry.Component.Path() == "B" {
			entryB = entry
		}

		if entry.Component.Path() == "C" {
			entryC = entry
		}
	}

	entryB.Status = queue.StatusSucceeded

	// After B is done, C should still be ready (if not already marked)
	readyEntries = q.GetReadyWithDependencies()
	if entryC.Status != queue.StatusSucceeded {
		assert.Len(t, readyEntries, 1, "After B is done, C should still be ready")
		assert.Equal(t, "C", readyEntries[0].Component.Path())

		entryC.Status = queue.StatusSucceeded
	}

	// After C is done, nothing should be ready
	readyEntries = q.GetReadyWithDependencies()
	assert.Empty(t, readyEntries, "After B and C are done, no entries should be ready")
}

func TestQueue_FailFast(t *testing.T) {
	t.Parallel()
	//   A
	//  / \
	// B   C
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgA)
	configs := component.Components{cfgA, cfgB, cfgC}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	q.FailFast = true

	assert.False(t, q.Finished(), "Finished should be false at start")

	// Simulate A failing
	var entryA *queue.Entry

	for _, entry := range q.Entries {
		if entry.Component.Path() == "A" {
			entryA = entry
			break
		}
	}

	require.NotNil(t, entryA, "Entry A should exist")
	entryA.Status = queue.StatusRunning
	q.FailEntry(entryA)

	// B and C should be marked as early exit due to fail-fast
	for _, entry := range q.Entries {
		switch entry.Component.Path() {
		case "A":
			assert.Equal(
				t,
				queue.StatusFailed,
				entry.Status,
				"Entry %s should have StatusFailed",
				entry.Component.Path(),
			)
		case "B", "C":
			assert.Equal(
				t,
				queue.StatusEarlyExit,
				entry.Status,
				"Entry %s should have StatusEarlyExit",
				entry.Component.Path(),
			)
		}
	}

	// All entries should be listed as terminal (A: Failed, B/C: EarlyExit)
	for _, entry := range q.Entries {
		assert.True(t, entry.Status == queue.StatusFailed || entry.Status == queue.StatusEarlyExit,
			"Entry %s should be terminal", entry.Component.Path())
	}

	// Now all should be terminal
	assert.True(t, q.Finished(), "Finished should be true after fail-fast triggers")

	// No entries should be ready after fail-fast
	readyEntries := q.GetReadyWithDependencies()
	assert.Empty(t, readyEntries, "No entries should be ready after fail-fast triggers")
}

// buildMultiLevelDependencyTree returns the configs for the following dependency tree:
//
//	  A
//	 / \
//	B   C
//
// / \
// D   E
func buildMultiLevelDependencyTree() component.Components {
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgA)

	cfgD := component.NewUnit("D")
	cfgD.AddDependency(cfgB)

	cfgE := component.NewUnit("E")
	cfgE.AddDependency(cfgB)
	components := component.Components{cfgA, cfgB, cfgC, cfgD, cfgE}

	return components
}

func TestQueue_AdvancedDependencyOrder(t *testing.T) {
	t.Parallel()

	configs := buildMultiLevelDependencyTree()

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	// 1. Initially, only A should be ready
	readyEntries := q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "Initially only A should be ready")
	assert.Equal(t, "A", readyEntries[0].Component.Path())

	// Mark A as succeeded
	entryA := readyEntries[0]
	entryA.Status = queue.StatusSucceeded

	// 2. After A, B and C should be ready
	readyEntries = q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 2, "After A, B and C should be ready")
	paths := []string{readyEntries[0].Component.Path(), readyEntries[1].Component.Path()}
	assert.Contains(t, paths, "B")
	assert.Contains(t, paths, "C")

	// Mark B as succeeded
	var entryB, entryC *queue.Entry

	for _, entry := range readyEntries {
		if entry.Component.Path() == "B" {
			entryB = entry
		}

		if entry.Component.Path() == "C" {
			entryC = entry
		}
	}

	entryB.Status = queue.StatusSucceeded

	// 3. After B is done, C should still be ready (if not already marked), and D and E should be ready
	readyEntries = q.GetReadyWithDependencies()

	readyPaths := map[string]bool{}
	for _, entry := range readyEntries {
		readyPaths[entry.Component.Path()] = true
	}
	// C may still be ready if not yet marked as succeeded
	assert.Contains(t, readyPaths, "C")
	assert.Contains(t, readyPaths, "D")
	assert.Contains(t, readyPaths, "E")
	assert.Len(t, readyEntries, 3, "After B is done, C, D, and E should be ready")

	// Mark C as succeeded
	entryC.Status = queue.StatusSucceeded

	// Mark D and E as succeeded
	var entryD, entryE *queue.Entry

	for _, entry := range readyEntries {
		if entry.Component.Path() == "D" {
			entryD = entry
		}

		if entry.Component.Path() == "E" {
			entryE = entry
		}
	}

	entryD.Status = queue.StatusSucceeded
	entryE.Status = queue.StatusSucceeded

	// 4. After all are done, nothing should be ready
	readyEntries = q.GetReadyWithDependencies()
	assert.Empty(t, readyEntries, "After all are done, no entries should be ready")
}

func TestQueue_AdvancedDependency_BFails(t *testing.T) {
	t.Parallel()

	configs := buildMultiLevelDependencyTree()

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	q.FailFast = true

	// 1. Initially, only A should be ready
	readyEntries := q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "Initially only A should be ready")
	assert.Equal(t, "A", readyEntries[0].Component.Path())

	// Mark A as succeeded
	entryA := readyEntries[0]
	entryA.Status = queue.StatusSucceeded

	// 2. After A, B and C should be ready
	readyEntries = q.GetReadyWithDependencies()

	var entryB, entryC *queue.Entry

	for _, entry := range readyEntries {
		if entry.Component.Path() == "B" {
			entryB = entry
		}

		if entry.Component.Path() == "C" {
			entryC = entry
		}
	}

	assert.NotNil(t, entryB)
	assert.NotNil(t, entryC)

	// Mark B as failed
	entryB.Status = queue.StatusRunning
	q.FailEntry(entryB)

	// Fail fast should mark all not-yet-started tasks as early exit
	assert.Equal(t, queue.StatusFailed, q.EntryByPath("B").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("D").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("E").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("C").Status)

	readyEntries = q.GetReadyWithDependencies()
	assert.Empty(t, readyEntries, "All entries should be terminal")
}

func TestQueue_AdvancedDependency_BFails_NoFailFast(t *testing.T) {
	t.Parallel()

	configs := buildMultiLevelDependencyTree()

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	q.FailFast = false

	assert.False(t, q.Finished(), "Finished should be false at start")

	// 1. Initially, only A should be ready
	readyEntries := q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "Initially only A should be ready")
	assert.Equal(t, "A", readyEntries[0].Component.Path())

	// Mark A as succeeded
	entryA := readyEntries[0]
	entryA.Status = queue.StatusSucceeded

	assert.False(t, q.Finished(), "Finished should be false after A is done")

	// 2. After A, B and C should be ready
	readyEntries = q.GetReadyWithDependencies()

	var entryB, entryC *queue.Entry

	for _, entry := range readyEntries {
		if entry.Component.Path() == "B" {
			entryB = entry
		}

		if entry.Component.Path() == "C" {
			entryC = entry
		}
	}

	assert.NotNil(t, entryB)
	assert.NotNil(t, entryC)

	// Mark B as failed
	entryB.Status = queue.StatusRunning
	q.FailEntry(entryB)

	assert.False(t, q.Finished(), "Finished should be false after B fails if C is not done")

	// D and E should be marked as early exit due to dependency on B
	assert.Equal(t, queue.StatusFailed, q.EntryByPath("B").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("D").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("E").Status)

	// C should still be ready
	readyEntries = q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "Only C should be ready after B fails")
	assert.Equal(t, "C", readyEntries[0].Component.Path())

	// Mark C as succeeded
	entryC.Status = queue.StatusSucceeded

	// After C is done, now all should be terminal
	assert.True(t, q.Finished(), "Finished should be true after all entries are terminal")

	// After C is done, nothing should be ready
	readyEntries = q.GetReadyWithDependencies()
	assert.Empty(t, readyEntries, "After C is done, no entries should be ready")
}

func TestQueue_FailFast_SequentialOrder(t *testing.T) {
	t.Parallel()

	// A -> B -> C, where A fails and fail-fast is enabled
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgB)
	configs := component.Components{cfgA, cfgB, cfgC}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	q.FailFast = true

	assert.False(t, q.Finished(), "Finished should be false at start")

	// Only A should be ready
	readyEntries := q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "Initially only A should be ready")
	assert.Equal(t, "A", readyEntries[0].Component.Path())

	// Mark A as running and then failed
	entryA := readyEntries[0]
	entryA.Status = queue.StatusRunning
	q.FailEntry(entryA)

	// After fail-fast, B and C should be early exit, A should be failed
	for _, entry := range q.Entries {
		switch entry.Component.Path() {
		case "A":
			assert.Equal(
				t,
				queue.StatusFailed,
				entry.Status,
				"Entry %s should have StatusFailed",
				entry.Component.Path(),
			)
		case "B", "C":
			assert.Equal(
				t,
				queue.StatusEarlyExit,
				entry.Status,
				"Entry %s should have StatusEarlyExit",
				entry.Component.Path(),
			)
		}
	}

	// Finished should be true
	assert.True(t, q.Finished(), "Finished should be true after fail-fast triggers")

	// No entries should be ready
	readyEntries = q.GetReadyWithDependencies()
	assert.Empty(t, readyEntries, "No entries should be ready after fail-fast triggers")
}

func TestQueue_IgnoreDependencyOrder_MultiLevel(t *testing.T) {
	t.Parallel()

	configs := buildMultiLevelDependencyTree()

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	q.IgnoreDependencyOrder = true

	readyEntries := q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 5, "Should be ready all entries")
}

func TestFailEntry_DirectAndRecursive(t *testing.T) {
	t.Parallel()
	// Build a graph: A -> B -> C, A -> D
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgB)

	cfgD := component.NewUnit("D")
	cfgD.AddDependency(cfgA)
	configs := component.Components{cfgA, cfgB, cfgC, cfgD}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	// Non-fail-fast: Should recursively mark all dependencies as StatusEarlyExit
	q.FailFast = false
	entryA := q.EntryByPath("A")
	q.FailEntry(entryA)
	assert.Equal(t, queue.StatusFailed, q.EntryByPath("A").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("B").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("C").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("D").Status)

	// Reset statuses for fail-fast test
	q, err = queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	q.FailFast = true
	entryA = q.EntryByPath("A")
	q.FailEntry(entryA)
	assert.Equal(t, queue.StatusFailed, q.EntryByPath("A").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("B").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("C").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("D").Status)
}

func TestQueue_DestroyFail_PropagatesToDependencies_NonFailFast(t *testing.T) {
	t.Parallel()
	// Build a graph: A -> B -> C, A -> D
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgB)

	cfgD := component.NewUnit("D")
	cfgD.AddDependency(cfgA)
	configs := component.Components{cfgA, cfgB, cfgC, cfgD}

	// Set all configs to destroy (down) command
	for _, cfg := range configs {
		cfg.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	q.FailFast = false

	// Fail C (should mark B and A as early exit, D should remain ready)
	entryC := q.EntryByPath("C")
	q.FailEntry(entryC)
	assert.Equal(t, queue.StatusFailed, q.EntryByPath("C").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("B").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("A").Status)
	assert.Equal(t, queue.StatusReady, q.EntryByPath("D").Status)
}

func TestQueue_DestroyFail_PropagatesToDependencies(t *testing.T) {
	t.Parallel()
	// Build a graph: A -> B -> C, A -> D
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgB)

	cfgD := component.NewUnit("D")
	cfgD.AddDependency(cfgA)
	configs := component.Components{cfgA, cfgB, cfgC, cfgD}

	// Set all configs to destroy (down) command
	for _, cfg := range configs {
		cfg.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	}

	// Only test fail-fast mode here
	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	q.FailFast = true
	entryC := q.EntryByPath("C")
	q.FailEntry(entryC)
	// All non-terminal entries should be early exit
	assert.Equal(t, queue.StatusFailed, q.EntryByPath("C").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("B").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("A").Status)
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("D").Status)
}

func TestDestroyCommandQueueOrderIsReverseOfDependencies(t *testing.T) {
	t.Parallel()

	// Create a simple chain: A -> B -> C
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgB)

	// Set all configs to destroy (down) command
	cfgA.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	cfgB.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	cfgC.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})

	configs := component.Components{cfgA, cfgB, cfgC}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	entries := q.Entries

	// For destroy, the queue should be in reverse dependency order: C, B, A
	assert.Equal(t, "C", entries[0].Component.Path())
	assert.Equal(t, "B", entries[1].Component.Path())
	assert.Equal(t, "A", entries[2].Component.Path())
}

func TestDestroyFlagQueueOrderIsReverseOfDependencies(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		cmd      string
		args     []string
		expected []string
	}{
		{
			name:     "apply with -destroy",
			cmd:      "apply",
			args:     []string{"-destroy"},
			expected: []string{"C", "B", "A"},
		},
		{
			name:     "apply with -destroy=true",
			cmd:      "apply",
			args:     []string{"-destroy=true"},
			expected: []string{"C", "B", "A"},
		},
		{
			name:     "plan with -destroy=true",
			cmd:      "plan",
			args:     []string{"-destroy=true"},
			expected: []string{"C", "B", "A"},
		},
		{
			name:     "apply with -destroy=false",
			cmd:      "apply",
			args:     []string{"-destroy=false"},
			expected: []string{"A", "B", "C"},
		},
		{
			name:     "apply with -destroy=true then -destroy=false",
			cmd:      "apply",
			args:     []string{"-destroy=true", "-destroy=false"},
			expected: []string{"A", "B", "C"},
		},
		{
			name:     "output with -destroy",
			cmd:      "output",
			args:     []string{"-destroy"},
			expected: []string{"A", "B", "C"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Create a simple chain: A -> B -> C
			cfgA := component.NewUnit("A")
			cfgB := component.NewUnit("B")
			cfgB.AddDependency(cfgA)

			cfgC := component.NewUnit("C")
			cfgC.AddDependency(cfgB)

			configs := component.Components{cfgA, cfgB, cfgC}
			for _, cfg := range configs {
				cfg.SetDiscoveryContext(&component.DiscoveryContext{Cmd: tt.cmd, Args: tt.args})
			}

			q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
			require.NoError(t, err)

			paths := make([]string, 0, len(q.Entries))
			for _, entry := range q.Entries {
				paths = append(paths, entry.Component.Path())
			}

			assert.Equal(t, tt.expected, paths)
		})
	}
}

func TestDestroyCommandQueueOrderMatchesDependenciesByPath(t *testing.T) {
	t.Parallel()

	// B depends on a separate component instance at A's path, not on the discovered A.
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(component.NewUnit("A"))

	cfgA.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	cfgB.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{cfgA, cfgB})
	require.NoError(t, err)

	require.Len(t, q.Entries, 2)
	assert.Equal(t, "B", q.Entries[0].Component.Path())
	assert.Equal(t, "A", q.Entries[1].Component.Path())
}

func TestDestroyCommandQueueOrder_MultiLevelDependencyTree(t *testing.T) {
	t.Parallel()

	configs := buildMultiLevelDependencyTree()
	for _, cfg := range configs {
		cfg.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	var processed []string

	for {
		ready := q.GetReadyWithDependencies()
		if len(ready) == 0 {
			break
		}

		for _, entry := range ready {
			processed = append(processed, entry.Component.Path())
			entry.Status = queue.StatusSucceeded
		}
	}

	// For destruction, the queue should be in reverse dependency order: E, D, C, B, A
	expected := []string{"C", "D", "E", "B", "A"}
	assert.Equal(t, expected, processed)
}

// TestQueue_DestroyWithIgnoreDependencyErrors_MaintainsOrder tests that when IgnoreDependencyErrors is true,
// the queue still respects dependency order for destroy operations. This is the bug reported in issue #4947.
// When a dependent fails, we should still wait for it to be in a terminal state before destroying the dependency.
func TestQueue_DestroyWithIgnoreDependencyErrors_MaintainsOrder(t *testing.T) {
	t.Parallel()

	// Build a graph: A -> B -> C
	// For destroy, the order should be: C (destroyed first), then B, then A
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgB)

	// Set all configs to destroy (down) command
	cfgA.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	cfgB.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	cfgC.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})

	configs := component.Components{cfgA, cfgB, cfgC}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	// Enable IgnoreDependencyErrors - this is the --queue-ignore-errors flag
	q.IgnoreDependencyErrors = true

	// Step 1: Only C should be ready (it has no dependents)
	readyEntries := q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "Initially only C should be ready for destruction")
	assert.Equal(
		t,
		"C",
		readyEntries[0].Component.Path(),
		"C should be the first entry ready for destruction",
	)

	// Mark C as succeeded
	entryC := readyEntries[0]
	entryC.Status = queue.StatusSucceeded

	// Step 2: After C is destroyed, B should be ready (but NOT A yet, as A is a dependency of B)
	readyEntries = q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "After C is destroyed, only B should be ready")
	assert.Equal(t, "B", readyEntries[0].Component.Path(), "B should be ready after C is destroyed")

	// Mark B as succeeded
	entryB := readyEntries[0]
	entryB.Status = queue.StatusSucceeded

	// Step 3: After B is destroyed, A should be ready
	readyEntries = q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "After B is destroyed, only A should be ready")
	assert.Equal(t, "A", readyEntries[0].Component.Path(), "A should be ready last")

	// Mark A as succeeded
	entryA := readyEntries[0]
	entryA.Status = queue.StatusSucceeded

	// Step 4: All entries should be finished
	readyEntries = q.GetReadyWithDependencies()
	assert.Empty(t, readyEntries, "After all are destroyed, no entries should be ready")
	assert.True(t, q.Finished(), "Queue should be finished")
}

// TestQueue_DestroyWithIgnoreDependencyErrors_AllowsProgressAfterFailure tests that when IgnoreDependencyErrors is true
// and a dependent fails, we can still destroy the dependency once the dependent is in a terminal state.
func TestQueue_DestroyWithIgnoreDependencyErrors_AllowsProgressAfterFailure(t *testing.T) {
	t.Parallel()

	// Build a graph: A -> B -> C
	cfgA := component.NewUnit("A")
	cfgB := component.NewUnit("B")
	cfgB.AddDependency(cfgA)

	cfgC := component.NewUnit("C")
	cfgC.AddDependency(cfgB)

	// Set all configs to destroy (down) command
	cfgA.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	cfgB.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})
	cfgC.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})

	configs := component.Components{cfgA, cfgB, cfgC}

	q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
	require.NoError(t, err)

	q.IgnoreDependencyErrors = true

	// Step 1: Only C should be ready
	readyEntries := q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "Initially only C should be ready")
	assert.Equal(t, "C", readyEntries[0].Component.Path())

	// Mark C as FAILED (simulating a destroy failure)
	entryC := readyEntries[0]
	entryC.Status = queue.StatusRunning
	q.FailEntry(entryC)

	// With IgnoreDependencyErrors = true, B should NOT be marked as early exit
	// Instead, B should still be ready to run
	assert.Equal(t, queue.StatusFailed, q.EntryByPath("C").Status, "C should be failed")
	assert.Equal(
		t,
		queue.StatusReady,
		q.EntryByPath("B").Status,
		"B should still be ready (not early exit)",
	)

	// Step 2: B should now be ready even though C failed
	readyEntries = q.GetReadyWithDependencies()
	assert.Len(
		t,
		readyEntries,
		1,
		"After C fails, B should still be ready due to IgnoreDependencyErrors",
	)
	assert.Equal(t, "B", readyEntries[0].Component.Path())

	// Mark B as succeeded
	entryB := readyEntries[0]
	entryB.Status = queue.StatusSucceeded

	// Step 3: After B succeeds, A should be ready
	readyEntries = q.GetReadyWithDependencies()
	assert.Len(t, readyEntries, 1, "After B succeeds, A should be ready")
	assert.Equal(t, "A", readyEntries[0].Component.Path())

	// Mark A as succeeded
	entryA := readyEntries[0]
	entryA.Status = queue.StatusSucceeded

	// Queue should be finished
	assert.True(t, q.Finished(), "Queue should be finished")
}

func TestSetEntryStatus_TerminalGuard(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		initial   queue.Status
		attempted queue.Status
	}{
		{queue.StatusSucceeded, queue.StatusFailed},
		{queue.StatusSucceeded, queue.StatusEarlyExit},
		{queue.StatusSucceeded, queue.StatusRunning},
		{queue.StatusFailed, queue.StatusSucceeded},
		{queue.StatusFailed, queue.StatusEarlyExit},
		{queue.StatusEarlyExit, queue.StatusSucceeded},
		{queue.StatusEarlyExit, queue.StatusFailed},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("%v_to_%v", tc.initial, tc.attempted), func(t *testing.T) {
			t.Parallel()

			configs := component.Components{component.NewUnit("Test")}
			q, err := queue.NewQueue(vfs.NewMemMapFS(), configs)
			require.NoError(t, err)

			entry := q.EntryByPath("Test")

			// Set initial terminal state directly
			entry.Status = tc.initial

			// Attempt transition via SetEntryStatus
			q.SetEntryStatus(entry, tc.attempted)

			assert.Equal(t, tc.initial, entry.Status, "Terminal status should not change")
		})
	}
}

// TestQueueClaimForRunningRacesFailEntryWithRacing exercises the dispatch-race
// invariant the runner pool relies on for fail-fast correctness: across many
// concurrent FailEntry / ClaimForRunning pairs, ClaimForRunning's return value
// must match the entry's resulting status. A `true` return guarantees the
// caller can safely launch the unit; a `false` return guarantees the entry has
// already been cancelled and must not run. The WithRacing suffix enrolls this
// test in CI's -race configuration so any regression that reintroduces a data
// race or a torn transition is caught at runtime, not via flake.
func TestQueueClaimForRunningRacesFailEntryWithRacing(t *testing.T) {
	t.Parallel()

	const iterations = 50

	for i := range iterations {
		cfgA := component.NewUnit(fmt.Sprintf("A-%d", i))
		cfgB := component.NewUnit(fmt.Sprintf("B-%d", i))

		q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{cfgA, cfgB})
		require.NoError(t, err)

		q.FailFast = true

		var entryA, entryB *queue.Entry

		for _, e := range q.Entries {
			if e.Component.Path() == cfgA.Path() {
				entryA = e
				continue
			}

			entryB = e
		}

		// FailEntry expects the failing entry to be in flight.
		entryA.Status = queue.StatusRunning

		var (
			claimed bool
			wg      sync.WaitGroup
		)

		wg.Add(2)

		go func() {
			defer wg.Done()

			q.FailEntry(entryA)
		}()

		go func() {
			defer wg.Done()

			claimed = q.ClaimForRunning(entryB)
		}()

		wg.Wait()

		require.Equal(t, queue.StatusFailed, entryA.Status, "iteration %d: A status", i)

		if claimed {
			require.Equal(
				t,
				queue.StatusRunning,
				entryB.Status,
				"iteration %d: claim true but B is %v",
				i,
				entryB.Status,
			)

			continue
		}

		require.Equal(
			t,
			queue.StatusEarlyExit,
			entryB.Status,
			"iteration %d: claim false but B is %v",
			i,
			entryB.Status,
		)
	}
}

func TestEntryIsUp(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		discoveryCtx *component.DiscoveryContext
		name         string
		want         bool
	}{
		{
			name: "no discovery context",
			want: true,
		},
		{
			name:         "plan",
			discoveryCtx: &component.DiscoveryContext{Cmd: "plan"},
			want:         true,
		},
		{
			name:         "plan -destroy",
			discoveryCtx: &component.DiscoveryContext{Cmd: "plan", Args: []string{"-destroy"}},
		},
		{
			name:         "apply",
			discoveryCtx: &component.DiscoveryContext{Cmd: "apply"},
			want:         true,
		},
		{
			name:         "apply -destroy",
			discoveryCtx: &component.DiscoveryContext{Cmd: "apply", Args: []string{"-destroy"}},
		},
		{
			name:         "destroy",
			discoveryCtx: &component.DiscoveryContext{Cmd: "destroy"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			unit := component.NewUnit("a")
			unit.SetDiscoveryContext(tc.discoveryCtx)

			entry := &queue.Entry{Component: unit}
			assert.Equal(t, tc.want, entry.IsUp())
		})
	}
}

func TestQueueComponents(t *testing.T) {
	t.Parallel()

	a := component.NewUnit("a")
	b := component.NewUnit("b")
	b.AddDependency(a)

	c := component.NewUnit("c")

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{b, c, a})
	require.NoError(t, err)

	paths := make([]string, 0, len(q.Entries))
	for _, comp := range q.Components() {
		paths = append(paths, comp.Path())
	}

	assert.Equal(t, []string{"a", "c", "b"}, paths, "components come back in queue order")
}

func TestQueueEntryByPathMissing(t *testing.T) {
	t.Parallel()

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{component.NewUnit("a")})
	require.NoError(t, err)

	assert.Nil(t, q.EntryByPath("b"))
}

func TestGetReadyWithDependenciesDependencyOutsideQueue(t *testing.T) {
	t.Parallel()

	app := component.NewUnit("app")
	app.AddDependency(component.NewUnit("external"))

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{app})
	require.NoError(t, err)

	ready := q.GetReadyWithDependencies()
	assert.Equal(t, []string{"app"}, entryPaths(ready), "a dependency outside the queue is assumed applied")
}

func TestGetReadyWithDependenciesMixedDirections(t *testing.T) {
	t.Parallel()

	dep := component.NewUnit("dep")
	dep.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})

	app := component.NewUnit("app")
	app.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "plan"})
	app.AddDependency(dep)

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{app, dep})
	require.NoError(t, err)

	ready := q.GetReadyWithDependencies()
	assert.ElementsMatch(
		t,
		[]string{"app", "dep"},
		entryPaths(ready),
		"a unit being destroyed and a unit being planned do not wait on each other",
	)
}

func TestGetReadyWithDependenciesIgnoreDependencyErrors(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		want      []string
		depStatus queue.Status
	}{
		{
			name:      "failed dependency",
			depStatus: queue.StatusFailed,
			want:      []string{"app"},
		},
		{
			name:      "running dependency",
			depStatus: queue.StatusRunning,
			want:      []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dep := component.NewUnit("dep")
			app := component.NewUnit("app")
			app.AddDependency(dep)

			q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{app, dep})
			require.NoError(t, err)

			q.IgnoreDependencyErrors = true
			q.EntryByPath("dep").Status = tc.depStatus

			ready := q.GetReadyWithDependencies()
			assert.Equal(t, tc.want, entryPaths(ready), "only a finished dependency lets its dependent start")
		})
	}
}

func TestSetEntryStatusNonTerminal(t *testing.T) {
	t.Parallel()

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{component.NewUnit("a")})
	require.NoError(t, err)

	entry := q.EntryByPath("a")
	q.SetEntryStatus(entry, queue.StatusRunning)

	assert.Equal(t, queue.StatusRunning, entry.Status)
}

func TestClaimForRunning(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		initial queue.Status
		want    queue.Status
		claimed bool
	}{
		{name: "ready", initial: queue.StatusReady, want: queue.StatusRunning, claimed: true},
		{name: "succeeded", initial: queue.StatusSucceeded, want: queue.StatusSucceeded},
		{name: "failed", initial: queue.StatusFailed, want: queue.StatusFailed},
		{name: "early exit", initial: queue.StatusEarlyExit, want: queue.StatusEarlyExit},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{component.NewUnit("a")})
			require.NoError(t, err)

			entry := q.EntryByPath("a")
			entry.Status = tc.initial

			assert.Equal(t, tc.claimed, q.ClaimForRunning(entry))
			assert.Equal(t, tc.want, entry.Status, "a finished entry is never claimed")
		})
	}
}

func TestFailEntryLeavesRunningDependents(t *testing.T) {
	t.Parallel()

	a := component.NewUnit("a")
	b := component.NewUnit("b")
	b.AddDependency(a)

	c := component.NewUnit("c")
	c.AddDependency(a)

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{a, b, c})
	require.NoError(t, err)

	q.EntryByPath("b").Status = queue.StatusRunning
	q.FailEntry(q.EntryByPath("a"))

	assert.Equal(t, queue.StatusRunning, q.EntryByPath("b").Status, "a running dependent keeps running")
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("c").Status)
}

func TestFailEntryDestroyLeavesFinishedAndOutsideDependencies(t *testing.T) {
	t.Parallel()

	destroy := &component.DiscoveryContext{Cmd: "destroy"}

	a := component.NewUnit("a")
	a.SetDiscoveryContext(destroy)

	d := component.NewUnit("d")
	d.SetDiscoveryContext(destroy)

	b := component.NewUnit("b")
	b.SetDiscoveryContext(destroy)
	b.AddDependency(a)
	b.AddDependency(component.NewUnit("external"))
	b.AddDependency(d)

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{a, b, d})
	require.NoError(t, err)

	q.EntryByPath("a").Status = queue.StatusSucceeded
	q.FailEntry(q.EntryByPath("b"))

	assert.Equal(t, queue.StatusSucceeded, q.EntryByPath("a").Status, "a finished dependency keeps its status")
	assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath("d").Status)
}

func TestFinishedUnknownStatus(t *testing.T) {
	t.Parallel()

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{component.NewUnit("a")})
	require.NoError(t, err)

	q.EntryByPath("a").Status = queue.Status(255)

	assert.False(t, q.Finished(), "a status outside the known set is not terminal")
}

func entryPaths(entries []*queue.Entry) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Component.Path())
	}

	return paths
}

func TestQueueWaitsThroughComponentsOutsideTheQueue(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		cmd       string
		first     string
		then      string
		wantOrder []string
	}{
		{name: "apply", cmd: "apply", wantOrder: []string{"c", "a"}, first: "c", then: "a"},
		{name: "destroy", cmd: "destroy", wantOrder: []string{"a", "c"}, first: "a", then: "c"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, c := excludedMiddleChain(tc.cmd)

			q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{a, c})
			require.NoError(t, err)

			assert.Equal(t, tc.wantOrder, entryPaths(q.Entries))
			assert.Equal(t, []string{"c"}, entryPaths(q.EntryByPath("a").Dependencies()))
			assert.Equal(t, []string{tc.first}, entryPaths(q.GetReadyWithDependencies()))

			q.EntryByPath(tc.first).Status = queue.StatusSucceeded

			assert.Equal(t, []string{tc.then}, entryPaths(q.GetReadyWithDependencies()))
		})
	}
}

func TestFailEntryPropagatesThroughComponentsOutsideTheQueue(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		cmd     string
		failed  string
		exiting string
	}{
		{name: "apply", cmd: "apply", failed: "c", exiting: "a"},
		{name: "destroy", cmd: "destroy", failed: "a", exiting: "c"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, c := excludedMiddleChain(tc.cmd)

			q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{a, c})
			require.NoError(t, err)

			q.FailEntry(q.EntryByPath(tc.failed))

			assert.Equal(t, queue.StatusEarlyExit, q.EntryByPath(tc.exiting).Status)
		})
	}
}

func TestNewQueueReportsCyclesThroughComponentsOutsideTheQueue(t *testing.T) {
	t.Parallel()

	a := component.NewUnit("a")
	c := component.NewUnit("c")
	x := component.NewUnit("x")
	y := component.NewUnit("y")

	a.AddDependency(x)
	x.AddDependency(c)
	c.AddDependency(y)
	y.AddDependency(a)

	_, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{a, c})
	require.Error(t, err)
}

func TestEntryDependenciesSkipItselfAndRepeats(t *testing.T) {
	t.Parallel()

	a := component.NewUnit("a")
	b := component.NewUnit("b")
	x := component.NewUnit("x")
	y := component.NewUnit("y")

	a.AddDependency(b)
	a.AddDependency(x)
	a.AddDependency(y)
	x.AddDependency(b)
	y.AddDependency(a)

	q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{a, b})
	require.NoError(t, err)

	assert.Equal(t, []string{"b"}, entryPaths(q.EntryByPath("a").Dependencies()))
	assert.Equal(t, []string{"b", "a"}, entryPaths(q.Entries))
}

func TestFailEntryStaysWithinItsDirection(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		failed    string
		untouched string
		excluded  bool
	}{
		{name: "apply failure, direct", failed: "a", untouched: "d"},
		{name: "destroy failure, direct", failed: "d", untouched: "a"},
		{name: "apply failure, through an excluded unit", failed: "a", untouched: "d", excluded: true},
		{name: "destroy failure, through an excluded unit", failed: "d", untouched: "a", excluded: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a := component.NewUnit("a")
			a.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "apply"})

			d := component.NewUnit("d")
			d.SetDiscoveryContext(&component.DiscoveryContext{Cmd: "destroy"})

			var dependency component.Component = a

			if tc.excluded {
				b := component.NewUnit("b")
				b.AddDependency(a)
				dependency = b
			}

			d.AddDependency(dependency)

			q, err := queue.NewQueue(vfs.NewMemMapFS(), component.Components{a, d})
			require.NoError(t, err)

			untouched := q.EntryByPath(tc.untouched)
			want := untouched.Status

			q.FailEntry(q.EntryByPath(tc.failed))

			assert.Equal(t, want, untouched.Status, "a unit being applied and a unit being destroyed never stop each other")
		})
	}
}

// excludedMiddleChain returns units a and c running cmd, where a depends on c only through a unit b that runs
// nothing.
func excludedMiddleChain(cmd string) (*component.Unit, *component.Unit) {
	c := component.NewUnit("c")
	c.SetDiscoveryContext(&component.DiscoveryContext{Cmd: cmd})

	b := component.NewUnit("b")
	b.AddDependency(c)

	a := component.NewUnit("a")
	a.SetDiscoveryContext(&component.DiscoveryContext{Cmd: cmd})
	a.AddDependency(b)

	return a, c
}

func TestQueueMatchesDependenciesAcrossSymlinkedPaths(t *testing.T) {
	t.Parallel()

	tmp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	realDir := filepath.Join(tmp, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(realDir, "base"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(realDir, "app"), 0o755))

	linkDir := filepath.Join(tmp, "link")
	require.NoError(t, os.Symlink(realDir, linkDir))

	// The units are queued under the symlinked path, while the dependency
	// is recorded under the physical path, as discovery does.
	base := component.NewUnit(filepath.Join(linkDir, "base"))
	app := component.NewUnit(filepath.Join(linkDir, "app"))
	app.AddDependency(component.NewUnit(filepath.Join(realDir, "base")))

	q, err := queue.NewQueue(venv.OSVenv().FS, component.Components{app, base})
	require.NoError(t, err)

	assert.Equal(t, []string{base.Path(), app.Path()}, entryPaths(q.Entries))
	assert.Equal(t, []string{base.Path()}, entryPaths(q.GetReadyWithDependencies()), "app must wait for base")
}
