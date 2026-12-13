package relay

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestSQLitePruneContactSeqsUsesKeys checks the statement that drops the seq
// counters of gone contact records probes both primary keys instead of
// running a correlated scan per seq row (quadratic in the contact count, and
// it holds the only writer connection).
func TestSQLitePruneContactSeqsUsesKeys(t *testing.T) {
	s := sqliteTestStore(t)
	rows, err := s.w.QueryContext(context.Background(), `EXPLAIN QUERY PLAN `+sqlitePruneContactSeqsSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, "\n")
	if strings.Contains(joined, "CORRELATED") {
		t.Fatalf("prune runs a correlated subquery per seq row:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN relay_seq") {
		t.Fatalf("prune scans all of relay_seq instead of the cdrop: range:\n%s", joined)
	}
}

// TestSQLitePruneContactSeqsAtScale prunes many contacts' seq counters,
// keeping live ones and every other scope. The bound leaves room for -race
// (pure-Go SQLite is slow under it: about 2 s here); the quadratic form took
// about 14 s without -race at this size. The query plan test above is the
// precise guard.
func TestSQLitePruneContactSeqsAtScale(t *testing.T) {
	s := sqliteTestStore(t)
	const n = 10000
	// n live contacts, each with a seq row; n orphan seq rows; one
	// non-contact scope that sorts inside the textual neighbourhood.
	s.sqlExec(t, `
WITH RECURSIVE i(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM i WHERE x < ?1)
INSERT INTO relay_contacts (cid, write_key_hash, record, updated_at, expires_at)
SELECT 'live' || x, 'h', '{}', 0, 1000000 FROM i`, n)
	s.sqlExec(t, `
WITH RECURSIVE i(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM i WHERE x < ?1)
INSERT INTO relay_seq (scope, next_seq)
SELECT 'cdrop:live' || x, 1 FROM i UNION ALL SELECT 'cdrop:gone' || x, 1 FROM i`, n)
	s.sqlExec(t, `INSERT INTO relay_seq (scope, next_seq) VALUES ('cdrop;x', 1), ('cdrop', 1), ('ws:a', 1)`)

	start := time.Now()
	if _, err := s.PruneContacts(context.Background(), 10, 0, 0); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("prune of %d contacts took %s", n, d)
	}
	count := func(where string) int {
		t.Helper()
		var c int
		if err := s.w.QueryRowContext(context.Background(), `SELECT count(*) FROM relay_seq WHERE `+where).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := count(`scope LIKE 'cdrop:gone%'`); c != 0 {
		t.Fatalf("%d orphan contact seqs left", c)
	}
	if c := count(`scope LIKE 'cdrop:live%'`); c != n {
		t.Fatalf("live contact seqs = %d, want %d", c, n)
	}
	if c := count(`scope IN ('cdrop;x', 'cdrop', 'ws:a')`); c != 3 {
		t.Fatalf("other scopes = %d, want 3", c)
	}
}
