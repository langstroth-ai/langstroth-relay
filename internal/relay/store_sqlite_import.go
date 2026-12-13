package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// One-time import of the memory store's JSON snapshot (relay-state.json,
// with attachment bytes in blobs/) into the SQLite store. It runs at startup
// when the snapshot exists: into an empty database it imports everything in
// one transaction, then renames the snapshot to relay-state.json.imported
// (and blobs/ to blobs.imported), so it runs once and the old files stay
// for a rollback. A snapshot next to a database that already holds data is
// a conflict a person must resolve: the relay refuses to start rather than
// pick one.

// importedSuffix marks a snapshot (and blob directory) already imported.
const importedSuffix = ".imported"

// snapshotImport counts what an import wrote (logged at startup).
type snapshotImport struct {
	Workspaces, Envelopes, Members, Accounts, Users, Tokens, Contacts, Blobs, TunnelHosts int
}

// importLegacySnapshot imports dataDir/relay-state.json into s if present.
// It returns ok=false when there was nothing to import.
func (s *sqliteStore) importLegacySnapshot(ctx context.Context, dataDir string) (snapshotImport, bool, error) {
	var res snapshotImport
	path := filepath.Join(dataDir, snapshotFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return res, false, nil
	}
	if err != nil {
		return res, false, fmt.Errorf("read %s: %w", path, err)
	}
	empty, err := s.empty(ctx)
	if err != nil {
		return res, false, err
	}
	if !empty {
		return res, false, &problem{Code: "import",
			Message: fmt.Sprintf("%s and %s both hold relay state", snapshotFile, sqliteFile),
			Why:     "the snapshot is imported only into an empty database; picking one would drop the other's changes",
			Fix: fmt.Sprintf("if %s was already imported, rename it to %s%s; to import it instead, stop the relay and move %s (and its -wal and -shm files) aside",
				path, snapshotFile, importedSuffix, filepath.Join(dataDir, sqliteFile)),
			exit: exitFailed}
	}
	snap, err := parseSnapshot(raw)
	raw = nil
	if err != nil {
		return res, false, &problem{Code: "import", Message: snapshotFile + ": " + err.Error(),
			Fix:  "restore a good snapshot from a backup (langstroth-relay restore --from relay-backup-<time>.json.gz), or move it aside to start empty",
			exit: exitFailed}
	}
	// Load it the way the memory store did (the same backfills for older
	// snapshots, and blob bytes checked against their size and hash), then
	// copy the loaded state.
	m := newMemoryStore()
	m.persistPath = path
	m.restore(snap)
	if err := s.writeTx(ctx, func(tx *sql.Tx) error {
		var err error
		res, err = importMemoryState(ctx, tx, m)
		return err
	}); err != nil {
		return res, false, fmt.Errorf("import %s: %w", path, err)
	}
	s.invalidateTotal()
	if err := os.Rename(path, path+importedSuffix); err != nil {
		return res, true, fmt.Errorf("imported %s but could not rename it (rename it to %s%s by hand before the next start): %w",
			path, snapshotFile, importedSuffix, err)
	}
	if dir := m.blobDir(); dir != "" {
		if _, err := os.Lstat(dir); err == nil {
			if err := os.Rename(dir, dir+importedSuffix); err != nil {
				slog.Warn("could not rename the imported blob directory; it is no longer used", "dir", dir, "error", err)
			}
		}
	}
	return res, true, nil
}

