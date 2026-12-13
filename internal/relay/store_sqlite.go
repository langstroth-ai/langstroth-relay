package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (the image is built with CGO_ENABLED=0)
)

// sqliteStore is the embedded single-instance backend: one SQLite database
// file (relay.db) in LANGSTROTH_RELAY_DATA_DIR. It holds the same tables
// with the same meaning as postgresStore, so the two behave alike and the
// handlers can't tell them apart; Postgres stays the choice for several
// relay processes sharing one database.
//
// Connections: one writer connection (every write transaction runs on it,
// BEGIN IMMEDIATE, so writes are serialized in-process and need none of the
// row or advisory locks the Postgres store takes) and a small read-only pool.
// The database runs in WAL mode, so reads never block the writer and see
// every committed write. synchronous=FULL: an acknowledged append (a seq
// handed to a client) survives a power cut, which a client's cursor depends
// on.
//
// Anything that runs inside a write transaction must use that transaction
// or the read pool, never s.w: the writer has one connection, so a second
// use would wait on itself.
type sqliteStore struct {
	w    *sql.DB // single connection: all writes
	r    *sql.DB // read-only pool
	path string
	lock *os.File // the data dir's lock (datadir_lock.go), held while open

	notify *wsNotifier

	maxKeyringPerWS      int
	maxKeyringBytesPerWS int
	maxDeviceBlobsPerWS  int
	inboxMaxRows         int
	// maxStoreBytes (LANGSTROTH_RELAY_MAX_STORE_BYTES; 0 = unbounded) bounds
	// room bytes plus attachment bytes: a write past it gets ErrStoreFull.
	maxStoreBytes int64

	total        pgTotal        // cached room totals (rooms_sqlite.go)
	contactTotal pgContactTotal // ContactLimits.MaxBytes (contacts_sqlite.go)
}

// sqliteFile is the database file name inside the data dir.
const sqliteFile = "relay.db"

// sqliteBusyTimeout is how long a statement waits for a lock held by another
// connection (a reader checkpointing, or an operator's sqlite3 shell).
const sqliteBusyTimeout = 10 * time.Second

// sqliteURI builds a SQLite URI filename for path with the given query. The
// characters a URI path gives meaning to are escaped.
func sqliteURI(path, query string) string {
	p := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	return "file:" + p + "?" + query
}

// newSQLiteStore opens (creating if needed) the database at dataDir/relay.db
// and migrates it. The directory and the file are owner-only: the database
// holds token hashes, invite-code hashes, push tokens and rosters.
func newSQLiteStore(ctx context.Context, dataDir string) (*sqliteStore, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	lock, err := lockDataDir(dataDir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dataDir, err)
	}
	s, err := openSQLiteFiles(ctx, dataDir)
	if err != nil {
		lock.Close()
		return nil, err
	}
	s.lock = lock
	return s, nil
}

// openSQLiteFiles opens and migrates the database (newSQLiteStore holds the
// data dir's lock around it).
func openSQLiteFiles(ctx context.Context, dataDir string) (*sqliteStore, error) {
	path := filepath.Join(dataDir, sqliteFile)
	// Create the file owner-only before SQLite does (it would use 0644);
	// SQLite gives the -wal and -shm files the database file's mode.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	busy := fmt.Sprintf("_pragma=busy_timeout(%d)", sqliteBusyTimeout.Milliseconds())
	w, err := sql.Open("sqlite", sqliteURI(path, busy+
		"&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(1)&_txlock=immediate"))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	w.SetConnMaxIdleTime(0)
	s := &sqliteStore{
		w:                    w,
		path:                 path,
		notify:               newWSNotifier(),
		maxKeyringPerWS:      int(envInt64("LANGSTROTH_RELAY_MAX_KEYRING_PER_WS", defaultMaxKeyringPerWS)),
		maxKeyringBytesPerWS: int(envInt64("LANGSTROTH_RELAY_MAX_KEYRING_BYTES_PER_WS", defaultMaxKeyringBytesPerWS)),
		maxDeviceBlobsPerWS:  int(envInt64("LANGSTROTH_RELAY_MAX_DEVICE_BLOBS_PER_WS", defaultMaxDeviceBlobsPerWS)),
		inboxMaxRows:         int(envInt64("LANGSTROTH_RELAY_INBOX_MAX_ROWS", defaultInboxMaxRows)),
		maxStoreBytes:        max(envInt64("LANGSTROTH_RELAY_MAX_STORE_BYTES", 0), 0),
	}
	if err := s.migrate(ctx); err != nil {
		w.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	// The read pool opens after the writer created the schema and switched
	// the file to WAL (a persistent setting).
	r, err := sql.Open("sqlite", sqliteURI(path, busy+"&_pragma=query_only(1)"))
	if err != nil {
		w.Close()
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	r.SetMaxOpenConns(8)
	r.SetMaxIdleConns(8)
	s.r = r
	if err := s.Ping(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// openSQLiteStore opens the SQLite store in dataDir and imports a legacy
// memory-store snapshot found there (store_sqlite_import.go).
func openSQLiteStore(ctx context.Context, dataDir string) (*sqliteStore, error) {
	s, err := newSQLiteStore(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	res, imported, err := s.importLegacySnapshot(ctx, dataDir)
	if err != nil {
		s.Close()
		return nil, err
	}
	if imported {
		slog.Warn("imported the memory-store snapshot into SQLite", "db", s.path,
			"workspaces", res.Workspaces, "envelopes", res.Envelopes, "members", res.Members,
			"accounts", res.Accounts, "users", res.Users, "tokens", res.Tokens,
			"contacts", res.Contacts, "blobs", res.Blobs, "tunnel_hosts", res.TunnelHosts,
			"kept_as", snapshotFile+importedSuffix)
	}
	return s, nil
}

func (s *sqliteStore) Close() error {
	var errs []error
	if s.r != nil {
		errs = append(errs, s.r.Close())
	}
	errs = append(errs, s.w.Close())
	if s.lock != nil {
		errs = append(errs, s.lock.Close())
	}
	return errors.Join(errs...)
}

// Ping checks both connections answer, backing /v1/health.
func (s *sqliteStore) Ping(ctx context.Context) error {
	var one int
	if err := s.r.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		return err
	}
	return s.w.PingContext(ctx)
}

func (s *sqliteStore) Flush(context.Context) error { return nil } // every write is committed
func (s *sqliteStore) PersistenceEnabled() bool    { return false }

// sqliteSchemaVersion is the schema this build writes (PRAGMA user_version).
// Migrations are additive: a release never drops or renames what the
// previous release still reads.
const sqliteSchemaVersion = 1

func (s *sqliteStore) migrate(ctx context.Context) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		var v int
		if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
			return err
		}
		if v > sqliteSchemaVersion {
			return fmt.Errorf("the database was written by a newer relay (schema %d, this relay knows %d): run that version, or restore a backup", v, sqliteSchemaVersion)
		}
		if v == sqliteSchemaVersion {
			return nil
		}
		if _, err := tx.ExecContext(ctx, sqliteSchemaSQL); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, sqliteSchemaVersion))
		return err
	})
}

