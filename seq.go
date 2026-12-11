// Copyright 2023 Les Voronin <me@ovoronin.info>
// SPDX-License-Identifier: MIT

package seqs

import (
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
)

// Seq is the sequence of elements supporting sequential and parallel aggregate operations.
// Operations on sequences are composed into a sequence pipeline. The pipeline consists of a source (which can be a slice,
// channel or any Producer), zero or more intermediate operations, which transform a sequence into another sequence
// and a terminal operation, which produces a result or a side effect (such as Count() or ToSlice())
//
// Sequences are lazy. Computation on source data is performed only when the terminal operation is initiated and source
// elements are consumed as needed
//
// Functions performing intermediate operations must be side effect-free and must not modify the sequence source
type Seq[T any] struct {
	producer    Producer[T]
	parallelism int
}

// isZero returns true for the zero value of Seq, which is treated as an empty sequence
func (t Seq[T]) isZero() bool {
	return t.producer == nil
}

// NewParallelSeq creates a new Seq that will execute operations in parallel manner.
// If parallelism level is not specified, then the parallelism will be set to the number of CPUs.
//
// All operations on the Seq will be performed in parallel. Ordering of elements in the
// resulting Seq is not guaranteed
//
// If the specified parallelism is equal to or less than 1, this will create a sequential Seq.
// Values above MaxGoroutinesFactor*runtime.NumCPU() are capped to that limit, so an untrusted value cannot
// exhaust memory by spawning a huge number of goroutines.
func NewParallelSeq[T any](producer Producer[T], parallelism ...int) Seq[T] {
	var parallelNum int
	if len(parallelism) == 0 {
		parallelNum = runtime.NumCPU()
	} else {
		parallelNum = parallelism[0]
	}
	return Seq[T]{producer: producer, parallelism: boundParallelism(parallelNum)}
}

// MaxGoroutinesFactor limits parallelism to this many goroutines per CPU.
const MaxGoroutinesFactor = 100

func boundParallelism(parallelism int) int {
	if parallelism <= 0 {
		return 1
	}
	if parallelism > MaxGoroutinesFactor*runtime.NumCPU() {
		return MaxGoroutinesFactor * runtime.NumCPU()
	}
	return parallelism
}

// Parallelism returns the number of goroutines used to perform operations on this Seq pipeline
func (t Seq[T]) Parallelism() int {
	if t.parallelism < 1 {
		return 1
	}
	return t.parallelism
}

// Next returns the next element in this Seq or an empty Option if the Seq is exhausted.
func (t Seq[T]) Next() Option[T] {
	if t.isZero() {
		return NoneOf[T]()
	}
	return t.producer()
}

// ToSlice returns a slice of all the elements of this Seq. This is a terminal operation that will execute the
// prepared Seq pipeline. For a parallel Seq the order of the elements is not guaranteed.
func (t Seq[T]) ToSlice() []T {
	result := make([]T, 0)
	t.ForEach(func(value T) {
		result = append(result, value)
	})
	return result
}

// ToSortedSlice returns a slice of all the elements of this Seq. The elements in the resulting slice will be
// ordered according to the provided comparison function.
// This is a terminal operation that will execute the prepared Seq pipeline
func (t Seq[T]) ToSortedSlice(comparator Comparator[T]) []T {
	data := t.ToSlice()
	sort.Slice(data, func(i, j int) bool {
		return comparator(data[i], data[j]) < 0
	})
	return data
}

// Filter returns a new Seq containing elements of this Seq that match the given predicate.
//
// Filter performs the operation lazily. For a parallel Seq the predicate can be called from several goroutines.
func (t Seq[T]) Filter(test Predicate[T]) Seq[T] {
	return Seq[T]{
		parallelism: t.parallelism,
		producer: func() Option[T] {
			for {
				v := t.Next()
				if !v.IsPresent() {
					return v
				}
				if test(v.Value()) {
					return v
				}
			}
		},
	}
}

// Peek returns a new Seq that calls the consumer for each element as it passes through, and then yields the element
// unchanged. It is mostly useful for debugging.
//
// Peek performs the operation lazily. For a parallel Seq the consumer can be called from several goroutines.
func (t Seq[T]) Peek(consumer Consumer[T]) Seq[T] {
	return Seq[T]{
		parallelism: t.parallelism,
		producer: func() Option[T] {
			v := t.Next()
			v.IfPresent(consumer)
			return v
		},
	}
}

