# Code review: findings and fix plan

Review of `github.com/uaraven/seqs`, covering logic errors, race conditions, concurrent behaviour and security.

Notes on confidence:
- Findings 1-2 were **reproduced** by running code.
- Finding 3 is flagged by `go test -race`.
- The rest come from reading the code.
- Most bugs came over from v1. They are not regressions of the v2 rewrite.

Every fix needs a **regression test**. The existing tests never run several matching workers at once, so run new tests with `go test -race -count=20`.

Suggested order: High (1-4), then Medium (5-8), then Low (9-17).

---

## High

- [x] **1. `AnyMatch` / `AllMatch` deadlock when parallelism > 1** (`seq.go:237-270`)
  - **Status:** fixed with a shared `atomic.Bool` and no channel. Regression tests: `TestProducerSeq_AnyMatchParallelNoDeadlock`, `TestProducerSeq_AllMatchParallelNoDeadlock`, `TestProducerSeq_AnyAllMatchEmpty` in `seq_test.go`.
  - **Problem:** the collector reads `output` exactly once. A second matching worker blocks forever on `output <- true`, so `wg.Wait()` never returns. `AllMatch` is built on `AnyMatch`, so it hangs when two or more elements fail the test.
  - **Repro:** `NewSeqFromSlice([]int{1,2,3,4,5,6,7,8}, 4).AnyMatch(func(int) bool { return true })` hangs.
  - **Plan:**
    1. Replace the channel and collector with a shared `found atomic.Bool`.
    2. Each worker loops `for !found.Load()`, calls `Next()`, and on a match does `found.Store(true)` and returns.
    3. After `wg.Wait()`, return `found.Load()`.
  - **Tests:** parallel `AnyMatch` where every element matches. Parallel `AllMatch` where several elements fail. Both with a timeout, and with `-race`.

- [x] **2. `Skip` is wrong in parallel** (`seq.go:165-191`)
  - **Status:** fixed. A mutex lets one worker discard the first `count` elements in source order, and an `atomic.Bool` is re-checked after taking the lock so waiting workers do not skip again. Regression tests in `seq_test.go`: `TestProducerSeq_SkipParallelCount`, `TestProducerSeq_SkipParallelCountOperation`, `TestProducerSeq_SkipSequentialOrder`. Verified with 40 runs of `go test -race -count=5`, including the previously flaky `TestProducerSeq_Rest`.
  - **Problem:** `skipped.Store(true)` runs before the skip loop finishes, so other workers return elements that should have been skipped.
  - **Repro:** `Skip(500)` on 1000 elements at parallelism 8 returned 244 instead of 500.
  - **Plan:**
    1. Use an atomic ticket counter. Each call does `n := atomic.AddInt64(&taken, 1)`.
    2. While `n <= count`, discard the element and draw the next one. Stop if the source is exhausted.
    3. Otherwise return the element.
    4. Alternatively, guard the skip phase with a mutex so all other workers wait for it to finish.
  - **Tests:** `Skip(n).Count()` equals `len - n` for several parallelism values. Also test `Skip` with `count >= len` and `count == 0`.

- [x] **3. `Take` data race and overshoot** (`seq.go:150-161`)
  - **Status:** fixed: `atomic.AddInt64(&taken, 1) > count` is a single atomic check-and-increment. Regression tests in `seq_test.go`: `TestProducerSeq_TakeParallelExactCount`, `TestProducerSeq_TakeConcurrentNextNeverExceedsCount`, plus guards `TestProducerSeq_TakeKeepsReturningNoneAfterCount` and `TestProducerSeq_TakeEdgeCases`. Verified with 30 runs of `go test -race -count=5`.
  - **Problem:** `counter` is read non-atomically and incremented atomically. The check-then-act is not atomic, so parallel workers can return more than `count` elements. `-race` flags it.
  - **Plan:**
    1. Replace the body with `if atomic.AddInt64(&counter, 1) > count { return NoneOf[T]() }; return t.Next()`.
    2. Once the counter passes `count`, keep returning `None`.
    3. Keep `count <= 0` returning an empty sequence.
  - **Tests:** `Take(10)` on 1000 elements at parallelism 8 returns exactly 10, repeated 100 times under `-race`. `Take(0)`. `Take` larger than the source.

