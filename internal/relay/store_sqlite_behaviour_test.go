package relay

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Storage selection: Postgres wins, then the data dir (SQLite); the memory
// store only when asked for by name; nothing configured refuses to start.
func TestStoreKindFromEnv(t *testing.T) {
	cases := []struct {
		dsn, dir, store, requireDB string
		want                       string // "" = error
	}{
		{dsn: "postgres://x", want: storePostgres},
		{dsn: "postgres://x", dir: "/data", want: storePostgres},
		{dir: "/data", want: storeSQLite},
		{store: "memory", want: storeMemory},
		{store: "MEMORY", want: storeMemory},
		{want: ""},                                // nothing configured
		{store: "sqlite", dir: "/data", want: ""}, // unknown value
		{store: "memory", dir: "/data", want: ""}, // conflicting
		{store: "memory", dsn: "postgres://x", want: ""},
		{dir: "/data", requireDB: "1", want: ""}, // REQUIRE_DB needs Postgres
		{dsn: "postgres://x", requireDB: "1", want: storePostgres},
	}
	for _, c := range cases {
		clearSettings(t)
		t.Setenv("DATABASE_URL", c.dsn)
		t.Setenv("LANGSTROTH_RELAY_DATA_DIR", c.dir)
		t.Setenv("LANGSTROTH_RELAY_STORE", c.store)
		t.Setenv("LANGSTROTH_RELAY_REQUIRE_DB", c.requireDB)
		got, err := storeKindFromEnv()
		if c.want == "" {
			if err == nil {
				t.Errorf("%+v: want an error, got %q", c, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%+v: got %q %v, want %q", c, got, err, c.want)
		}
	}
}

func TestBuildStoreOpensSQLiteInDataDir(t *testing.T) {
	clearSettings(t)
	dir := filepath.Join(t.TempDir(), "data")
	t.Setenv("LANGSTROTH_RELAY_DATA_DIR", dir)
	st, err := buildStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, ok := st.(*sqliteStore); !ok {
		t.Fatalf("store is %T, want SQLite", st)
	}
	if fi, err := os.Stat(filepath.Join(dir, sqliteFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("relay.db: %v %v, want mode 0600", fi, err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("data dir: %v %v, want mode 0700", fi, err)
	}
}

// State survives a restart: envelopes, dedup keys and the sequence (a seq is
// never reused after a reopen), rosters and tokens.
func TestSQLiteSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := newSQLiteStore(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEnvelope(bg, "ws", raw(`{"a":1}`), "k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEnvelope(bg, "ws", raw(`{"a":2}`), ""); err != nil {
		t.Fatal(err)
	}
	s.ClaimWorkspace(bg, "ws", "github:1", "alice", 1)
	u, _ := s.CreateUser(bg, "Alice", "alice", 1)
	if _, err := s.IssueToken(bg, u.ID, "laptop", HashToken("tok"), 2); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := newSQLiteStore(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if seq, _ := s2.AppendEnvelope(bg, "ws", raw(`{"a":1}`), "k1"); seq != 1 {
		t.Fatalf("dedup key lost across a restart: seq %d", seq)
	}
	if seq, _ := s2.AppendEnvelope(bg, "ws", raw(`{"a":3}`), ""); seq != 3 {
		t.Fatalf("sequence after a restart: %d, want 3", seq)
	}
	if role, ok, _ := s2.MemberRole(bg, "ws", "github:1"); !ok || role != "owner" {
		t.Fatalf("roster lost: %q %v", role, ok)
	}
	if _, ok, _ := s2.ResolveToken(bg, HashToken("tok"), 3); !ok {
		t.Fatal("token lost")
	}
}

// One relay per data dir: a second store on the same directory is refused
// while the first holds it, and allowed once it is closed.
func TestSQLiteDataDirLock(t *testing.T) {
	dir := t.TempDir()
	s, err := newSQLiteStore(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newSQLiteStore(bg, dir); !errors.Is(err, errDataDirInUse) {
		t.Fatalf("second relay on one data dir: %v", err)
	}
	s.Close()
	s2, err := newSQLiteStore(bg, dir)
	if err != nil {
		t.Fatalf("after the first closed: %v", err)
	}
	s2.Close()
}

// A database from a newer relay (a higher schema version) is refused rather
// than written by code that doesn't know its tables.
func TestSQLiteRefusesNewerSchema(t *testing.T) {
	dir := t.TempDir()
	s, err := newSQLiteStore(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.w.ExecContext(bg, `PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := newSQLiteStore(bg, dir); err == nil || !strings.Contains(err.Error(), "newer relay") {
		t.Fatalf("newer schema: %v", err)
	}
}

// A cursor past what SQLite's signed integers hold reads as "after
// everything" instead of failing the request.
func TestSQLiteHugeCursor(t *testing.T) {
	s := sqliteTestStore(t)
	s.AppendEnvelope(bg, "ws", raw(`{}`), "")
	rows, err := s.EnvelopesAfter(bg, "ws", math.MaxUint64)
	if err != nil || len(rows) != 0 {
		t.Fatalf("huge cursor: %v %v", rows, err)
	}
	if rows, more, err := s.EnvelopesPage(bg, "ws", math.MaxUint64, 10, 1000); err != nil || len(rows) != 0 || more {
		t.Fatalf("huge cursor page: %v %v %v", rows, more, err)
	}
}

// LANGSTROTH_RELAY_MAX_STORE_BYTES bounds room bytes plus attachments on
// SQLite, answering ErrStoreFull (507) past it.
func TestSQLiteMaxStoreBytes(t *testing.T) {
	s := sqliteTestStore(t)
	s.maxStoreBytes = 40
	if _, err := s.AppendEnvelope(bg, "ws", raw(`"0123456789"`), ""); err != nil { // 12
		t.Fatal(err)
	}
	if _, err := putTestBlob(s, "ws", "sub:a", 20, blobQuota{}); err != nil { // 32
		t.Fatal(err)
	}
	if _, err := s.AppendEnvelope(bg, "ws", raw(`"0123456789"`), ""); !errors.Is(err, ErrStoreFull) {
		t.Fatalf("append past the budget: %v", err)
	}
	if _, err := putTestBlob(s, "ws", "sub:a", 10, blobQuota{}); !errors.Is(err, ErrStoreFull) {
		t.Fatalf("blob past the budget: %v", err)
	}
	if rows, _ := s.EnvelopesAfter(bg, "ws", 0); len(rows) != 1 {
		t.Fatalf("a refused write stored something: %d rows", len(rows))
	}
}

// Bodies are stored and returned byte for byte (key order, whitespace and
// escapes included), like the other stores.
func TestSQLiteBodiesByteExact(t *testing.T) {
	s := sqliteTestStore(t)
	body := json.RawMessage("{\"z\": 1,  \"a\":\"\\u00e9\\n\", \"e\":\"é\"}")
	s.AppendEnvelope(bg, "ws", body, "")
	s.PutCandidate(bg, "ws", "d", body)
	s.AppendKeyRotation(bg, "ws", body)
	rows, _ := s.EnvelopesAfter(bg, "ws", 0)
	cands, _ := s.Candidates(bg, "ws")
	kr, _ := s.KeyRotations(bg, "ws")
	for what, got := range map[string]json.RawMessage{"envelope": rows[0].Body, "candidate": cands["d"], "keyring": kr[0]} {
		if string(got) != string(body) {
			t.Errorf("%s: got %q want %q", what, got, body)
		}
	}
}

// A batch wakes event streams once, with its newest seq; a batch of only
// duplicates wakes nobody.
func TestSQLiteBatchNotifiesOnceWithNewestSeq(t *testing.T) {
	s := sqliteTestStore(t)
	ctx := context.Background()
	sub, cancel := s.notifier().subscribe("w", true, false)
	defer cancel()
	items := []EnvelopeAppend{{Body: raw(`1`), DedupKey: "a"}, {Body: raw(`2`), DedupKey: "b"}, {Body: raw(`3`)}}
	if _, err := s.AppendEnvelopes(ctx, "w", items); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.wake:
		if seq, due, _ := sub.take(); !due || seq != 3 {
			t.Fatalf("woken with seq %d (due %v), want 3", seq, due)
		}
	default:
		t.Fatal("batch did not wake the stream")
	}
	if _, err := s.AppendEnvelopes(ctx, "w", items[:2]); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.wake:
		seq, _, _ := sub.take()
		t.Fatalf("an all-duplicate batch woke the stream (seq %d)", seq)
	default:
	}
	if n, _ := s.latestSeq(ctx, "w"); n != 3 {
		t.Fatalf("latest seq %d, want 3", n)
	}
}

// The byte budget is charged once for the batch's new bytes, and a batch
// past it is refused whole.
func TestSQLiteBatchRespectsStoreBudget(t *testing.T) {
	s := sqliteTestStore(t)
	s.maxStoreBytes = 10
	ctx := context.Background()
	_, err := s.AppendEnvelopes(ctx, "w", []EnvelopeAppend{{Body: raw(`"aaaa"`)}, {Body: raw(`"bbbb"`)}}) // 12 bytes
	if !errors.Is(err, ErrStoreFull) {
		t.Fatalf("over budget: %v", err)
	}
	if rows, _ := s.EnvelopesAfter(ctx, "w", 0); len(rows) != 0 {
		t.Fatalf("refused batch stored %d envelopes", len(rows))
	}
	if _, err := s.AppendEnvelopes(ctx, "w", []EnvelopeAppend{{Body: raw(`"aaa"`)}, {Body: raw(`"bbb"`)}}); err != nil { // 10 bytes
		t.Fatalf("within budget: %v", err)
	}
}
