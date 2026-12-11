// Copyright 2023 Les Voronin <me@ovoronin.info>
// SPDX-License-Identifier: MIT

package seqs

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

var mapPanicParallelism = []int{1, 2, 4, 8}

// A panic in a Map mapper must reach the goroutine that consumes the result, where the caller can recover it.
func TestMap_MapperPanicIsPropagatedToCaller(t *testing.T) {
	for _, parallelism := range mapPanicParallelism {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), parallelism).Map(func(v int) int {
					if v == 500 {
						panic("mapper")
					}
					return v
				}).ToSlice()
			})
			assert.Equal(t, "mapper", p, "parallelism=%d", parallelism)
		})
	}
}

func TestFlatMap_MapperPanicIsPropagatedToCaller(t *testing.T) {
	for _, parallelism := range mapPanicParallelism {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), parallelism).FlatMap(func(v int) Seq[int] {
					if v == 500 {
						panic("flat mapper")
					}
					return SeqOf(v, v)
				}).ToSlice()
			})
			assert.Equal(t, "flat mapper", p, "parallelism=%d", parallelism)
		})
	}
}

// A panic while reading a sequence returned by the mapper is also propagated.
func TestFlatMap_InnerSeqPanicIsPropagatedToCaller(t *testing.T) {
	for _, parallelism := range mapPanicParallelism {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(100), parallelism).FlatMap(func(v int) Seq[int] {
					return SeqOf(v, v).Map(func(x int) int {
						if v == 50 {
							panic("inner")
						}
						return x
					})
				}).ToSlice()
			})
			assert.Equal(t, "inner", p, "parallelism=%d", parallelism)
		})
	}
}

// Every mapper call panics: all workers fail at once, exactly one panic value is re-raised and nothing deadlocks.
func TestMap_AllMappersPanicDoesNotDeadlock(t *testing.T) {
	for range 50 {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), 8).Map(func(v int) int { panic("always") }).ToSlice()
			})
			assert.Equal(t, "always", p)
		})
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), 8).FlatMap(func(v int) Seq[int] { panic("always") }).ToSlice()
			})
			assert.Equal(t, "always", p)
		})
	}
}

// A panic in an upstream Map must pass through a downstream parallel Map to the final consumer.
func TestMap_PanicPropagatesThroughChainedStages(t *testing.T) {
	for _, parallelism := range []int{2, 4} {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), parallelism).
					Map(func(v int) int {
						if v == 300 {
							panic("upstream")
						}
						return v
					}).
					Map(func(v int) int { return v * 2 }).
					ToSlice()
			})
			assert.Equal(t, "upstream", p, "parallelism=%d", parallelism)
		})
	}
}

// Once a mapper has panicked, the workers stop reading the source instead of draining it.
func TestMap_PanicStopsWorkers(t *testing.T) {
	runWithTimeout(t, func() {
		const size = 100000
		var seen atomic.Int64
		recovered(func() {
			NewSeqFromSlice(makeSlice(size), 4).
				Peek(func(int) { seen.Add(1) }).
				Map(func(v int) int { panic("stop") }).
				ToSlice()
		})
		assert.Less(t, seen.Load(), int64(size))
	})
}

// No goroutines may stay behind once the panic was recovered and the sequence was dropped.
func TestMap_PanicDoesNotLeakGoroutines(t *testing.T) {
	runtime.GC()
	before := runtime.NumGoroutine()
	for range 20 {
		recovered(func() {
			NewSeqFromSlice(makeSlice(1000), 8).Map(func(v int) int {
				if v == 10 {
					panic("leak?")
				}
				return v
			}).ToSlice()
		})
	}
	assert.Eventually(t, func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= before+2
	}, 5*time.Second, 20*time.Millisecond, "goroutines before=%d now=%d", before, runtime.NumGoroutine())
}

// The pipeline machinery must still work after a recovered panic.
func TestMap_UsableAfterPanic(t *testing.T) {
	recovered(func() { NewSeqFromSlice(makeSlice(100), 4).Map(func(v int) int { panic("x") }).ToSlice() })
	recovered(func() { NewSeqFromSlice(makeSlice(100), 4).FlatMap(func(v int) Seq[int] { panic("x") }).ToSlice() })
	got := NewSeqFromSlice(makeSlice(100), 4).Map(func(v int) int { return v + 1 }).Reduce(sum)
	assert.Equal(t, 5050, got)
}