- [x] **4. `Accumulate` / `Count` unsound** (`seq_ops.go:15-39`)
  - **Problem:**
    - `atomic.Value.CompareAndSwap` panics for non-comparable `R` (slice, map, or a struct containing one).
    - `Store(nil)` panics when `R` is an interface holding nil.
    - It livelocks forever once a `float64` accumulator becomes NaN.
    - The reducer is re-run on every CAS retry, so side effects repeat.
    - The `output` channel is created and closed but never used.
  - **Plan:**
    1. Replace the CAS loop with a `sync.Mutex` around `acc = reducer(acc, v)`.
    2. Alternatively, keep a per-worker accumulator and merge them at the end. That needs a combiner function, which changes the API, so prefer the mutex.
    3. Remove the unused `output` channel and the `atomic.Value`.
    4. Document that the parallel result is deterministic only for associative and commutative reducers.
  - **Tests:** `Accumulate` with a slice accumulator, a nil-interface initial value, and a NaN float. A reducer-call count equal to the element count.

- [x] **18. `Reduce` dropped results from non-first workers** (`seq.go`)
  - **Status:** fixed. Partial results are now collected from every worker that produced one, and an empty `output[0]` is no longer treated as an empty sequence. Regression tests: `seq_reduce_test.go` (`TestReduce_ResultMatchesSequentialLoop`, `_EveryElementUsedExactlyOnce`, `_ReducerCalledNMinusOneTimes`, `_DegenerateInputs`, `_MinMaxParallel`, `_ConcurrentCallsOnIndependentSeqs`, `_AfterPipelineStages` and others). Verified with `go test -race -count=20 ./...`.
  - **Problem:** the merge started from `output[0]` and returned the zero value when it was nil. Worker 0 can find the source already drained, so results were lost depending on timing.

---

## Medium

- [x] **5. `parallelMap` / `parallelFlatMap` are not lazy and leak goroutines** (`map_support.go:17-57, 87-131`)
  - **Status:** fixed. Shared `lazyWorkers` helper starts workers on first `Next()` (`sync.Once`), the `wg` waiter closes `output`, and workers select on a `done` channel closed by `runtime.AddCleanup` when the consumer is garbage-collected (no Close API added). Tests: `TestParallelMap_LazyStart`, `TestParallelMap_AbandonedDoesNotLeak`. Verified with `go test -race -count=20 ./...`.
  - **Problem:**
    - Workers start inside `Map()` / `FlatMap()`, which contradicts the "lazy" docs. The mapper and upstream `Next()` run even if the result is never consumed.
    - If the consumer stops early (`First`, `Take`, `AnyMatch`), workers block forever on the unbuffered `output <- u`. The `wg.Wait(); allDone <- true` goroutine blocks too, and the source is never released.
    - `close(output)` after the `allDone` select is safe today, but any change that buffers `output` would make the select drop items.
  - **Plan:**
    1. Start the workers lazily on the first `Next()` with a `sync.Once`.
    2. Add a `done` channel. Workers send with `select { case output <- u: case <-done: return }`.
    3. Drop `allDone`. The goroutine that waits on `wg` closes `output`. Consumers receive until the channel is closed.
    4. Seq has no `Close`/`Stop` API, so abandoned sequences can be only partly cleaned up. Decide whether to add one, which is a v2 API addition, or to document it.
  - **Tests:** leak test comparing `runtime.NumGoroutine()` before and after `Map(f).Next()` once. A test that the mapper is not called before the first `Next()`. Existing `Map`/`FlatMap` tests must still pass.

- [x] **6. `NewSeqFromMapKeys` / `NewSeqFromMapValues` leak a goroutine and race with map writes** (`seq_helpers.go:36-62`)
  - **Status:** fixed. Both functions copy the keys or values into a slice at construction and return `NewSeqFromSlice(…)`, so there is no goroutine, no channel, and the map is never read after construction. Tests in `seq_helpers_map_test.go`: `TestNewSeqFromMap_SnapshotAtConstruction`, `_MapWritesDuringConsumption`, `_AbandonedDoesNotLeak`, `_NoGoroutineAtConstruction`, `_EmptyAndNilMaps`, `_ParallelEveryElementOnce`, `_Parallelism`. The old code fails them with `fatal error: concurrent map iteration and map write`. Verified with `go test -race -count=20 -run NewSeqFromMap`. **Remaining:** the snapshot semantics are not yet noted in the doc comments (step 3 of the plan).
  - **Problem:** the goroutine starts eagerly and sends on an unbuffered channel. If the sequence is never fully consumed, it blocks forever and keeps `source` alive. It also iterates the map lazily, so a caller write between construction and consumption causes an unrecoverable "concurrent map iteration and map write".
  - **Plan:**
    1. Snapshot the keys or values into a slice at construction and use `NewSliceProducer`.
    2. This removes the goroutine and the race. The cost is O(n) memory.
    3. Note the snapshot semantics in the doc comment.
  - **Tests:** construct, mutate the map, then consume, under `-race`. A goroutine leak test using `First()`.

