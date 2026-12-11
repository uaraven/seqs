package seqs

import (
	"sync"
	"sync/atomic"
)

// Not returns a new predicate that inverts the provided predicate function
func Not[T any](p Predicate[T]) Predicate[T] {
	return func(value T) bool {
		return !p(value)
	}
}

type panicCatcher struct {
	panicSync  sync.Once
	failed     atomic.Bool
	panicValue any
}

func (p *panicCatcher) catch() {
	recovered := recover()
	if recovered != nil {
		p.panicSync.Do(func() {
			p.panicValue = recovered
			p.failed.Store(true)
		})
	}
}

func (p *panicCatcher) hasFailed() bool {
	return p.failed.Load()
}

func (p *panicCatcher) rethrow() {
	if p.failed.Load() {
		panic(p.panicValue)
	}
}
