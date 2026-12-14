package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Cross-process fan-out over Postgres LISTEN/NOTIFY (notify_postgres.go).
// The database tests need TEST_DATABASE_URL, like the other Postgres tests.

// secondPGStore opens another relay process's store on the same database.
func secondPGStore(t *testing.T) *postgresStore {
	t.Helper()
	st, err := newPostgresStore(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st.(*postgresStore)
}

func waitFanout(t *testing.T, stores ...*postgresStore) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for _, s := range stores {
		for s.notifyBackend() != "postgres" {
			if time.Now().After(deadline) {
				t.Fatal("fan-out never came up")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func waitSubWake(t *testing.T, sub *wsSub) (uint64, bool, []presenceEvent) {
	t.Helper()
	select {
	case <-sub.wake:
		return sub.take()
	case <-time.After(5 * time.Second):
		t.Fatal("not woken")
	}
	return 0, false, nil
}

func TestPG_FanoutWakesOtherProcesses(t *testing.T) {
	a := pgStore(t)
	b := secondPGStore(t)
	waitFanout(t, a, b)
	ctx := context.Background()

	sub, cancel := b.notifier().subscribe("w", true, true)
	defer cancel()
	seq, err := a.AppendEnvelope(ctx, "w", json.RawMessage(`{"ct":1}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if got, due, _ := waitSubWake(t, sub); !due || got != seq {
		t.Fatalf("env on the other process: %d %v, want %d", got, due, seq)
	}
	// A batch wakes once, with its newest seq.
	out, err := a.AppendEnvelopes(ctx, "w", []EnvelopeAppend{{Body: raw(`2`)}, {Body: raw(`3`)}})
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := waitSubWake(t, sub); got != out[1].Seq {
		t.Fatalf("batch: %d, want %d", got, out[1].Seq)
	}

	if err := a.PutPresence(ctx, "w", "d1", json.RawMessage(`{"on":true}`)); err != nil {
		t.Fatal(err)
	}
	_, _, pres := waitSubWake(t, sub)
	if len(pres) != 1 || pres[0].DeviceID != "d1" || pres[0].State != presenceUpdated || string(pres[0].Data) != `{"on":true}` {
		t.Fatalf("presence on the other process: %+v", pres)
	}
	// Unchanged: nothing on either process.
	if err := a.PutPresence(ctx, "w", "d1", json.RawMessage(`{"on":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := b.PutPresence(ctx, "w", "d1", json.RawMessage(`{"on":true}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.wake:
		_, _, p := sub.take()
		t.Fatalf("an unchanged slot was announced: %+v", p)
	case <-time.After(300 * time.Millisecond):
	}

	// A revocation on one process drops the other's token cache, not its own
	// twice.
	hits := make(chan string, 4)
	a.notifier().setOnInvalidate(func() { hits <- "a" })
	b.notifier().setOnInvalidate(func() { hits <- "b" })
	a.notifier().publishInvalidate()
	select {
	case h := <-hits:
		if h != "b" {
			t.Fatalf("invalidation ran on %s", h)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("invalidation never reached the other process")
	}
	if a.fanout.received.Load() != 0 {
		t.Fatalf("a process handled its own notifications: %d", a.fanout.received.Load())
	}
}

// Over HTTP: a stream on one relay hears an envelope and a device stream that
// went through the other, and both relays say so in /v1/capabilities.
func TestPG_TypedStreamAcrossRelays(t *testing.T) {
	a := pgStore(t)
	b := secondPGStore(t)
	waitFanout(t, a, b)
	baseA, baseB := eventServer(t, a), eventServer(t, b)
	for _, base := range []string{baseA, baseB} {
		resp, err := http.Get(base + "/v1/capabilities")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(body), `"notify":"postgres"`) || !strings.Contains(string(body), `"sseTypes":["env","presence"]`) {
			t.Fatalf("%s capabilities: %s", base, body)
		}
	}
	s := openStream(t, baseB, "?types=env,presence")
	s.next()
	s.next()
	postEnvelope(t, baseA, `{"ct":"x"}`)
	if f := s.next(); f != "data: {\"seq\":1}\n\n" {
		t.Fatalf("env across relays: %q", f)
	}
	dev := openStream(t, baseA, "?device=phone-1")
	dev.next()
	if pe := s.presence(); pe.DeviceID != "phone-1" || pe.State != presenceConnected {
		t.Fatalf("connected across relays: %+v", pe)
	}
	dev.close()
	if pe := s.presence(); pe.DeviceID != "phone-1" || pe.State != presenceDisconnected {
		t.Fatalf("disconnected across relays: %+v", pe)
	}
}

// A phone that reconnects through the other relay stays connected when the
// relay it left closes its old stream late.
func TestPG_ReconnectThroughAnotherRelayStaysConnected(t *testing.T) {
	a := pgStore(t)
	b := secondPGStore(t)
	waitFanout(t, a, b)
	baseA, baseB := eventServer(t, a), eventServer(t, b)
	s := openStream(t, baseB, "?types=presence")
	s.next()
	old := openStream(t, baseA, "?device=phone-1")
	old.next()
	if pe := s.presence(); pe.DeviceID != "phone-1" || pe.State != presenceConnected {
		t.Fatalf("connected: %+v", pe)
	}
	cur := openStream(t, baseB, "?device=phone-1")
	cur.next()
	old.close() // relay A notices the dead socket after the reconnect
	time.Sleep(500 * time.Millisecond)
	putPresence(t, baseA, "marker", `1`)
	if pe := s.presence(); pe.DeviceID != "marker" {
		t.Fatalf("a device connected through relay B was reported as %+v", pe)
	}
	cur.close()
	if pe := s.presence(); pe.DeviceID != "phone-1" || pe.State != presenceDisconnected {
		t.Fatalf("disconnected: %+v", pe)
	}
}

// LANGSTROTH_RELAY_NOTIFY=inprocess turns the fan-out off, and says so.
func TestPG_NotifyInprocess(t *testing.T) {
	t.Setenv("LANGSTROTH_RELAY_NOTIFY", "inprocess")
	a := pgStore(t)
	if a.fanout != nil || notifyBackendOf(a) != "inprocess" {
		t.Fatalf("fan-out on with inprocess: %v %s", a.fanout != nil, notifyBackendOf(a))
	}
}

// A listener that hears nothing (here: LISTEN on another database, as behind
// a transaction-pooling PgBouncer) never claims the postgres backend.
func TestPG_NotifyUnprovenListenerReportsInprocess(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run Postgres integration tests")
	}
	t.Setenv("LANGSTROTH_RELAY_NOTIFY_DATABASE_URL", otherDatabaseURL(t, dsn))
	old := pgProbeTimeout
	pgProbeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { pgProbeTimeout = old })
	a := pgStore(t)
	time.Sleep(time.Second)
	if got := notifyBackendOf(a); got != "inprocess" {
		t.Fatalf("an unproven listener reported %q", got)
	}
}

// otherDatabaseURL returns dsn pointed at a database other than the one it
// names, which every Postgres has: "postgres", or "template1" when dsn
// already names "postgres" (the default of the stock image).
func otherDatabaseURL(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	other := "postgres"
	if cfg.Database == other {
		other = "template1"
	}
	q := u.Query()
	if q.Has("dbname") {
		q.Set("dbname", other)
		u.RawQuery = q.Encode()
	}
	u.Path = "/" + other
	return u.String()
}

func TestOtherDatabaseURL(t *testing.T) {
	for dsn, want := range map[string]string{
		"postgres://u:p@h:5432/relay":                    "postgres://u:p@h:5432/postgres",
		"postgres://u:p@h:5432/postgres":                 "postgres://u:p@h:5432/template1",
		"postgres://u:p@h:5432/postgres?sslmode=disable": "postgres://u:p@h:5432/template1?sslmode=disable",
		"postgres://u:p@h:5432/x?dbname=postgres":        "postgres://u:p@h:5432/template1?dbname=template1",
	} {
		if got := otherDatabaseURL(t, dsn); got != want {
			t.Errorf("%s: %s, want %s", dsn, got, want)
		}
	}
}

// Payloads stay under the NOTIFY limit: a presence event too big to carry
// goes without its data.
func TestFanoutDrainBoundsPayloads(t *testing.T) {
	f := &pgFanout{origin: "o", pending: map[string]*pgPendingWS{}, kick: make(chan struct{}, 1)}
	ws := strings.Repeat("\x01", maxWorkspaceIDLen) // escapes to 6 bytes each
	data := json.RawMessage(`"` + strings.Repeat("x", presenceInlineMax-2) + `"`)
	dev := strings.Repeat("\x01", maxDeviceIDLen)
	f.enqueue(ws, hubEvent{presence: &presenceEvent{DeviceID: dev, State: presenceUpdated, Data: data}})
	f.enqueue("w", hubEvent{env: true, seq: 4})
	f.enqueue("w", hubEvent{env: true, seq: 2})
	f.enqueue("", hubEvent{invalidate: true})
	got := f.drain()
	if len(got) != 3 {
		t.Fatalf("payloads: %d", len(got))
	}
	sawPresence := false
	for _, p := range got {
		if len(p) > pgNotifyMaxPayload {
			t.Fatalf("payload of %d bytes", len(p))
		}
		var w pgWire
		if err := json.Unmarshal([]byte(p), &w); err != nil || w.O != "o" {
			t.Fatalf("payload %q: %v", p, err)
		}
		switch {
		case w.P != nil && w.P.Data != nil:
			t.Fatal("oversized presence data was sent")
		case w.P != nil:
			sawPresence = w.P.DeviceID == dev
		case w.W == "w" && w.S != 4:
			t.Fatalf("env not coalesced to the newest seq: %d", w.S)
		}
	}
	if !sawPresence {
		t.Fatal("the oversized presence event was dropped instead of sent without data")
	}
	// Past the pending bound a workspace's presence collapses into a resync.
	for i := 0; i < pgFanoutMaxPending+1; i++ {
		f.enqueue("w", hubEvent{presence: &presenceEvent{DeviceID: strings.Repeat("d", 1+i%200) + string(rune('a'+i/200)), State: presenceUpdated}})
	}
	got = f.drain()
	if len(got) != 1 || !strings.Contains(got[0], `"r":true`) {
		t.Fatalf("overflow did not collapse to a resync: %d payloads", len(got))
	}
}

// Notifications from this process, or malformed ones, are ignored.
func TestFanoutHandleIgnoresOwnAndMalformed(t *testing.T) {
	hub := newWSNotifier()
	f := &pgFanout{origin: "me", hub: hub}
	sub, cancel := hub.subscribe("w", true, true)
	defer cancel()
	for _, p := range []string{
		`{"o":"me","w":"w","s":5}`,
		`not json`,
		`{"o":"x","w":"w","p":{"deviceId":"d","state":"bogus"}}`,
		`{"o":"x","w":"w","p":{"deviceId":"","state":"updated"}}`,
		`{"o":"","w":"w","s":5}`,
	} {
		f.handle(p)
	}
	select {
	case <-sub.wake:
		seq, due, pres := sub.take()
		t.Fatalf("delivered %d %v %+v", seq, due, pres)
	default:
	}
	f.handle(`{"o":"x","w":"w","s":5}`)
	if seq, due, _ := sub.take(); !due || seq != 5 {
		t.Fatalf("a valid notification was not delivered: %d %v", seq, due)
	}
}

// BenchmarkPG_Append measures one envelope append with the fan-out on (the
// default) and off (LANGSTROTH_RELAY_NOTIFY=inprocess): the NOTIFY is sent
// off the write path, so the two should match.
//
//	TEST_DATABASE_URL=... go test -run '^$' -bench PG_Append ./internal/relay
func BenchmarkPG_Append(b *testing.B) {
	for _, mode := range []string{"postgres", "inprocess"} {
		b.Run(mode, func(b *testing.B) {
			dsn := os.Getenv("TEST_DATABASE_URL")
			if dsn == "" {
				b.Skip("set TEST_DATABASE_URL")
			}
			b.Setenv("LANGSTROTH_RELAY_NOTIFY", mode)
			st, err := newPostgresStore(context.Background(), dsn)
			if err != nil {
				b.Fatal(err)
			}
			defer st.Close()
			ctx := context.Background()
			ws := "bench-" + mode
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := st.AppendEnvelope(ctx, ws, json.RawMessage(`{"ct":"x"}`), ""); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkPG_CrossProcessWake measures the time from an append on one relay
// process to the wake-up of a stream subscribed on another.
func BenchmarkPG_CrossProcessWake(b *testing.B) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		b.Skip("set TEST_DATABASE_URL")
	}
	open := func() *postgresStore {
		st, err := newPostgresStore(context.Background(), dsn)
		if err != nil {
			b.Fatal(err)
		}
		return st.(*postgresStore)
	}
	a, c := open(), open()
	defer a.Close()
	defer c.Close()
	for a.notifyBackend() == "" || c.notifyBackend() == "" {
		time.Sleep(10 * time.Millisecond)
	}
	sub, cancel := c.notifier().subscribe("bench-wake", true, false)
	defer cancel()
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := a.AppendEnvelope(ctx, "bench-wake", json.RawMessage(`{"ct":"x"}`), ""); err != nil {
			b.Fatal(err)
		}
		select {
		case <-sub.wake:
			sub.take()
		case <-time.After(5 * time.Second):
			b.Fatal("no wake")
		}
	}
}

// streamFrames drains sub and returns the presence frames as "device:state".
func streamFrames(sub *wsSub) []string {
	select {
	case <-sub.wake:
	default:
		return nil
	}
	_, _, pres := sub.take()
	var out []string
	for _, pe := range pres {
		out = append(out, pe.DeviceID+":"+pe.State)
	}
	return out
}

func remoteStream(origin, device, state string) string {
	return fmt.Sprintf(`{"o":%q,"w":"w","p":{"deviceId":%q,"state":%q}}`, origin, device, state)
}

// A device that reconnects through another relay is held by both until the
// first notices the dead socket: its late "disconnected" must not reach
// subscribers while the device is still connected elsewhere.
func TestFanoutStreamHeldAcrossProcesses(t *testing.T) {
	hub := newWSNotifier()
	f := &pgFanout{origin: "c", hub: hub, pending: map[string]*pgPendingWS{}, kick: make(chan struct{}, 1)}
	sub, cancel := hub.subscribe("w", false, true)
	defer cancel()

	f.handle(remoteStream("a", "phone", presenceConnected))
	if got := streamFrames(sub); len(got) != 1 || got[0] != "phone:connected" {
		t.Fatalf("first connect: %v", got)
	}
	f.handle(remoteStream("b", "phone", presenceConnected)) // reconnected through b
	f.handle(remoteStream("a", "phone", presenceDisconnected))
	if got := streamFrames(sub); got != nil {
		t.Fatalf("a device still connected through another relay was announced: %v", got)
	}
	f.handle(remoteStream("b", "phone", presenceDisconnected))
	if got := streamFrames(sub); len(got) != 1 || got[0] != "phone:disconnected" {
		t.Fatalf("last disconnect: %v", got)
	}

	// The same between this process and another.
	hub.publishPresence("w", presenceEvent{DeviceID: "tab", State: presenceConnected})
	f.handle(remoteStream("a", "tab", presenceConnected))
	hub.publishPresence("w", presenceEvent{DeviceID: "tab", State: presenceDisconnected})
	if got := streamFrames(sub); len(got) != 1 || got[0] != "tab:connected" {
		t.Fatalf("local and remote holds: %v", got)
	}
	// Out of order (the old relay's disconnect arrives first) still ends right.
	f.handle(remoteStream("a", "tab", presenceDisconnected))
	f.handle(remoteStream("b", "tab", presenceConnected))
	if got := streamFrames(sub); len(got) != 1 || got[0] != "tab:connected" {
		t.Fatalf("out of order: %v", got)
	}
}

// A relay that crashed never says "disconnected": once it has been silent
// for pgOriginTTL its holds go, and a relay that keeps sending heartbeats
// keeps its own.
func TestFanoutDropsHoldsOfSilentProcesses(t *testing.T) {
	hub := newWSNotifier()
	f := &pgFanout{origin: "c", hub: hub, pending: map[string]*pgPendingWS{}, kick: make(chan struct{}, 1)}
	f.healthy.Store(true)
	sub, cancel := hub.subscribe("w", false, true)
	defer cancel()
	f.handle(remoteStream("a", "phone", presenceConnected))
	f.handle(remoteStream("b", "tab", presenceConnected))
	streamFrames(sub)

	f.tick(time.Now().Add(pgOriginTTL / 2))
	if got := streamFrames(sub); got != nil {
		t.Fatalf("holds dropped too early: %v", got)
	}
	if d := strings.Join(f.drain(), ","); !strings.Contains(d, `"hb":true`) {
		t.Fatalf("no heartbeat sent: %s", d)
	}
	hub.seen("b", time.Now().Add(pgOriginTTL)) // b's heartbeat arrives later
	f.tick(time.Now().Add(pgOriginTTL + time.Second))
	if got := streamFrames(sub); len(got) != 1 || got[0] != "phone:disconnected" {
		t.Fatalf("silent relay's holds: %v", got)
	}
}

// After a gap in listening a relay asks the others to re-announce; holds not
// re-announced within a heartbeat go.
func TestFanoutHoldsAfterListenGap(t *testing.T) {
	hub := newWSNotifier()
	f := &pgFanout{origin: "c", hub: hub, pending: map[string]*pgPendingWS{}, kick: make(chan struct{}, 1)}
	f.healthy.Store(true)
	sub, cancel := hub.subscribe("w", false, true)
	defer cancel()
	f.handle(remoteStream("a", "phone", presenceConnected))
	f.handle(remoteStream("a", "tab", presenceConnected))
	streamFrames(sub)

	time.Sleep(2 * time.Millisecond)
	f.flag(func() { f.askHolds, f.syncAt = true, time.Now() })
	if d := strings.Join(f.drain(), ","); !strings.Contains(d, `"q":true`) {
		t.Fatalf("no re-announce request sent: %s", d)
	}
	time.Sleep(2 * time.Millisecond)
	f.handle(remoteStream("a", "tab", presenceConnected)) // a still holds tab
	f.tick(time.Now().Add(pgHeartbeat))
	if got := streamFrames(sub); len(got) != 1 || got[0] != "phone:disconnected" {
		t.Fatalf("after re-announce: %v", got)
	}
}

// A request to re-announce is answered with this process's holds, and a
// process heard from for the first time is asked for its own.
func TestFanoutAnswersHoldRequests(t *testing.T) {
	hub := newWSNotifier()
	f := &pgFanout{origin: "c", hub: hub, pending: map[string]*pgPendingWS{}, kick: make(chan struct{}, 1)}
	hub.forward = f.enqueue
	hub.publishPresence("w", presenceEvent{DeviceID: "phone", State: presenceConnected})
	f.drain()
	f.handle(`{"o":"x","q":true}`)
	d := strings.Join(f.drain(), ",")
	if !strings.Contains(d, `"deviceId":"phone","state":"connected"`) || strings.Contains(d, `"q":true`) {
		t.Fatalf("re-announce: %s", d)
	}
	f.handle(`{"o":"y","hb":true}`)
	if d := strings.Join(f.drain(), ","); !strings.Contains(d, `"q":true`) {
		t.Fatalf("a new relay was not asked for its holds: %s", d)
	}
	f.handle(`{"o":"y","hb":true}`)
	if d := f.drain(); len(d) != 0 {
		t.Fatalf("a known relay was asked again: %v", d)
	}
}
