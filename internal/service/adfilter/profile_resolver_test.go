package adfilter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

func TestProfileResolverCachesReadyAndEmpty(t *testing.T) {
	for _, bio := range []string{"  hello 世界\n  ", "", " \t\n "} {
		t.Run(fmt.Sprintf("bio=%q", bio), func(t *testing.T) {
			r, clock := newTestProfileResolver(5 * time.Minute)
			ctx := profileResolverTestContext(t)
			key := profileResolverTestKey(1, 42)
			var calls atomic.Int32
			load := func(context.Context) (string, error) {
				calls.Add(1)
				return bio, nil
			}
			wantBio, wantStatus := bio, ProfileStatusReady
			if strings.TrimSpace(bio) == "" {
				wantBio, wantStatus = "", ProfileStatusEmpty
			}

			assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), wantBio, wantStatus, clock.Now(), false)
			assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), wantBio, wantStatus, clock.Now(), true)
			assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), wantBio, wantStatus, clock.Now(), true)
			if calls.Load() != 1 {
				t.Fatalf("loader calls = %d, want 1", calls.Load())
			}
			r.mu.Lock()
			stored := r.cache[key].snapshot
			r.mu.Unlock()
			if stored.CacheHit {
				t.Fatal("returning a cache hit mutated the stored snapshot")
			}
		})
	}
}

func TestProfileResolverBoundedWhitespaceIsEmpty(t *testing.T) {
	r, clock := newTestProfileResolver(time.Minute)
	ctx := profileResolverTestContext(t)
	key := profileResolverTestKey(1, 42)
	var calls atomic.Int32
	load := func(context.Context) (string, error) {
		calls.Add(1)
		return strings.Repeat(" ", 1024) + "x", nil
	}

	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusEmpty, clock.Now(), false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusEmpty, clock.Now(), true)
	if calls.Load() != 1 {
		t.Fatalf("loader calls = %d, want 1", calls.Load())
	}
}

func TestProfileResolverEmptySuccessTTL(t *testing.T) {
	for _, bio := range []string{"", " \t\n "} {
		t.Run(fmt.Sprintf("bio=%q", bio), func(t *testing.T) {
			r, clock := newTestProfileResolver(5 * time.Second)
			ctx := profileResolverTestContext(t)
			key := profileResolverTestKey(1, 42)
			var calls atomic.Int32
			load := func(context.Context) (string, error) {
				calls.Add(1)
				return bio, nil
			}

			first := r.Resolve(ctx, key, load)
			assertProfileResolverSnapshot(t, first, "", ProfileStatusEmpty, clock.Now(), false)
			clock.Advance(4 * time.Second)
			assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusEmpty, first.FetchedAt, true)
			if calls.Load() != 1 {
				t.Fatalf("loader calls before TTL expiry = %d, want 1", calls.Load())
			}
			clock.Advance(time.Second)
			assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusEmpty, clock.Now(), false)
			if calls.Load() != 2 {
				t.Fatalf("loader calls at exact TTL expiry = %d, want 2", calls.Load())
			}
			assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusEmpty, clock.Now(), true)
			if calls.Load() != 2 {
				t.Fatalf("loader calls after renewed cache hit = %d, want 2", calls.Load())
			}
		})
	}
}

func TestProfileResolverTTLStartsAtCompletion(t *testing.T) {
	r, clock := newTestProfileResolver(5 * time.Second)
	ctx := profileResolverTestContext(t)
	key := profileResolverTestKey(1, 42)
	var calls atomic.Int32
	load := func(context.Context) (string, error) {
		n := calls.Add(1)
		clock.Advance(2 * time.Second)
		return fmt.Sprintf("bio %d", n), nil
	}

	first := r.Resolve(ctx, key, load)
	assertProfileResolverSnapshot(t, first, "bio 1", ProfileStatusReady, clock.Now(), false)
	clock.Advance(4 * time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "bio 1", ProfileStatusReady, first.FetchedAt, true)
	clock.Advance(time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "bio 2", ProfileStatusReady, clock.Now(), false)
	if calls.Load() != 2 {
		t.Fatalf("loader calls = %d, want 2", calls.Load())
	}
}

