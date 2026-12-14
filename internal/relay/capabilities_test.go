package relay

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func getCapabilities(t *testing.T, h http.Handler) (int, map[string]any, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/capabilities", nil))
	var m map[string]any
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
	}
	return rec.Code, m, rec.Body.String()
}

func TestCapabilitiesNeedNoTokenAndDescribeTheRelay(t *testing.T) {
	sk := testKey(t)
	s := New(Options{Store: newMemoryStore(), Entitlement: entitlementPolicy{kind: entSigned, pubkey: sk.Public().(ed25519.PublicKey)}})
	code, m, body := getCapabilities(t, s.Handler())
	if code != http.StatusOK {
		t.Fatalf("capabilities without a token: %d %s", code, body)
	}
	if ct := m["apiVersion"]; ct != "v1" {
		t.Fatalf("apiVersion %v", ct)
	}
	if m["batchPush"] != true || m["notify"] != "inprocess" {
		t.Fatalf("features: %s", body)
	}
	if types, _ := m["sseTypes"].([]any); len(types) != 2 || types[0] != "env" || types[1] != "presence" {
		t.Fatalf("sseTypes: %s", body)
	}
	lim, _ := m["limits"].(map[string]any)
	if lim["maxBodyBytes"] != float64(maxRequestBodyBytes) ||
		lim["envelopePageMaxCount"] != float64(maxEnvelopePageLimit) ||
		lim["envelopePageMaxBytes"] != float64(envelopePageMaxBytes) ||
		lim["batchMaxEnvelopes"] != float64(maxBatchEnvelopes) {
		t.Fatalf("limits: %s", body)
	}
	// Content-free: exactly these top-level fields.
	if len(m) != 5 {
		t.Fatalf("unexpected fields: %s", body)
	}
	// Other routes still need the token.
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/workspaces/w/envelopes", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("envelopes without a token: %d", rec.Code)
	}
}

// plainStore hides the optional store capabilities (batch append, in-process
// notify), as a third-party Store would.
type plainStore struct{ Store }

func TestCapabilitiesFollowTheStore(t *testing.T) {
	s := New(Options{Store: plainStore{newMemoryStore()}, Entitlement: entitlementPolicy{kind: entOpen}})
	h := s.Handler()
	_, m, body := getCapabilities(t, h)
	if m["batchPush"] != false || m["notify"] != "none" {
		t.Fatalf("plain store: %s", body)
	}
	// A store that can't push serves the envelope nudge only (the stream
	// still opens, with keep-alives), so presence is not advertised.
	if types, _ := m["sseTypes"].([]any); len(types) != 1 || types[0] != "env" {
		t.Fatalf("plain store sseTypes: %s", body)
	}
	if strings.Contains(body, "batchMaxEnvelopes") {
		t.Fatalf("batch limit advertised without batch push: %s", body)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/workspaces/w/envelopes:batch", strings.NewReader(`{"envelopes":[{"body":1}]}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("batch route on a store without batch append: %d", rec.Code)
	}
}

// The data-dir default (SQLite) serves batch push and wakes event streams in
// process, so it advertises both.
func TestCapabilitiesOnTheSQLiteStore(t *testing.T) {
	s := New(Options{Store: sqliteTestStore(t), Entitlement: entitlementPolicy{kind: entOpen}})
	h := s.Handler()
	_, m, body := getCapabilities(t, h)
	if m["batchPush"] != true || m["notify"] != "inprocess" || !strings.Contains(body, `"sseTypes":["env","presence"]`) {
		t.Fatalf("sqlite store: %s", body)
	}
	if !strings.Contains(body, `"batchMaxEnvelopes":100`) {
		t.Fatalf("batch limit missing: %s", body)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/workspaces/w/envelopes:batch", strings.NewReader(`{"envelopes":[{"body":1},{"body":2}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("batch push on sqlite: %d %s", rec.Code, rec.Body)
	}
}
