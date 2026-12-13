package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// SQLite ContactStore, as in contacts_postgres.go: records and drops are TEXT
// (returned byte for byte), drop-box seqs use relay_seq scope "cdrop:<cid>"
// started at contactSeqBase, and ContactLimits.MaxBytes bounds record plus
// drop bytes across the relay.

func (s *sqliteStore) admitContactBytes(ctx context.Context, add, max int64) error {
	if max <= 0 {
		return nil
	}
	t := &s.contactTotal
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.at.IsZero() || time.Since(t.at) >= pgTotalTTL {
		var b int64
		if err := s.r.QueryRowContext(ctx, `SELECT
  (SELECT coalesce(sum(octet_length(record)), 0) FROM relay_contacts) +
  (SELECT coalesce(sum(octet_length(blob)), 0) FROM relay_contact_drop)`).Scan(&b); err != nil {
			return err
		}
		t.bytes, t.at = b, time.Now()
	}
	if t.bytes+add > max {
		return ErrContactsFull
	}
	t.bytes += add
	return nil
}

func startContactSeqSQLiteTx(ctx context.Context, tx *sql.Tx, cid string, now int64) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO relay_seq (scope, next_seq) VALUES (?1, ?2)
ON CONFLICT (scope) DO UPDATE SET next_seq = max(relay_seq.next_seq, excluded.next_seq)`,
		contactSeqScope(cid), int64(contactSeqBase(now)))
	return err
}

func wipeContactSQLiteTx(ctx context.Context, tx *sql.Tx, cid string) error {
	for _, q := range []string{
		`DELETE FROM relay_contact_drop WHERE cid = ?1`,
		`DELETE FROM relay_contacts WHERE cid = ?1`,
	} {
		if _, err := tx.ExecContext(ctx, q, cid); err != nil {
			return err
		}
	}
	return nil
}

func (s *sqliteStore) PutContact(ctx context.Context, cid, keyHash string, record json.RawMessage, now, expiresAt int64, lim ContactLimits) (bool, error) {
	created := false
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		var stored string
		var exp int64
		err := tx.QueryRowContext(ctx, `SELECT write_key_hash, expires_at FROM relay_contacts WHERE cid = ?1`, cid).Scan(&stored, &exp)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err := s.admitContactBytes(ctx, int64(len(record)), lim.MaxBytes); err != nil {
				return err
			}
			// A fresh cid: clear any drop-box leftovers of a pruned predecessor.
			if _, err := tx.ExecContext(ctx, `DELETE FROM relay_contact_drop WHERE cid = ?1`, cid); err != nil {
				return err
			}
		case err != nil:
			return err
		case exp <= now:
			// Expired: during the reclaim hold only the old key may create
			// it again; after it the cid is free.
			if now < exp+int64(lim.ReclaimHold/time.Second) && !constantTimeEq(stored, keyHash) {
				return ErrContactKey
			}
			if err := s.admitContactBytes(ctx, int64(len(record)), lim.MaxBytes); err != nil {
				return err
			}
			if err := wipeContactSQLiteTx(ctx, tx, cid); err != nil {
				return err
			}
		default:
			if !constantTimeEq(stored, keyHash) {
				return ErrContactKey
			}
			_, err := tx.ExecContext(ctx,
				`UPDATE relay_contacts SET record = ?2, updated_at = ?3, expires_at = ?4 WHERE cid = ?1`,
				cid, string(record), now, expiresAt)
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relay_contacts (cid, write_key_hash, record, updated_at, expires_at) VALUES (?1, ?2, ?3, ?4, ?5)`,
			cid, keyHash, string(record), now, expiresAt); err != nil {
			return err
		}
		if err := startContactSeqSQLiteTx(ctx, tx, cid, now); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return created, nil
}