func TestProfileResolverKeysIncludeBotAndUser(t *testing.T) {
	r, clock := newTestProfileResolver(5 * time.Minute)
	ctx := profileResolverTestContext(t)
	a, b, c := profileResolverTestKey(1, 42), profileResolverTestKey(2, 42), profileResolverTestKey(1, 43)
	var calls atomic.Int32
	load := func(bio string) ProfileLoader {
		return func(context.Context) (string, error) {
			calls.Add(1)
			return bio, nil
		}
	}
	at := clock.Now()
	assertProfileResolverSnapshot(t, r.Resolve(ctx, a, load("a")), "a", ProfileStatusReady, at, false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, b, load("b")), "b", ProfileStatusReady, at, false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, c, load("c")), "", ProfileStatusBudgetExhausted, at, false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, a, load("wrong")), "a", ProfileStatusReady, at, true)
	clock.Advance(time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, c, load("c")), "c", ProfileStatusReady, clock.Now(), false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, b, load("wrong")), "b", ProfileStatusReady, at, true)
	if calls.Load() != 3 {
		t.Fatalf("loader calls = %d, want 3", calls.Load())
	}
}

func TestProfileResolverFailureNeverUsesStaleBioAndCachesFor30Seconds(t *testing.T) {
	r, clock := newTestProfileResolver(5 * time.Second)
	ctx := profileResolverTestContext(t)
	key := profileResolverTestKey(1, 42)
	var calls atomic.Int32
	load := func(context.Context) (string, error) {
		switch calls.Add(1) {
		case 1:
			return "old bio", nil
		case 2:
			return "must not retain failed bio", errors.New("raw upstream secret")
		default:
			return "fresh bio", nil
		}
	}
	r.Resolve(ctx, key, load)
	clock.Advance(5 * time.Second)
	failedAt := clock.Now()
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusUnavailable, failedAt, false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusUnavailable, failedAt, true)
	clock.Advance(29 * time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusUnavailable, failedAt, true)
	if calls.Load() != 2 {
		t.Fatalf("loader calls during negative cache = %d, want 2", calls.Load())
	}
	// A negative cache hit does not spend the now-available bot budget.
	other := profileResolverTestKey(1, 43)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, other, load), "fresh bio", ProfileStatusReady, clock.Now(), false)
	clock.Advance(time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "fresh bio", ProfileStatusReady, clock.Now(), false)
	if calls.Load() != 4 {
		t.Fatalf("loader calls after negative-cache expiry = %d, want 4", calls.Load())
	}
}

func TestProfileResolverBoundsBioByRunes(t *testing.T) {
	r, clock := newTestProfileResolver(time.Minute)
	ctx := profileResolverTestContext(t)
	key := profileResolverTestKey(1, 42)
	want := strings.Repeat("界", 1023) + "🙂"
	var calls atomic.Int32
	load := func(context.Context) (string, error) {
		calls.Add(1)
		return want + "not stored", nil
	}
	for i := 0; i < 2; i++ {
		got := r.Resolve(ctx, key, load)
		assertProfileResolverSnapshot(t, got, want, ProfileStatusReady, clock.Now(), i > 0)
		if !utf8.ValidString(got.Bio) || utf8.RuneCountInString(got.Bio) != 1024 {
			t.Fatal("bio is not bounded to 1024 intact runes")
		}
	}
	r.mu.Lock()
	stored := r.cache[key].snapshot.Bio
	r.mu.Unlock()
	if stored != want || calls.Load() != 1 {
		t.Fatalf("stored bio or cache reuse incorrect: runes=%d calls=%d", utf8.RuneCountInString(stored), calls.Load())
	}
}