// ForEach applies the provided consumer to each element of this Seq. This is a terminal operation.
//
// For a parallel Seq the order of iteration is not guaranteed. The consumer is never called concurrently, so it does
// not need to be thread-safe. If the consumer panics, the first panic is re-raised to the caller.
func (t Seq[T]) ForEach(consumer Consumer[T]) {
	guard := sync.Mutex{}
	catcher := &panicCatcher{}

	var wg sync.WaitGroup

	process := func(v T) {
		guard.Lock()
		defer guard.Unlock()
		consumer(v)
	}

	for i := 0; i < t.Parallelism(); i++ {
		wg.Go(func() {
			defer catcher.catch()
			for v := t.Next(); v.IsPresent(); v = t.Next() {
				if catcher.hasFailed() {
					return
				}
				process(v.Value())
			}
		})
	}

	wg.Wait()
	catcher.rethrow()
}

// First returns the first element of this Seq or an empty Option if the Seq is empty. It consumes that element.
func (t Seq[T]) First() Option[T] {
	return t.Next()
}

// Rest returns a new Seq consisting of all the elements of this Seq except for the first one.
func (t Seq[T]) Rest() Seq[T] {
	return t.Skip(1)
}

// Take returns a new Seq consisting of the first count elements of this Seq. If count is zero or negative the new Seq
// is empty.
//
// The returned Seq keeps a count of the elements taken, so it can be consumed only once: a second terminal operation
// on it sees an exhausted Seq. For a parallel Seq the elements taken are the first ones to be pulled from the source,
// which are not necessarily the first ones in source order.
func (t Seq[T]) Take(count int64) Seq[T] {
	taken := int64(0)
	return NewParallelSeq(
		func() Option[T] {
			if atomic.AddInt64(&taken, 1) > count {
				return NoneOf[T]()
			}
			return t.Next()
		},
		t.Parallelism(),
	)
}

// Skip returns a new Seq consisting of all the elements of this Seq except for the first count elements.
//
// The skipped elements are discarded in source order before any other element is returned. The returned Seq keeps
// state, so it can be consumed only once: a second terminal operation on it sees an exhausted Seq.
func (t Seq[T]) Skip(count int64) Seq[T] {
	var mtx sync.Mutex
	var skipped atomic.Bool
	return NewParallelSeq(
		func() Option[T] {
			if !skipped.Load() {
				mtx.Lock()
				if skipped.Load() {
					mtx.Unlock()
					return t.Next()
				}
				for range count {
					v := t.Next()
					if !v.IsPresent() {
						skipped.Store(true)
						mtx.Unlock()
						return v
					}
				}
				skipped.Store(true)
				mtx.Unlock()
			}
			return t.Next()
		},
		t.Parallelism(),
	)
}

// Reduce combines all elements of the sequence into a single value using reducer, and consumes the sequence.
// If the sequence is empty, the zero value of T is returned. A sequence with a single element returns that element
// without calling reducer.
//
// reducer must be associative, and for a parallel sequence (Parallelism() > 1) also commutative, otherwise the
// result is not deterministic. For a sequential Seq elements are reduced strictly from left to right.
//
// reducer can be called from different goroutines, so it must be safe for concurrent use if it touches any state
// outside its arguments.
//
// Parameters:
//
//	reducer - a function that combines two values into one.
//
// If reducer panics, the first panic is re-raised to the caller.
//
// Reduce consumes the sequence: calling it again on the same Seq returns the zero value.
func (t Seq[T]) Reduce(reducer func(a T, b T) T) T {
	output := make([]*T, t.Parallelism())
	catcher := &panicCatcher{}

	var wg sync.WaitGroup
	for i := 0; i < t.Parallelism(); i++ {
		wg.Go(func() {
			defer catcher.catch()
			vopt := t.Next()
			if vopt.IsPresent() {
				v := vopt.Value()
				output[i] = &v
			} else {
				return
			}
			v := t.Next()
			for v.IsPresent() {
				if catcher.hasFailed() {
					return
				}
				*output[i] = reducer(*output[i], v.Value())
				v = t.Next()
			}
		})
	}

	wg.Wait()
	catcher.rethrow()
	var accum []T
	for _, v := range output {
		if v != nil {
			accum = append(accum, *v)
		}
	}
	if len(accum) == 0 {
		var zero T
		return zero
	}
	var result = accum[0]
	for idx := 1; idx < len(accum); idx++ {
		result = reducer(result, accum[idx])
	}
	return result
}

