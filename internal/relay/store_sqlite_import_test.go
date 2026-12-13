package relay

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// legacyRelayState fills a persisted memory store with one of everything the
// snapshot holds and flushes it to relay-state.json (and blobs/).
func legacyRelayState(t *testing.T, dataDir string) (cid, keyHash, blobID string, blobData []byte) {
	t.Helper()
	m := newMemoryStoreWithPersistence(dataDir)
	ctx := qctx(writeQuota{Tenant: "acme", Creator: "client-1"})
	for i, body := range []string{`{"seed":1}`, `{"n":2}`} {
		key := ""
		if i == 0 {
			key = "k-seed"
		}
		if _, err := m.AppendEnvelope(ctx, "acme/ws", raw(body), key); err != nil {
			t.Fatal(err)
		}
	}
	m.PutCandidate(ctx, "acme/ws", "dev1", raw(`{"cand":1}`))
	m.PutPresence(ctx, "acme/ws", "dev1", raw(`{"here":true}`))
	if err := m.AppendKeyRotation(ctx, "acme/ws", raw(`{"rot":1}`)); err != nil {
		t.Fatal(err)
	}
	m.ClaimWorkspace(bg, "acme/ws", "github:1", "alice", 10)
	m.UpsertMember(bg, "acme/ws", "github:2", "bob", "contributor", "github:1", 11)
	m.CreateInvite(bg, "acme/ws", "inv1", HashToken("code"), "viewer", "github:1", 0, 3, 12)

	m.UpsertDirDevice(bg, 7, "Mona", strptr("Mona L"), "mac", "ka-mac")
	key, _ := m.RegisterAccountDevice(bg, 42, "Octocat", "devA", strptr("nodeA"), nil, 100)
	m.PushAccountEvent(bg, key, raw(`{"kind":"ping"}`))
	m.PushAccountEvent(bg, key, raw(`{"kind":"pong"}`))
	a, b := accountKey(1), accountKey(2)
	req, _ := m.CreateFriendRequest(bg, a, "alice", b, "bob", time.Now().Unix(), nil)
	m.AcceptFriendRequest(bg, req.ID, b, nil)
	m.CreateFriendRequest(bg, accountKey(3), "carol", a, "alice", time.Now().Unix(), nil)

	u, _ := m.CreateUser(bg, "Alice", "alice", 1)
	if _, err := m.IssueToken(bg, u.ID, "laptop", HashToken("tok-live"), 2); err != nil {
		t.Fatal(err)
	}
	revoked, _ := m.IssueToken(bg, u.ID, "old", HashToken("tok-revoked"), 3)
	m.RevokeToken(bg, revoked.ID, 4)

	m.UpsertTunnelHost(bg, TunnelHostRecord{HostID: "h1", Pub: []byte{1, 2, 3}, CreatedAt: 1, LastSeen: 2, Active: true, Tenant: "acme"})
	m.SetTunnelPushToken(bg, "h1", "p1", &PushToken{Provider: "fcm", Token: "fcm-tok", App: "com.example"}, 5)
	m.RevokeTunnelPhone(bg, "h1", "p2", time.Now().Unix()+3600)

	now := time.Now().Unix()
	cid, keyHash = newCID(), sha256hex(newWriteKey())
	if _, err := m.PutContact(bg, cid, keyHash, raw(`{"rec":1}`), now, now+3600, ContactLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AppendContactDrop(WithDropSender(bg, DropSender{Tag: "sub:x", Verified: true}), cid, raw(`"drop1"`), now, ContactLimits{}); err != nil {
		t.Fatal(err)
	}

	meta, data := testBlob("acme/ws", "sub:alice", 64)
	meta.Tenant, meta.Bound = "acme", true
	if err := m.PutBlob(bg, meta, data, blobQuota{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Flush(bg); err != nil {
		t.Fatal(err)
	}
	return cid, keyHash, meta.ID, data
}

// The memory store's snapshot is imported once into an empty SQLite store:
// every kind of state comes across, sequences and dedup keys continue, and
// the snapshot is renamed so the next start doesn't import it again.
func TestSQLiteImportsLegacySnapshot(t *testing.T) {
	dir := t.TempDir()
	cid, keyHash, blobID, blobData := legacyRelayState(t, dir)

	s, err := openSQLiteStore(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, snapshotFile)); !os.IsNotExist(err) {
		t.Fatalf("relay-state.json still in place: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, snapshotFile+importedSuffix)); err != nil {
		t.Fatalf("relay-state.json.imported: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "blobs"+importedSuffix)); err != nil {
		t.Fatalf("blobs.imported: %v", err)
	}

	rows, _ := s.EnvelopesAfter(bg, "acme/ws", 0)
	if len(rows) != 2 || rows[0].Seq != 1 || string(rows[1].Body) != `{"n":2}` {
		t.Fatalf("envelopes: %+v", rows)
	}
	if seq, _ := s.AppendEnvelope(bg, "acme/ws", raw(`{"seed":1}`), "k-seed"); seq != 1 {
		t.Fatalf("dedup key not imported: seq %d", seq)
	}
	if seq, _ := s.AppendEnvelope(bg, "acme/ws", raw(`{"n":3}`), ""); seq != 3 {
		t.Fatalf("sequence after import: %d, want 3", seq)
	}
	if c, _ := s.Candidates(bg, "acme/ws"); string(c["dev1"]) != `{"cand":1}` {
		t.Fatalf("candidates: %v", c)
	}
	if p, _ := s.PresenceBlobs(bg, "acme/ws"); string(p["dev1"]) != `{"here":true}` {
		t.Fatalf("presence: %v", p)
	}
	if kr, _ := s.KeyRotations(bg, "acme/ws"); len(kr) != 1 || string(kr[0]) != `{"rot":1}` {
		t.Fatalf("keyring: %v", kr)
	}
	if ms, _ := s.WorkspaceMembers(bg, "acme/ws"); len(ms) != 2 || ms[0].Role != "owner" || ms[1].Login != "bob" {
		t.Fatalf("members: %+v", ms)
	}
	if role, ok, _ := s.RedeemInvite(bg, "acme/ws", HashToken("code"), 13); !ok || role != "viewer" {
		t.Fatalf("invite: %q %v", role, ok)
	}
	rooms, roomBytes, _ := s.RoomTotals(bg)
	if tb, tr, _ := s.TenantUsage(bg, "acme"); rooms != 1 || tr != 1 || tb != roomBytes || roomBytes != int64(len(`{"seed":1}{"n":2}{"rot":1}{"n":3}`)) {
		t.Fatalf("room accounting: rooms %d bytes %d tenant %d/%d", rooms, roomBytes, tb, tr)
	}

	if acct, _ := s.DirAccountByHandle(bg, "mona"); acct == nil || acct.GitHubID != 7 || acct.Devices["mac"] != "ka-mac" {
		t.Fatalf("directory: %+v", acct)
	}
	key := accountKey(42)
	if inbox, _ := s.AccountInboxAfter(bg, key, 0); len(inbox) != 2 {
		t.Fatalf("inbox: %+v", inbox)
	}
	if seq, _ := s.PushAccountEvent(bg, key, raw(`{}`)); seq != 3 {
		t.Fatalf("inbox sequence after import: %d", seq)
	}
	if k, ok, _ := s.AccountKeyForLogin(bg, "octocat"); !ok || k != key {
		t.Fatalf("login index: %q %v", k, ok)
	}
	if f, _ := s.AreFriends(bg, accountKey(1), accountKey(2)); !f {
		t.Fatal("friend edge lost")
	}
	if in, _ := s.IncomingRequests(bg, accountKey(1), time.Now().Unix()); len(in) != 1 {
		t.Fatalf("pending request: %+v", in)
	}

	if _, ok, _ := s.ResolveToken(bg, HashToken("tok-live"), 10); !ok {
		t.Fatal("live token lost")
	}
	if _, ok, _ := s.ResolveToken(bg, HashToken("tok-revoked"), 10); ok {
		t.Fatal("a revoked token resolves after the import")
	}

	if h, _ := s.TunnelHost(bg, "h1"); h == nil || !bytes.Equal(h.Pub, []byte{1, 2, 3}) || h.Tenant != "acme" {
		t.Fatalf("tunnel host: %+v", h)
	}
	if tok, _ := s.TunnelPushToken(bg, "h1", "p1"); tok == nil || tok.Provider != "fcm" || tok.App != "com.example" {
		t.Fatalf("push token: %+v", tok)
	}
	if rv, _ := s.TunnelPhoneRevoked(bg, "h1", "p2", time.Now().Unix()); !rv {
		t.Fatal("phone revocation lost")
	}

	now := time.Now().Unix()
	if rec, _ := s.GetContact(bg, cid, now); rec == nil || string(rec.Record) != `{"rec":1}` || rec.WriteKeyHash != keyHash {
		t.Fatalf("contact: %+v", rec)
	}
	drops, _, err := s.ContactDropsAfter(bg, cid, keyHash, 0, 0, 0, now)
	if err != nil || len(drops) != 1 || string(drops[0].Blob) != `"drop1"` {
		t.Fatalf("drops: %+v %v", drops, err)
	}
	seq, err := s.AppendContactDrop(bg, cid, raw(`"drop2"`), now, ContactLimits{})
	if err != nil || seq != drops[0].Seq+1 {
		t.Fatalf("drop seq after import: %d (last %d) %v", seq, drops[0].Seq, err)
	}

	m, data, ok, _ := s.GetBlob(bg, "acme/ws", blobID, now)
	if !ok || !bytes.Equal(data, blobData) || !m.Bound || m.Tenant != "acme" {
		t.Fatalf("blob: %+v %v", m, ok)
	}
	checkBlobUsage(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// The next start doesn't import again (the snapshot was renamed).
	s2, err := openSQLiteStore(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if rows, _ := s2.EnvelopesAfter(bg, "acme/ws", 0); len(rows) != 3 {
		t.Fatalf("after a restart: %d envelopes", len(rows))
	}
}

// A snapshot next to a database that already holds data is a conflict: the
// relay refuses to start and leaves both files alone.
func TestSQLiteImportRefusesNonEmptyDatabase(t *testing.T) {
	dir := t.TempDir()
	s, err := newSQLiteStore(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	s.AppendEnvelope(bg, "ws", raw(`{}`), "")
	s.Close()
	legacyRelayState(t, dir)
	_, err = openSQLiteStore(bg, dir)
	var p *problem
	if !errors.As(err, &p) || p.Code != "import" || p.Fix == "" {
		t.Fatalf("snapshot next to a used database: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, snapshotFile)); err != nil {
		t.Fatalf("snapshot touched: %v", err)
	}
}

// An unreadable snapshot stops the relay instead of starting empty (which
// would leave every roster unclaimed) and is left in place.
func TestSQLiteImportRefusesUnreadableSnapshot(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, snapshotFile), []byte(`{"workspaces": [`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := openSQLiteStore(context.Background(), dir)
	var p *problem
	if !errors.As(err, &p) || p.Code != "import" {
		t.Fatalf("unreadable snapshot: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, snapshotFile)); err != nil {
		t.Fatalf("snapshot moved: %v", err)
	}
	s, err := newSQLiteStore(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if empty, _ := s.empty(bg); !empty {
		t.Fatal("a failed import left rows behind")
	}
}