func (s *sqliteStore) GetContact(ctx context.Context, cid string, now int64) (*ContactRecord, error) {
	var r ContactRecord
	var rec string
	err := s.r.QueryRowContext(ctx,
		`SELECT write_key_hash, record, updated_at, expires_at FROM relay_contacts WHERE cid = ?1 AND expires_at > ?2`,
		cid, now).Scan(&r.WriteKeyHash, &rec, &r.UpdatedAt, &r.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.CID, r.Record = cid, json.RawMessage(rec)
	return &r, nil
}

// ownedContactSQLite checks the live record's key hash.
func ownedContactSQLite(ctx context.Context, q sqlQuerier, cid, keyHash string, now int64) error {
	var stored string
	err := q.QueryRowContext(ctx,
		`SELECT write_key_hash FROM relay_contacts WHERE cid = ?1 AND expires_at > ?2`, cid, now).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrContactNotFound
	}
	if err != nil {
		return err
	}
	if !constantTimeEq(stored, keyHash) {
		return ErrContactKey
	}
	return nil
}

func (s *sqliteStore) DeleteContact(ctx context.Context, cid, keyHash string, now int64) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		if err := ownedContactSQLite(ctx, tx, cid, keyHash, now); err != nil {
			return err
		}
		return wipeContactSQLiteTx(ctx, tx, cid)
	})
}

func (s *sqliteStore) AppendContactDrop(ctx context.Context, cid string, blob json.RawMessage, now int64, lim ContactLimits) (uint64, error) {
	var seq uint64
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM relay_contacts WHERE cid = ?1 AND expires_at > ?2`, cid, now).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrContactNotFound
		}
		if err != nil {
			return err
		}
		if err := s.admitContactBytes(ctx, int64(len(blob)), lim.MaxBytes); err != nil {
			return err
		}
		n, err := nextSeqTx(ctx, tx, contactSeqScope(cid))
		if err != nil {
			return err
		}
		snd := dropSenderFrom(ctx)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relay_contact_drop (cid, seq, blob, created_at, sender, verified) VALUES (?1, ?2, ?3, ?4, ?5, ?6)`,
			cid, int64(n), string(blob), now, dropSenderHash(cid, snd), snd.Verified); err != nil {
			return err
		}
		if lim.DropMaxRows > 0 || lim.DropMaxBoxBytes > 0 {
			var rows, bytes int64
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*), COALESCE(SUM(octet_length(blob)), 0) FROM relay_contact_drop WHERE cid = ?1`, cid).
				Scan(&rows, &bytes); err != nil {
				return err
			}
			if (lim.DropMaxRows > 0 && rows > int64(lim.DropMaxRows)) || (lim.DropMaxBoxBytes > 0 && bytes > int64(lim.DropMaxBoxBytes)) {
				if err := evictContactDropsSQLiteTx(ctx, tx, cid, lim); err != nil {
					return err
				}
			}
		}
		seq = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return seq, nil
}

// evictContactDropsSQLiteTx trims a full box per dropEvictions, reading only
// the eviction metadata.
func evictContactDropsSQLiteTx(ctx context.Context, tx *sql.Tx, cid string, lim ContactLimits) error {
	rows, err := tx.QueryContext(ctx, `
SELECT seq, octet_length(blob), sender, verified, delivered FROM relay_contact_drop WHERE cid = ?1 ORDER BY seq`, cid)
	if err != nil {
		return err
	}
	var drops []ContactDrop
	for rows.Next() {
		var d ContactDrop
		var seq int64
		var size int
		if err := rows.Scan(&seq, &size, &d.sender, &d.verified, &d.delivered); err != nil {
			rows.Close()
			return err
		}
		d.Seq = uint64(seq)
		d.Blob = make(json.RawMessage, size) // length only: dropEvictions counts bytes
		drops = append(drops, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	ev := dropEvictions(drops, lim)
	if len(ev) == 0 {
		return nil
	}
	args := make([]any, 0, len(ev)+1)
	args = append(args, cid)
	for _, j := range ev {
		args = append(args, int64(drops[j].Seq))
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM relay_contact_drop WHERE cid = ?1 AND seq IN (`+inArgs(2, len(ev))+`)`, args...)
	return err
}