// Count returns the number of elements in this Seq. This is a terminal operation.
func (t Seq[T]) Count() int64 {
	return t.Accumulate(int64(0), func(a int64, b T) int64 {
		return a + 1
	})
}

// AnyMatch returns true if any of the sequence elements matches the provided predicate. This is a terminal operation.
//
// The Seq may be only partially consumed once a match is found. For a parallel Seq the predicate can be called from
// several goroutines. If the predicate panics, the first panic is re-raised to the caller.
func (t Seq[T]) AnyMatch(test Predicate[T]) bool {
	found := atomic.Bool{}
	catcher := &panicCatcher{}

	var wg sync.WaitGroup
	for i := 0; i < t.Parallelism(); i++ {
		wg.Go(func() {
			defer catcher.catch()
			v := t.Next()
			for v.IsPresent() {
				if catcher.hasFailed() {
					return
				}
				if found.Load() {
					break
				}
				if test(v.Value()) {
					found.Store(true)
					return
				}
				v = t.Next()
			}
		})
	}

	wg.Wait()
	catcher.rethrow()
	return found.Load()
}

// AllMatch returns true if all the sequence elements match the provided predicate. It returns true for an empty Seq.
// This is a terminal operation.
//
// The Seq may be only partially consumed once an element that does not match is found. For a parallel Seq the
// predicate can be called from several goroutines. If the predicate panics, the first panic is re-raised to the
// caller.
func (t Seq[T]) AllMatch(test Predicate[T]) bool {
	return !t.AnyMatch(func(e T) bool {
		return !test(e)
	})
}

// Ordered returns a sequential Seq whose elements are sorted using the comparator.
//
// Unlike most intermediate operations, Ordered is not lazy: sorting needs every element, so the whole sequence is
// consumed and sorted immediately when Ordered is called, and the comparator runs at that point. The returned Seq
// reads from the sorted result, which is held in memory. It is always sequential, regardless of the parallelism of
// the receiver, so that the order is kept; call Parallel() on the result to process it with several goroutines (the
// order in which elements are then seen is no longer guaranteed).
//
// Because the receiver is consumed, it must not be used again after calling Ordered.
func (t Seq[T]) Ordered(comparator Comparator[T]) Seq[T] {
	return NewSeqFromSlice(t.ToSortedSlice(comparator), 1)
}

// Parallel creates a new Seq with a parallel pipeline and a number of goroutines equal to the provided parallelism
// value. If parallelism is not provided it is set to the number of CPU cores. A value of 1 or less gives a sequential
// Seq.
//
// If the new parallelism is equal to the parallelism of this Seq, then this Seq is returned unchanged. Otherwise the
// new Seq reads from the same source, so this Seq must not be used afterwards.
func (t Seq[T]) Parallel(parallelism ...int) Seq[T] {
	if len(parallelism) == 0 {
		parallelism = []int{runtime.NumCPU()}
	}
	if parallelism[0] == t.Parallelism() {
		return t
	}
	return NewParallelSeq(t.producer, parallelism...)
}

// Sequential creates a new Seq with a sequential pipeline that reads from the same source as this Seq. If this Seq is
// already sequential it is returned unchanged. Use it before operations whose result depends on source order, such
// as ToMap with MergeFirst or ToMultiMap.
//
// Elements that a parallel pipeline has already consumed are not seen again, and the order of the remaining elements
// is whatever the source produces.
func (t Seq[T]) Sequential() Seq[T] {
	if t.Parallelism() == 1 {
		return t
	}
	return NewParallelSeq(t.producer, 1)
}

// TODO:
// Partition Seq[T] -> Seq[Seq[T]]
// SinkToChannel(chan)
