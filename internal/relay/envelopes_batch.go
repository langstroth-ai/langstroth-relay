package relay

import (
	"encoding/json"
	"net/http"
)

// POST /v1/workspaces/{id}/envelopes:batch appends up to maxBatchEnvelopes
// envelopes in one request and, on the store, in one transaction:
//
//	{"envelopes":[{"body":<opaque JSON>,"idempotencyKey":"<optional>"}, ...]}
//	→ 200 {"results":[{"seq":N,"duplicate":false}, ...]}   (one per item, in order)
//
// A batch of more than batchMaxEnvelopes items (GET /v1/capabilities) gets
// 400: split it. Each item is what one POST /envelopes would send: body is the request body
// a single push carries, and idempotencyKey takes the place of its
// Idempotency-Key header (absent: the body's hash is the key, as for a single
// push). The request is checked exactly like that many single pushes, before
// anything is stored: the same access gate and WriteGuard, the same body cap
// (for the whole request), and the per-client and per-(workspace, writer)
// rates charged one token per item. Either every new item is stored, with
// consecutive seqs in item order, or none is and the request fails as a single
// push would (a quota answers 429/507 with the same refusal codes).
// duplicate=true marks an item whose key was already stored, or appeared
// earlier in the batch; its seq is the stored one.
//
// Registered only when the Store implements EnvelopeBatchStore (both built-in
// stores do); GET /v1/capabilities reports it as batchPush.

// maxBatchEnvelopes caps the items of one batch.
const maxBatchEnvelopes = 100

// batchMaxEnvelopes is the largest batch this relay can ever accept:
// maxBatchEnvelopes, lowered to the burst of the per-client push rate and of
// the per-(workspace, writer) rate when an operator sets either below it. A
// batch costs one token per item from each bucket at once, so a batch bigger
// than a bucket could never pass and would be refused with 429 forever. It is
// what GET /v1/capabilities advertises; a bigger batch gets 400.
func (s *Server) batchMaxEnvelopes() int {
	n := maxBatchEnvelopes
	for _, l := range []*ipRateLimiter{s.pushLimiter, s.wsWriterLimit} {
		if l == nil || l.rate <= 0 {
			continue
		}
		if b := int(l.burst); b < n {
			n = b
		}
	}
	return max(n, 1)
}

type batchEnvelopeItem struct {
	Body           json.RawMessage `json:"body"`
	IdempotencyKey string          `json:"idempotencyKey,omitempty"`
}

type batchEnvelopeReq struct {
	Envelopes []batchEnvelopeItem `json:"envelopes"`
}

type batchEnvelopeResult struct {
	Seq       uint64 `json:"seq"`
	Duplicate bool   `json:"duplicate"`
}

type batchEnvelopeResp struct {
	Results []batchEnvelopeResult `json:"results"`
}

func (s *Server) postEnvelopeBatch(w http.ResponseWriter, r *http.Request) {
	bs, ok := s.store.(EnvelopeBatchStore)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// The request itself costs what a single push costs; the remaining items
	// are charged below, once their number is known.
	if !s.limitWrite(w, r) {
		return
	}
	id := r.PathValue("id")
	var req batchEnvelopeReq
	if !readJSON(w, r, &req) {
		return
	}
	n := len(req.Envelopes)
	if n == 0 {
		http.Error(w, "envelopes is empty", http.StatusBadRequest)
		return
	}
	if n > s.batchMaxEnvelopes() {
		http.Error(w, "too many envelopes in one batch (see batchMaxEnvelopes in GET /v1/capabilities)", http.StatusBadRequest)
		return
	}
	for _, it := range req.Envelopes {
		if len(it.Body) == 0 {
			http.Error(w, "an envelope has no body", http.StatusBadRequest)
			return
		}
	}
	if rateRefusedN(w, s.pushLimiter, clientKey(r), n-1, refWriteRate, "rate limit exceeded") {
		return
	}
	if s.writerQuotaRefused(w, r, id, n) {
		return
	}
	if !s.enforceWrite(w, r, id) {
		return
	}
	items := make([]EnvelopeAppend, n)
	for i, it := range req.Envelopes {
		items[i] = EnvelopeAppend{Body: it.Body, DedupKey: dedupKeyWith(r, it.IdempotencyKey, it.Body)}
	}
	res, err := bs.AppendEnvelopes(r.Context(), id, items)
	if storeErr(w, err) {
		return
	}
	out := batchEnvelopeResp{Results: make([]batchEnvelopeResult, len(res))}
	for i, x := range res {
		s.afterWorkspaceWrite(r.Context(), id, x.Seq)
		out.Results[i] = batchEnvelopeResult{Seq: x.Seq, Duplicate: x.Duplicate}
	}
	writeJSON(w, http.StatusOK, out)
}
