// Copyright 2023 Les Voronin <me@ovoronin.info>
// SPDX-License-Identifier: MIT

package seqs

import (
	"sync"
)

// Accumulate reduces a sequence to a single value, combining each element of the sequence with a previous value
// of the accumulator
//
// Arguments:
//
//	initial - the initial value of the accumulator
//	reducer - a function that takes the current value of the accumulator and an element of the sequence and returns the new value of the accumulator. If reducer panics, the first panic will be re-raised to the caller
//
// # Initial value of the accumulator is passed as an argument
//
// With a parallel Seq the reducer is called from several goroutines, one at a time, so it does not need to be
// thread-safe. The order in which the elements reach it is not defined, so the reducer must be associative and
// commutative (for example a sum or a max) for the result to be deterministic. For a sequential Seq elements are
// reduced strictly from left to right.
//
// Note: almost all of the time, you should use Fold instead of Accumulate. Accumulate is provided for backwards compatibility only
func (input Seq[T]) Accumulate[R any](initial R, reducer func(a R, b T) R) R {
	var mtx sync.Mutex
	acc := initial
	var wg sync.WaitGroup
	catcher := &panicCatcher{}

	step := func(v T) {
		mtx.Lock()
		defer mtx.Unlock()
		acc = reducer(acc, v)
	}

	for range input.Parallelism() {
		wg.Go(func() {
			defer catcher.catch()
			for v := input.Next(); v.IsPresent(); v = input.Next() {
				if catcher.hasFailed() {
					return
				}
				step(v.Value())
			}
		})
	}
	wg.Wait()
	catcher.rethrow()
	return acc
}

// Map returns a Seq consisting of the results of applying the given mapping function to the elements for the provided input sequence
//
// Map returns a new Seq and performs the transformation lazily.
//
// If the mapper panics while the sequence is being consumed, the first panic is re-raised to the goroutine that is
// reading the resulting Seq, once the elements already produced have been delivered.
func (input Seq[T]) Map[U any](mapper func(T) U) Seq[U] {
	if input.Parallelism() <= 1 {
		return sequentialMap(input, mapper)
	} else {
		return parallelMap(input, mapper)
	}
}

// FlatMap returns a sequence consisting of the results of replacing each element of the provided input sequence with
// the contents of a mapped sequence produced by applying the provided mapping function to each element.
//
// If a mapped sequence is nil an empty sequence is used, instead.
//
// FlatMap returns a new Seq and performs the transformation lazily.
//
// If the mapper panics while the sequence is being consumed, the first panic is re-raised to the goroutine that is
// reading the resulting Seq, once the elements already produced have been delivered. The same applies to a panic
// raised while reading a sequence returned by the mapper.
func (input Seq[T]) FlatMap[U any](mapper func(T) Seq[U]) Seq[U] {
	if input.Parallelism() <= 1 {
		return sequentialFlatMap(input, mapper)
	} else {
		return parallelFlatMap(input, mapper)
	}
}

// ToMap accumulates sequence elements into a map whose keys and values are the result of the applying the provided
// mapping functions to the input element.
// If the mapping keys contains duplicates then the value mapping function is applied to each element and the results
// are merged using the provided merging function.
//
// Ordering: if the sequence is sequential, elements are processed in source order and mergeFunc receives the value
// that was stored first as its second argument and the new one as the third. If the sequence is parallel
// (Parallelism() > 1), elements are processed in the order in which the workers happen to get to them, so which value
// is "first" and which is "second" is not determined by source order and may differ between runs. In that case
// mergeFunc should be associative and commutative (for example a sum or a max), and MergeFirst and MergeSecond mean
// "the one that arrived first" and "the one that arrived later". Call Sequential() before ToMap if the result must
// depend on source order.
func (input Seq[T]) ToMap[K comparable, V any](keyFunc func(T) K, valueFunc func(T) V, mergeFunc func(K, V, V) V) map[K]V {
	result := make(map[K]V)
	mapLock := sync.Mutex{}
	catcher := &panicCatcher{}

	// mergeFunc is user code and may panic, so the lock must be released with defer
	merge := func(k K, v V) {
		mapLock.Lock()
		defer mapLock.Unlock()
		if l, present := result[k]; present {
			result[k] = mergeFunc(k, l, v)
		} else {
			result[k] = v
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < input.Parallelism(); i++ {
		wg.Go(func() {
			defer catcher.catch()
			u := input.Next()
			for u.IsPresent() {
				if catcher.hasFailed() {
					return
				}
				k := keyFunc(u.Value())
				v := valueFunc(u.Value())
				merge(k, v)
				u = input.Next()
			}
		})
	}

	// collector
	wg.Wait()
	catcher.rethrow()
	return result
}

// MergeFirst is a merge function to be used with ToMap. It always selects the first value.
//
// With a parallel sequence "first" means the value that was added to the map first, which is not necessarily the one
// that comes first in the source. Use Sequential() if source order matters.
func MergeFirst[K comparable, V any](key K, value1 V, value2 V) V {
	return value1
}

// MergeSecond is a merge function to be used with ToMap. It always selects the second value.
//
// With a parallel sequence "second" means the value that was added to the map later, which is not necessarily the one
// that comes later in the source. Use Sequential() if source order matters.
func MergeSecond[K comparable, V any](key K, value1 V, value2 V) V {
	return value2
}

// ToMultiMap accumulates sequence elements into the map using the provider key and value mapping functions.
// Result is a map from the key to the slice of values. If multiple sequence elements map to the same
// key, the values will be appended to a slice mapped to the key.
//
// Ordering: if the sequence is sequential, the values in each slice are in source order. If the sequence is parallel
// (Parallelism() > 1), the order of the values inside each slice is not determined and may differ between runs; only
// the set of values for each key is guaranteed. Call Sequential() before ToMultiMap if the order matters.
func (input Seq[T]) ToMultiMap[K comparable, V any](keyFunc func(T) K, valueFunc func(T) V) map[K][]V {
	result := make(map[K][]V)
	catcher := &panicCatcher{}
	mapLock := sync.Mutex{}

	var wg sync.WaitGroup
	for i := 0; i < input.Parallelism(); i++ {
		wg.Go(func() {
			defer catcher.catch()
			u := input.Next()
			for u.IsPresent() {
				if catcher.hasFailed() {
					return
				}
				k := keyFunc(u.Value())
				v := valueFunc(u.Value())
				mapLock.Lock()
				if l, present := result[k]; present {
					result[k] = append(l, v)
				} else {
					result[k] = []V{v}
				}
				mapLock.Unlock()
				u = input.Next()
			}
		})
	}

	// collector
	wg.Wait()
	catcher.rethrow()
	return result
}
