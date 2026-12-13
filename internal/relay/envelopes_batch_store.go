package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// EnvelopeAppend is one envelope of a batch append: the opaque body and its
// idempotency key (see Store.AppendEnvelope; empty disables dedup).
type EnvelopeAppend struct {
	Body     json.RawMessage
	DedupKey string
}

// EnvelopeAppendResult is where one envelope of a batch landed. Duplicate is
// true when its key was already stored (or appeared earlier in the same
// batch); Seq is then the seq it was stored under.
type EnvelopeAppendResult struct {
	Seq       uint64
	Duplicate bool
}

// EnvelopeBatchStore is implemented by stores that can append several
// envelopes to one workspace atomically: either every new envelope is stored,
// with consecutive seqs in item order, or none is and an error is returned.
// Quotas and the byte budget are checked against the batch as a whole. All
// built-in stores (memory, SQLite, Postgres) implement it;
// POST /v1/workspaces/{id}/envelopes:batch is served only when the
// configured Store does.
type EnvelopeBatchStore interface {
	AppendEnvelopes(ctx context.Context, workspace string, items []EnvelopeAppend) ([]EnvelopeAppendResult, error)
}

// batchPlan sorts a batch into envelopes to append and duplicates, given a
// lookup of keys already stored. fresh lists the indexes to append in order;
// dupOf maps an in-batch duplicate to the index of its first occurrence.
type batchPlan struct {
	out      []EnvelopeAppendResult
	fresh    []int
	dupOf    map[int]int
	addBytes int64
}

func planBatch(items []EnvelopeAppend, stored func(key string) (uint64, bool)) batchPlan {
	p := batchPlan{out: make([]EnvelopeAppendResult, len(items)), dupOf: map[int]int{}}
	first := map[string]int{}
	for i, it := range items {
		if it.DedupKey != "" {
			if seq, ok := stored(it.DedupKey); ok {
				p.out[i] = EnvelopeAppendResult{Seq: seq, Duplicate: true}
				continue
			}
			if j, ok := first[it.DedupKey]; ok {
				p.out[i].Duplicate = true
				p.dupOf[i] = j
				continue
			}
			first[it.DedupKey] = i
		}
		p.fresh = append(p.fresh, i)
		p.addBytes += int64(len(it.Body))
	}
	return p
}

// assign fills in the seqs of the fresh envelopes (consecutive from firstSeq)
// and of their in-batch duplicates.
func (p *batchPlan) assign(firstSeq uint64) {
	for n, i := range p.fresh {
		p.out[i].Seq = firstSeq + uint64(n)
	}
	for i, j := range p.dupOf {
		p.out[i].Seq = p.out[j].Seq
	}
}

// ── memory ───────────────────────────────────────────────────────────────────

func (s *memoryStore) AppendEnvelopes(ctx context.Context, workspace string, items []EnvelopeAppend) ([]EnvelopeAppendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendEnvelopesLocked(ctx, workspace, items)
}

// appendEnvelopesLocked is the one append path of the memory store (a single
// append is a batch of one). Everything is checked before anything changes,
// so a refused batch leaves the store as it was. Caller holds s.mu.
func (s *memoryStore) appendEnvelopesLocked(ctx context.Context, workspace string, items []EnvelopeAppend) ([]EnvelopeAppendResult, error) {
	w := s.workspaces[workspace]
	p := planBatch(items, func(k string) (uint64, bool) {
		if w == nil {
			return 0, false
		}
		seq, ok := w.dedup[k]
		return seq, ok
	})
	if len(p.fresh) == 0 {
		return p.out, nil // all already stored: an idempotent no-op, even when full
	}
	w, err := s.workspaceForWrite(ctx, workspace, p.addBytes, int64(len(p.fresh)))
	if err != nil {
		return nil, err
	}
	// Realign envKey with envelopes in case envelopes were populated directly
	// (older snapshots without keys, or tests): pad the older prefix with empty
	// keys so the appends below stay index-aligned.
	if len(w.envKey) < len(w.envelopes) {
		w.envKey = append(make([]string, len(w.envelopes)-len(w.envKey)), w.envKey...)
	}
	p.assign(w.nextSeq + 1)
	now := time.Now().Unix()
	for _, i := range p.fresh {
		it := items[i]
		w.nextSeq++
		w.envelopes = append(w.envelopes, Envelope{Seq: w.nextSeq, Body: it.Body})
		w.envAt = append(w.envAt, now)
		w.envKey = append(w.envKey, it.DedupKey)
		if it.DedupKey != "" {
			if w.dedup == nil {
				w.dedup = map[string]uint64{}
			}
			w.dedup[it.DedupKey] = w.nextSeq
		}
	}
	// Wake SSE subscribers once with the newest seq; only reached when
	// something new was stored, so a re-push never spams. publish is
	// non-blocking and takes a separate mutex, so holding s.mu here is safe.
	s.notify.publish(workspace, w.nextSeq)
	return p.out, nil
}