// sqliteSchemaSQL is the Postgres schema (store_postgres.go and its
// siblings) in SQLite's dialect. Opaque bodies are TEXT, stored and returned
// byte for byte; booleans are INTEGER 0/1.
const sqliteSchemaSQL = `
CREATE TABLE IF NOT EXISTS relay_seq (
  scope    TEXT PRIMARY KEY,
  next_seq INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS relay_envelopes (
  workspace  TEXT    NOT NULL,
  seq        INTEGER NOT NULL,
  body       TEXT    NOT NULL,
  dedup_key  TEXT,
  created_at INTEGER,
  PRIMARY KEY (workspace, seq)
);
CREATE UNIQUE INDEX IF NOT EXISTS relay_envelopes_dedup
  ON relay_envelopes (workspace, dedup_key) WHERE dedup_key IS NOT NULL;
CREATE TABLE IF NOT EXISTS relay_candidates (
  workspace TEXT NOT NULL,
  device_id TEXT NOT NULL,
  blob      TEXT NOT NULL,
  PRIMARY KEY (workspace, device_id)
);
CREATE TABLE IF NOT EXISTS relay_presence (
  workspace TEXT NOT NULL,
  device_id TEXT NOT NULL,
  blob      TEXT NOT NULL,
  PRIMARY KEY (workspace, device_id)
);
CREATE TABLE IF NOT EXISTS relay_keyring (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  workspace TEXT NOT NULL,
  blob      TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS relay_keyring_ws ON relay_keyring (workspace, id);
CREATE TABLE IF NOT EXISTS relay_workspace_members (
  workspace TEXT    NOT NULL,
  account   TEXT    NOT NULL,
  login     TEXT    NOT NULL DEFAULT '',
  role      TEXT    NOT NULL,
  added_by  TEXT    NOT NULL DEFAULT '',
  added_at  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace, account)
);
CREATE TABLE IF NOT EXISTS relay_workspace_invites (
  workspace  TEXT    NOT NULL,
  id         TEXT    NOT NULL,
  code_hash  TEXT    NOT NULL,
  role       TEXT    NOT NULL,
  created_by TEXT    NOT NULL DEFAULT '',
  expires_at INTEGER NOT NULL DEFAULT 0,
  max_uses   INTEGER NOT NULL DEFAULT 0,
  uses       INTEGER NOT NULL DEFAULT 0,
  revoked    INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace, id)
);
CREATE INDEX IF NOT EXISTS relay_invites_code ON relay_workspace_invites (workspace, code_hash);
CREATE TABLE IF NOT EXISTS relay_directory (
  login     TEXT PRIMARY KEY,
  github_id INTEGER NOT NULL,
  name      TEXT
);
CREATE TABLE IF NOT EXISTS relay_directory_devices (
  login     TEXT NOT NULL,
  device_id TEXT NOT NULL,
  ka_pub    TEXT NOT NULL,
  PRIMARY KEY (login, device_id)
);
CREATE TABLE IF NOT EXISTS relay_accounts (
  account_key    TEXT PRIMARY KEY,
  login          TEXT NOT NULL DEFAULT '',
  appear_offline INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS relay_account_devices (
  account_key TEXT    NOT NULL,
  device_id   TEXT    NOT NULL,
  node_id     TEXT,
  label       TEXT,
  last_seen   INTEGER NOT NULL,
  PRIMARY KEY (account_key, device_id)
);
CREATE TABLE IF NOT EXISTS relay_login_index (
  login       TEXT PRIMARY KEY,
  account_key TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS relay_inbox (
  account_key TEXT    NOT NULL,
  seq         INTEGER NOT NULL,
  body        TEXT    NOT NULL,
  created_at  INTEGER,
  PRIMARY KEY (account_key, seq)
);
CREATE TABLE IF NOT EXISTS relay_friend_requests (
  id           TEXT PRIMARY KEY,
  from_account TEXT    NOT NULL,
  from_login   TEXT    NOT NULL,
  to_account   TEXT    NOT NULL,
  to_login     TEXT    NOT NULL,
  created_at   INTEGER NOT NULL,
  state        TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS relay_friend_requests_to   ON relay_friend_requests (to_account, state);
CREATE INDEX IF NOT EXISTS relay_friend_requests_from ON relay_friend_requests (from_account, state);
CREATE TABLE IF NOT EXISTS relay_friend_edges (
  a TEXT NOT NULL,
  b TEXT NOT NULL,
  PRIMARY KEY (a, b)
);
CREATE TABLE IF NOT EXISTS relay_users (
  id         TEXT PRIMARY KEY,
  name       TEXT    NOT NULL,
  login      TEXT    NOT NULL DEFAULT '',
  disabled   INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS relay_tokens (
  id         TEXT PRIMARY KEY,
  user_id    TEXT    NOT NULL REFERENCES relay_users(id) ON DELETE CASCADE,
  token_hash TEXT    NOT NULL UNIQUE,
  label      TEXT    NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  last_used  INTEGER NOT NULL DEFAULT 0,
  revoked_at INTEGER
);
CREATE INDEX IF NOT EXISTS relay_tokens_user ON relay_tokens (user_id);

CREATE TABLE IF NOT EXISTS relay_tunnel_hosts (
  host_id    TEXT PRIMARY KEY,
  pub        BLOB    NOT NULL,
  created_at INTEGER NOT NULL,
  last_seen  INTEGER NOT NULL,
  active     INTEGER NOT NULL DEFAULT 1,
  tenant     TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS relay_tunnel_hosts_tenant ON relay_tunnel_hosts (tenant) WHERE tenant <> '';
CREATE TABLE IF NOT EXISTS relay_tunnel_revocations (
  host_id TEXT    NOT NULL,
  pid     TEXT    NOT NULL,
  exp     INTEGER NOT NULL,
  PRIMARY KEY (host_id, pid)
);
CREATE TABLE IF NOT EXISTS relay_tunnel_push_tokens (
  host_id    TEXT    NOT NULL,
  pid        TEXT    NOT NULL,
  token      TEXT    NOT NULL,
  env        TEXT    NOT NULL,
  topic      TEXT    NOT NULL DEFAULT '',
  provider   TEXT    NOT NULL DEFAULT 'apns',
  app        TEXT    NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (host_id, pid)
);

CREATE TABLE IF NOT EXISTS relay_contacts (
  cid            TEXT PRIMARY KEY,
  write_key_hash TEXT    NOT NULL,
  record         TEXT    NOT NULL,
  updated_at     INTEGER NOT NULL,
  expires_at     INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS relay_contacts_expires ON relay_contacts (expires_at);
CREATE TABLE IF NOT EXISTS relay_contact_drop (
  cid        TEXT    NOT NULL,
  seq        INTEGER NOT NULL,
  blob       TEXT    NOT NULL,
  created_at INTEGER NOT NULL,
  sender     TEXT    NOT NULL DEFAULT '',
  verified   INTEGER NOT NULL DEFAULT 0,
  delivered  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (cid, seq)
);
CREATE INDEX IF NOT EXISTS relay_contact_drop_created ON relay_contact_drop (created_at);

CREATE TABLE IF NOT EXISTS relay_rooms (
  workspace  TEXT    PRIMARY KEY,
  tenant     TEXT    NOT NULL DEFAULT '',
  creator    TEXT    NOT NULL DEFAULT '',
  bytes      INTEGER NOT NULL DEFAULT 0,
  envelopes  INTEGER NOT NULL DEFAULT 0,
  last_write INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS relay_rooms_tenant ON relay_rooms (tenant, workspace);
CREATE INDEX IF NOT EXISTS relay_rooms_creator ON relay_rooms (creator) WHERE creator <> '';
CREATE INDEX IF NOT EXISTS relay_rooms_idle ON relay_rooms (last_write);
CREATE TABLE IF NOT EXISTS relay_tenant_usage (
  tenant TEXT    PRIMARY KEY,
  bytes  INTEGER NOT NULL DEFAULT 0,
  rooms  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS relay_blobs (
  workspace  TEXT    NOT NULL,
  id         TEXT    NOT NULL,
  tenant     TEXT    NOT NULL DEFAULT '',
  uploader   TEXT    NOT NULL,
  size       INTEGER NOT NULL,
  sha256     TEXT    NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL DEFAULT 0,
  data       BLOB    NOT NULL,
  bound      INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace, id)
);
CREATE INDEX IF NOT EXISTS relay_blobs_uploader ON relay_blobs (workspace, uploader);
CREATE INDEX IF NOT EXISTS relay_blobs_expiry ON relay_blobs (expires_at) WHERE expires_at > 0;
CREATE TABLE IF NOT EXISTS relay_blob_usage (
  scope TEXT    PRIMARY KEY,
  bytes INTEGER NOT NULL DEFAULT 0,
  count INTEGER NOT NULL DEFAULT 0
);
`