func TestProfileResolverPerBotBudgetIncludesFailures(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure=%t", fail), func(t *testing.T) {
			r, clock := newTestProfileResolver(time.Minute)
			ctx := profileResolverTestContext(t)
			var calls atomic.Int32
			load := func(context.Context) (string, error) {
				calls.Add(1)
				if fail {
					return "", errors.New("failed")
				}
				return "bio", nil
			}
			key, other := profileResolverTestKey(1, 1), profileResolverTestKey(1, 2)
			first := r.Resolve(ctx, key, load)
			wantBio, wantStatus := "bio", ProfileStatusReady
			if fail {
				wantBio, wantStatus = "", ProfileStatusUnavailable
			}
			assertProfileResolverSnapshot(t, first, wantBio, wantStatus, clock.Now(), false)
			assertProfileResolverSnapshot(t, r.Resolve(ctx, other, load), "", ProfileStatusBudgetExhausted, clock.Now(), false)
			assertProfileResolverSnapshot(t, r.Resolve(ctx, profileResolverTestKey(2, 1), load), wantBio, wantStatus, clock.Now(), false)
			assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), wantBio, wantStatus, first.FetchedAt, true)
			clock.Advance(999 * time.Millisecond)
			assertProfileResolverSnapshot(t, r.Resolve(ctx, other, load), "", ProfileStatusBudgetExhausted, clock.Now(), false)
			clock.Advance(time.Millisecond)
			assertProfileResolverSnapshot(t, r.Resolve(ctx, other, load), wantBio, wantStatus, clock.Now(), false)
			if calls.Load() != 3 {
				t.Fatalf("loader calls = %d, want 3", calls.Load())
			}
		})
	}
}

func TestProfileResolverWrappedRateLimitOutlivesNegativeCache(t *testing.T) {
	r, clock := newTestProfileResolver(5 * time.Minute)
	ctx := profileResolverTestContext(t)
	key, other := profileResolverTestKey(1, 1), profileResolverTestKey(1, 2)
	var calls atomic.Int32
	load := func(context.Context) (string, error) {
		if calls.Add(1) == 1 {
			return "discard me", fmt.Errorf("wrapped: %w", &ProfileLookupError{
				Err: errors.New("sensitive upstream failure"), RetryAfter: 90 * time.Second,
			})
		}
		return "recovered", nil
	}
	at := clock.Now()
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusRateLimited, at, false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusRateLimited, at, true)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, other, load), "", ProfileStatusRateLimited, at, false)
	clock.Advance(31 * time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusRateLimited, clock.Now(), false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, other, load), "", ProfileStatusRateLimited, clock.Now(), false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, profileResolverTestKey(2, 1), load), "recovered", ProfileStatusReady, clock.Now(), false)
	if calls.Load() != 2 {
		t.Fatalf("loader calls during cooldown = %d, want 2 across two bots", calls.Load())
	}
	clock.Advance(60 * time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "recovered", ProfileStatusReady, clock.Now(), false)
	if calls.Load() != 3 {
		t.Fatalf("loader calls after cooldown = %d, want 3", calls.Load())
	}
}

func TestProfileResolverNonpositiveRetryAfterIsUnavailable(t *testing.T) {
	for _, retry := range []time.Duration{0, -time.Second} {
		t.Run(retry.String(), func(t *testing.T) {
			r, clock := newTestProfileResolver(time.Minute)
			load := func(context.Context) (string, error) {
				return "discard", &ProfileLookupError{Err: errors.New("failure"), RetryAfter: retry}
			}
			assertProfileResolverSnapshot(t, r.Resolve(profileResolverTestContext(t), profileResolverTestKey(1, 1), load), "", ProfileStatusUnavailable, clock.Now(), false)
		})
	}
}

