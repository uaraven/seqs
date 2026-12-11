// Copyright 2023 Les Voronin <me@ovoronin.info>
// SPDX-License-Identifier: MIT

package seqs

import (
	"math"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// Accumulate used atomic.Value.CompareAndSwap, which panics when the accumulator type is not comparable.
func TestAccumulate_NonComparableAccumulator(t *testing.T) {
	inSubprocess(t, 20*time.Second, func(t *testing.T) {
		for _, parallelism := range []int{1, 4} {
			result := NewSeqFromSlice(makeSlice(100), parallelism).Accumulate([]int{}, func(a []int, b int) []int {
				return append(a, b)
			})
			assert.ElementsMatch(t, makeSlice(100), result, "parallelism=%d", parallelism)
		}

		result := NewSeqFromSlice([]string{"a", "b", "c"}, 3).Accumulate(map[string]int{}, func(a map[string]int, b string) map[string]int {
			a[b] = len(b)
			return a
		})
		assert.Equal(t, map[string]int{"a": 1, "b": 1, "c": 1}, result)
	})
}

// atomic.Value.Store panics when storing a nil interface value.
func TestAccumulate_NilInterfaceInitialValue(t *testing.T) {
	inSubprocess(t, 20*time.Second, func(t *testing.T) {
		var initial any
		for _, parallelism := range []int{1, 4} {
			result := NewSeqFromSlice(makeSlice(101), parallelism).Accumulate(initial, func(a any, b int) any {
				if a == nil {
					return b
				}
				return a.(int) + b
			})
			assert.Equal(t, 5050, result, "parallelism=%d", parallelism)
		}

		var initialErr error
		err := NewSeqFromSlice(makeSlice(3), 1).Accumulate(initialErr, func(a error, b int) error { return a })
		assert.NoError(t, err)
	})
}

// atomic.Value panics if the dynamic type of the stored value changes ("inconsistently typed value").
func TestAccumulate_AccumulatorChangesDynamicType(t *testing.T) {
	inSubprocess(t, 20*time.Second, func(t *testing.T) {
		result := NewSeqFromSlice(makeSlice(101), 1).Accumulate(any(0), func(a any, b int) any {
			switch v := a.(type) {
			case int:
				return int64(v + b)
			default:
				return v.(int64) + int64(b)
			}
		})
		assert.Equal(t, int64(5050), result)
	})
}

// With a NaN accumulator CompareAndSwap compares NaN == NaN, which is never true, so the CAS loop spins forever.
func TestAccumulate_NaNAccumulatorDoesNotLivelock(t *testing.T) {
	inSubprocess(t, 5*time.Second, func(t *testing.T) {
		for _, parallelism := range []int{1, 4} {
			result := NewSeqFromSlice(makeSlice(10), parallelism).Accumulate(math.NaN(), func(a float64, b int) float64 {
				return a + float64(b)
			})
			assert.True(t, math.IsNaN(result), "parallelism=%d", parallelism)
		}
	})
}

// When the CAS fails, the reducer used to be run again for the same element, so reducers with side effects
// were executed more than once per element and the call count exceeded the number of elements.
func TestAccumulate_ReducerCalledOncePerElement(t *testing.T) {
	const elements = 2000
	for _, parallelism := range []int{2, 4, 8, 32} {
		var calls atomic.Int64
		result := NewSeqFromSlice(makeSlice(elements), parallelism).Accumulate(int64(0), func(a int64, b int) int64 {
			calls.Add(1)
			runtime.Gosched() // widen the window so concurrent workers conflict
			return a + int64(b)
		})
		assert.EqualValues(t, elements*(elements-1)/2, result, "parallelism=%d", parallelism)
		assert.EqualValues(t, elements, calls.Load(), "reducer must be called exactly once per element, parallelism=%d", parallelism)
	}
}

// The reducer must never run concurrently with itself, otherwise reducers that mutate the accumulator are unsafe.
func TestAccumulate_ReducerIsNotRunConcurrently(t *testing.T) {
	var running, overlaps atomic.Int64
	NewSeqFromSlice(makeSlice(2000), 8).Accumulate(0, func(a int, b int) int {
		if running.Add(1) > 1 {
			overlaps.Add(1)
		}
		runtime.Gosched()
		running.Add(-1)
		return a + b
	})
	assert.EqualValues(t, 0, overlaps.Load(), "reducer calls overlapped")
}

// recovered runs f and returns the value f panicked with (nil if it did not panic).
func recovered(f func()) (p any) {
	defer func() { p = recover() }()
	f()
	return nil
}

// A panic in the reducer happens on a worker goroutine, where the caller cannot recover it. Accumulate must
// re-panic on the caller's goroutine with the original value, and must not deadlock or kill the process.
func TestAccumulate_ReducerPanicIsPropagatedToCaller(t *testing.T) {
	for _, parallelism := range []int{1, 2, 8} {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), parallelism).Accumulate(0, func(a, b int) int {
					if b == 500 {
						panic("boom")
					}
					return a + b
				})
			})
			assert.Equal(t, "boom", p, "parallelism=%d", parallelism)
		})
	}
}