// sqlQuerier is satisfied by *sql.DB and *sql.Tx.
type sqlQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// writeTx runs fn in one write transaction on the writer connection,
// committing when fn returns nil and rolling back otherwise.
func (s *sqliteStore) writeTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			slog.Warn("sqlite rollback failed", "error", rerr)
		}
		return err
	}
	return tx.Commit()
}

// seqArg is a client-supplied cursor as an SQL integer. SQLite integers are
// signed 64-bit; no stored seq reaches past that, so a larger cursor reads
// as "after everything".
func seqArg(after uint64) int64 {
	if after > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(after)
}

// inArgs renders n positional placeholders starting at ?start ("?2, ?3").
func inArgs(start, n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "?%d", start+i)
	}
	return b.String()
}

func rowsAffected(res sql.Result) int64 {
	n, err := res.RowsAffected()
	if err != nil {
		return 0
	}
	return n
}

// nextSeqTx advances and returns a monotonic counter (workspace log, inbox,
// contact drop box).
func nextSeqTx(ctx context.Context, tx *sql.Tx, scope string) (uint64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx,
		`INSERT INTO relay_seq (scope, next_seq) VALUES (?1, 1)
		 ON CONFLICT (scope) DO UPDATE SET next_seq = relay_seq.next_seq + 1
		 RETURNING next_seq`, scope).Scan(&seq)
	return uint64(seq), err
}

// ── Workspace sync ───────────────────────────────────────────────────────────

func (s *sqliteStore) AppendEnvelope(ctx context.Context, workspace string, body json.RawMessage, dedupKey string) (uint64, error) {
	// A single append is a batch of one, so both routes share one path.
	res, err := s.AppendEnvelopes(ctx, workspace, []EnvelopeAppend{{Body: body, DedupKey: dedupKey}})
	if err != nil {
		return 0, err
	}
	return res[0].Seq, nil
}

