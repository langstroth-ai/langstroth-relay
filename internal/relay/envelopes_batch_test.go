package relay

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ── store level (memory, and Postgres with TEST_DATABASE_URL) ──────────────

func TestAppendEnvelopesStore(t *testing.T) {
	roomStores(t, func(t *testing.T, s Store) {
		bs := s.(EnvelopeBatchStore)
		ctx := qctx(writeQuota{})
		seq, err := s.AppendEnvelope(ctx, "r", raw(`"a"`), "k-a")
		if err != nil || seq != 1 {
			t.Fatalf("single: %d %v", seq, err)
		}
		res, err := bs.AppendEnvelopes(ctx, "r", []EnvelopeAppend{
			{Body: raw(`"b"`), DedupKey: "k-b"},
			{Body: raw(`"a"`), DedupKey: "k-a"}, // already stored
			{Body: raw(`"c"`), DedupKey: "k-c"},
			{Body: raw(`"b"`), DedupKey: "k-b"}, // earlier in this batch
			{Body: raw(`"d"`), DedupKey: ""},    // no dedup
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []EnvelopeAppendResult{{2, false}, {1, true}, {3, false}, {2, true}, {4, false}}
		if fmt.Sprint(res) != fmt.Sprint(want) {
			t.Fatalf("results %v, want %v", res, want)
		}
		rows, _ := s.EnvelopesAfter(ctx, "r", 0)
		var got []string
		for _, e := range rows {
			got = append(got, fmt.Sprintf("%d=%s", e.Seq, e.Body))
		}
		if strings.Join(got, ",") != `1="a",2="b",3="c",4="d"` {
			t.Fatalf("log %v", got)
		}
		// A single append afterwards sees the batch's keys and seqs.
		if seq, err := s.AppendEnvelope(ctx, "r", raw(`"c"`), "k-c"); err != nil || seq != 3 {
			t.Fatalf("re-push of a batched key: %d %v", seq, err)
		}
		if seq, err := s.AppendEnvelope(ctx, "r", raw(`"e"`), "k-e"); err != nil || seq != 5 {
			t.Fatalf("next single: %d %v", seq, err)
		}
		// All duplicates: nothing appended.
		res, err = bs.AppendEnvelopes(ctx, "r", []EnvelopeAppend{{Body: raw(`"a"`), DedupKey: "k-a"}})
		if err != nil || len(res) != 1 || res[0] != (EnvelopeAppendResult{1, true}) {
			t.Fatalf("all-duplicate batch: %v %v", res, err)
		}
	})
}

func TestAppendEnvelopesIsAtomicUnderQuota(t *testing.T) {
	roomStores(t, func(t *testing.T, s Store) {
		bs := s.(EnvelopeBatchStore)
		ctx := qctx(writeQuota{RoomMaxEnvelopes: 3})
		if _, err := s.AppendEnvelope(ctx, "r", raw(`1`), "k1"); err != nil {
			t.Fatal(err)
		}
		_, err := bs.AppendEnvelopes(ctx, "r", []EnvelopeAppend{
			{Body: raw(`2`), DedupKey: "k2"}, {Body: raw(`3`), DedupKey: "k3"}, {Body: raw(`4`), DedupKey: "k4"},
		})
		wantQuota(t, err, limRoomEnvelopes)
		rows, _ := s.EnvelopesAfter(ctx, "r", 0)
		if len(rows) != 1 {
			t.Fatalf("a refused batch stored %d envelopes, want none of it", len(rows))
		}
		// Nothing of the refused batch was kept: not its seqs, not its keys.
		res, err := bs.AppendEnvelopes(ctx, "r", []EnvelopeAppend{
			{Body: raw(`2`), DedupKey: "k2"}, {Body: raw(`3`), DedupKey: "k3"},
		})
		if err != nil || res[0] != (EnvelopeAppendResult{2, false}) || res[1] != (EnvelopeAppendResult{3, false}) {
			t.Fatalf("after a refused batch: %v %v", res, err)
		}
	})
}

// ── HTTP ─────────────────────────────────────────────────────────────────────

type batchItem struct {
	Body           json.RawMessage `json:"body"`
	IdempotencyKey string          `json:"idempotencyKey,omitempty"`
}

func postBatch(t *testing.T, h http.Handler, ws, bearer string, items []batchItem) (*httptest.ResponseRecorder, []batchEnvelopeResult) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"envelopes": items})
	req := httptest.NewRequest("POST", "/v1/workspaces/"+ws+"/envelopes:batch", strings.NewReader(string(b)))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out batchEnvelopeResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
	}
	return rec, out.Results
}

