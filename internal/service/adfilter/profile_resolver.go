package adfilter

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

type profileCacheEntry struct {
	snapshot BioSnapshot
	expires  time.Time
}

type profileBotBudget struct {
	nextAllowed time.Time
	cooldown    time.Time
	inFlight    int
}

// ProfileResolver lazily caches bios and limits actual lookups per bot.
// It stores neither sender identity fields nor advertising verdicts.
type ProfileResolver struct {
	mu    sync.Mutex
	cache map[BatchKey]profileCacheEntry
	bots  map[uuid.UUID]profileBotBudget
	group singleflight.Group

	ttl      time.Duration
	timeout  time.Duration
	now      func() time.Time
	capacity int
}

// NewProfileResolver expects positive, validated TTL and timeout values.
func NewProfileResolver(ttl, timeout time.Duration) *ProfileResolver {
	return &ProfileResolver{
		cache:    make(map[BatchKey]profileCacheEntry),
		bots:     make(map[uuid.UUID]profileBotBudget),
		ttl:      ttl,
		timeout:  timeout,
		now:      time.Now,
		capacity: 4096,
	}
}

// Resolve fails open on missing, cancelled, throttled, or failed lookups.
// Same-key callers share the leader's bounded query, not follower cancellation.
func (r *ProfileResolver) Resolve(ctx context.Context, key BatchKey, load ProfileLoader) BioSnapshot {
	if ctx.Err() != nil || load == nil {
		return BioSnapshot{Status: ProfileStatusUnavailable, FetchedAt: r.now()}
	}

	r.mu.Lock()
	cached, ok := r.cachedLocked(key, r.now())
	r.mu.Unlock()
	if ok {
		return cached
	}

	result := r.group.DoChan(key.BotID.String()+"/"+strconv.FormatInt(key.UserID, 10), func() (any, error) {
		return r.lookup(ctx, key, load), nil
	})
	select {
	case <-ctx.Done():
		return BioSnapshot{Status: ProfileStatusUnavailable, FetchedAt: r.now()}
	case got := <-result:
		if ctx.Err() != nil {
			return BioSnapshot{Status: ProfileStatusUnavailable, FetchedAt: r.now()}
		}
		return got.Val.(BioSnapshot)
	}
}

func (r *ProfileResolver) lookup(ctx context.Context, key BatchKey, load ProfileLoader) BioSnapshot {
	r.mu.Lock()
	now := r.now()
	if ctx.Err() != nil {
		r.mu.Unlock()
		return BioSnapshot{Status: ProfileStatusUnavailable, FetchedAt: now}
	}
	// Another shared call may have completed since Resolve's first cache check.
	if cached, ok := r.cachedLocked(key, now); ok {
		r.mu.Unlock()
		return cached
	}
	status := r.takeBudgetLocked(key.BotID, now)
	r.mu.Unlock()
	if status != "" {
		return BioSnapshot{Status: status, FetchedAt: now}
	}

	queryCtx, cancel := context.WithTimeout(ctx, r.timeout)
	bio, err := load(queryCtx)
	if err == nil {
		err = queryCtx.Err()
		// Reject late success even if the deadline timer has not run yet.
		if deadline, ok := queryCtx.Deadline(); err == nil && ok && !time.Now().Before(deadline) {
			err = context.DeadlineExceeded
		}
	}
	cancel()

	now = r.now()
	snapshot := BioSnapshot{FetchedAt: now}
	cacheTTL := r.ttl
	var retryAfter time.Duration
	if err != nil {
		snapshot.Status = ProfileStatusUnavailable
		cacheTTL = 30 * time.Second
		var lookupErr *ProfileLookupError
		if errors.As(err, &lookupErr) && lookupErr != nil && lookupErr.RetryAfter > 0 {
			snapshot.Status = ProfileStatusRateLimited
			retryAfter = lookupErr.RetryAfter
		}
	} else {
		bio = truncate(bio, 1024)
		if strings.TrimSpace(bio) == "" {
			snapshot.Status = ProfileStatusEmpty
		} else {
			snapshot.Status = ProfileStatusReady
			snapshot.Bio = bio
		}
	}

	r.mu.Lock()
	budget := r.bots[key.BotID]
	budget.inFlight--
	if until := now.Add(retryAfter); retryAfter > 0 && until.After(budget.cooldown) {
		budget.cooldown = until
	}
	r.bots[key.BotID] = budget
	r.storeLocked(key, snapshot, now.Add(cacheTTL), now)
	r.mu.Unlock()
	return snapshot
}

func (r *ProfileResolver) cachedLocked(key BatchKey, now time.Time) (BioSnapshot, bool) {
	entry, ok := r.cache[key]
	if !ok {
		return BioSnapshot{}, false
	}
	if !now.Before(entry.expires) {
		delete(r.cache, key)
		return BioSnapshot{}, false
	}
	snapshot := entry.snapshot
	snapshot.CacheHit = true
	return snapshot, true
}

// takeBudgetLocked returns a denial status, or reserves a lookup without waiting.
func (r *ProfileResolver) takeBudgetLocked(bot uuid.UUID, now time.Time) string {
	budget, exists := r.bots[bot]
	if !exists {
		for id, state := range r.bots {
			// Keep a reservation until all its loaders finish: a pending query
			// can still establish a cooldown after its one-second budget expires.
			if state.inFlight == 0 && !now.Before(state.nextAllowed) && !now.Before(state.cooldown) {
				delete(r.bots, id)
			}
		}
		if len(r.bots) >= r.capacity {
			return ProfileStatusBudgetExhausted
		}
	}
	if now.Before(budget.cooldown) {
		return ProfileStatusRateLimited
	}
	if now.Before(budget.nextAllowed) {
		return ProfileStatusBudgetExhausted
	}
	budget.nextAllowed = now.Add(time.Second)
	budget.inFlight++
	r.bots[bot] = budget
	return ""
}

func (r *ProfileResolver) storeLocked(key BatchKey, snapshot BioSnapshot, expires, now time.Time) {
	for k, entry := range r.cache {
		if !now.Before(entry.expires) {
			delete(r.cache, k)
		}
	}
	if _, exists := r.cache[key]; !exists && len(r.cache) >= r.capacity {
		var earliest BatchKey
		var expiry time.Time
		for k, entry := range r.cache {
			if expiry.IsZero() || entry.expires.Before(expiry) {
				earliest, expiry = k, entry.expires
			}
		}
		delete(r.cache, earliest)
	}
	r.cache[key] = profileCacheEntry{snapshot: snapshot, expires: expires}
}