// AppendEnvelopes appends a batch in one write transaction: one seq block,
// one room accounting update (quotas and the byte budget checked against the
// batch as a whole) and the inserts. A refused batch rolls back entirely.
func (s *sqliteStore) AppendEnvelopes(ctx context.Context, workspace string, items []EnvelopeAppend) ([]EnvelopeAppendResult, error) {
	var p batchPlan
	var last uint64
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		// The dedup lookup runs in the write transaction: writes are
		// serialized, so a concurrent push of the same key can't slip in
		// between the lookup and the insert.
		stored := map[string]uint64{}
		var keys []any
		seen := map[string]bool{}
		for _, it := range items {
			if it.DedupKey != "" && !seen[it.DedupKey] {
				seen[it.DedupKey] = true
				keys = append(keys, it.DedupKey)
			}
		}
		if len(keys) > 0 {
			rows, err := tx.QueryContext(ctx,
				`SELECT dedup_key, seq FROM relay_envelopes WHERE workspace = ?1 AND dedup_key IN (`+inArgs(2, len(keys))+`)`,
				append([]any{workspace}, keys...)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var k string
				var seq int64
				if err := rows.Scan(&k, &seq); err != nil {
					rows.Close()
					return err
				}
				stored[k] = uint64(seq)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		p = planBatch(items, func(k string) (uint64, bool) {
			seq, ok := stored[k]
			return seq, ok
		})
		if len(p.fresh) == 0 {
			return nil // all already stored: an idempotent no-op, even when full
		}
		n := int64(len(p.fresh))
		var l int64
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO relay_seq (scope, next_seq) VALUES (?1, ?2)
			 ON CONFLICT (scope) DO UPDATE SET next_seq = relay_seq.next_seq + excluded.next_seq
			 RETURNING next_seq`, "ws:"+workspace, n).Scan(&l); err != nil {
			return err
		}
		last = uint64(l)
		if err := s.touchRoomTx(ctx, tx, workspace, p.addBytes, n); err != nil {
			return err
		}
		p.assign(last - uint64(n) + 1)
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO relay_envelopes (workspace, seq, body, dedup_key, created_at) VALUES (?1, ?2, ?3, ?4, ?5)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		now := time.Now().Unix()
		for _, i := range p.fresh {
			var keyArg any // NULL when dedup is disabled, so un-keyed appends never collide
			if k := items[i].DedupKey; k != "" {
				keyArg = k
			}
			if _, err := stmt.ExecContext(ctx, workspace, int64(p.out[i].Seq), string(items[i].Body), keyArg, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(p.fresh) > 0 {
		s.addTotal(p.addBytes)
		// Wake event streams once with the newest seq; a re-push never does.
		s.notify.publish(workspace, last)
	}
	return p.out, nil
}

// PruneInbox bounds the account-inbox table: rows older than maxAge, and all
// but the newest maxRows per account. A zero bound disables that half.
func (s *sqliteStore) PruneInbox(ctx context.Context, maxRows int, maxAge time.Duration) (int64, error) {
	var total int64
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		if maxAge > 0 {
			res, err := tx.ExecContext(ctx,
				`DELETE FROM relay_inbox WHERE created_at IS NOT NULL AND created_at < ?1`, time.Now().Add(-maxAge).Unix())
			if err != nil {
				return err
			}
			total += rowsAffected(res)
		}
		if maxRows > 0 {
			res, err := tx.ExecContext(ctx,
				`DELETE FROM relay_inbox WHERE rowid IN (
				   SELECT i.rowid FROM relay_inbox i
				   JOIN (SELECT account_key, MAX(seq) AS mx FROM relay_inbox GROUP BY account_key) m
				     ON i.account_key = m.account_key
				   WHERE i.seq <= m.mx - ?1)`, int64(maxRows))
			if err != nil {
				return err
			}
			total += rowsAffected(res)
		}
		return nil
	})
	return total, err
}

// PruneFriendRequests sweeps terminal friend requests older than maxAge.
func (s *sqliteStore) PruneFriendRequests(ctx context.Context, maxAge time.Duration) (int64, error) {
	if maxAge <= 0 {
		return 0, nil
	}
	res, err := s.w.ExecContext(ctx,
		`DELETE FROM relay_friend_requests WHERE state <> 'pending' AND created_at < ?1`, time.Now().Add(-maxAge).Unix())
	if err != nil {
		return 0, err
	}
	return rowsAffected(res), nil
}

func (s *sqliteStore) notifier() *wsNotifier { return s.notify }

func (s *sqliteStore) latestSeq(ctx context.Context, workspace string) (uint64, error) {
	var seq int64
	err := s.r.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM relay_envelopes WHERE workspace = ?1`, workspace).Scan(&seq)
	return uint64(seq), err
}

func scanEnvelopes(rows *sql.Rows) ([]Envelope, error) {
	defer rows.Close()
	out := []Envelope{}
	for rows.Next() {
		var e Envelope
		var seq int64
		var body []byte
		if err := rows.Scan(&seq, &body); err != nil {
			return nil, err
		}
		e.Seq, e.Body = uint64(seq), json.RawMessage(body)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *sqliteStore) EnvelopesAfter(ctx context.Context, workspace string, after uint64) ([]Envelope, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT seq, body FROM relay_envelopes WHERE workspace = ?1 AND seq > ?2 ORDER BY seq`,
		workspace, seqArg(after))
	if err != nil {
		return nil, err
	}
	return scanEnvelopes(rows)
}

// EnvelopesPage satisfies envelopePager with the same windowed query as the
// Postgres store: at most limit+1 rows, and only the prefix within maxBytes
// (plus the row proving "more").
func (s *sqliteStore) EnvelopesPage(ctx context.Context, workspace string, after uint64, limit, maxBytes int) ([]Envelope, bool, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT seq, body FROM (
		   SELECT seq, body,
		          row_number() OVER (ORDER BY seq) AS rn,
		          sum(octet_length(body)) OVER (ORDER BY seq) - octet_length(body) AS start_off
		   FROM (SELECT seq, body FROM relay_envelopes
		         WHERE workspace = ?1 AND seq > ?2 ORDER BY seq LIMIT ?3) head
		 ) paged
		 WHERE rn <= 2 OR start_off <= ?4
		 ORDER BY seq`,
		workspace, seqArg(after), limit+1, maxBytes)
	if err != nil {
		return nil, false, err
	}
	all, err := scanEnvelopes(rows)
	if err != nil {
		return nil, false, err
	}
	pb := newPageBuilder(limit, maxBytes)
	for _, e := range all {
		if !pb.add(e) {
			return pb.rows, true, nil
		}
	}
	return pb.rows, false, nil
}

func (s *sqliteStore) PutCandidate(ctx context.Context, workspace, deviceID string, candidate json.RawMessage) error {
	_, err := s.putDeviceBlob(ctx, "relay_candidates", workspace, deviceID, candidate)
	return err
}

func (s *sqliteStore) PutPresence(ctx context.Context, workspace, deviceID string, presence json.RawMessage) error {
	changed, err := s.putDeviceBlob(ctx, "relay_presence", workspace, deviceID, presence)
	if err == nil && changed {
		s.notify.publishPresence(workspace, presenceEvent{DeviceID: deviceID, State: presenceUpdated, Data: presence})
	}
	return err
}

// putDeviceBlob upserts a candidate or presence blob, creating the room on
// its first write. A new device in a workspace at its device cap evicts the
// oldest other entry first (blobs are ephemeral rendezvous state: a live
// device re-publishes), as the memory store does. table is one of the two
// constant table names above. changed reports whether the stored blob differs
// from the one there before (or there was none).
func (s *sqliteStore) putDeviceBlob(ctx context.Context, table, workspace, deviceID string, blob json.RawMessage) (changed bool, err error) {
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		if err := s.touchRoomTx(ctx, tx, workspace, 0, 0); err != nil {
			return err
		}
		var old sql.NullString
		if err := tx.QueryRowContext(ctx,
			`SELECT blob FROM `+table+` WHERE workspace = ?1 AND device_id = ?2`,
			workspace, deviceID).Scan(&old); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if !old.Valid && s.maxDeviceBlobsPerWS > 0 {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM `+table+` WHERE rowid IN (
				   SELECT rowid FROM `+table+` WHERE workspace = ?1 ORDER BY rowid
				   LIMIT max((SELECT count(*) FROM `+table+` WHERE workspace = ?1) - ?2 + 1, 0))`,
				workspace, s.maxDeviceBlobsPerWS); err != nil {
				return err
			}
		}
		changed = !old.Valid || old.String != string(blob)
		_, err := tx.ExecContext(ctx,
			`INSERT INTO `+table+` (workspace, device_id, blob) VALUES (?1, ?2, ?3)
			 ON CONFLICT (workspace, device_id) DO UPDATE SET blob = excluded.blob`,
			workspace, deviceID, string(blob))
		return err
	})
	if err != nil {
		changed = false
	}
	return changed, err
}

func (s *sqliteStore) Candidates(ctx context.Context, workspace string) (map[string]json.RawMessage, error) {
	return s.deviceBlobs(ctx, `SELECT device_id, blob FROM relay_candidates WHERE workspace = ?1`, workspace)
}

func (s *sqliteStore) PresenceBlobs(ctx context.Context, workspace string) (map[string]json.RawMessage, error) {
	return s.deviceBlobs(ctx, `SELECT device_id, blob FROM relay_presence WHERE workspace = ?1`, workspace)
}

func (s *sqliteStore) deviceBlobs(ctx context.Context, query string, args ...any) (map[string]json.RawMessage, error) {
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		out[id] = json.RawMessage(blob)
	}
	return out, rows.Err()
}

func (s *sqliteStore) AppendKeyRotation(ctx context.Context, workspace string, blob json.RawMessage) error {
	// Refuse past the caps, never evict (the oldest rows are the real
	// rotations). Writes are serialized, so the count can't be overshot.
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		if s.maxKeyringPerWS > 0 || s.maxKeyringBytesPerWS > 0 {
			var n, bytes int64
			if err := tx.QueryRowContext(ctx,
				`SELECT count(*), coalesce(sum(octet_length(blob)), 0) FROM relay_keyring WHERE workspace = ?1`,
				workspace).Scan(&n, &bytes); err != nil {
				return err
			}
			if s.maxKeyringPerWS > 0 && n >= int64(s.maxKeyringPerWS) {
				return ErrKeyringFull
			}
			if s.maxKeyringBytesPerWS > 0 && bytes+int64(len(blob)) > int64(s.maxKeyringBytesPerWS) {
				return ErrKeyringFull
			}
		}
		if err := s.touchRoomTx(ctx, tx, workspace, int64(len(blob)), 0); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO relay_keyring (workspace, blob) VALUES (?1, ?2)`, workspace, string(blob))
		return err
	})
	if err != nil {
		return err
	}
	s.addTotal(int64(len(blob)))
	return nil
}

