// Copyright 2023 Les Voronin <me@ovoronin.info>
// SPDX-License-Identifier: MIT

package seqs

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSliceProducer_SmallSlices(t *testing.T) {
	for _, n := range []int{0, 1, 2, 5} {
		p := NewSliceProducer(makeSlice(n))
		for i := 0; i < n; i++ {
			v, ok := p().Unwrap()
			assert.True(t, ok, "len %d, call %d", n, i)
			assert.Equal(t, i, v)
		}
		assert.False(t, p().IsPresent(), "len %d", n)
	}
}

func TestSliceProducer_NilSlice(t *testing.T) {
	assert.False(t, NewSliceProducer[int](nil)().IsPresent())
}

func TestSliceProducer_StaysExhausted(t *testing.T) {
	p := NewSliceProducer(makeSlice(2))
	p()
	p()
	for i := 0; i < 1_000_000; i++ {
		if p().IsPresent() {
			t.Fatalf("producer returned a value after exhaustion on call %d", i)
		}
	}
}

// Length must not be truncated to int32: with the old int32 conversion a slice of
// 1<<32+3 elements looked like a slice of 3 elements.
func TestSliceProducer_LengthAboveInt32(t *testing.T) {
	if strconvIntSize() < 64 {
		t.Skip("needs 64-bit int")
	}
	data := make([]struct{}, 1<<32+3) // zero-size elements: no real memory
	p := NewSliceProducer(data)
	for i := 0; i < 10; i++ {
		assert.True(t, p().IsPresent(), "call %d", i)
	}
}

func TestSliceProducer_ConcurrentEachElementOnce(t *testing.T) {
	const n = 10000
	p := NewSliceProducer(makeSlice(n))
	var seen [n]atomic.Int32
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Go(func() {
			for v, ok := p().Unwrap(); ok; v, ok = p().Unwrap() {
				seen[v].Add(1)
			}
			for i := 0; i < 1000; i++ { // keep hammering after exhaustion
				if p().IsPresent() {
					t.Error("value after exhaustion")
				}
			}
		})
	}
	wg.Wait()
	for i := range seen {
		if seen[i].Load() != 1 {
			t.Fatalf("element %d seen %d times", i, seen[i].Load())
		}
	}
}

func strconvIntSize() int { return strconv.IntSize }