func postSingle(t *testing.T, h http.Handler, ws, bearer, key, body string) (*httptest.ResponseRecorder, uint64) {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/workspaces/"+ws+"/envelopes", strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out struct {
		Seq uint64 `json:"seq"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out.Seq
}

func TestBatchPushDedupsLikeSinglePushes(t *testing.T) {
	s := New(Options{Store: newMemoryStore(), Entitlement: entitlementPolicy{kind: entOpen}})
	h := s.Handler()
	// A single push without a key dedups on the body hash; one with a key on
	// the writer-scoped key. The batch derives its keys the same way.
	if rec, seq := postSingle(t, h, "w", "", "", `{"ct":"A"}`); rec.Code != 200 || seq != 1 {
		t.Fatalf("single: %d %s", rec.Code, rec.Body.String())
	}
	if rec, seq := postSingle(t, h, "w", "", "evt-1", `{"ct":"B"}`); rec.Code != 200 || seq != 2 {
		t.Fatalf("single keyed: %d %s", rec.Code, rec.Body.String())
	}
	rec, res := postBatch(t, h, "w", "", []batchItem{
		{Body: raw(`{"ct":"A"}`)},                              // body hash already stored
		{Body: raw(`{"ct":"other"}`), IdempotencyKey: "evt-1"}, // key already stored
		{Body: raw(`{"ct":"C"}`), IdempotencyKey: "evt-2"},
		{Body: raw(`{"ct":"D"}`)},
		{Body: raw(`{"ct":"D"}`)}, // same body twice in one batch
	})
	if rec.Code != 200 {
		t.Fatalf("batch: %d %s", rec.Code, rec.Body.String())
	}
	want := []batchEnvelopeResult{{1, true}, {2, true}, {3, false}, {4, false}, {4, true}}
	if fmt.Sprint(res) != fmt.Sprint(want) {
		t.Fatalf("results %v, want %v", res, want)
	}
	// And a later single push of a batched item is a duplicate too.
	if rec, seq := postSingle(t, h, "w", "", "evt-2", `{"ct":"C"}`); rec.Code != 200 || seq != 3 {
		t.Fatalf("single re-push: %d seq %d", rec.Code, seq)
	}
	if rec, seq := postSingle(t, h, "w", "", "", `{"ct":"D"}`); rec.Code != 200 || seq != 4 {
		t.Fatalf("single re-push by hash: %d seq %d", rec.Code, seq)
	}
	// The list shows exactly the four distinct envelopes.
	lrec := httptest.NewRecorder()
	h.ServeHTTP(lrec, httptest.NewRequest("GET", "/v1/workspaces/w/envelopes", nil))
	var rows []Envelope
	_ = json.Unmarshal(lrec.Body.Bytes(), &rows)
	if len(rows) != 4 || string(rows[2].Body) != `{"ct":"C"}` {
		t.Fatalf("list: %s", lrec.Body.String())
	}
}

func TestBatchPushChargesPerWriterQuotaPerItem(t *testing.T) {
	s := New(Options{Store: newMemoryStore(), Entitlement: entitlementPolicy{kind: entOpen}})
	s.wsWriterLimit = newIPRateLimiter(0.0001, 5) // 5 appends, effectively no refill
	h := s.Handler()

	// A batch bigger than what's left is refused whole, and stores nothing.
	rec, _ := postBatch(t, h, "w", "", []batchItem{
		{Body: raw(`1`)}, {Body: raw(`2`)}, {Body: raw(`3`)}, {Body: raw(`4`)}, {Body: raw(`5`)}, {Body: raw(`6`)},
	})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), refRoomWriterRate) {
		t.Fatalf("oversized batch: %d %s", rec.Code, rec.Body.String())
	}
	// Three items cost three appends: two single pushes are left, then none.
	if rec, _ := postBatch(t, h, "w", "", []batchItem{{Body: raw(`1`)}, {Body: raw(`2`)}, {Body: raw(`3`)}}); rec.Code != 200 {
		t.Fatalf("batch of 3: %d %s", rec.Code, rec.Body.String())
	}
	for i := range 2 {
		if rec, _ := postSingle(t, h, "w", "", "", fmt.Sprintf(`"s%d"`, i)); rec.Code != 200 {
			t.Fatalf("single %d: %d", i, rec.Code)
		}
	}
	if rec, _ := postSingle(t, h, "w", "", "", `"over"`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("single past the quota: %d", rec.Code)
	}
	if rec, _ := postBatch(t, h, "w", "", []batchItem{{Body: raw(`9`)}}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("batch past the quota: %d", rec.Code)
	}
	// Duplicates are charged too, as single re-pushes are.
	if rec, _ := postBatch(t, h, "w", "", []batchItem{{Body: raw(`1`)}}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("duplicate past the quota: %d", rec.Code)
	}
	// Another workspace has its own quota.
	if rec, _ := postBatch(t, h, "w2", "", []batchItem{{Body: raw(`1`)}}); rec.Code != 200 {
		t.Fatalf("other workspace: %d", rec.Code)
	}
}

func TestBatchPushChargesClientWriteRatePerItem(t *testing.T) {
	s := New(Options{Store: newMemoryStore(), Entitlement: entitlementPolicy{kind: entOpen}})
	s.pushLimiter = newIPRateLimiter(0.0001, 4)
	h := s.Handler()
	if rec, _ := postBatch(t, h, "w", "", []batchItem{{Body: raw(`1`)}, {Body: raw(`2`)}, {Body: raw(`3`)}}); rec.Code != 200 {
		t.Fatalf("batch of 3: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ := postBatch(t, h, "w", "", []batchItem{{Body: raw(`4`)}, {Body: raw(`5`)}})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), refWriteRate) {
		t.Fatalf("batch past the client rate: %d %s", rec.Code, rec.Body.String())
	}
}

func TestBatchPushQuotaIsAtomicOverHTTP(t *testing.T) {
	s := New(Options{Store: newMemoryStore(), Entitlement: entitlementPolicy{kind: entOpen}})
	s.lim.roomMaxEnvelopes = 2
	h := s.Handler()
	rec, _ := postBatch(t, h, "w", "", []batchItem{{Body: raw(`1`)}, {Body: raw(`2`)}, {Body: raw(`3`)}})
	if rec.Code == http.StatusOK || !strings.Contains(rec.Body.String(), limRoomEnvelopes) {
		t.Fatalf("over the room quota: %d %s", rec.Code, rec.Body.String())
	}
	lrec := httptest.NewRecorder()
	h.ServeHTTP(lrec, httptest.NewRequest("GET", "/v1/workspaces/w/envelopes", nil))
	if strings.TrimSpace(lrec.Body.String()) != "[]" {
		t.Fatalf("a refused batch stored envelopes: %s", lrec.Body.String())
	}
}

func TestBatchPushValidation(t *testing.T) {
	s := New(Options{Store: newMemoryStore(), Entitlement: entitlementPolicy{kind: entOpen}})
	h := s.Handler()
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/workspaces/w/envelopes:batch", strings.NewReader(body)))
		return rec
	}
	for name, body := range map[string]string{
		"not json":   `{not json`,
		"empty":      `{"envelopes":[]}`,
		"no list":    `{}`,
		"no body":    `{"envelopes":[{"idempotencyKey":"k"}]}`,
		"bad body":   `{"envelopes":[{"body":{]}`,
		"wrong type": `{"envelopes":"x"}`,
	} {
		if rec := post(body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, rec.Code)
		}
	}
	var many []string
	for i := range maxBatchEnvelopes + 1 {
		many = append(many, fmt.Sprintf(`{"body":%d}`, i))
	}
	if rec := post(`{"envelopes":[` + strings.Join(many, ",") + `]}`); rec.Code != http.StatusBadRequest {
		t.Errorf("too many items: got %d, want 400", rec.Code)
	}
	if rec := post(`{"envelopes":[` + strings.Join(many[:maxBatchEnvelopes], ",") + `]}`); rec.Code != http.StatusOK {
		t.Errorf("max items: got %d %s", rec.Code, rec.Body.String())
	}
	// The request body cap is the single push's.
	old := maxRequestBodyBytes
	maxRequestBodyBytes = 64
	defer func() { maxRequestBodyBytes = old }()
	if rec := post(`{"envelopes":[{"body":"` + strings.Repeat("x", 100) + `"}]}`); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("over the body cap: got %d, want 413", rec.Code)
	}
	// Only POST.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/workspaces/w/envelopes:batch", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: got %d, want 405", rec.Code)
	}
}

func TestBatchPushNeedsTheSameAccessAsSinglePush(t *testing.T) {
	sk := testKey(t)
	s := New(Options{Store: newMemoryStore(), Entitlement: entitlementPolicy{kind: entSigned, pubkey: sk.Public().(ed25519.PublicKey)}})
	h := s.Handler()
	if rec, _ := postBatch(t, h, "w", "", []batchItem{{Body: raw(`1`)}}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	tok := issueToken(sk, TokenClaims{Sub: "alice", Plan: "team"})
	if rec, _ := postBatch(t, h, "w", tok, []batchItem{{Body: raw(`1`)}}); rec.Code != http.StatusOK {
		t.Fatalf("valid token: %d %s", rec.Code, rec.Body.String())
	}
}

// guardFunc is a WriteGuard answering every write with f().
type guardFunc func() error

func (g guardFunc) CheckWrite(context.Context, string, *TokenClaims, *http.Request) error { return g() }

func TestBatchPushRunsTheWriteGuard(t *testing.T) {
	st := newMemoryStore()
	s := New(Options{Store: st, Entitlement: entitlementPolicy{kind: entOpen}, WriteGuard: guardFunc(func() error { return fmt.Errorf("no") })})
	h := s.Handler()
	if rec, _ := postBatch(t, h, "w", "", []batchItem{{Body: raw(`1`)}}); rec.Code != http.StatusForbidden {
		t.Fatalf("guarded: %d", rec.Code)
	}
	if rows, _ := st.EnvelopesAfter(t.Context(), "w", 0); len(rows) != 0 {
		t.Fatal("a guarded batch stored envelopes")
	}
}