// empty reports whether no relay table holds a row.
func (s *sqliteStore) empty(ctx context.Context) (bool, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'relay\_%' ESCAPE '\'`)
	if err != nil {
		return false, err
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return false, err
		}
		tables = append(tables, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, t := range tables {
		var any bool
		if err := s.r.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "`+t+`")`).Scan(&any); err != nil {
			return false, err
		}
		if any {
			return false, nil
		}
	}
	return true, nil
}

// importMemoryState writes a loaded memory store's state into the SQLite
// tables. Caller holds m exclusively (it was just built), so its maps are
// read without its locks.
func importMemoryState(ctx context.Context, tx *sql.Tx, m *memoryStore) (snapshotImport, error) {
	var res snapshotImport
	exec := func(query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}
	setSeq := func(scope string, n uint64) error {
		if n == 0 {
			return nil
		}
		return exec(`INSERT INTO relay_seq (scope, next_seq) VALUES (?1, ?2)`, scope, int64(n))
	}
	nullable := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}

	tenantUse := map[string][2]int64{}
	for _, id := range sortedMapKeys(m.workspaces) {
		w := m.workspaces[id]
		res.Workspaces++
		if err := setSeq("ws:"+id, w.nextSeq); err != nil {
			return res, err
		}
		for i, e := range w.envelopes {
			var at any
			if i < len(w.envAt) {
				at = w.envAt[i]
			}
			key := ""
			if i < len(w.envKey) {
				key = w.envKey[i]
			}
			if err := exec(`INSERT INTO relay_envelopes (workspace, seq, body, dedup_key, created_at) VALUES (?1, ?2, ?3, ?4, ?5)`,
				id, int64(e.Seq), string(e.Body), nullable(key), at); err != nil {
				return res, err
			}
			res.Envelopes++
		}
		for dev, b := range w.candidates {
			if err := exec(`INSERT INTO relay_candidates (workspace, device_id, blob) VALUES (?1, ?2, ?3)`, id, dev, string(b)); err != nil {
				return res, err
			}
		}
		for dev, b := range w.presence {
			if err := exec(`INSERT INTO relay_presence (workspace, device_id, blob) VALUES (?1, ?2, ?3)`, id, dev, string(b)); err != nil {
				return res, err
			}
		}
		for _, k := range w.keyring {
			if err := exec(`INSERT INTO relay_keyring (workspace, blob) VALUES (?1, ?2)`, id, string(k)); err != nil {
				return res, err
			}
		}
		for acct, mr := range w.members {
			if mr == nil {
				continue
			}
			if err := exec(`INSERT INTO relay_workspace_members (workspace, account, login, role, added_by, added_at) VALUES (?1, ?2, ?3, ?4, ?5, ?6)`,
				id, acct, mr.Login, mr.Role, mr.AddedBy, mr.AddedAt); err != nil {
				return res, err
			}
			res.Members++
		}
		for invID, iv := range w.invites {
			if err := exec(`INSERT INTO relay_workspace_invites (workspace, id, code_hash, role, created_by, expires_at, max_uses, uses, revoked)
				VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)`,
				id, invID, iv.codeHash, iv.row.Role, iv.row.CreatedBy, iv.row.ExpiresAt, iv.row.MaxUses, iv.row.Uses, iv.row.Revoked); err != nil {
				return res, err
			}
		}
		if w.live {
			if err := exec(`INSERT INTO relay_rooms (workspace, tenant, creator, bytes, envelopes, last_write) VALUES (?1, ?2, ?3, ?4, ?5, ?6)`,
				id, w.tenant, w.creator, w.roomBytes, int64(len(w.envelopes)), w.lastWrite); err != nil {
				return res, err
			}
			if w.tenant != "" {
				u := tenantUse[w.tenant]
				tenantUse[w.tenant] = [2]int64{u[0] + w.roomBytes, u[1] + 1}
			}
		}
	}
	for tenant, u := range tenantUse {
		if err := exec(`INSERT INTO relay_tenant_usage (tenant, bytes, rooms) VALUES (?1, ?2, ?3)`, tenant, u[0], u[1]); err != nil {
			return res, err
		}
	}

	for login, d := range m.directory {
		if err := exec(`INSERT INTO relay_directory (login, github_id, name) VALUES (?1, ?2, ?3)`, login, int64(d.GitHubID), d.Name); err != nil {
			return res, err
		}
		for dev, ka := range d.Devices {
			if err := exec(`INSERT INTO relay_directory_devices (login, device_id, ka_pub) VALUES (?1, ?2, ?3)`, login, dev, ka); err != nil {
				return res, err
			}
		}
	}
	now := time.Now().Unix()
	for key, a := range m.accounts {
		res.Accounts++
		if err := exec(`INSERT INTO relay_accounts (account_key, login, appear_offline) VALUES (?1, ?2, ?3)`, key, a.login, a.appearOffline); err != nil {
			return res, err
		}
		for dev, d := range a.devices {
			if err := exec(`INSERT INTO relay_account_devices (account_key, device_id, node_id, label, last_seen) VALUES (?1, ?2, ?3, ?4, ?5)`,
				key, dev, d.nodeID, d.label, d.lastSeen); err != nil {
				return res, err
			}
		}
		for _, r := range a.inbox {
			// The snapshot has no inbox times: age retention counts from now.
			if err := exec(`INSERT INTO relay_inbox (account_key, seq, body, created_at) VALUES (?1, ?2, ?3, ?4)`,
				key, int64(r.Seq), string(r.Body), now); err != nil {
				return res, err
			}
		}
		if err := setSeq("inbox:"+key, a.nextSeq); err != nil {
			return res, err
		}
	}
	for login, key := range m.loginIndex {
		if err := exec(`INSERT INTO relay_login_index (login, account_key) VALUES (?1, ?2)`, login, key); err != nil {
			return res, err
		}
	}
	for _, r := range m.friendReqs {
		if err := exec(`INSERT INTO relay_friend_requests (`+friendReqCols+`) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
			r.ID, r.FromAccount, r.FromLogin, r.ToAccount, r.ToLogin, r.CreatedAt, string(r.State)); err != nil {
			return res, err
		}
	}
	for pair := range m.friendEdges {
		if err := exec(`INSERT INTO relay_friend_edges (a, b) VALUES (?1, ?2) ON CONFLICT DO NOTHING`, pair[0], pair[1]); err != nil {
			return res, err
		}
	}

	for _, u := range m.users {
		res.Users++
		if err := exec(`INSERT INTO relay_users (id, name, login, disabled, created_at) VALUES (?1, ?2, ?3, ?4, ?5)`,
			u.ID, u.Name, u.Login, u.Disabled, u.CreatedAt); err != nil {
			return res, err
		}
	}
	for id, tok := range m.tokens {
		if m.users[tok.rec.UserID] == nil {
			// A token whose user is gone resolves to nothing in the memory
			// store either; the foreign key would refuse it.
			slog.Warn("snapshot import: skipping a token of an unknown user", "token", id)
			continue
		}
		res.Tokens++
		if err := exec(`INSERT INTO relay_tokens (id, user_id, token_hash, label, created_at, last_used, revoked_at) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
			id, tok.rec.UserID, tok.hash, tok.rec.Label, tok.rec.CreatedAt, tok.rec.LastUsed, tok.rec.RevokedAt); err != nil {
			return res, err
		}
	}

	if ts := m.toTunnelSnap(); ts != nil {
		for id, h := range ts.Hosts {
			res.TunnelHosts++
			if err := exec(`INSERT INTO relay_tunnel_hosts (host_id, pub, created_at, last_seen, active, tenant) VALUES (?1, ?2, ?3, ?4, ?5, ?6)`,
				id, h.Pub, h.CreatedAt, h.LastSeen, h.Active, h.Tenant); err != nil {
				return res, err
			}
		}
		for _, r := range ts.Revocations {
			if err := exec(`INSERT INTO relay_tunnel_revocations (host_id, pid, exp) VALUES (?1, ?2, ?3)`, r.Host, r.PID, r.Exp); err != nil {
				return res, err
			}
		}
		for _, p := range ts.PushTokens {
			if err := exec(`INSERT INTO relay_tunnel_push_tokens (host_id, pid, token, env, topic, provider, app, updated_at) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)`,
				p.Host, p.PID, p.Token.Token, p.Token.Env, p.Token.Topic, p.Token.ProviderName(), p.Token.App, p.UpdatedAt); err != nil {
				return res, err
			}
		}
	}

	for cid, c := range m.toContactSnap() {
		res.Contacts++
		record := c.Record
		if c.Stripped {
			record = ""
		}
		if err := exec(`INSERT INTO relay_contacts (cid, write_key_hash, record, updated_at, expires_at) VALUES (?1, ?2, ?3, ?4, ?5)`,
			cid, c.KeyHash, record, c.UpdatedAt, c.ExpiresAt); err != nil {
			return res, err
		}
		for _, d := range c.Drops {
			if err := exec(`INSERT INTO relay_contact_drop (cid, seq, blob, created_at, sender, verified, delivered) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
				cid, int64(d.Seq), d.Blob, d.CreatedAt, d.Sender, d.Verified, d.Delivered); err != nil {
				return res, err
			}
		}
		if err := setSeq(contactSeqScope(cid), c.NextSeq); err != nil {
			return res, err
		}
	}

	usage := map[string][2]int64{}
	for _, room := range sortedMapKeys(m.blobs) {
		for _, b := range m.blobs[room] {
			res.Blobs++
			bm := b.meta
			if err := exec(`INSERT INTO relay_blobs (workspace, id, tenant, uploader, size, sha256, created_at, expires_at, data, bound)
				VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10)`,
				bm.Room, bm.ID, bm.Tenant, bm.Uploader, bm.Size, bm.SHA256, bm.CreatedAt, bm.ExpiresAt, b.data, bm.Bound); err != nil {
				return res, err
			}
			for _, sc := range blobScopes(bm.Room, bm.Tenant, bm.Uploader) {
				u := usage[sc]
				usage[sc] = [2]int64{u[0] + bm.Size, u[1] + 1}
			}
		}
	}
	for sc, u := range usage {
		if err := exec(`INSERT INTO relay_blob_usage (scope, bytes, count) VALUES (?1, ?2, ?3)`, sc, u[0], u[1]); err != nil {
			return res, err
		}
	}
	return res, nil
}

// sortedMapKeys returns a map's keys in order (deterministic import order).
func sortedMapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
