package relay

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sqliteBackupEnv is backupEnv with an open SQLite store in the data dir
// and a runner that backs it up.
func sqliteBackupEnv(t *testing.T) (string, backupConfig, *sqliteStore, *backupRunner) {
	t.Helper()
	dataDir, cfg := backupEnv(t)
	s, err := openSQLiteStore(bg, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	r := newBackupRunner(cfg)
	r.db = s
	clockAt(r, time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC))
	return dataDir, cfg, s, r
}

func TestSQLiteBackupOnce(t *testing.T) {
	_, cfg, s, r := sqliteBackupEnv(t)
	// An empty database is not backed up.
	if name, err := r.backupOnce(); err != nil || name != "" {
		t.Fatalf("empty database: %q %v", name, err)
	}
	s.AppendEnvelope(bg, "ws", raw(`{"c":1}`), "")
	s.ClaimWorkspace(bg, "ws", "github:1", "alice", 1)
	first, err := r.backupOnce()
	if err != nil || !strings.HasSuffix(first, sqliteBackupSuffix) {
		t.Fatalf("first backup: %q %v", first, err)
	}
	if m := modeOf(t, filepath.Join(cfg.dir, first)); m != 0o600 {
		t.Fatalf("backup mode %04o", m)
	}
	// Unchanged: skipped, so an idle relay doesn't rotate good backups away.
	if name, err := r.backupOnce(); err != nil || name != "" {
		t.Fatalf("unchanged database: %q %v", name, err)
	}
	// A fresh runner (a restart) compares with the newest backup on disk.
	r2 := newBackupRunner(cfg)
	r2.db = s
	r2.now = r.now
	if name, err := r2.backupOnce(); err != nil || name != "" {
		t.Fatalf("unchanged database after a restart: %q %v", name, err)
	}
	s.AppendEnvelope(bg, "ws", raw(`{"c":2}`), "")
	second, err := r.backupOnce()
	if err != nil || second == "" || second == first {
		t.Fatalf("changed database: %q %v", second, err)
	}
	// The backup is a sound relay database holding what was committed.
	tmp, err := unpackSQLiteBackup(t.TempDir(), filepath.Join(cfg.dir, second), restoreLimit())
	if err != nil {
		t.Fatal(err)
	}
	if err := checkSQLiteFile(tmp); err != nil {
		t.Fatal(err)
	}
	// No temp files are left in the backup directory.
	ents, _ := os.ReadDir(cfg.dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

// relay.db missing at startup: the newest good backup is restored, a
// damaged newer one skipped.
func TestSQLiteRestoreOnBoot(t *testing.T) {
	dataDir, cfg, s, r := sqliteBackupEnv(t)
	s.AppendEnvelope(bg, "ws", raw(`{"c":1}`), "")
	good, err := r.backupOnce()
	if err != nil || good == "" {
		t.Fatalf("backup: %q %v", good, err)
	}
	s.Close()
	// A newer, damaged backup.
	bad := sqliteBackupName(time.Date(2026, 11, 24, 4, 0, 0, 0, time.UTC))
	data, _ := gzipBytes([]byte("not a database"))
	if err := os.WriteFile(filepath.Join(cfg.dir, bad), data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(filepath.Join(dataDir, sqliteFile+suffix))
	}
	if err := prepareSQLiteDataDir(cfg); err != nil {
		t.Fatal(err)
	}
	s2, err := openSQLiteStore(bg, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if rows, _ := s2.EnvelopesAfter(bg, "ws", 0); len(rows) != 1 {
		t.Fatalf("restored %d envelopes", len(rows))
	}
	// A present relay.db is never replaced.
	if err := prepareSQLiteDataDir(cfg); err != nil {
		t.Fatal(err)
	}
}

// Only damaged backups: the relay refuses to start rather than start empty.
func TestSQLiteRestoreOnBootRefusesWhenEveryBackupFails(t *testing.T) {
	_, cfg := backupEnv(t)
	if err := ensureBackupDir(cfg.dir); err != nil {
		t.Fatal(err)
	}
	data, _ := gzipBytes([]byte("not a database"))
	os.WriteFile(filepath.Join(cfg.dir, sqliteBackupName(time.Now().Add(-time.Hour))), data, 0o600)
	var p *problem
	if err := prepareSQLiteDataDir(cfg); !errors.As(err, &p) || p.Code != "restore" {
		t.Fatalf("every backup damaged: %v", err)
	}
}

// A snapshot backup from before the SQLite store restores too: it becomes
// relay-state.json and is imported when the store opens.
func TestSQLiteRestoreOnBootFromSnapshotBackup(t *testing.T) {
	dataDir, cfg := backupEnv(t)
	seededStore(t, dataDir, "ws-1")
	jr := newBackupRunner(cfg)
	if name, err := jr.backupOnce(); err != nil || name == "" {
		t.Fatalf("snapshot backup: %q %v", name, err)
	}
	os.Remove(filepath.Join(dataDir, snapshotFile))
	if err := prepareSQLiteDataDir(cfg); err != nil {
		t.Fatal(err)
	}
	s, err := openSQLiteStore(bg, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if role, ok, _ := s.MemberRole(bg, "ws-1", "acct-owner"); !ok || role != "owner" {
		t.Fatalf("roster not restored: %q %v", role, ok)
	}
}

func TestSQLiteRestoreCommand(t *testing.T) {
	dataDir, cfg, s, r := sqliteBackupEnv(t)
	s.AppendEnvelope(bg, "ws", raw(`{"c":1}`), "")
	first, _ := r.backupOnce()
	s.AppendEnvelope(bg, "ws", raw(`{"c":2}`), "")
	if _, err := r.backupOnce(); err != nil {
		t.Fatal(err)
	}

	// The relay holds the data dir: restore refuses.
	var p *problem
	if _, err := runRestore(t, "--from", first); !errors.As(err, &p) || p.Code != "running" {
		t.Fatalf("running relay: %v", err)
	}
	s.Close()

	out, err := runRestore(t, "--from", first)
	if err != nil || !strings.Contains(out, "restored") {
		t.Fatalf("restore: %q %v", out, err)
	}
	if aside, _ := filepath.Glob(filepath.Join(dataDir, sqliteFile+".before-restore-*")); len(aside) == 0 {
		t.Fatal("previous relay.db not kept")
	}
	s2, err := openSQLiteStore(bg, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if rows, _ := s2.EnvelopesAfter(bg, "ws", 0); len(rows) != 1 {
		t.Fatalf("restored %d envelopes, want the older backup's 1", len(rows))
	}
	s2.Close()

	// Group-writable: refused like a snapshot backup.
	os.Chmod(filepath.Join(cfg.dir, first), 0o660)
	if _, err := runRestore(t, "--from", first); !errors.As(err, &p) || p.Code != "unsafe" {
		t.Fatalf("group-writable backup: %v", err)
	}
}
