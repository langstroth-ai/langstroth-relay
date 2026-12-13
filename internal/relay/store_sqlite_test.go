package relay

import (
	"context"
	"os"
	"testing"
)

// sqliteTestStore opens a fresh SQLite store in a temporary data dir. The
// SQLite store runs every store contract test the Postgres store runs, with
// no external service, so they always run.
func sqliteTestStore(t *testing.T) *sqliteStore {
	t.Helper()
	s, err := newSQLiteStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close sqlite store: %v", err)
		}
	})
	return s
}

// sqlExec runs a statement on the store's writer (tests rewrite timestamps).
func (s *sqliteStore) sqlExec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := s.w.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// eachStore runs fn against every built-in store: memory, SQLite and, with
// TEST_DATABASE_URL, Postgres. mk opens a fresh, empty store of the kind
// under test (Postgres: the same truncated database).
func eachStore(t *testing.T, fn func(t *testing.T, mk func() Store)) {
	t.Run("memory", func(t *testing.T) { fn(t, func() Store { return newMemoryStore() }) })
	t.Run("sqlite", func(t *testing.T) { fn(t, func() Store { return sqliteTestStore(t) }) })
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("TEST_DATABASE_URL") == "" {
			t.Skip("set TEST_DATABASE_URL to run Postgres integration tests")
		}
		fn(t, func() Store { return pgStore(t) })
	})
}