func TestProfileResolverCooldownDoesNotShortenAndCachedReadyStillWorks(t *testing.T) {
	r, clock := newTestProfileResolver(5 * time.Minute)
	ctx := profileResolverTestContext(t)
	cachedKey := profileResolverTestKey(1, 1)
	cached := r.Resolve(ctx, cachedKey, func(context.Context) (string, error) { return "cached", nil })
	clock.Advance(time.Second)
	shortStarted, longStarted := make(chan struct{}), make(chan struct{})
	shortGate, releaseShort := profileResolverTestGate(t)
	longGate, releaseLong := profileResolverTestGate(t)
	var calls atomic.Int32
	load := func(started chan struct{}, gate <-chan struct{}, retry time.Duration) ProfileLoader {
		return func(ctx context.Context) (string, error) {
			calls.Add(1)
			close(started)
			select {
			case <-gate:
				return "", &ProfileLookupError{RetryAfter: retry}
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
	shortResult := profileResolverTestAsync(r, ctx, profileResolverTestKey(1, 2), load(shortStarted, shortGate, 10*time.Second))
	profileResolverTestAwaitSignal(t, ctx, shortStarted)
	clock.Advance(time.Second)
	longResult := profileResolverTestAsync(r, ctx, profileResolverTestKey(1, 3), load(longStarted, longGate, 90*time.Second))
	profileResolverTestAwaitSignal(t, ctx, longStarted)
	releaseLong()
	assertProfileResolverSnapshot(t, profileResolverTestAwait(t, ctx, longResult), "", ProfileStatusRateLimited, clock.Now(), false)
	releaseShort()
	assertProfileResolverSnapshot(t, profileResolverTestAwait(t, ctx, shortResult), "", ProfileStatusRateLimited, clock.Now(), false)
	unexpectedLoad := func(context.Context) (string, error) {
		calls.Add(1)
		return "recovered", nil
	}
	assertProfileResolverSnapshot(t, r.Resolve(ctx, cachedKey, unexpectedLoad), "cached", ProfileStatusReady, cached.FetchedAt, true)
	clock.Advance(31 * time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, profileResolverTestKey(1, 4), unexpectedLoad), "", ProfileStatusRateLimited, clock.Now(), false)
	if calls.Load() != 2 {
		t.Fatalf("shorter failure or cache hit bypassed cooldown: calls=%d", calls.Load())
	}
	clock.Advance(60 * time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, profileResolverTestKey(1, 4), unexpectedLoad), "recovered", ProfileStatusReady, clock.Now(), false)
}

func TestProfileResolverCoalescesSameKey(t *testing.T) {
	r, clock := newTestProfileResolver(time.Minute)
	ctx := profileResolverTestContext(t)
	key := profileResolverTestKey(1, 1)
	started := make(chan struct{})
	gate, release := profileResolverTestGate(t)
	var calls atomic.Int32
	load := func(ctx context.Context) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-gate:
			return "shared bio", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	results := []<-chan BioSnapshot{profileResolverTestAsync(r, ctx, key, load)}
	profileResolverTestAwaitSignal(t, ctx, started)
	// Done is evaluated by Resolve's wait select after joining singleflight.
	// Wait for every follower to reach that point before releasing the loader.
	for i := 0; i < 12; i++ {
		follower := &profileResolverObservedContext{Context: ctx, waiting: make(chan struct{})}
		results = append(results, profileResolverTestAsync(r, follower, key, load))
		profileResolverTestAwaitSignal(t, ctx, follower.waiting)
	}
	// An unrelated key must fail its budget immediately, not join a waiting queue.
	assertProfileResolverSnapshot(t, r.Resolve(ctx, profileResolverTestKey(1, 2), load), "", ProfileStatusBudgetExhausted, clock.Now(), false)
	release()
	for _, result := range results {
		assertProfileResolverSnapshot(t, profileResolverTestAwait(t, ctx, result), "shared bio", ProfileStatusReady, clock.Now(), false)
	}
	if calls.Load() != 1 {
		t.Fatalf("coalesced loader calls = %d, want 1", calls.Load())
	}
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "shared bio", ProfileStatusReady, clock.Now(), true)
}

func TestProfileResolverCancelledFollowerDoesNotCancelLeader(t *testing.T) {
	r, clock := newTestProfileResolver(time.Minute)
	ctx := profileResolverTestContext(t)
	key := profileResolverTestKey(1, 1)
	started := make(chan struct{})
	gate, release := profileResolverTestGate(t)
	var calls atomic.Int32
	load := func(ctx context.Context) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-gate:
			return "leader bio", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	leader := profileResolverTestAsync(r, ctx, key, load)
	profileResolverTestAwaitSignal(t, ctx, started)
	followerCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	followerCtxObserved := &profileResolverObservedContext{Context: followerCtx, waiting: make(chan struct{})}
	follower := profileResolverTestAsync(r, followerCtxObserved, key, load)
	profileResolverTestAwaitSignal(t, ctx, followerCtxObserved.waiting)
	cancel()
	assertProfileResolverSnapshot(t, profileResolverTestAwait(t, ctx, follower), "", ProfileStatusUnavailable, clock.Now(), false)
	select {
	case got := <-leader:
		t.Fatalf("leader returned before release: %+v", got)
	default:
	}
	release()
	assertProfileResolverSnapshot(t, profileResolverTestAwait(t, ctx, leader), "leader bio", ProfileStatusReady, clock.Now(), false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "leader bio", ProfileStatusReady, clock.Now(), true)
	if calls.Load() != 1 {
		t.Fatalf("loader calls = %d, want 1", calls.Load())
	}
}