// ── postgres ─────────────────────────────────────────────────────────────────

// maxBatchRetries bounds the retries of a batch that lost a race on a dedup
// key to a concurrent push (the retry sees the winner's key as a duplicate).
const maxBatchRetries = 3

func (s *postgresStore) AppendEnvelopes(ctx context.Context, workspace string, items []EnvelopeAppend) ([]EnvelopeAppendResult, error) {
	for attempt := 1; ; attempt++ {
		out, err := s.appendEnvelopesTx(ctx, workspace, items)
		var pgErr *pgconn.PgError
		if err != nil && attempt < maxBatchRetries && errors.As(err, &pgErr) && pgErr.Code == "23505" {
			continue
		}
		return out, err
	}
}

// appendEnvelopesTx appends the batch in one transaction: one seq block, one
// room accounting update and one multi-row insert.
func (s *postgresStore) appendEnvelopesTx(ctx context.Context, workspace string, items []EnvelopeAppend) ([]EnvelopeAppendResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var keys []string
	for _, it := range items {
		if it.DedupKey != "" {
			keys = append(keys, it.DedupKey)
		}
	}
	stored := map[string]uint64{}
	if len(keys) > 0 {
		rows, err := tx.Query(ctx,
			`SELECT dedup_key, seq FROM relay_envelopes WHERE workspace = $1 AND dedup_key = ANY($2)`,
			workspace, keys)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k string
			var seq uint64
			if err := rows.Scan(&k, &seq); err != nil {
				rows.Close()
				return nil, err
			}
			stored[k] = seq
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	p := planBatch(items, func(k string) (uint64, bool) {
		seq, ok := stored[k]
		return seq, ok
	})
	if len(p.fresh) == 0 {
		return p.out, nil
	}
	n := int64(len(p.fresh))
	var last uint64
	if err := tx.QueryRow(ctx,
		`INSERT INTO relay_seq (scope, next_seq) VALUES ($1, $2)
		 ON CONFLICT (scope) DO UPDATE SET next_seq = relay_seq.next_seq + EXCLUDED.next_seq
		 RETURNING next_seq`, "ws:"+workspace, n).Scan(&last); err != nil {
		return nil, err
	}
	if err := s.touchRoomTx(ctx, tx, workspace, p.addBytes, n); err != nil {
		return nil, err
	}
	p.assign(last - uint64(n) + 1)
	seqs := make([]int64, 0, n)
	bodies := make([]string, 0, n)
	dkeys := make([]*string, 0, n) // NULL when dedup is disabled, as in AppendEnvelope
	for _, i := range p.fresh {
		seqs = append(seqs, int64(p.out[i].Seq))
		// body as a string, not []byte: see AppendEnvelope.
		bodies = append(bodies, string(items[i].Body))
		if k := items[i].DedupKey; k != "" {
			dkeys = append(dkeys, &k)
		} else {
			dkeys = append(dkeys, nil)
		}
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO relay_envelopes (workspace, seq, body, dedup_key, created_at)
		 SELECT $1, t.seq, t.body, t.dedup_key, $5
		 FROM unnest($2::bigint[], $3::text[], $4::text[]) AS t(seq, body, dedup_key)`,
		workspace, seqs, bodies, dkeys, time.Now().Unix()); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.addTotal(p.addBytes)
	s.notify.publish(workspace, last)
	return p.out, nil
}
