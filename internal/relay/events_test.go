package relay

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Typed event streams (events.go): the contract every store must keep.

// sseStream reads an event stream frame by frame on a goroutine.
type sseStream struct {
	t      *testing.T
	resp   *http.Response
	frames chan string
	cancel context.CancelFunc
	raw    *strings.Builder
}

func openStream(t *testing.T, base, query string) *sseStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/v1/workspaces/wsEv/events"+query, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	s := &sseStream{t: t, resp: resp, frames: make(chan string, 64), cancel: cancel, raw: &strings.Builder{}}
	t.Cleanup(s.close)
	if resp.StatusCode != http.StatusOK {
		return s
	}
	go func() {
		defer close(s.frames)
		br := bufio.NewReader(resp.Body)
		var b strings.Builder
		for {
			line, err := br.ReadString('\n')
			b.WriteString(line)
			if err != nil {
				return
			}
			if line == "\n" {
				s.frames <- b.String()
				b.Reset()
			}
		}
	}()
	return s
}

func (s *sseStream) close() {
	s.cancel()
	s.resp.Body.Close()
}

// next returns the next frame other than a keep-alive, failing after 3s.
func (s *sseStream) next() string {
	s.t.Helper()
	for {
		select {
		case f, ok := <-s.frames:
			if !ok {
				s.t.Fatal("stream ended")
			}
			if f == ": keep-alive\n\n" {
				continue
			}
			s.raw.WriteString(f)
			return f
		case <-time.After(3 * time.Second):
			s.t.Fatal("timed out waiting for a frame")
		}
	}
}

// presence decodes an `event: presence` frame.
func (s *sseStream) presence() presenceEvent {
	s.t.Helper()
	f := s.next()
	const pre = "event: presence\ndata: "
	if !strings.HasPrefix(f, pre) || !strings.HasSuffix(f, "\n\n") || strings.Count(f, "\n") != 3 {
		s.t.Fatalf("want one presence frame, got %q", f)
	}
	var pe presenceEvent
	if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(f, pre), "\n\n")), &pe); err != nil {
		s.t.Fatalf("presence frame %q: %v", f, err)
	}
	return pe
}

func putPresence(t *testing.T, base, device, data string) {
	t.Helper()
	body := fmt.Sprintf(`{"device_id":%q,"data":%s}`, device, data)
	resp, err := http.Post(base+"/v1/workspaces/wsEv/presence", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put presence: %d", resp.StatusCode)
	}
}

func postEnvelope(t *testing.T, base, body string) {
	t.Helper()
	resp, err := http.Post(base+"/v1/workspaces/wsEv/envelopes", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post envelope: %d", resp.StatusCode)
	}
}

// eventStores runs f against every built-in store (Postgres when
// TEST_DATABASE_URL is set).
func eventStores(t *testing.T, f func(t *testing.T, st Store)) {
	t.Run("memory", func(t *testing.T) { f(t, newMemoryStore()) })
	t.Run("sqlite", func(t *testing.T) { f(t, sqliteTestStore(t)) })
	t.Run("postgres", func(t *testing.T) { f(t, pgStore(t)) })
}