- [x] **7. Panics in callbacks crash the process or hang the caller**
  - **Status:** `panicCatcher` is in `utils.go` and is used by `Accumulate`, `Fold`, `ForEach`, `Reduce`, `AnyMatch`/`AllMatch`, `ToMap`, `ToMultiMap` and `lazyWorkers` (`Map`/`FlatMap`). In `lazyWorkers` each worker defers `catch()`, `emit` stops once a worker has failed, and the producer re-raises the panic from the consumer's goroutine when `output` is closed. Tests: `TestReduce_*Panic*` and `TestForEach_Reduce_UsableAfterPanic` in `seq_ops_test.go`; `TestMap_*` and `TestFlatMap_*` in `map_support_test.go` (mapper panic, inner sequence panic, all workers panic, chained stages, workers stop early, no goroutine leak, usable afterwards). Verified with `go test -race -count=20`.
  - **Where:** `lazyWorkers` in `map_support.go` (`Map`, `FlatMap`), `seq.go` (`ForEach`, `Reduce`, `AnyMatch`/`AllMatch`), `seq_ops.go` (`ToMap`, `ToMultiMap`).
  - **Already handled:** `Accumulate` and `Fold` recover in the worker and re-panic on the caller. The sequential path runs on the caller's goroutine, so panics already propagate. `wg.Done()` is no longer an issue: the workers use `wg.Go`, which defers `Done`.
  - **Problem (parallel path only):**
    - A panic in a mapper, predicate, reducer or key/value/merge function inside a worker goroutine cannot be recovered by the caller and kills the program.
    - A panic in a `ForEach` consumer kills the collector goroutine. The workers would then block on `output <-`.
    - A panic in `ToMap`/`ToMultiMap` while `mapLock` is held leaves the lock held.
  - **Policy:** re-panic the first panic value on the caller's goroutine, as `Accumulate` and `Fold` already do. Document it.
  - **Plan:**
    1. Add a small `panicCatcher` helper in `utils.go`: `catch()` (deferred in a worker) keeps the first recovered value and sets an atomic `failed` flag, and `rethrow()` panics with it. Migrate `Accumulate` to it.
    2. Workers check `failed` and exit early, so the other workers stop draining the source.
    3. `AnyMatch`, `Reduce`: catch in the workers (and the collector for `Reduce`), then rethrow after `wg.Wait()`.
    4. `ToMap`, `ToMultiMap`: the same. Compute key and value outside the lock, and put the locked section in a function with `defer Unlock()`.
    5. `ForEach`: run the consumer inside the workers under a mutex and drop the channel and collector. This removes the deadlock class.
    6. `lazyWorkers`: workers `defer catch()` and return. `Next()` re-panics on the caller's goroutine when it sees the closed channel and a recorded panic.
    7. Update the doc comments, including the stale "Reducer must not panic" wording on `Accumulate`.
  - **Tests:** a table over parallelism 1 and 4, with a 5s timeout helper, covering a panicking `Map`, `FlatMap`, `ForEach`, `Reduce`, `AnyMatch`/`AllMatch`, `ToMap` and `ToMultiMap` callback. Each panic must be recoverable by the caller with no deadlock. Also test that several simultaneous panics re-raise exactly one, that the goroutine count does not grow after a recovered panic, and that `ToMap` still works afterwards. Run with `-race -count=20`.