func (s *sqliteStore) KeyRotations(ctx context.Context, workspace string) ([]json.RawMessage, error) {
	return s.rawList(ctx, `SELECT blob FROM relay_keyring WHERE workspace = ?1 ORDER BY id`, workspace)
}

func (s *sqliteStore) rawList(ctx context.Context, query string, args ...any) ([]json.RawMessage, error) {
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var blob []byte
		if err := rows.Scan(&blob); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(blob))
	}
	return out, rows.Err()
}

// KeyRotationsBounded, CandidatesBounded, PresenceBounded: boundedLister,
// with the same size windows as the Postgres store.
func (s *sqliteStore) KeyRotationsBounded(ctx context.Context, workspace string, maxBytes int) ([]json.RawMessage, error) {
	return s.rawList(ctx,
		`SELECT blob FROM (
		   SELECT id, blob,
		          row_number() OVER (ORDER BY id DESC) AS rn,
		          sum(octet_length(blob)) OVER (ORDER BY id DESC) AS cum
		   FROM relay_keyring WHERE workspace = ?1
		 ) k
		 WHERE rn = 1 OR cum <= ?2
		 ORDER BY id`, workspace, maxBytes)
}

func (s *sqliteStore) CandidatesBounded(ctx context.Context, workspace string, maxBytes int) (map[string]json.RawMessage, error) {
	return s.deviceBlobsBounded(ctx, "relay_candidates", workspace, maxBytes)
}

func (s *sqliteStore) PresenceBounded(ctx context.Context, workspace string, maxBytes int) (map[string]json.RawMessage, error) {
	return s.deviceBlobsBounded(ctx, "relay_presence", workspace, maxBytes)
}

func (s *sqliteStore) deviceBlobsBounded(ctx context.Context, table, workspace string, maxBytes int) (map[string]json.RawMessage, error) {
	return s.deviceBlobs(ctx,
		`SELECT device_id, blob FROM (
		   SELECT device_id, blob,
		          row_number() OVER (ORDER BY device_id) AS rn,
		          sum(octet_length(blob)) OVER (ORDER BY device_id) AS cum
		   FROM `+table+` WHERE workspace = ?1
		 ) d
		 WHERE rn = 1 OR cum <= ?2`, workspace, maxBytes)
}

// ── Relay-managed team membership ────────────────────────────────────────────

func (s *sqliteStore) ClaimWorkspace(ctx context.Context, workspace, account, login string, now int64) (bool, error) {
	res, err := s.w.ExecContext(ctx,
		`INSERT INTO relay_workspace_members (workspace, account, login, role, added_by, added_at)
		 SELECT ?1, ?2, ?3, 'owner', ?2, ?4
		 WHERE NOT EXISTS (SELECT 1 FROM relay_workspace_members WHERE workspace = ?1)`,
		workspace, account, login, now)
	if err != nil {
		return false, err
	}
	return rowsAffected(res) > 0, nil
}

func (s *sqliteStore) WorkspaceMembers(ctx context.Context, workspace string) ([]MemberRow, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT account, login, role, added_by, added_at FROM relay_workspace_members
		 WHERE workspace = ?1
		 ORDER BY CASE role WHEN 'owner' THEN 3 WHEN 'admin' THEN 2 WHEN 'contributor' THEN 1 ELSE 0 END DESC, account`,
		workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MemberRow{}
	for rows.Next() {
		var m MemberRow
		if err := rows.Scan(&m.Account, &m.Login, &m.Role, &m.AddedBy, &m.AddedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *sqliteStore) UpsertMember(ctx context.Context, workspace, account, login, role, addedBy string, now int64) error {
	_, err := s.w.ExecContext(ctx,
		`INSERT INTO relay_workspace_members (workspace, account, login, role, added_by, added_at)
		 VALUES (?1, ?2, ?3, ?4, ?5, ?6)
		 ON CONFLICT (workspace, account) DO UPDATE SET login = excluded.login, role = excluded.role`,
		workspace, account, login, role, addedBy, now)
	return err
}

func (s *sqliteStore) RemoveMember(ctx context.Context, workspace, account string) error {
	_, err := s.w.ExecContext(ctx,
		`DELETE FROM relay_workspace_members WHERE workspace = ?1 AND account = ?2`, workspace, account)
	return err
}

func (s *sqliteStore) MemberRole(ctx context.Context, workspace, account string) (string, bool, error) {
	var role string
	err := s.r.QueryRowContext(ctx,
		`SELECT role FROM relay_workspace_members WHERE workspace = ?1 AND account = ?2`,
		workspace, account).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return role, true, nil
}

func (s *sqliteStore) CreateInvite(ctx context.Context, workspace, id, codeHash, role, createdBy string, expiresAt int64, maxUses int, _ int64) error {
	_, err := s.w.ExecContext(ctx,
		`INSERT INTO relay_workspace_invites (workspace, id, code_hash, role, created_by, expires_at, max_uses)
		 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
		workspace, id, codeHash, role, createdBy, expiresAt, maxUses)
	return err
}

