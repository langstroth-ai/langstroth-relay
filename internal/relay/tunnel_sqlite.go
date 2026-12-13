package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// TunnelStore for SQLite, as in tunnel_store.go's Postgres half.

func (s *sqliteStore) TunnelHostsOfTenant(ctx context.Context, tenant string) (int64, error) {
	var n int64
	err := s.r.QueryRowContext(ctx, `SELECT count(*) FROM relay_tunnel_hosts WHERE tenant = ?1`, tenant).Scan(&n)
	return n, err
}

func (s *sqliteStore) TunnelHost(ctx context.Context, hostID string) (*TunnelHostRecord, error) {
	var r TunnelHostRecord
	err := s.r.QueryRowContext(ctx,
		`SELECT host_id, pub, created_at, last_seen, active, tenant FROM relay_tunnel_hosts WHERE host_id = ?1`, hostID).
		Scan(&r.HostID, &r.Pub, &r.CreatedAt, &r.LastSeen, &r.Active, &r.Tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *sqliteStore) UpsertTunnelHost(ctx context.Context, rec TunnelHostRecord) error {
	_, err := s.w.ExecContext(ctx, `
INSERT INTO relay_tunnel_hosts (host_id, pub, created_at, last_seen, active, tenant) VALUES (?1, ?2, ?3, ?4, ?5, ?6)
ON CONFLICT (host_id) DO UPDATE SET last_seen = excluded.last_seen, active = excluded.active`,
		rec.HostID, rec.Pub, rec.CreatedAt, rec.LastSeen, rec.Active, rec.Tenant)
	return err
}

func (s *sqliteStore) DeleteTunnelHost(ctx context.Context, hostID string) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM relay_tunnel_push_tokens WHERE host_id = ?1`,
			`DELETE FROM relay_tunnel_revocations WHERE host_id = ?1`,
			`DELETE FROM relay_tunnel_hosts WHERE host_id = ?1`,
		} {
			if _, err := tx.ExecContext(ctx, q, hostID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *sqliteStore) RevokeTunnelPhone(ctx context.Context, hostID, pid string, exp int64) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO relay_tunnel_revocations (host_id, pid, exp) VALUES (?1, ?2, ?3)
ON CONFLICT (host_id, pid) DO UPDATE SET exp = max(relay_tunnel_revocations.exp, excluded.exp)`,
			hostID, pid, exp); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM relay_tunnel_push_tokens WHERE host_id = ?1 AND pid = ?2`, hostID, pid)
		return err
	})
}

func (s *sqliteStore) TunnelPhoneRevoked(ctx context.Context, hostID, pid string, now int64) (bool, error) {
	var n int
	err := s.r.QueryRowContext(ctx,
		`SELECT count(*) FROM relay_tunnel_revocations WHERE host_id = ?1 AND pid = ?2 AND exp > ?3`,
		hostID, pid, now).Scan(&n)
	return n > 0, err
}

func (s *sqliteStore) SetTunnelPushToken(ctx context.Context, hostID, pid string, tok *PushToken, now int64) error {
	if tok == nil {
		_, err := s.w.ExecContext(ctx, `DELETE FROM relay_tunnel_push_tokens WHERE host_id = ?1 AND pid = ?2`, hostID, pid)
		return err
	}
	_, err := s.w.ExecContext(ctx, `
INSERT INTO relay_tunnel_push_tokens (host_id, pid, token, env, topic, provider, app, updated_at) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)
ON CONFLICT (host_id, pid) DO UPDATE SET token = excluded.token, env = excluded.env, topic = excluded.topic,
  provider = excluded.provider, app = excluded.app, updated_at = excluded.updated_at`,
		hostID, pid, tok.Token, tok.Env, tok.Topic, tok.ProviderName(), tok.App, now)
	return err
}

func (s *sqliteStore) TunnelPushToken(ctx context.Context, hostID, pid string) (*PushToken, error) {
	var t PushToken
	err := s.r.QueryRowContext(ctx,
		`SELECT token, env, topic, provider, app FROM relay_tunnel_push_tokens WHERE host_id = ?1 AND pid = ?2`, hostID, pid).
		Scan(&t.Token, &t.Env, &t.Topic, &t.Provider, &t.App)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *sqliteStore) PruneTunnel(ctx context.Context, now int64, pendingMaxAge time.Duration) (int64, error) {
	var n int64
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM relay_tunnel_revocations WHERE exp <= ?1`, now)
		if err != nil {
			return err
		}
		n += rowsAffected(res)
		cutoff := now - int64(pendingMaxAge/time.Second)
		stale := `SELECT host_id FROM relay_tunnel_hosts WHERE NOT active AND last_seen < ?1`
		for _, q := range []string{
			`DELETE FROM relay_tunnel_push_tokens WHERE host_id IN (` + stale + `)`,
			`DELETE FROM relay_tunnel_revocations WHERE host_id IN (` + stale + `)`,
		} {
			if _, err := tx.ExecContext(ctx, q, cutoff); err != nil {
				return err
			}
		}
		res, err = tx.ExecContext(ctx, `DELETE FROM relay_tunnel_hosts WHERE NOT active AND last_seen < ?1`, cutoff)
		if err != nil {
			return err
		}
		n += rowsAffected(res)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// The SQLite store implements every optional interface the Postgres store
// does, so the server enables the same features on both.
var (
	_ Store              = (*sqliteStore)(nil)
	_ TunnelStore        = (*sqliteStore)(nil)
	_ tenantHostCounter  = (*sqliteStore)(nil)
	_ ContactStore       = (*sqliteStore)(nil)
	_ blobStore          = (*sqliteStore)(nil)
	_ blobRetainer       = (*sqliteStore)(nil)
	_ roomStore          = (*sqliteStore)(nil)
	_ envelopePager      = (*sqliteStore)(nil)
	_ boundedLister      = (*sqliteStore)(nil)
	_ notifyStore        = (*sqliteStore)(nil)
	_ housekeepingPruner = (*sqliteStore)(nil)
)
