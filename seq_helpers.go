// Copyright 2023 Les Voronin <me@ovoronin.info>
// SPDX-License-Identifier: MIT

package seqs

import (
	"maps"
	"slices"
)

// EmptySeq creates a new sequence that has no elements
func EmptySeq[T any]() Seq[T] {
	return Seq[T]{
		producer: func() Option[T] {
			return NoneOf[T]()
		},
		parallelism: 1,
	}
}

// SeqOf returns a sequential Seq of provided values
func SeqOf[T any](values ...T) Seq[T] {
	return NewSeq(NewSliceProducer(values))
}

// NewSeq creates a new sequence that executes operations sequentially
func NewSeq[T any](producer Producer[T]) Seq[T] {
	return Seq[T]{producer: producer, parallelism: 1}
}

// NewSeqFromSlice creates a new sequence from the given slice
//
// If optional parallelism value is provided, and it is higher than 1, then the created Seq will perform
// operations in parallel.
func NewSeqFromSlice[T any](source []T, parallelism ...int) Seq[T] {
	if len(parallelism) == 0 {
		parallelism = []int{1}
	}
	return NewParallelSeq(NewSliceProducer(source), parallelism...)
}

// NewSeqFromMapKeys creates a new sequence from the keys of the given map.
//
// The keys are copied into a slice when the sequence is created, so changes made to the map afterwards are not seen
// by the sequence, and the map may be modified safely while the sequence is consumed. The copy needs O(n) memory.
// The order of the keys is not defined.
//
// If optional parallelism value is provided, and it is higher than 1, then the created Seq will perform
// operations in parallel.
func NewSeqFromMapKeys[K comparable, V any](source map[K]V, parallelism ...int) Seq[K] {
	if len(parallelism) == 0 {
		parallelism = []int{1}
	}
	keys := slices.Collect(maps.Keys(source))
	return NewSeqFromSlice(keys, parallelism...)
}

// NewSeqFromMapValues creates a new sequence from the values of the given map.
//
// The values are copied into a slice when the sequence is created, so changes made to the map afterwards are not seen
// by the sequence, and the map may be modified safely while the sequence is consumed. The copy needs O(n) memory.
// The order of the values is not defined.
//
// If optional parallelism value is provided, and it is higher than 1, then the created Seq will perform
// operations in parallel.
func NewSeqFromMapValues[K comparable, V any](source map[K]V, parallelism ...int) Seq[V] {
	if len(parallelism) == 0 {
		parallelism = []int{1}
	}
	values := slices.Collect(maps.Values(source))
	return NewSeqFromSlice(values, parallelism...)
}