func (s *sqliteStore) ListInvites(ctx context.Context, workspace string) ([]InviteRow, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT id, role, created_by, expires_at, max_uses, uses, revoked
		 FROM relay_workspace_invites WHERE workspace = ?1 ORDER BY id`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InviteRow{}
	for rows.Next() {
		var i InviteRow
		if err := rows.Scan(&i.ID, &i.Role, &i.CreatedBy, &i.ExpiresAt, &i.MaxUses, &i.Uses, &i.Revoked); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func (s *sqliteStore) RevokeInvite(ctx context.Context, workspace, id string) error {
	_, err := s.w.ExecContext(ctx,
		`UPDATE relay_workspace_invites SET revoked = 1 WHERE workspace = ?1 AND id = ?2`, workspace, id)
	return err
}

func (s *sqliteStore) RedeemInvite(ctx context.Context, workspace, codeHash string, now int64) (string, bool, error) {
	var role string
	err := s.w.QueryRowContext(ctx,
		`UPDATE relay_workspace_invites SET uses = uses + 1
		 WHERE workspace = ?1 AND code_hash = ?2 AND revoked = 0
		   AND (expires_at = 0 OR expires_at > ?3)
		   AND (max_uses = 0 OR uses < max_uses)
		 RETURNING role`,
		workspace, codeHash, now).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return role, true, nil
}

// ── Identity directory ───────────────────────────────────────────────────────

func (s *sqliteStore) UpsertDirDevice(ctx context.Context, githubID uint64, login string, name *string, deviceID, kaPub string) error {
	key := lower(login)
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relay_directory (login, github_id, name) VALUES (?1, ?2, ?3)
			 ON CONFLICT (login) DO UPDATE SET github_id = excluded.github_id, name = excluded.name`,
			key, int64(githubID), name); err != nil {
			return err
		}
		if kaPub != "" && deviceID != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO relay_directory_devices (login, device_id, ka_pub) VALUES (?1, ?2, ?3)
				 ON CONFLICT (login, device_id) DO UPDATE SET ka_pub = excluded.ka_pub`,
				key, deviceID, kaPub); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *sqliteStore) DirAccountByHandle(ctx context.Context, handle string) (*DirAccount, error) {
	key := normHandle(handle)
	var acct DirAccount
	var ghID int64
	err := s.r.QueryRowContext(ctx,
		`SELECT github_id, login, name FROM relay_directory WHERE login = ?1`, key).
		Scan(&ghID, &acct.Login, &acct.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	acct.GitHubID = uint64(ghID)
	acct.Devices = map[string]string{}
	rows, err := s.r.QueryContext(ctx,
		`SELECT device_id, ka_pub FROM relay_directory_devices WHERE login = ?1`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, pk string
		if err := rows.Scan(&id, &pk); err != nil {
			return nil, err
		}
		acct.Devices[id] = pk
	}
	return &acct, rows.Err()
}

// ── Account registry + inbox ─────────────────────────────────────────────────

func (s *sqliteStore) RegisterAccountDevice(ctx context.Context, githubID uint64, login, deviceID string, nodeID, label *string, now int64) (string, error) {
	key := accountKey(githubID)
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relay_login_index (login, account_key) VALUES (?1, ?2)
			 ON CONFLICT (login) DO UPDATE SET account_key = excluded.account_key`,
			lower(login), key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relay_accounts (account_key, login) VALUES (?1, ?2)
			 ON CONFLICT (account_key) DO UPDATE SET login = excluded.login`,
			key, login); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO relay_account_devices (account_key, device_id, node_id, label, last_seen)
			 VALUES (?1, ?2, ?3, ?4, ?5)
			 ON CONFLICT (account_key, device_id)
			 DO UPDATE SET node_id = excluded.node_id, label = excluded.label, last_seen = excluded.last_seen`,
			key, deviceID, nodeID, label, now)
		return err
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

func (s *sqliteStore) HeartbeatDevice(ctx context.Context, githubID uint64, deviceID string, now int64) (bool, error) {
	res, err := s.w.ExecContext(ctx,
		`UPDATE relay_account_devices SET last_seen = ?3 WHERE account_key = ?1 AND device_id = ?2`,
		accountKey(githubID), deviceID, now)
	if err != nil {
		return false, err
	}
	return rowsAffected(res) > 0, nil
}

func (s *sqliteStore) PushAccountEvent(ctx context.Context, key string, body json.RawMessage) (uint64, error) {
	var seq uint64
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relay_accounts (account_key) VALUES (?1) ON CONFLICT DO NOTHING`, key); err != nil {
			return err
		}
		n, err := nextSeqTx(ctx, tx, "inbox:"+key)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relay_inbox (account_key, seq, body, created_at) VALUES (?1, ?2, ?3, ?4)`,
			key, int64(n), string(body), time.Now().Unix()); err != nil {
			return err
		}
		// Past the cap, drop this account's oldest rows (inbox spam can't
		// grow an account without limit).
		if s.inboxMaxRows > 0 && n > uint64(s.inboxMaxRows) {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM relay_inbox WHERE account_key = ?1 AND seq <= ?2`,
				key, int64(n-uint64(s.inboxMaxRows))); err != nil {
				return err
			}
		}
		seq = n
		return nil
	})
	return seq, err
}

func (s *sqliteStore) AccountInboxAfter(ctx context.Context, key string, after uint64) ([]InboxRow, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT seq, body FROM relay_inbox WHERE account_key = ?1 AND seq > ?2 ORDER BY seq`, key, seqArg(after))
	if err != nil {
		return nil, err
	}
	envs, err := scanEnvelopes(rows)
	if err != nil {
		return nil, err
	}
	out := make([]InboxRow, len(envs))
	for i, e := range envs {
		out[i] = InboxRow{Seq: e.Seq, Body: e.Body}
	}
	return out, nil
}