- [x] **8. `NewSliceProducer` integer problems** (`producers.go:42-52`)
  - **Status:** fixed with `atomic.Int64` and `int64(len(data))` (plan step 1). The CAS loop (step 2) was not adopted: wrapping a 64-bit counter needs 2^63 calls, which is unreachable. Regression tests in `producers_test.go`: `TestSliceProducer_SmallSlices`, `_NilSlice`, `_StaysExhausted`, `_LengthAboveInt32` (fails with the old int32 code), `_ConcurrentEachElementOnce`. Verified with `go test -race -count=20 -run SliceProducer` and a full `-race` run.
  - **Problem:**
    - `int32(len(data))` wraps for slices longer than `MaxInt32`.
    - The index is incremented on every call, even after exhaustion. After about 2^31 further calls it goes negative, `idx < len` is true again, and `data[idx]` panics.
  - **Plan:**
    1. Use `atomic.Int64` and compare against `int64(len(data))`.
    2. Better, increment with a CAS loop only while `idx < len`, so the counter never passes `len`.
  - **Tests:** calling the producer many times after exhaustion keeps returning `None`. A table test for empty and single-element slices.

---

## Low

- [x] **9. `NewParallelSeq` mutates the caller's variadic slice** (`seq.go:39-47`)
  - **Status:** fixed: the value is read into a local `parallelNum` and clamped there. Tests in `seq_test.go`: `TestNewParallelSeq_DoesNotMutateCallerSlice`, `TestNewParallelSeq_DefaultAndExtraArguments`, `TestParallelAndNewSeqFromSlice_DoNotMutateCallerSlice`.
  - **Problem:** `parallelism[0] = 1` writes into the caller's slice when they pass `xs...`.
  - **Plan:** read `parallelism[0]` into a local variable and clamp the local.
  - **Tests:** pass a slice containing `0` with `...` and check that it is unchanged afterwards.

- [x] **10. `sequentialFlatMap` is eager, and its state is shared if `.Parallel(n)` is called on the result** (`map_support.go:79-105`)
  - **Status:** fixed. The construction-time `Next()` is gone (starts with no chunk), and the producer body runs under one `sync.Mutex`, so fetching a chunk, reading from it and advancing are a single step. This makes `.Parallel(n)` on the result safe. Only producing the next element is serialized: work done after `FlatMap` still runs in parallel. Tests in `map_support_test.go`: `TestFlatMap_SequentialIsLazy`, `_FirstMapperPanicFiresOnConsumption`, `_SequentialResultThenParallel`, `_SequentialResultThenParallelWithZeroChunks`, `_SequentialResultThenParallelExhaustion`, `_SequentialResultThenParallelLongChunks`, `_SequentialEmptyAndZeroChunks`. Verified with `go test -race -count=20 -run FlatMap`.
  - **Problem:**
    - **Eager (real defect):** it calls `chunkSeq.Next()` at construction, so `FlatMap(f)` reads the first source element and runs the first mapper call immediately. This contradicts the "performs the transformation lazily" doc on `FlatMap`. A panic in the first mapper call also fires at `FlatMap()` instead of at consumption.
    - **Shared state (narrower than first thought):** `sequentialFlatMap` is private and is only called when `Parallelism() <= 1`, so its own use is safe. The returned `Seq` is public, though: `seq.FlatMap(f).Parallel(4)` reuses the same producer, so several workers share the unsynchronized `chunk` and `chunkValid`. This is a data race. It comes from reading the code and has not been reproduced yet. `sequentialMap` keeps no state, so it has no such problem.
  - **Plan:**
    1. Remove the construction-time `Next()` call and start with `chunkValid = false`. The producer loop already fetches a chunk when `!chunkValid`.
    2. Guard the producer body with a `sync.Mutex` so `.Parallel(n)` on the result is safe. Cost: one uncontended lock per element on the sequential path. Cheaper alternative: skip the mutex and document that the result is sequential-only, which leaves the race in place. Decide with the maintainer.
    3. Update the `FlatMap` test that wraps construction in `recovered` (`TestFlatMap_MapperPanicIsPropagatedToCaller`) if it depends on eager behaviour. It should still pass, since the panic then fires on consumption.
  - **Tests:** the mapper is not called before the first `Next()`. A `-race` test running `FlatMap(f).Parallel(4)` and checking the result. Run with `-race -count=20`.

- [x] **11. `ToMap` / `ToMultiMap` ordering semantics are undocumented** (`seq_ops.go:70-142`)
  - **Problem:** with parallelism above 1, `MergeFirst` and `MergeSecond` mean "first or second to arrive", not source order. The order of values inside each `ToMultiMap` slice is non-deterministic.
  - **Status:** documented in the `ToMap`, `ToMultiMap`, `MergeFirst` and `MergeSecond` comments and in the README, with `Sequential()` recommended when order matters.
  - **Plan:** document this in the method comments and the README. Optionally recommend `Sequential()` when ordering matters.

