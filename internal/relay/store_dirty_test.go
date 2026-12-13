package relay

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// snapshotMtime flushes and returns the snapshot file's modification time,
// after first backdating it so a rewrite is visible whatever the clock's
// resolution.
func flushAndCheckWritten(t *testing.T, s *memoryStore) bool {
	t.Helper()
	old := time.Unix(1_000_000, 0)
	if _, err := os.Stat(s.persistPath); err == nil {
		if err := os.Chtimes(s.persistPath, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(s.persistPath)
	if err != nil {
		t.Fatal(err)
	}
	return !fi.ModTime().Equal(old)
}

func TestSnapshotFlushSkipsWhenUnchanged(t *testing.T) {
	s := newMemoryStoreWithPersistence(filepath.Join(t.TempDir(), "data"))
	ctx := t.Context()
	if !flushAndCheckWritten(t, s) {
		t.Fatal("first flush must write the snapshot, even when empty")
	}
	if flushAndCheckWritten(t, s) {
		t.Fatal("flush rewrote an unchanged snapshot")
	}
	// Reads don't dirty the store.
	if _, err := s.EnvelopesAfter(ctx, "w", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TunnelHost(ctx, "h"); err != nil {
		t.Fatal(err)
	}
	if flushAndCheckWritten(t, s) {
		t.Fatal("a read made the next flush write")
	}

	// Each kind of state change makes the next flush write, once.
	changes := map[string]func() error{
		"envelope": func() error {
			_, err := s.AppendEnvelope(ctx, "w", []byte(`"x"`), "")
			return err
		},
		"tunnel host": func() error {
			return s.UpsertTunnelHost(ctx, TunnelHostRecord{HostID: "h1"})
		},
		"user": func() error {
			_, err := s.CreateUser(ctx, "n", "l", 1)
			return err
		},
	}
	for name, change := range changes {
		if err := change(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !flushAndCheckWritten(t, s) {
			t.Fatalf("%s: flush skipped a changed store", name)
		}
		if flushAndCheckWritten(t, s) {
			t.Fatalf("%s: second flush rewrote an unchanged snapshot", name)
		}
	}

	// The written snapshot holds the changes.
	re := newMemoryStoreWithPersistence(filepath.Dir(s.persistPath))
	if env, _ := re.EnvelopesAfter(ctx, "w", 0); len(env) != 1 {
		t.Fatalf("reloaded envelopes: %d", len(env))
	}
}

func TestSnapshotContactsChangeIsWritten(t *testing.T) {
	s := newMemoryStoreWithPersistence(filepath.Join(t.TempDir(), "data"))
	flushAndCheckWritten(t, s)
	before := s.stateGen()
	s.memContacts.cmu.Lock()
	s.memContacts.cmu.Unlock()
	if s.stateGen() == before {
		t.Fatal("taking the contacts write lock did not move the generation")
	}
	if !flushAndCheckWritten(t, s) {
		t.Fatal("flush skipped after a contacts change")
	}
}