func (s *sqliteStore) AccountDevices(ctx context.Context, key string) ([]DeviceRow, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT device_id, node_id, label, last_seen FROM relay_account_devices
		 WHERE account_key = ?1 ORDER BY device_id`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeviceRow{}
	for rows.Next() {
		var d DeviceRow
		if err := rows.Scan(&d.DeviceID, &d.NodeID, &d.Label, &d.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *sqliteStore) AccountKeyForLogin(ctx context.Context, login string) (string, bool, error) {
	var key string
	err := s.r.QueryRowContext(ctx,
		`SELECT account_key FROM relay_login_index WHERE login = ?1`, normHandle(login)).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return key, true, nil
}

func (s *sqliteStore) SetVisibility(ctx context.Context, githubID uint64, appearOffline bool) error {
	_, err := s.w.ExecContext(ctx,
		`UPDATE relay_accounts SET appear_offline = ?2 WHERE account_key = ?1`,
		accountKey(githubID), appearOffline)
	return err
}

func (s *sqliteStore) PresenceOf(ctx context.Context, key string, now int64) (string, error) {
	var appearOffline bool
	err := s.r.QueryRowContext(ctx, `SELECT appear_offline FROM relay_accounts WHERE account_key = ?1`, key).Scan(&appearOffline)
	if errors.Is(err, sql.ErrNoRows) {
		return "offline", nil
	}
	if err != nil {
		return "", err
	}
	if appearOffline {
		return "offline", nil
	}
	var latest sql.NullInt64
	if err := s.r.QueryRowContext(ctx,
		`SELECT MAX(last_seen) FROM relay_account_devices WHERE account_key = ?1`, key).Scan(&latest); err != nil {
		return "", err
	}
	if !latest.Valid {
		return "offline", nil
	}
	return presenceStr(latest.Int64, now), nil
}

// ── Friend graph ─────────────────────────────────────────────────────────────

func areFriendsQ(ctx context.Context, q sqlQuerier, a, b string) (bool, error) {
	pair := canonicalPair(a, b)
	var exists bool
	err := q.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM relay_friend_edges WHERE a = ?1 AND b = ?2)`, pair[0], pair[1]).Scan(&exists)
	return exists, err
}

func friendCountQ(ctx context.Context, q sqlQuerier, account string) (int, error) {
	var n int
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM relay_friend_edges WHERE a = ?1 OR b = ?1`, account).Scan(&n)
	return n, err
}

func expirePendingQ(ctx context.Context, q sqlQuerier, now int64) error {
	_, err := q.ExecContext(ctx,
		`UPDATE relay_friend_requests SET state = 'cancelled'
		 WHERE state = 'pending' AND ?1 - created_at > ?2`, now, int64(requestTTLSecs))
	return err
}

const friendReqCols = `id, from_account, from_login, to_account, to_login, created_at, state`

func scanFriendReq(row interface{ Scan(...any) error }) (FriendRequest, error) {
	var r FriendRequest
	err := row.Scan(&r.ID, &r.FromAccount, &r.FromLogin, &r.ToAccount, &r.ToLogin, &r.CreatedAt, &r.State)
	return r, err
}

func (s *sqliteStore) AreFriends(ctx context.Context, a, b string) (bool, error) {
	return areFriendsQ(ctx, s.r, a, b)
}

func (s *sqliteStore) FriendCount(ctx context.Context, account string) (int, error) {
	return friendCountQ(ctx, s.r, account)
}

func (s *sqliteStore) CreateFriendRequest(ctx context.Context, fromAccount, fromLogin, toAccount, toLogin string, now int64, friendCap *int) (FriendRequest, error) {
	if fromAccount == toAccount {
		return FriendRequest{}, ErrSelfRequest
	}
	var out FriendRequest
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		if friends, err := areFriendsQ(ctx, tx, fromAccount, toAccount); err != nil {
			return err
		} else if friends {
			return ErrAlreadyFriends
		}
		if friendCap != nil {
			if n, err := friendCountQ(ctx, tx, fromAccount); err != nil {
				return err
			} else if n >= *friendCap {
				return ErrCapReached
			}
		}
		if err := expirePendingQ(ctx, tx, now); err != nil {
			return err
		}
		// Idempotent on a pending duplicate.
		existing, err := scanFriendReq(tx.QueryRowContext(ctx,
			`SELECT `+friendReqCols+` FROM relay_friend_requests
			 WHERE state = 'pending' AND from_account = ?1 AND to_account = ?2 LIMIT 1`,
			fromAccount, toAccount))
		if err == nil {
			out = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var pendingOut int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM relay_friend_requests WHERE state = 'pending' AND from_account = ?1`,
			fromAccount).Scan(&pendingOut); err != nil {
			return err
		}
		if pendingOut >= maxPendingOutbound {
			return ErrTooManyPending
		}
		req := FriendRequest{
			ID: newRequestID(), FromAccount: fromAccount, FromLogin: fromLogin,
			ToAccount: toAccount, ToLogin: toLogin, CreatedAt: now, State: StatePending,
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relay_friend_requests (`+friendReqCols+`) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
			req.ID, req.FromAccount, req.FromLogin, req.ToAccount, req.ToLogin, req.CreatedAt, string(req.State)); err != nil {
			return err
		}
		out = req
		return nil
	})
	if err != nil {
		return FriendRequest{}, err
	}
	return out, nil
}

func (s *sqliteStore) AcceptFriendRequest(ctx context.Context, requestID, acceptor string, friendCap *int) (FriendRequest, error) {
	var out FriendRequest
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		req, err := scanFriendReq(tx.QueryRowContext(ctx,
			`SELECT `+friendReqCols+` FROM relay_friend_requests WHERE id = ?1`, requestID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if req.ToAccount != acceptor {
			return ErrNotYours
		}
		if req.State != StatePending {
			return ErrNotPending
		}
		if friendCap != nil {
			for _, acc := range []string{req.FromAccount, req.ToAccount} {
				if n, err := friendCountQ(ctx, tx, acc); err != nil {
					return err
				} else if n >= *friendCap {
					return ErrCapReached
				}
			}
		}
		pair := canonicalPair(req.FromAccount, req.ToAccount)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relay_friend_edges (a, b) VALUES (?1, ?2) ON CONFLICT DO NOTHING`, pair[0], pair[1]); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE relay_friend_requests SET state = 'accepted' WHERE id = ?1`, requestID); err != nil {
			return err
		}
		req.State = StateAccepted
		out = req
		return nil
	})
	if err != nil {
		return FriendRequest{}, err
	}
	return out, nil
}

