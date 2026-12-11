// Copyright 2023 Les Voronin <me@ovoronin.info>
// SPDX-License-Identifier: MIT

package seqs

import (
	"runtime"
	"sync"
)

func sequentialMap[T any, U any](input Seq[T], mapper func(T) U) Seq[U] {
	return NewParallelSeq(
		func() Option[U] {
			v := input.Next()
			return v.Map(mapper)
		}, input.Parallelism(),
	)
}

// lazyWorkers returns a producer that starts n worker goroutines on the first call and hands
// their results to the consumer.
//
// Each worker calls work, which pulls from the upstream and passes results to emit. emit returns
// false when the consumer has been abandoned, and work must then return.
//
// There is no Close API, so abandonment is detected by garbage collection: once the returned
// producer is unreachable, the workers are told to stop and the upstream is no longer read.
//
// If work panics in any worker, the first panic value is recorded and the other workers stop at their next emit.
// The panic is re-raised by the producer call that observes the end of the output, which runs on the consumer's
// goroutine, so the caller can recover it. Results that were already emitted are delivered first.
func lazyWorkers[U any](n int, work func(emit func(U) bool)) Producer[U] {
	type state struct{ once sync.Once }
	st := &state{}
	output := make(chan U)
	done := make(chan struct{})
	catcher := &panicCatcher{}
	// The cleanup must not capture st (or anything referencing it), otherwise it never runs.
	runtime.AddCleanup(st, func(d chan struct{}) { close(d) }, done)

	emit := func(u U) bool {
		if catcher.hasFailed() {
			return false
		}
		select {
		case output <- u:
			return true
		case <-done:
			return false
		}
	}
	start := func() {
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				defer catcher.catch()
				work(emit)
			})
		}
		go func() {
			wg.Wait()
			close(output)
		}()
	}

	return func() Option[U] {
		st.once.Do(start)
		u, ok := <-output
		if !ok {
			catcher.rethrow()
			return NoneOf[U]()
		}
		return SomeOf(u)
	}
}

func parallelMap[T any, U any](input Seq[T], mapper func(T) U) Seq[U] {
	n := input.Parallelism()
	return NewParallelSeq(lazyWorkers(n, func(emit func(U) bool) {
		for v := input.Next(); v.IsPresent(); v = input.Next() {
			if !emit(mapper(v.Value())) {
				return
			}
		}
	}), n)
}

// chunkSource combines the source and it's validity flag
// and provides operations that may change both
type chunkSource[T any] struct {
	source      Seq[T]
	sourceValid bool
}

type sourceProvider[T any] func() Option[Seq[T]]

func emptyChunkSource[T any]() *chunkSource[T] {
	return &chunkSource[T]{
		source:      EmptySeq[T](),
		sourceValid: false,
	}
}

func (cs *chunkSource[T]) updateChunkSourceIfNotValid(srcProvider sourceProvider[T]) bool {
	if !cs.sourceValid {
		subchunk, srcValid := srcProvider().Unwrap()
		cs.source = subchunk
		cs.sourceValid = srcValid
	}
	return cs.sourceValid
}

func (cs *chunkSource[T]) updateChunkSource(srcProvider sourceProvider[T]) bool {
	subchunk, srcValid := srcProvider().Unwrap()
	cs.source = subchunk
	cs.sourceValid = srcValid
	return cs.sourceValid
}

func (cs *chunkSource[T]) isEmpty() bool {
	return cs.source.isZero()
}

func (cs *chunkSource[T]) next() Option[T] {
	return cs.source.Next()
}

func sequentialFlatMap[T any, U any](input Seq[T], mapper func(T) Seq[U]) Seq[U] {
	chunkSeq := sequentialMap(input, mapper)
	fetchMtx := sync.Mutex{}

	fetchNext := func(src *chunkSource[U]) (Option[U], bool) {
		if src.isEmpty() {
			src.updateChunkSource(chunkSeq.Next)
			return NoneOf[U](), false
		}
		item, valid := src.next().Unwrap()
		if valid {
			return SomeOf(item), true
		} else {
			src.updateChunkSource(chunkSeq.Next)
			return NoneOf[U](), false
		}
	}

	src := emptyChunkSource[U]()

	return NewParallelSeq(
		func() Option[U] {
			fetchMtx.Lock()
			defer fetchMtx.Unlock()
			for {
				if !src.updateChunkSourceIfNotValid(chunkSeq.Next) {
					// source has no more items
					return NoneOf[U]()
				}
				if item, ok := fetchNext(src); ok {
					return item
				}
			}
		}, input.Parallelism(),
	)
}

func parallelFlatMap[T any, U any](input Seq[T], mapper func(T) Seq[U]) Seq[U] {
	n := input.Parallelism()
	return NewParallelSeq(lazyWorkers(n, func(emit func(U) bool) {
		for v := input.Next(); v.IsPresent(); v = input.Next() {
			u := mapper(v.Value())
			if u.isZero() {
				continue
			}
			for u1 := u.Next(); u1.IsPresent(); u1 = u.Next() {
				if !emit(u1.Value()) {
					return
				}
			}
		}
	}), n)
}