func (s *sqliteStore) ContactDropsAfter(ctx context.Context, cid, keyHash string, after uint64, limit, maxBytes int, now int64) ([]ContactDrop, bool, error) {
	out := []ContactDrop{}
	more := false
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		if err := ownedContactSQLite(ctx, tx, cid, keyHash, now); err != nil {
			return err
		}
		q := `SELECT seq, blob, created_at FROM relay_contact_drop WHERE cid = ?1 AND seq > ?2 ORDER BY seq`
		args := []any{cid, seqArg(after)}
		if limit > 0 {
			q += ` LIMIT ?3`
			args = append(args, limit+1)
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		size := 0
		for rows.Next() {
			var d ContactDrop
			var seq int64
			var blob string
			if err := rows.Scan(&seq, &blob, &d.CreatedAt); err != nil {
				rows.Close()
				return err
			}
			if len(out) > 0 && ((limit > 0 && len(out) >= limit) || (maxBytes > 0 && size+len(blob) > maxBytes)) {
				more = true
				break
			}
			d.Seq, d.Blob = uint64(seq), json.RawMessage(blob)
			out = append(out, d)
			size += len(blob)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		// Served drops count as delivered: a full box evicts them first.
		if len(out) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE relay_contact_drop SET delivered = 1
WHERE cid = ?1 AND seq >= ?2 AND seq <= ?3 AND NOT delivered`, cid, int64(out[0].Seq), int64(out[len(out)-1].Seq)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, more, nil
}

func (s *sqliteStore) AckContactDrops(ctx context.Context, cid, keyHash string, through uint64, now int64) (int64, error) {
	var n int64
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		if err := ownedContactSQLite(ctx, tx, cid, keyHash, now); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM relay_contact_drop WHERE cid = ?1 AND seq <= ?2`, cid, seqArg(through))
		if err != nil {
			return err
		}
		n = rowsAffected(res)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// sqlitePruneContactSeqsSQL deletes the "cdrop:<cid>" seq counters of
// contact records that are gone. The range on scope searches relay_seq's
// primary key, and comparing the bare cid lets SQLite probe relay_contacts'
// primary key once per seq row; a correlated subquery joining on
// 'cdrop:' || cid can use neither, which makes the statement quadratic in
// the number of contacts (it runs inside the single write transaction).
// ';' is the character after ':', so the range is exactly the "cdrop:"
// prefix under the default BINARY collation.
const sqlitePruneContactSeqsSQL = `
DELETE FROM relay_seq WHERE scope >= 'cdrop:' AND scope < 'cdrop;'
  AND substr(scope, 7) NOT IN (SELECT cid FROM relay_contacts WHERE cid IS NOT NULL)`

func (s *sqliteStore) PruneContacts(ctx context.Context, now int64, dropMaxAge, reclaimHold time.Duration) (int64, error) {
	var n int64
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM relay_contact_drop WHERE cid IN (SELECT cid FROM relay_contacts WHERE expires_at <= ?1)`, now)
		if err != nil {
			return err
		}
		n += rowsAffected(res)
		// An expired record keeps only its key hash during the reclaim hold.
		if _, err := tx.ExecContext(ctx, `UPDATE relay_contacts SET record = '' WHERE expires_at <= ?1 AND record <> ''`, now); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, `DELETE FROM relay_contacts WHERE expires_at <= ?1`, now-int64(reclaimHold/time.Second))
		if err != nil {
			return err
		}
		n += rowsAffected(res)
		// Seq counters of records that are gone.
		if _, err := tx.ExecContext(ctx, sqlitePruneContactSeqsSQL); err != nil {
			return err
		}
		if dropMaxAge > 0 {
			res, err = tx.ExecContext(ctx, `DELETE FROM relay_contact_drop WHERE created_at < ?1`, now-int64(dropMaxAge/time.Second))
			if err != nil {
				return err
			}
			n += rowsAffected(res)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}
