package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// countingVerifier counts Allow calls and admits everything.
type countingVerifier struct{ n *atomic.Int64 }

func (v countingVerifier) Allow(string, int64) (*TokenClaims, bool) {
	v.n.Add(1)
	return &TokenClaims{Sub: "alice"}, true
}

func TestWorkspaceReadVerifiesTokenOnce(t *testing.T) {
	var n atomic.Int64
	s := New(Options{Store: newMemoryStore(), Entitlement: countingVerifier{&n}})
	h := s.Handler()
	for _, path := range []string{
		"/v1/workspaces/ws1/envelopes?after=0",
		"/v1/workspaces/ws1/keyring",
		"/v1/workspaces/ws1/presence",
		"/v1/workspaces/ws1/candidates",
	} {
		n.Store(0)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer t")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got %d %s", path, rec.Code, rec.Body.String())
		}
		if got := n.Load(); got != 1 {
			t.Fatalf("%s: token verified %d times, want 1", path, got)
		}
	}
}

func TestEnforceReadStillVerifiesWithoutGate(t *testing.T) {
	// A handler reached without the gate (no admitted mark) must still check
	// the token itself.
	store := newMemoryStore()
	s := New(Options{Store: store, Entitlement: StoreEntitlementVerifier{Store: store}})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/workspaces/ws1/envelopes", nil)
	req.SetPathValue("id", "ws1")
	if s.enforceRead(rec, req, "ws1") {
		t.Fatal("enforceRead admitted a request without a valid token")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
}

// countingResolveStore counts ResolveToken lookups.
type countingResolveStore struct {
	*memoryStore
	n atomic.Int64
}

func (c *countingResolveStore) ResolveToken(ctx context.Context, h string, now int64) (*TokenClaims, bool, error) {
	c.n.Add(1)
	return c.memoryStore.ResolveToken(ctx, h, now)
}

func issueTestToken(t *testing.T, s Store) (raw, tokenID, userID string) {
	t.Helper()
	ctx := context.Background()
	u, err := s.CreateUser(ctx, "Bob", "bob", 1)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	rec, err := s.IssueToken(ctx, u.ID, "", HashToken(raw), 1)
	if err != nil {
		t.Fatal(err)
	}
	return raw, rec.ID, u.ID
}

// hookResolveStore runs a hook after each ResolveToken lookup, before the
// verifier sees the result.
type hookResolveStore struct {
	*memoryStore
	after func()
}

func (h *hookResolveStore) ResolveToken(ctx context.Context, hash string, now int64) (*TokenClaims, bool, error) {
	c, ok, err := h.memoryStore.ResolveToken(ctx, hash, now)
	if h.after != nil {
		h.after()
	}
	return c, ok, err
}

// A lookup that resolved a token before a revocation must not put the stale
// admission back after the revocation dropped the cache.
func TestInvalidateDuringLookupKeepsRevocationImmediate(t *testing.T) {
	ctx := context.Background()
	st := &hookResolveStore{memoryStore: newMemoryStore()}
	raw, tokID, _ := issueTestToken(t, st)
	v := NewStoreEntitlementVerifier(st)
	// The revocation commits, and the cache is dropped, while the lookup is
	// between ResolveToken (which saw the live token) and storing its result.
	st.after = func() {
		st.after = nil
		if err := st.RevokeToken(ctx, tokID, 1000); err != nil {
			t.Error(err)
		}
		v.InvalidateCache()
	}
	if _, ok := v.Allow(raw, 1000); !ok {
		t.Fatal("the in-flight lookup itself resolved before the revocation")
	}
	if v.Cache.Len() != 0 {
		t.Fatalf("stale admission cached after the revocation (len %d)", v.Cache.Len())
	}
	if _, ok := v.Allow(raw, 1001); ok {
		t.Fatal("revoked token admitted from the cache on the same relay")
	}
	// Lookups that start after the revocation cache again.
	raw2, _, _ := issueTestToken(t, st)
	if _, ok := v.Allow(raw2, 1002); !ok || v.Cache.Len() != 1 {
		t.Fatalf("a later lookup should be cached: ok=%v len=%d", ok, v.Cache.Len())
	}
}

func TestStoreVerifierCacheAvoidsRepeatLookups(t *testing.T) {
	st := &countingResolveStore{memoryStore: newMemoryStore()}
	raw, _, _ := issueTestToken(t, st)
	v := NewStoreEntitlementVerifier(st)
	for i := range 5 {
		c, ok := v.Allow(raw, 100+int64(i))
		if !ok || c == nil || c.Sub != "bob" {
			t.Fatalf("allow #%d: %v %v", i, c, ok)
		}
		c.Sub = "mallory" // a caller changing its copy must not touch the cache
	}
	if got := st.n.Load(); got != 1 {
		t.Fatalf("store lookups = %d, want 1", got)
	}
	// Unknown tokens are not cached: every use is looked up.
	v.Allow("garbage", 100)
	v.Allow("garbage", 100)
	if got := st.n.Load(); got != 3 {
		t.Fatalf("store lookups = %d, want 3", got)
	}
	// Without a cache every use is a lookup (the old behaviour).
	plain := StoreEntitlementVerifier{Store: st}
	plain.Allow(raw, 100)
	plain.Allow(raw, 100)
	if got := st.n.Load(); got != 5 {
		t.Fatalf("store lookups = %d, want 5", got)
	}
}

func TestStoreVerifierCacheRevocationWithinTTL(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore()
	raw, tokID, _ := issueTestToken(t, st)
	v := StoreEntitlementVerifier{Store: st, Cache: NewEntitlementCache(30*time.Second, 16)}
	if _, ok := v.Allow(raw, 1000); !ok {
		t.Fatal("live token refused")
	}
	// Revoked directly in the store (as another replica would): still admitted
	// from the cache until the TTL runs out, refused after.
	if err := st.RevokeToken(ctx, tokID, 1001); err != nil {
		t.Fatal(err)
	}
	if _, ok := v.Allow(raw, 1029); !ok {
		t.Fatal("cached admission should hold inside the TTL")
	}
	if _, ok := v.Allow(raw, 1030); ok {
		t.Fatal("revoked token admitted after the TTL")
	}
}

func TestStoreVerifierCacheHonoursClaimExpiry(t *testing.T) {
	c := NewEntitlementCache(30*time.Second, 16)
	c.put("k", &TokenClaims{Sub: "a", Exp: 1010}, 1000, c.generation())
	if _, ok := c.get("k", 1009); !ok {
		t.Fatal("entry should be valid before exp")
	}
	if _, ok := c.get("k", 1010); ok {
		t.Fatal("entry outlived the claims' exp")
	}
}

func TestEntitlementCacheIsBounded(t *testing.T) {
	c := NewEntitlementCache(time.Minute, 3)
	for _, k := range []string{"a", "b", "c"} {
		c.put(k, &TokenClaims{Sub: k}, 1, c.generation())
	}
	c.get("a", 2) // a is now the most recently used
	c.put("d", &TokenClaims{Sub: "d"}, 2, c.generation())
	if c.Len() != 3 {
		t.Fatalf("len %d, want 3", c.Len())
	}
	if _, ok := c.get("b", 2); ok {
		t.Fatal("least recently used entry should have been evicted")
	}
	for _, k := range []string{"a", "c", "d"} {
		if _, ok := c.get(k, 2); !ok {
			t.Fatalf("entry %s missing", k)
		}
	}
}

func TestAdminRevokeDropsCachedAdmission(t *testing.T) {
	st := newMemoryStore()
	raw, tokID, userID := issueTestToken(t, st)
	s := New(Options{Store: st, AdminAuth: allowAdmin{}, Entitlement: NewStoreEntitlementVerifier(st)})
	h := s.Handler()
	get := func() int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/v1/workspaces/ws1/envelopes", nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := get(); c != http.StatusOK {
		t.Fatalf("live token: got %d", c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("DELETE", "/v1/admin/tokens/"+tokID, nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	if c := get(); c != http.StatusUnauthorized {
		t.Fatalf("revoked token on the same relay: got %d, want 401 at once", c)
	}

	// Disabling a user likewise applies at once.
	raw2, _ := GenerateToken()
	if _, err := st.IssueToken(context.Background(), userID, "", HashToken(raw2), 2); err != nil {
		t.Fatal(err)
	}
	raw = raw2
	if c := get(); c != http.StatusOK {
		t.Fatalf("second token: got %d", c)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/admin/users/"+userID+"/disabled", strings.NewReader(`{"disabled":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body.String())
	}
	if c := get(); c != http.StatusUnauthorized {
		t.Fatalf("disabled user's token: got %d, want 401 at once", c)
	}
}
