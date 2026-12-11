// Copyright 2023 Les Voronin <me@ovoronin.info>
// SPDX-License-Identifier: MIT

package seqs

import (
	"github.com/stretchr/testify/assert"
	"strconv"
	"testing"
)

func TestOptionApply(t *testing.T) {
	o := SomeOf(10)
	o.Apply(func(value int) {
		assert.Equal(t, 10, value)
	}, func() {
		assert.Fail(t, "Should not be called")
	})
}

func TestEmptyOptionApply(t *testing.T) {
	o := NoneOf[int]()
	o.Apply(func(value int) {
		assert.Fail(t, "Should not be called")
	}, func() {
	})
}

func TestFoldOption(t *testing.T) {
	o := SomeOf(10)
	r := o.Fold(func(value int) string {
		return strconv.Itoa(value)
	}, func() string {
		return "none"
	})
	assert.Equal(t, "10", r)
}

func TestFoldEmptyOption(t *testing.T) {
	o := NoneOf[int]()
	r := o.Fold(func(value int) string {
		return strconv.Itoa(value)
	}, func() string {
		return "none"
	})
	assert.Equal(t, "none", r)
}

func TestMapOptionPresent(t *testing.T) {
	o := SomeOf(10)
	om := o.Map(func(t int) string {
		return strconv.Itoa(t)
	})

	assert.True(t, om.IsPresent())
	assert.Equal(t, "10", om.Value())
	assert.Equal(t, "10", om.OrElse("20"))
}

func TestMapOptionNone(t *testing.T) {
	o := NoneOf[int]()
	om := o.Map(func(t int) string {
		return strconv.Itoa(t)
	})

	assert.False(t, om.IsPresent())
	assert.Equal(t, "20", om.OrElse("20"))
	assert.Equal(t, "", om.Value())
}

func TestOptionSomeToSeq(t *testing.T) {
	o := SomeOf(10)
	s := o.ToSeq().ToSlice()

	assert.Len(t, s, 1)
	containsAll(t, s, 10)
}

func TestOptionNoneToSeq(t *testing.T) {
	o := NoneOf[int]()
	s := o.ToSeq().ToSlice()

	assert.Len(t, s, 0)
}

// Nil functions are not checked: they panic only when the branch that calls them is taken.
func TestOption_NilFunctionArguments(t *testing.T) {
	some, none := SomeOf(1), NoneOf[int]()

	assert.Panics(t, func() { some.IfPresent(nil) })
	assert.NotPanics(t, func() { none.IfPresent(nil) })

	assert.Panics(t, func() { none.OrElseGet(nil) })
	assert.NotPanics(t, func() { some.OrElseGet(nil) })

	assert.Panics(t, func() { some.Map[string](nil) })
	assert.NotPanics(t, func() { none.Map[string](nil) })

	assert.Panics(t, func() { some.FlatMap[string](nil) })
	assert.NotPanics(t, func() { none.FlatMap[string](nil) })

	assert.Panics(t, func() { some.Apply(nil, func() {}) })
	assert.Panics(t, func() { none.Apply(func(int) {}, nil) })
	assert.NotPanics(t, func() { some.Apply(func(int) {}, nil) })
	assert.NotPanics(t, func() { none.Apply(nil, func() {}) })

	assert.Panics(t, func() { some.Fold(nil, func() string { return "" }) })
	assert.Panics(t, func() { none.Fold(func(int) string { return "" }, nil) })
	assert.NotPanics(t, func() { some.Fold(func(int) string { return "" }, nil) })
	assert.NotPanics(t, func() { none.Fold(nil, func() string { return "" }) })
}