func eventServer(t *testing.T, st Store) string {
	ts := httptest.NewServer(New(Options{Store: st, Entitlement: entitlementPolicy{kind: entOpen}}).Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}

// A stream without ?types= is byte for byte what clients have always read,
// whatever presence traffic happens around it: a client that treats any
// data: line as "pull now" must never see a presence frame.
func TestEventsUntypedStreamIsUnchanged(t *testing.T) {
	eventStores(t, func(t *testing.T, st Store) {
		base := eventServer(t, st)
		old := openStream(t, base, "")
		old.next()
		old.next()
		putPresence(t, base, "d1", `{"v":1}`)
		other := openStream(t, base, "?device=d2")
		other.next()
		other.next()
		other.close()
		postEnvelope(t, base, `{"ct":"x"}`)
		old.next()
		if got, want := old.raw.String(), ": connected\n\ndata: {\"seq\":0}\n\ndata: {\"seq\":1}\n\n"; got != want {
			t.Fatalf("untyped stream changed:\n got %q\nwant %q", got, want)
		}
		// types=env alone is the same stream.
		env := openStream(t, base, "?types=env")
		env.next()
		if f := env.next(); f != "data: {\"seq\":1}\n\n" {
			t.Fatalf("types=env head: %q", f)
		}
	})
}

// types=presence: a changed slot is announced once with its data, an
// unchanged re-publish is not, and a device naming itself on a stream is
// announced connected, then disconnected when its stream closes.
func TestEventsPresenceFrames(t *testing.T) {
	eventStores(t, func(t *testing.T, st Store) {
		base := eventServer(t, st)
		s := openStream(t, base, "?types=env,presence")
		if f := s.next(); f != ": connected\n\n" {
			t.Fatalf("preamble %q", f)
		}
		if f := s.next(); f != "data: {\"seq\":0}\n\n" {
			t.Fatalf("head %q", f)
		}

		putPresence(t, base, "d1", "{\n  \"online\": true\n}")
		pe := s.presence()
		if pe.DeviceID != "d1" || pe.State != presenceUpdated || string(pe.Data) != `{"online":true}` {
			t.Fatalf("updated frame: %+v %s", pe, pe.Data)
		}
		// The same slot again changes nothing; the next frame is the envelope.
		putPresence(t, base, "d1", "{\n  \"online\": true\n}")
		postEnvelope(t, base, `{"ct":"x"}`)
		if f := s.next(); f != "data: {\"seq\":1}\n\n" {
			t.Fatalf("an unchanged slot was announced, or the env frame changed: %q", f)
		}

		dev := openStream(t, base, "?device=phone-1")
		dev.next()
		if pe := s.presence(); pe.DeviceID != "phone-1" || pe.State != presenceConnected || pe.Data != nil {
			t.Fatalf("connected frame: %+v", pe)
		}
		// A second stream of the same device is not a new connection, and
		// closing it is not a disconnection.
		dev2 := openStream(t, base, "?device=phone-1")
		dev2.next()
		dev2.close()
		dev.close()
		if pe := s.presence(); pe.DeviceID != "phone-1" || pe.State != presenceDisconnected {
			t.Fatalf("disconnected frame: %+v", pe)
		}

		// A big slot is announced without its data.
		big := `{"pad":"` + strings.Repeat("x", presenceInlineMax) + `"}`
		putPresence(t, base, "d1", big)
		if pe := s.presence(); pe.State != presenceUpdated || pe.Data != nil {
			t.Fatalf("a slot over %d bytes was inlined: %d bytes", presenceInlineMax, len(pe.Data))
		}
	})
}

// types=presence alone: no envelope head, no envelope nudges.
func TestEventsPresenceOnly(t *testing.T) {
	eventStores(t, func(t *testing.T, st Store) {
		base := eventServer(t, st)
		s := openStream(t, base, "?types=presence")
		s.next() // : connected
		postEnvelope(t, base, `{"ct":"x"}`)
		putPresence(t, base, "d1", `1`)
		if pe := s.presence(); pe.DeviceID != "d1" {
			t.Fatalf("got %+v", pe)
		}
	})
}

func TestEventsRefusals(t *testing.T) {
	base := eventServer(t, newMemoryStore())
	for q, want := range map[string]int{
		"?types=":                              400,
		"?types=bogus":                         400,
		"?types=" + strings.Repeat("env,", 40): 400,
		"?types=bogus,env":                     200, // unknown types are ignored
		"?device=":                             400,
		"?device=" + strings.Repeat("d", maxDeviceIDLen+1): 400,
	} {
		s := openStream(t, base, q)
		if s.resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", q, s.resp.StatusCode, want)
		}
		s.close()
	}
	// A store that can't push serves only the envelope stream.
	plain := eventServer(t, plainStore{newMemoryStore()})
	if s := openStream(t, plain, "?types=presence"); s.resp.StatusCode != 400 {
		t.Errorf("presence on a store without push: %d", s.resp.StatusCode)
	}
}

type refuseWrites struct{}

func (refuseWrites) CheckWrite(context.Context, string, *TokenClaims, *http.Request) error {
	return errors.New("no")
}

// Naming a device announces it to every reader, so it takes the write check.
func TestEventsDeviceNeedsWriteAccess(t *testing.T) {
	ts := httptest.NewServer(New(Options{Store: newMemoryStore(), Entitlement: entitlementPolicy{kind: entOpen}, WriteGuard: refuseWrites{}}).Handler())
	t.Cleanup(ts.Close) // after the streams' own cleanups
	if s := openStream(t, ts.URL, "?types=presence&device=d1"); s.resp.StatusCode != http.StatusForbidden {
		t.Fatalf("device on a read-only caller: %d", s.resp.StatusCode)
	}
	if s := openStream(t, ts.URL, "?types=presence"); s.resp.StatusCode != http.StatusOK {
		t.Fatalf("reading presence needs only read access: %d", s.resp.StatusCode)
	}
}

// A slow reader's presence backlog is bounded: past the cap it collapses
// into one resync, and the env nudge keeps only the newest seq.
func TestNotifierCoalescesAndBounds(t *testing.T) {
	n := newWSNotifier()
	sub, cancel := n.subscribe("w", true, true)
	defer cancel()
	n.publish("w", 3)
	n.publish("w", 2)
	n.publishPresence("w", presenceEvent{DeviceID: "a", State: presenceUpdated, Data: json.RawMessage(`1`)})
	n.publishPresence("w", presenceEvent{DeviceID: "a", State: presenceConnected})
	n.publishPresence("w", presenceEvent{DeviceID: "a", State: presenceUpdated, Data: json.RawMessage(`2`)})
	seq, due, pres := sub.take()
	if !due || seq != 3 {
		t.Fatalf("env: %d %v", seq, due)
	}
	if len(pres) != 2 || string(pres[0].Data) != `2` || pres[1].State != presenceConnected {
		t.Fatalf("presence not coalesced per device and kind: %+v", pres)
	}
	for i := 0; i < subPresenceMax+10; i++ {
		n.publishPresence("w", presenceEvent{DeviceID: fmt.Sprint(i), State: presenceUpdated})
	}
	if _, due, pres = sub.take(); due || len(pres) != 1 || pres[0].State != presenceResync {
		t.Fatalf("overflow: %v %+v", due, pres)
	}
	// An env-only subscriber is never woken by presence.
	envOnly, cancel2 := n.subscribe("w", true, false)
	defer cancel2()
	n.publishPresence("w", presenceEvent{DeviceID: "a", State: presenceUpdated})
	select {
	case <-envOnly.wake:
		t.Fatal("presence woke an env-only stream")
	default:
	}
}