func TestProfileResolverLeaderCancellationFailsOpenSharedWork(t *testing.T) {
	r, clock := newTestProfileResolver(time.Minute)
	ctx := profileResolverTestContext(t)
	leaderCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	started, stopped := make(chan struct{}), make(chan struct{})
	load := func(ctx context.Context) (string, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return "late success must not survive cancellation", nil
	}
	key := profileResolverTestKey(1, 1)
	leader := profileResolverTestAsync(r, leaderCtx, key, load)
	profileResolverTestAwaitSignal(t, ctx, started)
	followerCtx := &profileResolverObservedContext{Context: ctx, waiting: make(chan struct{})}
	follower := profileResolverTestAsync(r, followerCtx, key, load)
	profileResolverTestAwaitSignal(t, ctx, followerCtx.waiting)
	cancel()
	assertProfileResolverSnapshot(t, profileResolverTestAwait(t, ctx, leader), "", ProfileStatusUnavailable, clock.Now(), false)
	assertProfileResolverSnapshot(t, profileResolverTestAwait(t, ctx, follower), "", ProfileStatusUnavailable, clock.Now(), false)
	profileResolverTestAwaitSignal(t, ctx, stopped)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusUnavailable, clock.Now(), true)
}

func TestProfileResolverInitiallyCancelledOrNilLoaderDoesNotLookup(t *testing.T) {
	r, clock := newTestProfileResolver(time.Minute)
	ctx := profileResolverTestContext(t)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	key := profileResolverTestKey(1, 1)
	var calls atomic.Int32
	load := func(context.Context) (string, error) {
		calls.Add(1)
		return "bio", nil
	}
	assertProfileResolverSnapshot(t, r.Resolve(cancelled, key, load), "", ProfileStatusUnavailable, clock.Now(), false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, nil), "", ProfileStatusUnavailable, clock.Now(), false)
	assertProfileResolverSizes(t, r, 0, 0)
	if calls.Load() != 0 {
		t.Fatalf("invalid requests made %d loader calls", calls.Load())
	}
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "bio", ProfileStatusReady, clock.Now(), false)
	// Invalid requests do not return evidence even when a valid cache exists.
	assertProfileResolverSnapshot(t, r.Resolve(cancelled, key, load), "", ProfileStatusUnavailable, clock.Now(), false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, nil), "", ProfileStatusUnavailable, clock.Now(), false)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "bio", ProfileStatusReady, clock.Now(), true)
	if calls.Load() != 1 {
		t.Fatalf("loader calls = %d, want 1", calls.Load())
	}
}

func TestProfileResolverTimeoutIsUnavailableIncludingLateSuccess(t *testing.T) {
	for _, lateSuccess := range []bool{false, true} {
		t.Run(fmt.Sprintf("late_success=%t", lateSuccess), func(t *testing.T) {
			r, clock := newTestProfileResolver(time.Minute)
			r.timeout = 20 * time.Millisecond
			ctx := profileResolverTestContext(t)
			key := profileResolverTestKey(1, 1)
			observed := make(chan error, 1)
			var calls atomic.Int32
			load := func(ctx context.Context) (string, error) {
				calls.Add(1)
				<-ctx.Done()
				observed <- ctx.Err()
				if lateSuccess {
					return "too late", nil
				}
				return "", ctx.Err()
			}
			assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusUnavailable, clock.Now(), false)
			select {
			case err := <-observed:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("loader context error = %v, want deadline exceeded", err)
				}
			case <-ctx.Done():
				t.Fatal("loader never observed the configured timeout")
			}
			if ctx.Err() != nil {
				t.Fatalf("caller context expired instead of query timeout: %v", ctx.Err())
			}
			assertProfileResolverSnapshot(t, r.Resolve(ctx, key, load), "", ProfileStatusUnavailable, clock.Now(), true)
			if calls.Load() != 1 {
				t.Fatalf("timeout was not negative-cached: calls=%d", calls.Load())
			}
		})
	}
}