func (s *sqliteStore) CloseFriendRequest(ctx context.Context, requestID, actor string) (FriendRequest, error) {
	var out FriendRequest
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		req, err := scanFriendReq(tx.QueryRowContext(ctx,
			`SELECT `+friendReqCols+` FROM relay_friend_requests WHERE id = ?1`, requestID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if req.State != StatePending {
			return ErrNotPending
		}
		switch actor {
		case req.ToAccount:
			req.State = StateRejected
		case req.FromAccount:
			req.State = StateCancelled
		default:
			return ErrNotYours
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE relay_friend_requests SET state = ?2 WHERE id = ?1`, requestID, string(req.State)); err != nil {
			return err
		}
		out = req
		return nil
	})
	if err != nil {
		return FriendRequest{}, err
	}
	return out, nil
}

func (s *sqliteStore) RemoveFriend(ctx context.Context, account, other string) (bool, error) {
	pair := canonicalPair(account, other)
	res, err := s.w.ExecContext(ctx, `DELETE FROM relay_friend_edges WHERE a = ?1 AND b = ?2`, pair[0], pair[1])
	if err != nil {
		return false, err
	}
	return rowsAffected(res) > 0, nil
}

func (s *sqliteStore) ListFriends(ctx context.Context, account string) ([]Friend, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT CASE WHEN e.a = ?1 THEN e.b ELSE e.a END AS other,
		        COALESCE(acc.login, '') AS login
		 FROM relay_friend_edges e
		 LEFT JOIN relay_accounts acc
		   ON acc.account_key = CASE WHEN e.a = ?1 THEN e.b ELSE e.a END
		 WHERE e.a = ?1 OR e.b = ?1
		 ORDER BY other`, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Friend{}
	for rows.Next() {
		var f Friend
		if err := rows.Scan(&f.AccountKey, &f.Login); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *sqliteStore) IncomingRequests(ctx context.Context, account string, now int64) ([]FriendRequest, error) {
	if err := expirePendingQ(ctx, s.w, now); err != nil {
		return nil, err
	}
	rows, err := s.r.QueryContext(ctx,
		`SELECT `+friendReqCols+` FROM relay_friend_requests
		 WHERE state = 'pending' AND to_account = ?1 ORDER BY created_at`, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FriendRequest{}
	for rows.Next() {
		r, err := scanFriendReq(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sqliteStore) FriendDevices(ctx context.Context, caller, friend string) ([]DeviceRow, bool, error) {
	if friends, err := s.AreFriends(ctx, caller, friend); err != nil {
		return nil, false, err
	} else if !friends {
		return nil, false, nil
	}
	devs, err := s.AccountDevices(ctx, friend)
	return devs, true, err
}

func (s *sqliteStore) FriendPresence(ctx context.Context, account string, now int64) ([]FriendPresence, error) {
	friends, err := s.ListFriends(ctx, account)
	if err != nil {
		return nil, err
	}
	out := make([]FriendPresence, 0, len(friends))
	for _, f := range friends {
		pres, err := s.PresenceOf(ctx, f.AccountKey, now)
		if err != nil {
			return nil, err
		}
		out = append(out, FriendPresence{AccountKey: f.AccountKey, Login: f.Login, Presence: pres})
	}
	return out, nil
}

// ── Users + access tokens ────────────────────────────────────────────────────

func (s *sqliteStore) CreateUser(ctx context.Context, name, login string, now int64) (UserRecord, error) {
	u := UserRecord{ID: newObjectID("usr"), Name: name, Login: login, CreatedAt: now}
	if _, err := s.w.ExecContext(ctx,
		`INSERT INTO relay_users (id, name, login, disabled, created_at) VALUES (?1, ?2, ?3, 0, ?4)`,
		u.ID, u.Name, u.Login, u.CreatedAt); err != nil {
		return UserRecord{}, err
	}
	return u, nil
}

func (s *sqliteStore) ListUsers(ctx context.Context) ([]UserRecord, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT id, name, login, disabled, created_at FROM relay_users ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserRecord
	for rows.Next() {
		var u UserRecord
		if err := rows.Scan(&u.ID, &u.Name, &u.Login, &u.Disabled, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *sqliteStore) SetUserDisabled(ctx context.Context, userID string, disabled bool) error {
	res, err := s.w.ExecContext(ctx, `UPDATE relay_users SET disabled = ?2 WHERE id = ?1`, userID, disabled)
	if err != nil {
		return err
	}
	if rowsAffected(res) == 0 {
		return ErrUserNotFound
	}
	return nil
}

func (s *sqliteStore) IssueToken(ctx context.Context, userID, label, tokenHash string, now int64) (TokenRecord, error) {
	rec := TokenRecord{ID: newObjectID("tok"), UserID: userID, Label: label, CreatedAt: now}
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM relay_users WHERE id = ?1)`, userID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrUserNotFound
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO relay_tokens (id, user_id, token_hash, label, created_at) VALUES (?1, ?2, ?3, ?4, ?5)`,
			rec.ID, rec.UserID, tokenHash, rec.Label, rec.CreatedAt)
		return err
	})
	if err != nil {
		return TokenRecord{}, err
	}
	return rec, nil
}

func (s *sqliteStore) ListTokens(ctx context.Context) ([]TokenRecord, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT id, user_id, label, created_at, last_used, revoked_at FROM relay_tokens ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TokenRecord
	for rows.Next() {
		var t TokenRecord
		if err := rows.Scan(&t.ID, &t.UserID, &t.Label, &t.CreatedAt, &t.LastUsed, &t.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *sqliteStore) RevokeToken(ctx context.Context, tokenID string, now int64) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM relay_tokens WHERE id = ?1)`, tokenID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrTokenNotFound
		}
		// Already revoked: keep the first revocation time.
		_, err := tx.ExecContext(ctx,
			`UPDATE relay_tokens SET revoked_at = ?2 WHERE id = ?1 AND revoked_at IS NULL`, tokenID, now)
		return err
	})
}

// tokenStampInterval is how stale (seconds) a token's last-used time may
// get before ResolveToken writes it again.
const tokenStampInterval = 60

func (s *sqliteStore) ResolveToken(ctx context.Context, tokenHash string, now int64) (*TokenClaims, bool, error) {
	var (
		userID   string
		login    string
		disabled bool
		revoked  *int64
		lastUsed int64
	)
	err := s.r.QueryRowContext(ctx,
		`SELECT t.user_id, u.login, u.disabled, t.revoked_at, t.last_used
		   FROM relay_tokens t JOIN relay_users u ON u.id = t.user_id
		  WHERE t.token_hash = ?1`, tokenHash).Scan(&userID, &login, &disabled, &revoked, &lastUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if disabled || revoked != nil {
		return nil, false, nil
	}
	// Last-used is best effort: a failed stamp never fails the request. It
	// is stamped at most once per tokenStampInterval, so an authenticated
	// read doesn't queue behind the single writer (and fsync) every time.
	if now-lastUsed >= tokenStampInterval {
		if _, err := s.w.ExecContext(ctx,
			`UPDATE relay_tokens SET last_used = ?2 WHERE token_hash = ?1 AND last_used < ?2`, tokenHash, now); err != nil {
			slog.Debug("token last-used stamp failed", "error", err)
		}
	}
	sub := login
	if sub == "" {
		sub = userID
	}
	return &TokenClaims{Sub: sub, Plan: "team"}, true, nil
}