- [x] **12. `Ordered` is eager and resets parallelism** (`seq.go:276`)
  - **Problem:** it collects the whole sequence immediately and returns a sequential `Seq`, although the type docs describe sequences as lazy.
  - **Status:** documented on `Ordered` and in the README (eager, always sequential, consumes the receiver). It was not made lazy.
  - **Plan:** document the behaviour. Making it lazy is optional and would change when the work runs.

- [x] **13. `Take` and `Skip` return one-shot sequences** (`seq.go:150-186`)
  - **Status:** documented on `Take` and `Skip`. A re-iterable design was deliberately not pursued: every `Seq` wraps a consuming producer, so resetting the counters would not make a second pass work.
  - **Problem:** they capture mutable state (`counter`, `skipped`), so a second terminal operation sees the exhausted state.
  - **Plan:** state this in the doc comments. Fixing it properly needs a re-iterable sequence design, which is out of scope.

- [x] **14. Cleanups**
  - **Status:** done except the optional `NewOrderedComparator` change: `Peek` loop removed, `ToMap`/`ToMultiMap` use `sync.Mutex`, and doc comments added to every `Seq` method that lacked one (taken from the old interface and adjusted to the current behaviour: `ForEach` serializes the consumer, `Take`/`Skip` are one-shot, `Sequential` shares the source). `NewOrderedComparator` is unchanged: its `less` argument is user-supplied, so a single call cannot tell "equal" from "greater" without changing the API.
  - **Plan:**
    - Remove the pointless `for { ... return v }` loop in `Peek` (`seq.go:98-109`).
    - Replace `sync.RWMutex` with `sync.Mutex` in `ToMap` and `ToMultiMap`, since only `Lock()` is used.
    - Optionally make `NewOrderedComparator` call `less` once, with a single `<` and `>` check.
    - Re-add the doc comments that were lost from the old `Seq` interface methods onto the `Seq` methods.

- [x] **15. Reducer requirements are undocumented** (`seq.go` `Reduce`, `seq_ops.go` `Accumulate`)
  - **Status:** documented on both `Reduce` and `Accumulate` (associative; commutative when parallel; call serialization differs: `Reduce` may run the reducer concurrently, `Accumulate` one call at a time).
  - **Problem:** parallel `Reduce` and `Accumulate` combine partial results in a non-deterministic order.
  - **Plan:** document that the reducer must be associative and commutative.

- [x] **16. Unbounded goroutines from the `parallelism` value** (`seq.go`, `NewParallelSeq`, `Parallel`, `NewSeqFromSlice`)
  - **Status:** fixed. `boundParallelism` caps the value at `MaxGoroutinesFactor` (100) × `runtime.NumCPU()`; all constructors and `Parallel` go through `NewParallelSeq`. Documented on `NewParallelSeq`. Tests: `TestParallelism_CappedPerCPU`, `TestParallelism_HugeValueStillWorks`.
  - **Problem:** any positive `n` spawns `n` goroutines per terminal operation. An untrusted value such as 1e9 exhausts memory. This is resource exhaustion, not a code-execution or data-exposure issue.
  - **Plan:** cap with something like `min(n, 64*runtime.NumCPU())`, or document that the value must come from trusted configuration. Decide with the maintainer.

- [x] **17. Nil function arguments on `Option` methods panic** (`option.go`)
  - **Status:** verified still valid by running each method with nil arguments: `IfPresent`, `OrElseGet`, `Map` and `FlatMap` panic only when the branch that calls the nil function is taken. `Apply` and `Fold` take two functions and panic in both cases here, because the other function is also nil. Documented on the `Option` type; behaviour unchanged from v1. Locked in by `TestOption_NilFunctionArguments`.
  - **Problem:** `Apply`, `Fold`, `Map` and `FlatMap` panic on a nil function in the branch that is taken. This is inherited from v1.
  - **Plan:** no change needed. Document it, or add explicit nil checks if you want friendlier failures.

---

## Verification checklist (after all fixes)

- [x] `gofmt -l .` prints nothing and `go vet ./...` is clean (verified)
- [x] `go test -race -count=20 ./...` passes (verified, ~177s)
- [x] No goroutine growth in the leak tests (findings 5 and 6)
- [ ] README and doc comments updated for the documentation-only items (11, 12, 13, 15, 16, 17)
- [x] `go mod tidy` leaves `go.mod` unchanged (verified)
