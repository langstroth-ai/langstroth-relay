package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Room accounting for SQLite (quota.go): relay_rooms and relay_tenant_usage,
// as in rooms_postgres.go. Writes are serialized on the writer connection,
// so the per-creator count needs no lock.

func (s *sqliteStore) totalRoomBytes(ctx context.Context) (int64, error) {
	s.total.mu.Lock()
	defer s.total.mu.Unlock()
	if !s.total.at.IsZero() && time.Since(s.total.at) < pgTotalTTL {
		return s.total.bytes, nil
	}
	if err := s.refreshTotalLocked(ctx); err != nil {
		return 0, err
	}
	return s.total.bytes, nil
}

// refreshTotalLocked re-reads the cached totals from the read pool (never
// the writer: a caller may be inside a write transaction). Caller holds
// s.total.mu.
func (s *sqliteStore) refreshTotalLocked(ctx context.Context) error {
	var b, r int64
	if err := s.r.QueryRowContext(ctx, `SELECT coalesce(sum(bytes), 0), count(*) FROM relay_rooms`).Scan(&b, &r); err != nil {
		return err
	}
	s.total.bytes, s.total.rooms, s.total.at = b, r, time.Now()
	return nil
}

func (s *sqliteStore) reserveRoom(ctx context.Context, max int64) (bool, error) {
	s.total.mu.Lock()
	defer s.total.mu.Unlock()
	if s.total.at.IsZero() || time.Since(s.total.at) >= pgTotalTTL {
		if err := s.refreshTotalLocked(ctx); err != nil {
			return false, err
		}
	}
	if s.total.rooms >= max {
		return false, nil
	}
	s.total.rooms++
	return true, nil
}

func (s *sqliteStore) addTotal(n int64) {
	s.total.mu.Lock()
	s.total.bytes += n
	s.total.mu.Unlock()
}

func (s *sqliteStore) invalidateTotal() {
	s.total.mu.Lock()
	s.total.at = time.Time{}
	s.total.mu.Unlock()
}