// The panic value must be passed through unchanged, whatever its type.
func TestAccumulate_ReducerPanicValueIsPreserved(t *testing.T) {
	err := assert.AnError
	p := recovered(func() {
		NewSeqFromSlice(makeSlice(10), 1).Accumulate(0, func(a, b int) int { panic(err) })
	})
	assert.Same(t, err, p)
}

// Every worker may panic at once. Accumulate must still return control to the caller, with a panic.
func TestAccumulate_AllWorkersPanic(t *testing.T) {
	for _, parallelism := range []int{2, 8, 32} {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), parallelism).Accumulate(0, func(a, b int) int { panic("always") })
			})
			assert.Equal(t, "always", p, "parallelism=%d", parallelism)
		})
	}
}

// The mutex must be released when the reducer panics, otherwise the other workers block forever on Lock and
// wg.Wait never returns.
func TestAccumulate_ReducerPanicDoesNotLeaveMutexLocked(t *testing.T) {
	for _, parallelism := range []int{2, 8} {
		var calls atomic.Int64
		runWithTimeout(t, func() {
			recovered(func() {
				NewSeqFromSlice(makeSlice(1000), parallelism).Accumulate(0, func(a, b int) int {
					calls.Add(1)
					if b == 0 {
						panic("first element")
					}
					return a + b
				})
			})
		})
		// Other workers stop early once one has panicked, so the exact count is timing dependent.
		assert.GreaterOrEqual(t, calls.Load(), int64(1), "parallelism=%d", parallelism)
	}
}

// A successful Accumulate after a failed one must not be affected by it (no shared or leaked state).
func TestAccumulate_UsableAfterPanic(t *testing.T) {
	recovered(func() {
		NewSeqFromSlice(makeSlice(10), 4).Accumulate(0, func(a, b int) int { panic("x") })
	})
	assert.Equal(t, 45, NewSeqFromSlice(makeSlice(10), 4).Accumulate(0, func(a, b int) int { return a + b }))
}

// Count is built on Accumulate and has no reducer of its own that can panic, but a panicking upstream stage that runs
// on the Accumulate worker (sequential Map) must surface to the caller too.
func TestAccumulate_UpstreamPanicIsPropagated(t *testing.T) {
	runWithTimeout(t, func() {
		p := recovered(func() {
			NewSeqFromSlice(makeSlice(10), 1).Map(func(v int) int {
				if v == 3 {
					panic("mapper")
				}
				return v
			}).Accumulate(0, func(a, b int) int { return a + b })
		})
		assert.Equal(t, "mapper", p)
	})
}

func TestAccumulate_Basics(t *testing.T) {
	for _, parallelism := range []int{1, 4, 16} {
		assert.Equal(t, 15, NewSeqFromSlice([]int{1, 2, 3, 4, 5}, parallelism).Accumulate(0, func(a, b int) int { return a + b }))
		assert.Equal(t, 7, NewSeqFromSlice([]int{}, parallelism).Accumulate(7, func(a, b int) int { return a + b }))
	}
	assert.Equal(t, 7, Seq[int]{}.Accumulate(7, func(a, b int) int { return a + b }))
}

// Count is built on Accumulate. These guard its result under heavy contention.
func TestCount_ExactUnderContention(t *testing.T) {
	for _, parallelism := range []int{1, 2, 8, 32} {
		runWithTimeout(t, func() {
			assert.EqualValues(t, 100000, NewSeqFromSlice(makeSlice(100000), parallelism).Count(), "parallelism=%d", parallelism)
		})
	}
	assert.EqualValues(t, 0, NewSeqFromSlice([]int{}, 4).Count())
	assert.EqualValues(t, 0, Seq[int]{}.Count())
}

// Count must not invoke the user-visible pipeline more than once per element.
func TestCount_EvaluatesEachElementOnce(t *testing.T) {
	var seen atomic.Int64
	n := NewSeqFromSlice(makeSlice(5000), 8).Peek(func(int) { seen.Add(1) }).Count()
	assert.EqualValues(t, 5000, n)
	assert.EqualValues(t, 5000, seen.Load())
}

func mod10(v int) int { return v % 10 }
func ident(v int) int { return v }

// Panics in any of the callbacks must reach the caller, not kill the process or hang it.
func TestToMap_CallbackPanicIsPropagatedToCaller(t *testing.T) {
	for _, parallelism := range []int{1, 2, 8} {
		for name, call := range map[string]func(s Seq[int]){
			"key": func(s Seq[int]) {
				s.ToMap(func(v int) int {
					if v == 500 {
						panic("key")
					}
					return v
				}, ident, MergeFirst)
			},
			"value": func(s Seq[int]) {
				s.ToMap(ident, func(v int) int {
					if v == 500 {
						panic("value")
					}
					return v
				}, MergeFirst)
			},
			// mergeFunc runs while the map lock is held
			"merge": func(s Seq[int]) {
				s.ToMap(mod10, ident, func(k, a, b int) int { panic("merge") })
			},
		} {
			runWithTimeout(t, func() {
				p := recovered(func() { call(NewSeqFromSlice(makeSlice(1000), parallelism)) })
				assert.Equal(t, name, p, "%s parallelism=%d", name, parallelism)
			})
		}
	}
}