func TestProfileResolverCapacityPrunesExpiredAndEvictsEarliestExpiry(t *testing.T) {
	t.Run("expired entries are pruned before eviction", func(t *testing.T) {
		r, clock := newTestProfileResolver(10 * time.Second)
		r.capacity = 2
		ctx := profileResolverTestContext(t)
		load := func(context.Context) (string, error) { return "bio", nil }
		a, b, c, d := profileResolverTestKey(1, 1), profileResolverTestKey(2, 1), profileResolverTestKey(3, 1), profileResolverTestKey(4, 1)
		r.Resolve(ctx, a, load)
		clock.Advance(time.Second)
		r.Resolve(ctx, b, load)
		clock.Advance(time.Second)
		r.Resolve(ctx, c, load)
		assertProfileResolverCacheKeys(t, r, b, c)
		clock.Advance(9 * time.Second) // b expires exactly now; c is still valid.
		r.Resolve(ctx, d, load)
		assertProfileResolverCacheKeys(t, r, c, d)
		clock.Advance(10 * time.Second)
		r.Resolve(ctx, a, load)
		assertProfileResolverCacheKeys(t, r, a)
		assertProfileResolverSizes(t, r, 1, 1)
	})
	t.Run("earliest expiry is not necessarily oldest insertion", func(t *testing.T) {
		r, clock := newTestProfileResolver(5 * time.Minute)
		r.capacity = 2
		ctx := profileResolverTestContext(t)
		load := func(context.Context) (string, error) { return "bio", nil }
		a, b, c := profileResolverTestKey(1, 1), profileResolverTestKey(2, 1), profileResolverTestKey(3, 1)
		r.Resolve(ctx, a, load)
		clock.Advance(time.Second)
		r.Resolve(ctx, b, func(context.Context) (string, error) { return "", errors.New("failure") })
		clock.Advance(time.Second)
		r.Resolve(ctx, c, load)
		assertProfileResolverCacheKeys(t, r, a, c)
		assertProfileResolverSizes(t, r, 2, 1)
	})
}

