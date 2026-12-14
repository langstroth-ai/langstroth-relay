package relay

import (
	"container/list"
	"slices"
	"sync"
	"time"
)

// EntitlementCache remembers, for a short time, which store-managed access
// tokens resolved to live claims, so a busy client doesn't cost a database
// lookup on every request.
//
// Only admissions are cached; a token that fails to resolve is looked up again
// on its next use. Entries are keyed by the token's SHA-256 hash (the raw
// token is never kept) and expire TTL after the lookup that admitted them, or
// at the claims' own expiry if that is sooner.
//
// Revocation: revoking a token or disabling its user takes effect on this
// relay at once when done through the admin API of the same process (the
// server drops the whole cache). Replicas sharing a Postgres store with the
// event fan-out on (notify_postgres.go) drop theirs as soon as the
// notification arrives; failing that, every other replica within TTL, when
// that replica's cached entry expires and the next lookup misses. A token's
// LastUsed time is refreshed at most once per TTL for the same reason.
//
// A lookup that started before an Invalidate never stores its result after it:
// Invalidate bumps a generation, and an admission is stored only when the
// generation read before its lookup is still current.
//
// A verifier that wraps a StoreEntitlementVerifier (one that tries several
// sources, say) must forward InvalidateCache to it; otherwise the admin API
// can't reach the cache and a revocation on this relay waits out the TTL too.
type EntitlementCache struct {
	mu  sync.Mutex
	ttl int64 // seconds
	max int
	gen uint64     // bumped by Invalidate
	ll  *list.List // front = most recently used
	m   map[string]*list.Element
}

type entCacheEntry struct {
	key    string
	claims TokenClaims
	until  int64 // unix seconds; the entry is valid while now < until
}

const (
	// DefaultEntitlementCacheTTL bounds how long a revoked token can still be
	// admitted by a replica that resolved it just before the revocation.
	DefaultEntitlementCacheTTL = 30 * time.Second
	// DefaultEntitlementCacheSize bounds the number of tokens remembered.
	DefaultEntitlementCacheSize = 4096
)

// NewEntitlementCache returns a cache holding at most size tokens for ttl
// (rounded down to whole seconds, at least one). A ttl or size of zero or less
// selects the default.
func NewEntitlementCache(ttl time.Duration, size int) *EntitlementCache {
	if ttl <= 0 {
		ttl = DefaultEntitlementCacheTTL
	}
	secs := int64(ttl / time.Second)
	if secs < 1 {
		secs = 1
	}
	if size <= 0 {
		size = DefaultEntitlementCacheSize
	}
	return &EntitlementCache{ttl: secs, max: size, ll: list.New(), m: map[string]*list.Element{}}
}

// get returns a copy of the cached claims for key when an entry is still
// valid at now.
func (c *EntitlementCache) get(key string, now int64) (*TokenClaims, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.m[key]
	if !ok {
		return nil, false
	}
	e := el.Value.(*entCacheEntry)
	if now >= e.until {
		c.ll.Remove(el)
		delete(c.m, key)
		return nil, false
	}
	c.ll.MoveToFront(el)
	return cloneClaims(&e.claims), true
}

// generation returns the current invalidation generation; pass it to put
// after the lookup it was read before.
func (c *EntitlementCache) generation() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

// put remembers claims for key from now, evicting the least recently used
// entry past the size bound. It stores nothing when the cache was invalidated
// since gen was read: the lookup may predate a revocation.
func (c *EntitlementCache) put(key string, claims *TokenClaims, now int64, gen uint64) {
	if c == nil || claims == nil {
		return
	}
	until := now + c.ttl
	if claims.Exp != 0 && int64(claims.Exp) < until {
		until = int64(claims.Exp)
	}
	if until <= now {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	if el, ok := c.m[key]; ok {
		e := el.Value.(*entCacheEntry)
		e.claims, e.until = *cloneClaims(claims), until
		c.ll.MoveToFront(el)
		return
	}
	c.m[key] = c.ll.PushFront(&entCacheEntry{key: key, claims: *cloneClaims(claims), until: until})
	for c.ll.Len() > c.max {
		last := c.ll.Back()
		c.ll.Remove(last)
		delete(c.m, last.Value.(*entCacheEntry).key)
	}
}

// Invalidate drops every cached admission, so the next use of any token is
// looked up again. Call it after revoking a token or disabling a user.
func (c *EntitlementCache) Invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.ll.Init()
	clear(c.m)
}

// Len reports the number of cached entries (expired ones included until they
// are next touched or evicted).
func (c *EntitlementCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

// cloneClaims deep-copies claims so a caller can't change a cached entry.
func cloneClaims(c *TokenClaims) *TokenClaims {
	if c == nil {
		return nil
	}
	out := *c
	if c.MaxMembers != nil {
		v := *c.MaxMembers
		out.MaxMembers = &v
	}
	if c.RetentionDays != nil {
		v := *c.RetentionDays
		out.RetentionDays = &v
	}
	out.Caps = slices.Clone(c.Caps)
	out.Workspaces = slices.Clone(c.Workspaces)
	return &out
}

// cacheInvalidator is implemented by access verifiers that cache admissions;
// the admin API calls it after a revocation so the change applies at once.
type cacheInvalidator interface {
	InvalidateCache()
}

// invalidateEntitlementCache drops the access verifier's cached admissions,
// if it keeps any, here and (with the Postgres event fan-out) on every other
// relay process sharing the database.
func (s *Server) invalidateEntitlementCache() {
	s.invalidateLocalEntitlementCache()
	if ns, ok := s.store.(notifyStore); ok {
		ns.notifier().publishInvalidate()
	}
}

func (s *Server) invalidateLocalEntitlementCache() {
	if ci, ok := s.entitlement.(cacheInvalidator); ok {
		ci.InvalidateCache()
	}
}