// blobTotalBytes is the attachment bytes held across the relay.
func blobTotalBytes(ctx context.Context, q sqlQuerier) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, `SELECT bytes FROM relay_blob_usage WHERE scope = ?1`, blobScopeTotal).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// touchRoomTx accounts a write of addBytes room bytes and addEnv envelopes
// to room inside tx, creating the room on its first write, and enforces the
// quotas in ctx and the store byte budget. The caller rolls tx back on an
// error, which undoes the accounting with the write.
func (s *sqliteStore) touchRoomTx(ctx context.Context, tx *sql.Tx, room string, addBytes, addEnv int64) error {
	q := quotaFrom(ctx)
	tenant, creator := "", ""
	if q != nil {
		tenant, creator = q.Tenant, q.Creator
	}
	if addBytes > 0 && ((q != nil && q.TotalMaxBytes > 0) || s.maxStoreBytes > 0) {
		total, err := s.totalRoomBytes(ctx)
		if err != nil {
			return err
		}
		if q != nil && q.TotalMaxBytes > 0 && total+addBytes > q.TotalMaxBytes {
			return errQuota(limTotalBytes, tenant)
		}
		if s.maxStoreBytes > 0 {
			blobs, err := blobTotalBytes(ctx, tx)
			if err != nil {
				return err
			}
			if total+blobs+addBytes > s.maxStoreBytes {
				return ErrStoreFull
			}
		}
	}
	var bytes, envs int64
	var rowTenant string
	inserted := false
	err := tx.QueryRowContext(ctx, `
UPDATE relay_rooms SET
  bytes = bytes + ?2,
  envelopes = envelopes + ?3,
  last_write = CASE WHEN ?2 > 0 OR ?3 > 0 THEN ?4 ELSE last_write END
WHERE workspace = ?1
RETURNING bytes, envelopes, tenant`, room, addBytes, addEnv, time.Now().Unix()).Scan(&bytes, &envs, &rowTenant)
	if errors.Is(err, sql.ErrNoRows) {
		inserted = true
		bytes, envs, rowTenant = addBytes, addEnv, tenant
		_, err = tx.ExecContext(ctx,
			`INSERT INTO relay_rooms (workspace, tenant, creator, bytes, envelopes, last_write) VALUES (?1, ?2, ?3, ?4, ?5, ?6)`,
			room, tenant, creator, addBytes, addEnv, time.Now().Unix())
	}
	if err != nil {
		return err
	}
	if q != nil {
		switch {
		case addBytes > 0 && q.RoomMaxBytes > 0 && bytes > q.RoomMaxBytes:
			return errQuota(limRoomBytes, rowTenant)
		case addEnv > 0 && q.RoomMaxEnvelopes > 0 && envs > q.RoomMaxEnvelopes:
			return errQuota(limRoomEnvelopes, rowTenant)
		}
		if inserted && q.TotalMaxRooms > 0 {
			ok, err := s.reserveRoom(ctx, q.TotalMaxRooms)
			if err != nil {
				return err
			}
			if !ok {
				return errQuota(limTotalRooms, rowTenant)
			}
		}
		if inserted && q.CreatorMaxRooms > 0 && creator != "" {
			var n int64
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM relay_rooms WHERE creator = ?1`, creator).Scan(&n); err != nil {
				return err
			}
			if n > q.CreatorMaxRooms {
				return errQuota(limClientRooms, rowTenant)
			}
		}
	}
	if rowTenant != "" && (addBytes != 0 || inserted) {
		var newRoom int64
		if inserted {
			newRoom = 1
		}
		var tb, tr int64
		if err := tx.QueryRowContext(ctx, `
INSERT INTO relay_tenant_usage (tenant, bytes, rooms) VALUES (?1, ?2, ?3)
ON CONFLICT (tenant) DO UPDATE SET bytes = relay_tenant_usage.bytes + excluded.bytes, rooms = relay_tenant_usage.rooms + excluded.rooms
RETURNING bytes, rooms`, rowTenant, addBytes, newRoom).Scan(&tb, &tr); err != nil {
			return err
		}
		if q != nil {
			switch {
			case addBytes > 0 && q.TenantMaxBytes > 0 && tb > q.TenantMaxBytes:
				return errQuota(limTenantBytes, rowTenant)
			case inserted && q.TenantMaxRooms > 0 && tr > q.TenantMaxRooms:
				return errQuota(limTenantRooms, rowTenant)
			}
		}
	}
	return nil
}

func (s *sqliteStore) RoomTotals(ctx context.Context) (int64, int64, error) {
	var rooms, bytes int64
	err := s.r.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(bytes), 0) FROM relay_rooms`).Scan(&rooms, &bytes)
	return rooms, bytes, err
}

func (s *sqliteStore) TenantUsage(ctx context.Context, tenant string) (int64, int64, error) {
	var bytes, rooms int64
	if tenant == "" {
		err := s.r.QueryRowContext(ctx, `SELECT coalesce(sum(bytes), 0), count(*) FROM relay_rooms WHERE tenant = ''`).Scan(&bytes, &rooms)
		return bytes, rooms, err
	}
	err := s.r.QueryRowContext(ctx, `SELECT bytes, rooms FROM relay_tenant_usage WHERE tenant = ?1`, tenant).Scan(&bytes, &rooms)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return bytes, rooms, err
}

func (s *sqliteStore) ListRooms(ctx context.Context, tenant, after string, limit int) ([]RoomUsage, error) {
	if limit <= 0 {
		limit = maxTenantRoomPage
	}
	rows, err := s.r.QueryContext(ctx,
		`SELECT workspace, tenant, bytes, envelopes, last_write FROM relay_rooms
		 WHERE tenant = ?1 AND workspace > ?2 ORDER BY workspace LIMIT ?3`, tenant, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RoomUsage{}
	for rows.Next() {
		var r RoomUsage
		if err := rows.Scan(&r.Room, &r.Tenant, &r.Bytes, &r.Envelopes, &r.LastWrite); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// expireRoomsTx deletes the stored data of rooms (and, with roster, their
// roster and invites), their blobs and their accounting rows. relay_seq is
// kept, so a room written again continues its sequence.
func (s *sqliteStore) expireRoomsTx(ctx context.Context, tx *sql.Tx, rooms []string, roster bool) error {
	if len(rooms) == 0 {
		return nil
	}
	args := make([]any, len(rooms))
	for i, r := range rooms {
		args[i] = r
	}
	in := "(" + inArgs(1, len(rooms)) + ")"
	tables := []string{"relay_envelopes", "relay_keyring", "relay_candidates", "relay_presence"}
	if roster {
		tables = append(tables, "relay_workspace_members", "relay_workspace_invites")
	}
	for _, t := range tables {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t+` WHERE workspace IN `+in, args...); err != nil {
			return err
		}
	}
	if _, err := deleteBlobsSQLiteTx(ctx, tx, `DELETE FROM relay_blobs WHERE workspace IN `+in+blobReturning, args...); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT tenant, sum(bytes), count(*) FROM relay_rooms WHERE workspace IN `+in+` AND tenant <> '' GROUP BY tenant`, args...)
	if err != nil {
		return err
	}
	type use struct {
		tenant       string
		bytes, rooms int64
	}
	var uses []use
	for rows.Next() {
		var u use
		if err := rows.Scan(&u.tenant, &u.bytes, &u.rooms); err != nil {
			rows.Close()
			return err
		}
		uses = append(uses, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range uses {
		if _, err := tx.ExecContext(ctx,
			`UPDATE relay_tenant_usage SET bytes = bytes - ?2, rooms = rooms - ?3 WHERE tenant = ?1`,
			u.tenant, u.bytes, u.rooms); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM relay_rooms WHERE workspace IN `+in, args...)
	return err
}

func (s *sqliteStore) PurgeRoom(ctx context.Context, room string) (bool, error) {
	var existed bool
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM relay_rooms WHERE workspace = ?1)
			OR EXISTS (SELECT 1 FROM relay_workspace_members WHERE workspace = ?1)`, room).Scan(&existed); err != nil {
			return err
		}
		return s.expireRoomsTx(ctx, tx, []string{room}, true)
	})
	if err != nil {
		return false, err
	}
	s.invalidateTotal()
	return existed, nil
}

// PruneIdleRooms expires rooms last written before cutoff, in batches (one
// transaction each, so the writer is never held for long).
func (s *sqliteStore) PruneIdleRooms(ctx context.Context, cutoff int64) (int64, error) {
	const batch = 500
	var total int64
	for {
		var n int64
		err := s.writeTx(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx,
				`SELECT workspace FROM relay_rooms WHERE last_write < ?1 ORDER BY workspace LIMIT ?2`, cutoff, batch)
			if err != nil {
				return err
			}
			var rooms []string
			for rows.Next() {
				var w string
				if err := rows.Scan(&w); err != nil {
					rows.Close()
					return err
				}
				rooms = append(rooms, w)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			n = int64(len(rooms))
			return s.expireRoomsTx(ctx, tx, rooms, false)
		})
		if err != nil {
			n = 0
		}
		total += n
		if err != nil || n < batch {
			if total > 0 {
				s.invalidateTotal()
			}
			return total, err
		}
	}
}
