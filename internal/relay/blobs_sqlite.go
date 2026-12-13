package relay

import (
	"context"
	"database/sql"
	"errors"
	"sort"
)

// blobStore for SQLite (blobs.go), as in blobs_postgres.go: relay_blob_usage
// holds running totals per scope, updated in the same transaction as every
// insert and delete. Writes are serialized, so the quota checks see the
// totals no other upload can change before the commit.

func (s *sqliteStore) PutBlob(ctx context.Context, meta BlobMeta, data []byte, q blobQuota) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		var tenant string
		if err := tx.QueryRowContext(ctx, `SELECT tenant FROM relay_rooms WHERE workspace = ?1`, meta.Room).Scan(&tenant); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errNoRoom
			}
			return err
		}
		size := int64(len(data))
		scopes := blobScopes(meta.Room, tenant, meta.Uploader)
		sort.Strings(scopes)
		for _, sc := range scopes {
			var bytes, count int64
			if err := tx.QueryRowContext(ctx, `
INSERT INTO relay_blob_usage (scope, bytes, count) VALUES (?1, ?2, 1)
ON CONFLICT (scope) DO UPDATE SET bytes = relay_blob_usage.bytes + excluded.bytes, count = relay_blob_usage.count + 1
RETURNING bytes, count`, sc, size).Scan(&bytes, &count); err != nil {
				return err
			}
			if lim := blobScopeRefusal(sc, tenant, bytes, count, q); lim != "" {
				return errQuota(lim, tenant)
			}
			if sc == blobScopeTotal && s.maxStoreBytes > 0 {
				rooms, err := s.totalRoomBytes(ctx)
				if err != nil {
					return err
				}
				if rooms+bytes > s.maxStoreBytes {
					return ErrStoreFull
				}
			}
		}
		_, err := tx.ExecContext(ctx, `
INSERT INTO relay_blobs (workspace, id, tenant, uploader, size, sha256, created_at, expires_at, data, bound)
VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10)`,
			meta.Room, meta.ID, tenant, meta.Uploader, size, meta.SHA256, meta.CreatedAt, meta.ExpiresAt, data, meta.Bound)
		return err
	})
}

func (s *sqliteStore) GetBlob(ctx context.Context, room, id string, now int64) (BlobMeta, []byte, bool, error) {
	m := BlobMeta{Room: room, ID: id}
	var data []byte
	err := s.r.QueryRowContext(ctx, `
SELECT tenant, uploader, size, sha256, created_at, expires_at, bound, data FROM relay_blobs
WHERE workspace = ?1 AND id = ?2 AND (expires_at = 0 OR expires_at > ?3)`, room, id, now).
		Scan(&m.Tenant, &m.Uploader, &m.Size, &m.SHA256, &m.CreatedAt, &m.ExpiresAt, &m.Bound, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return BlobMeta{}, nil, false, nil
	}
	if err != nil {
		return BlobMeta{}, nil, false, err
	}
	return m, data, true, nil
}

// deleteBlobsSQLiteTx runs a DELETE ... RETURNING workspace, tenant,
// uploader, size on relay_blobs and takes the deleted blobs off their
// scopes' totals.
func deleteBlobsSQLiteTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	type use struct{ bytes, count int64 }
	dec := map[string]*use{}
	var n int64
	for rows.Next() {
		var room, tenant, uploader string
		var size int64
		if err := rows.Scan(&room, &tenant, &uploader, &size); err != nil {
			rows.Close()
			return 0, err
		}
		n++
		for _, sc := range blobScopes(room, tenant, uploader) {
			u := dec[sc]
			if u == nil {
				u = &use{}
				dec[sc] = u
			}
			u.bytes += size
			u.count++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	scopes := make([]string, 0, len(dec))
	for sc := range dec {
		scopes = append(scopes, sc)
	}
	sort.Strings(scopes)
	for _, sc := range scopes {
		u := dec[sc]
		if _, err := tx.ExecContext(ctx, `UPDATE relay_blob_usage SET bytes = bytes - ?2, count = count - ?3 WHERE scope = ?1`,
			sc, u.bytes, u.count); err != nil {
			return 0, err
		}
		// Drop emptied scopes (writer and room scopes would otherwise pile up).
		if sc != blobScopeTotal {
			if _, err := tx.ExecContext(ctx, `DELETE FROM relay_blob_usage WHERE scope = ?1 AND count <= 0`, sc); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

func (s *sqliteStore) deleteBlobs(ctx context.Context, query string, args ...any) (int64, error) {
	var n int64
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		var err error
		n, err = deleteBlobsSQLiteTx(ctx, tx, query, args...)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// RetainBlob moves a live blob's expiry forward (retainedExpiry's rule, in
// one statement).
func (s *sqliteStore) RetainBlob(ctx context.Context, room, id string, now, until, maxAge int64) (int64, bool, error) {
	var exp int64
	err := s.w.QueryRowContext(ctx, `
UPDATE relay_blobs SET expires_at = CASE WHEN expires_at = 0 THEN 0 ELSE
  max(expires_at, CASE WHEN ?5 > 0 THEN min(?4, created_at + ?5) ELSE ?4 END) END
WHERE workspace = ?1 AND id = ?2 AND (expires_at = 0 OR expires_at > ?3)
RETURNING expires_at`, room, id, now, until, maxAge).Scan(&exp)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return exp, true, nil
}

func (s *sqliteStore) DeleteBlob(ctx context.Context, room, id string) (bool, error) {
	n, err := s.deleteBlobs(ctx, `DELETE FROM relay_blobs WHERE workspace = ?1 AND id = ?2`+blobReturning, room, id)
	return n > 0, err
}

func (s *sqliteStore) DeleteBlobAs(ctx context.Context, room, id string, by blobDeleter) (blobDeleteResult, error) {
	res := blobDeleteAbsent
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		n, err := deleteBlobsSQLiteTx(ctx, tx, `DELETE FROM relay_blobs WHERE workspace = ?1 AND id = ?2
AND (NOT bound OR uploader = ?3 OR ?4)`+blobReturning, room, id, by.Uploader, by.Any)
		if err != nil {
			return err
		}
		if n > 0 {
			res = blobDeleteDone
			return nil
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM relay_blobs WHERE workspace = ?1 AND id = ?2)`,
			room, id).Scan(&exists); err != nil {
			return err
		}
		if exists {
			res = blobDeleteRefused
		}
		return nil
	})
	if err != nil {
		return blobDeleteAbsent, err
	}
	return res, nil
}

func (s *sqliteStore) DeleteBlobsByUploader(ctx context.Context, room, uploader string) (int64, error) {
	return s.deleteBlobs(ctx, `DELETE FROM relay_blobs WHERE workspace = ?1 AND uploader = ?2`+blobReturning, room, uploader)
}

// PruneExpiredBlobs deletes expired blobs in batches.
func (s *sqliteStore) PruneExpiredBlobs(ctx context.Context, now int64) (int64, error) {
	const batch = 200
	var total int64
	for {
		n, err := s.deleteBlobs(ctx, `
DELETE FROM relay_blobs WHERE rowid IN (
  SELECT rowid FROM relay_blobs WHERE expires_at > 0 AND expires_at <= ?1
  ORDER BY workspace, id LIMIT ?2)`+blobReturning, now, batch)
		total += n
		if err != nil || n < batch {
			return total, err
		}
	}
}
