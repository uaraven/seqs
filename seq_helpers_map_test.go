// Copyright 2023 Les Voronin <me@ovoronin.info>
// SPDX-License-Identifier: MIT

package seqs

import (
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func makeMap(n int) map[int]string {
	m := make(map[int]string, n)
	for i := 0; i < n; i++ {
		m[i] = "v"
	}
	return m
}

// The map is copied when the sequence is constructed: later changes to the map are not seen.
func TestNewSeqFromMap_SnapshotAtConstruction(t *testing.T) {
	src := map[int]string{1: "one", 2: "two", 3: "three"}
	keys := NewSeqFromMapKeys(src)
	vals := NewSeqFromMapValues(src)

	delete(src, 1)
	src[4] = "four"
	src[2] = "changed"

	assert.ElementsMatch(t, []int{1, 2, 3}, keys.ToSlice())
	assert.ElementsMatch(t, []string{"one", "two", "three"}, vals.ToSlice())
}

// Writing to the map while the sequence is being consumed must not crash or race, because the sequence no longer
// reads the map after construction. Run with -race.
func TestNewSeqFromMap_MapWritesDuringConsumption(t *testing.T) {
	for _, parallelism := range []int{1, 4} {
		runWithTimeout(t, func() {
			src := makeMap(1000)
			keys := NewSeqFromMapKeys(src, parallelism)
			vals := NewSeqFromMapValues(src, parallelism)

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 5000; i++ {
					src[i] = "w"
					delete(src, i/2)
				}
			}()
			gotKeys := keys.ToSlice()
			gotVals := vals.ToSlice()
			wg.Wait()

			assert.Len(t, gotKeys, 1000, "parallelism=%d", parallelism)
			assert.Len(t, gotVals, 1000, "parallelism=%d", parallelism)
		})
	}
}

// An abandoned sequence must not leave a goroutine behind.
func TestNewSeqFromMap_AbandonedDoesNotLeak(t *testing.T) {
	src := makeMap(1000)
	runtime.GC()
	before := runtime.NumGoroutine()
	for range 50 {
		NewSeqFromMapKeys(src).First()
		NewSeqFromMapValues(src).First()
		NewSeqFromMapKeys(src, 4).First()
		NewSeqFromMapValues(src, 4).First()
	}
	assert.Eventually(t, func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= before+2
	}, 5*time.Second, 20*time.Millisecond, "goroutines before=%d now=%d", before, runtime.NumGoroutine())
}

// Nothing runs in the background after construction.
func TestNewSeqFromMap_NoGoroutineAtConstruction(t *testing.T) {
	src := makeMap(100)
	runtime.GC()
	before := runtime.NumGoroutine()
	s1 := NewSeqFromMapKeys(src)
	s2 := NewSeqFromMapValues(src)
	assert.LessOrEqual(t, runtime.NumGoroutine(), before)
	runtime.KeepAlive(s1)
	runtime.KeepAlive(s2)
}

func TestNewSeqFromMap_EmptyAndNilMaps(t *testing.T) {
	for _, src := range []map[int]string{nil, {}} {
		assert.Empty(t, NewSeqFromMapKeys(src).ToSlice())
		assert.Empty(t, NewSeqFromMapValues(src).ToSlice())
		assert.False(t, NewSeqFromMapKeys(src, 4).First().IsPresent())
		assert.False(t, NewSeqFromMapValues(src, 4).First().IsPresent())
	}
}

// Every key and value is delivered exactly once, at any parallelism.
func TestNewSeqFromMap_ParallelEveryElementOnce(t *testing.T) {
	const n = 2000
	src := make(map[int]int, n)
	for i := 0; i < n; i++ {
		src[i] = i + n
	}
	for _, parallelism := range []int{1, 2, 8} {
		runWithTimeout(t, func() {
			keys := NewSeqFromMapKeys(src, parallelism).ToSlice()
			vals := NewSeqFromMapValues(src, parallelism).ToSlice()
			assert.Len(t, keys, n, "parallelism=%d", parallelism)
			assert.Len(t, vals, n, "parallelism=%d", parallelism)
			seenK, seenV := map[int]bool{}, map[int]bool{}
			for _, k := range keys {
				seenK[k] = true
			}
			for _, v := range vals {
				seenV[v] = true
			}
			assert.Len(t, seenK, n, "duplicate or missing keys, parallelism=%d", parallelism)
			assert.Len(t, seenV, n, "duplicate or missing values, parallelism=%d", parallelism)
		})
	}
}

// The requested parallelism is honoured by the result.
func TestNewSeqFromMap_Parallelism(t *testing.T) {
	src := makeMap(10)
	assert.Equal(t, 1, NewSeqFromMapKeys(src).Parallelism())
	assert.Equal(t, 1, NewSeqFromMapValues(src).Parallelism())
	assert.Equal(t, 2, NewSeqFromMapKeys(src, 2).Parallelism())
	assert.Equal(t, 2, NewSeqFromMapValues(src, 2).Parallelism())
}