func TestProfileResolverBotStateBoundedAndPreservesInflightCooldowns(t *testing.T) {
	r, clock := newTestProfileResolver(time.Minute)
	r.capacity = 2
	ctx := profileResolverTestContext(t)
	if NewProfileResolver(time.Minute, time.Second).capacity != 4096 {
		t.Fatal("default capacity is not 4096")
	}
	gate, release := profileResolverTestGate(t)
	var calls atomic.Int32
	load := func(started chan struct{}) ProfileLoader {
		return func(ctx context.Context) (string, error) {
			calls.Add(1)
			close(started)
			select {
			case <-gate:
				return "", &ProfileLookupError{RetryAfter: 90 * time.Second}
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
	startedA, startedB := make(chan struct{}), make(chan struct{})
	a := profileResolverTestAsync(r, ctx, profileResolverTestKey(1, 1), load(startedA))
	b := profileResolverTestAsync(r, ctx, profileResolverTestKey(2, 1), load(startedB))
	profileResolverTestAwaitSignal(t, ctx, startedA)
	profileResolverTestAwaitSignal(t, ctx, startedB)
	clock.Advance(2 * time.Second) // Budgets elapsed, but their queries can still establish cooldowns.
	newLoad := func(context.Context) (string, error) {
		calls.Add(1)
		return "new bot", nil
	}
	for bot := byte(3); bot < 30; bot++ {
		assertProfileResolverSnapshot(t, r.Resolve(ctx, profileResolverTestKey(bot, 1), newLoad), "", ProfileStatusBudgetExhausted, clock.Now(), false)
	}
	assertProfileResolverSizes(t, r, 0, 2)
	release()
	assertProfileResolverSnapshot(t, profileResolverTestAwait(t, ctx, a), "", ProfileStatusRateLimited, clock.Now(), false)
	assertProfileResolverSnapshot(t, profileResolverTestAwait(t, ctx, b), "", ProfileStatusRateLimited, clock.Now(), false)
	assertProfileResolverSizes(t, r, 2, 2)
	clock.Advance(31 * time.Second)
	for bot := byte(1); bot <= 2; bot++ {
		assertProfileResolverSnapshot(t, r.Resolve(ctx, profileResolverTestKey(bot, 2), newLoad), "", ProfileStatusRateLimited, clock.Now(), false)
	}
	for bot := byte(3); bot < 30; bot++ {
		assertProfileResolverSnapshot(t, r.Resolve(ctx, profileResolverTestKey(bot, 2), newLoad), "", ProfileStatusBudgetExhausted, clock.Now(), false)
	}
	assertProfileResolverSizes(t, r, 2, 2)
	if calls.Load() != 2 {
		t.Fatalf("bounded state lost active cooldowns or in-flight reservations: calls=%d", calls.Load())
	}
	clock.Advance(60 * time.Second)
	assertProfileResolverSnapshot(t, r.Resolve(ctx, profileResolverTestKey(3, 1), newLoad), "new bot", ProfileStatusReady, clock.Now(), false)
	assertProfileResolverSizes(t, r, 1, 1)
}

type profileResolverClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *profileResolverClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *profileResolverClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func newTestProfileResolver(ttl time.Duration) (*ProfileResolver, *profileResolverClock) {
	clock := &profileResolverClock{at: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)}
	r := NewProfileResolver(ttl, 3*time.Second)
	r.now = clock.Now
	return r, clock
}

func profileResolverTestKey(bot byte, user int64) BatchKey {
	return BatchKey{BotID: uuid.UUID{15: bot}, UserID: user}
}

func profileResolverTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func assertProfileResolverSnapshot(t *testing.T, got BioSnapshot, bio, status string, at time.Time, hit bool) {
	t.Helper()
	if got.Bio != bio || got.Status != status || !got.FetchedAt.Equal(at) || got.CacheHit != hit {
		t.Fatalf("snapshot = %+v, want bio=%q status=%s fetchedAt=%s cacheHit=%t", got, bio, status, at, hit)
	}
}

func profileResolverTestAsync(r *ProfileResolver, ctx context.Context, key BatchKey, load ProfileLoader) <-chan BioSnapshot {
	result := make(chan BioSnapshot, 1)
	go func() { result <- r.Resolve(ctx, key, load) }()
	return result
}

func profileResolverTestAwait(t *testing.T, ctx context.Context, result <-chan BioSnapshot) BioSnapshot {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-ctx.Done():
		t.Fatal("resolver did not complete before test deadline")
		return BioSnapshot{}
	}
}

func profileResolverTestAwaitSignal(t *testing.T, ctx context.Context, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatal("resolver did not reach expected synchronization point before test deadline")
	}
}

func profileResolverTestGate(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return gate, release
}

// Observing Done lets tests register shared waiters without scheduler-dependent sleeps.
// Err and cancellation semantics still come from the embedded real context.
type profileResolverObservedContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *profileResolverObservedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func assertProfileResolverSizes(t *testing.T, r *ProfileResolver, cache, bots int) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cache) != cache || len(r.bots) != bots || len(r.cache) > r.capacity || len(r.bots) > r.capacity {
		t.Fatalf("map sizes: cache=%d bots=%d capacity=%d; want cache=%d bots=%d", len(r.cache), len(r.bots), r.capacity, cache, bots)
	}
}

func assertProfileResolverCacheKeys(t *testing.T, r *ProfileResolver, keys ...BatchKey) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cache) != len(keys) || len(r.cache) > r.capacity {
		t.Fatalf("cache size = %d, want %d (capacity %d)", len(r.cache), len(keys), r.capacity)
	}
	for _, key := range keys {
		if _, ok := r.cache[key]; !ok {
			t.Fatalf("cache missing expected key %+v", key)
		}
	}
}
