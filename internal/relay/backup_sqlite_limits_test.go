package relay

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A backup bigger than a restore accepts is refused when it is taken, not
// discovered when relay.db is gone.
func TestSQLiteBackupRefusesWhatRestoreWouldRefuse(t *testing.T) {
	_, cfg, s, r := sqliteBackupEnv(t)
	s.AppendEnvelope(bg, "ws", raw(`{"c":1}`), "")
	old := restoreLimit
	restoreLimit = func() int64 { return 1024 }
	t.Cleanup(func() { restoreLimit = old })
	name, err := r.backupOnce()
	if err == nil || !strings.Contains(err.Error(), "more than a restore accepts") {
		t.Fatalf("oversized backup: %q %v", name, err)
	}
	if list, _ := listBackups(cfg.dir); len(list) != 0 {
		t.Fatalf("an unrestorable backup was written: %v", list)
	}
	if ents, _ := os.ReadDir(cfg.dir); len(ents) != 0 {
		t.Fatalf("files left in the backup directory: %v", ents)
	}
}

// A backup that would fill the volume is skipped before it writes anything.
func TestSQLiteBackupRefusesWithoutFreeSpace(t *testing.T) {
	_, cfg, s, r := sqliteBackupEnv(t)
	s.AppendEnvelope(bg, "ws", raw(`{"c":1}`), "")
	old := backupDiskFree
	backupDiskFree = func(string) (uint64, bool) { return backupHeadroom, true }
	t.Cleanup(func() { backupDiskFree = old })
	if name, err := r.backupOnce(); err == nil || !strings.Contains(err.Error(), "not enough free space") {
		t.Fatalf("full volume: %q %v", name, err)
	}
	if ents, _ := os.ReadDir(cfg.dir); len(ents) != 0 {
		t.Fatalf("files left in the backup directory: %v", ents)
	}
	backupDiskFree = func(string) (uint64, bool) { return 1 << 40, true }
	if name, err := r.backupOnce(); err != nil || name == "" {
		t.Fatalf("with room: %q %v", name, err)
	}
}

// A snapshot restore that fails after relay.db was moved aside puts it back.
func TestSQLiteRestoreSnapshotFailureKeepsDatabase(t *testing.T) {
	dataDir, cfg := backupEnv(t)
	seededStore(t, dataDir, "ws-1")
	jr := newBackupRunner(cfg)
	clockAt(jr, time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC))
	snapName, err := jr.backupOnce()
	if err != nil || snapName == "" {
		t.Fatalf("snapshot backup: %q %v", snapName, err)
	}
	if err := os.Remove(filepath.Join(dataDir, snapshotFile)); err != nil {
		t.Fatal(err)
	}
	s, err := openSQLiteStore(bg, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEnvelope(bg, "ws-2", raw(`{"c":"newer"}`), ""); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Writing relay-state.json fails: something that isn't a file is there.
	if err := os.Mkdir(filepath.Join(dataDir, snapshotFile), 0o700); err != nil {
		t.Fatal(err)
	}
	ageSnapshot(t, dataDir)
	var p *problem
	if _, err := runRestore(t, "--from", snapName); err == nil || errors.As(err, &p) && p.Code == "running" {
		t.Fatalf("restore over a non-file relay-state.json: %v", err)
	}
	if aside, _ := filepath.Glob(filepath.Join(dataDir, sqliteFile+"*.before-restore-*")); len(aside) != 0 {
		t.Fatalf("database left aside after a failed restore: %v", aside)
	}
	if err := os.Remove(filepath.Join(dataDir, snapshotFile)); err != nil {
		t.Fatal(err)
	}
	s2, err := openSQLiteStore(bg, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if rows, _ := s2.EnvelopesAfter(bg, "ws-2", 0); len(rows) != 1 {
		t.Fatalf("database after a failed restore holds %d envelopes, want 1", len(rows))
	}
}

// Backups and restore-on-boot use the trimmed data dir, like the store.
func TestBackupConfigTrimsDataDir(t *testing.T) {
	dataDir, _ := backupEnv(t)
	t.Setenv("LANGSTROTH_RELAY_DATA_DIR", dataDir+" \n")
	cfg, err := backupConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.dataDir != dataDir || cfg.dir != filepath.Join(dataDir, backupSubdir) {
		t.Fatalf("data dir %q, backup dir %q; want %q", cfg.dataDir, cfg.dir, dataDir)
	}
}

// The token last-used time is written at most once a minute.
func TestSQLiteTokenStampThrottled(t *testing.T) {
	s := sqliteTestStore(t)
	u, err := s.CreateUser(bg, "Alice", "alice", 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.IssueToken(bg, u.ID, "laptop", HashToken("tok"), 100); err != nil {
		t.Fatal(err)
	}
	lastUsed := func() int64 {
		t.Helper()
		toks, err := s.ListTokens(bg)
		if err != nil || len(toks) != 1 {
			t.Fatalf("list tokens: %v %v", toks, err)
		}
		return toks[0].LastUsed
	}
	for _, step := range []struct{ now, want int64 }{
		{1000, 1000}, {1030, 1000}, {1059, 1000}, {1060, 1060}, {1061, 1060},
	} {
		if _, ok, err := s.ResolveToken(bg, HashToken("tok"), step.now); !ok || err != nil {
			t.Fatalf("resolve at %d: %v %v", step.now, ok, err)
		}
		if got := lastUsed(); got != step.want {
			t.Fatalf("after resolve at %d: last used %d, want %d", step.now, got, step.want)
		}
	}
}

// help backup spells out the rollback across the move to SQLite.
func TestBackupHelpExplainsRollback(t *testing.T) {
	h := helpText(t, "backup")
	for _, want := range []string{"previous release can't read relay.db", "rename the .imported files back"} {
		if !strings.Contains(strings.Join(strings.Fields(h), " "), want) {
			t.Errorf("help backup does not say %q", want)
		}
	}
}