func TestToMultiMap_CallbackPanicIsPropagatedToCaller(t *testing.T) {
	for _, parallelism := range []int{1, 2, 8} {
		for name, call := range map[string]func(s Seq[int]){
			"key": func(s Seq[int]) {
				s.ToMultiMap(func(v int) int {
					if v == 500 {
						panic("key")
					}
					return v
				}, ident)
			},
			"value": func(s Seq[int]) {
				s.ToMultiMap(ident, func(v int) int {
					if v == 500 {
						panic("value")
					}
					return v
				})
			},
		} {
			runWithTimeout(t, func() {
				p := recovered(func() { call(NewSeqFromSlice(makeSlice(1000), parallelism)) })
				assert.Equal(t, name, p, "%s parallelism=%d", name, parallelism)
			})
		}
	}
}

// Every worker panics at once: still exactly one panic reaches the caller.
func TestToMap_AllWorkersPanic(t *testing.T) {
	runWithTimeout(t, func() {
		p := recovered(func() {
			NewSeqFromSlice(makeSlice(1000), 8).ToMap(func(int) int { panic("always") }, ident, MergeFirst)
		})
		assert.Equal(t, "always", p)
	})
}

// A failed call must not poison later ones, and the happy path must stay correct in parallel.
func TestToMap_ToMultiMap_UsableAfterPanic(t *testing.T) {
	recovered(func() {
		NewSeqFromSlice(makeSlice(100), 4).ToMap(mod10, ident, func(k, a, b int) int { panic("x") })
	})
	m := NewSeqFromSlice(makeSlice(100), 4).ToMap(mod10, func(int) int { return 1 }, func(k, a, b int) int { return a + b })
	assert.Len(t, m, 10)
	for _, v := range m {
		assert.Equal(t, 10, v)
	}
	mm := NewSeqFromSlice(makeSlice(100), 4).ToMultiMap(mod10, ident)
	assert.Len(t, mm, 10)
	for _, v := range mm {
		assert.Len(t, v, 10)
	}
}

func TestForEach_ConsumerPanicIsPropagatedToCaller(t *testing.T) {
	for _, parallelism := range []int{1, 2, 8} {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), parallelism).ForEach(func(v int) {
					if v == 500 {
						panic("consumer")
					}
				})
			})
			assert.Equal(t, "consumer", p, "parallelism=%d", parallelism)
		})
	}
}

func TestForEach_ConsumerPanicOnFirstElementDoesNotDeadlock(t *testing.T) {
	for range 50 {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), 8).ForEach(func(int) { panic("always") })
			})
			assert.Equal(t, "always", p)
		})
	}
}

func TestReduce_ReducerPanicIsPropagatedToCaller(t *testing.T) {
	for _, parallelism := range []int{1, 2, 8} {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), parallelism).Reduce(func(a, b int) int {
					if b == 500 || a == 500 {
						panic("reducer")
					}
					return a + b
				})
			})
			assert.Equal(t, "reducer", p, "parallelism=%d", parallelism)
		})
	}
}

func TestReduce_AllReducersPanicDoesNotDeadlock(t *testing.T) {
	for range 50 {
		runWithTimeout(t, func() {
			p := recovered(func() {
				NewSeqFromSlice(makeSlice(1000), 8).Reduce(func(a, b int) int { panic("always") })
			})
			assert.Equal(t, "always", p)
		})
	}
}

// Each worker gets exactly one element (a barrier makes them all call Next before any gets an answer), so the workers
// never call the reducer and the panic can only come from the collector's merge step.
func TestReduce_CollectorPanicDoesNotDeadlock(t *testing.T) {
	const n = 4
	for range 50 {
		runWithTimeout(t, func() {
			var calls atomic.Int64
			ready := make(chan struct{})
			seq := NewParallelSeq(func() Option[int] {
				i := calls.Add(1)
				if i == n {
					close(ready)
				}
				<-ready
				// the first n calls are the workers' first calls, all of which precede any second call
				if i <= n {
					return SomeOf(int(i))
				}
				return NoneOf[int]()
			}, n)
			p := recovered(func() {
				seq.Reduce(func(a, b int) int { panic("merge") })
			})
			assert.Equal(t, "merge", p)
		})
	}
}

func TestForEach_Reduce_UsableAfterPanic(t *testing.T) {
	recovered(func() { NewSeqFromSlice(makeSlice(100), 4).ForEach(func(int) { panic("x") }) })
	recovered(func() { NewSeqFromSlice(makeSlice(100), 4).Reduce(func(a, b int) int { panic("x") }) })
	var n atomic.Int64
	NewSeqFromSlice(makeSlice(100), 4).ForEach(func(int) { n.Add(1) })
	assert.EqualValues(t, 100, n.Load())
	assert.Equal(t, 4950, NewSeqFromSlice(makeSlice(100), 4).Reduce(func(a, b int) int { return a + b }))
}