// FlatMap is lazy: neither the source nor the mapper is touched before the first Next().
func TestFlatMap_SequentialIsLazy(t *testing.T) {
	var calls atomic.Int64
	s := NewSeqFromSlice(makeSlice(10)).FlatMap(func(v int) Seq[int] {
		calls.Add(1)
		return SeqOf(v, v)
	})
	assert.Equal(t, int64(0), calls.Load(), "mapper must not run at construction")
	s.Next()
	assert.Equal(t, int64(1), calls.Load())
}

// A panic in the first mapper call fires on consumption, not at FlatMap().
func TestFlatMap_FirstMapperPanicFiresOnConsumption(t *testing.T) {
	var s Seq[int]
	assert.Nil(t, recovered(func() {
		s = NewSeqFromSlice(makeSlice(10)).FlatMap(func(v int) Seq[int] { panic("first") })
	}))
	assert.Equal(t, "first", recovered(func() { s.Next() }))
}

// The result of a sequential FlatMap can be made parallel; no element may be lost or duplicated.
func TestFlatMap_SequentialResultThenParallel(t *testing.T) {
	const n = 2000
	for _, parallelism := range []int{2, 4, 8} {
		runWithTimeout(t, func() {
			got := NewSeqFromSlice(makeSlice(n)).FlatMap(func(v int) Seq[int] {
				return NewSeqFromSlice([]int{v, v + n, v + 2*n})
			}).Parallel(parallelism).ToSlice()
			assert.Len(t, got, 3*n, "parallelism=%d", parallelism)
			seen := make(map[int]int, len(got))
			for _, v := range got {
				seen[v]++
			}
			for i := 0; i < 3*n; i++ {
				assert.Equal(t, 1, seen[i], "value %d parallelism=%d", i, parallelism)
			}
		})
	}
}

func TestFlatMap_SequentialEmptyAndZeroChunks(t *testing.T) {
	got := NewSeqFromSlice(makeSlice(10)).FlatMap(func(v int) Seq[int] {
		if v%2 == 0 {
			return Seq[int]{}
		}
		return SeqOf(v)
	}).ToSlice()
	assert.Equal(t, []int{1, 3, 5, 7, 9}, got)
}

// Mappers that return zero-value sequences must not lose elements when the result is made parallel.
func TestFlatMap_SequentialResultThenParallelWithZeroChunks(t *testing.T) {
	const n = 2000
	for _, parallelism := range []int{2, 8} {
		runWithTimeout(t, func() {
			for i := 0; i < 50; i++ {
				got := NewSeqFromSlice(makeSlice(n)).FlatMap(func(v int) Seq[int] {
					if v%2 == 0 {
						return Seq[int]{}
					}
					return NewSeqFromSlice([]int{v, v + n})
				}).Parallel(parallelism).ToSlice()
				assert.Len(t, got, n, "parallelism=%d", parallelism)
			}
		})
	}
}

// Many workers racing on a tiny, quickly exhausted source must return each element exactly once.
func TestFlatMap_SequentialResultThenParallelExhaustion(t *testing.T) {
	runWithTimeout(t, func() {
		for i := 0; i < 500; i++ {
			got := NewSeqFromSlice(makeSlice(3)).FlatMap(func(v int) Seq[int] {
				return SeqOf(v)
			}).Parallel(16).ToSlice()
			assert.ElementsMatch(t, []int{0, 1, 2}, got)
		}
	})
}

// A chunk that is longer than one element must be consumed completely before the next one is fetched,
// including when several workers read it at the same time.
func TestFlatMap_SequentialResultThenParallelLongChunks(t *testing.T) {
	runWithTimeout(t, func() {
		got := NewSeqFromSlice(makeSlice(5)).FlatMap(func(v int) Seq[int] {
			return NewSeqFromSlice(makeSlice(1000))
		}).Parallel(8).Count()
		assert.Equal(t, int64(5000), int64(got))
	})
}
