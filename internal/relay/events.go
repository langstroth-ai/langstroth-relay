package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// sseKeepAlive is the idle heartbeat interval. A comment line every ~25s keeps
// proxies and load balancers from culling an otherwise-silent stream.
const sseKeepAlive = 25 * time.Second

// Event types a client can ask for with ?types= on the events stream.
const (
	sseTypeEnv      = "env"
	sseTypePresence = "presence"

	maxSSETypesLen = 128 // bound on the raw ?types= value
)

// streamEvents is the Server-Sent Events push endpoint. It is a content-blind
// nudge channel: it never streams envelope bodies.
//
// Without ?types= (every client before typed events) the stream is exactly
// what it always was: a `: connected` comment, `data: {"seq":N}` with the
// workspace's head seq, then `data: {"seq":N}` on every new envelope and a
// `: keep-alive` comment when idle. Such a client treats any data: line as
// "pull now", so nothing else is ever sent to it.
//
// ?types=env,presence opts in to typed frames (GET /v1/capabilities lists the
// types this relay serves; unknown ones are ignored, and asking for none it
// serves is a 400):
//
//   - env: the envelope nudge above, unchanged (no event: line);
//   - presence: `event: presence` frames, data a presenceEvent (notify.go).
//
// ?device=ID names the device holding the stream, so the relay announces
// "connected" when its first stream opens and "disconnected" when its last
// one closes. Naming a device is a write (it changes what others see), so it
// needs the workspace write check on top of the read check.
//
// Read-authorized exactly like the other workspace reads (enforceRead), so
// under a token-gated policy an unauthenticated connect is 401 and under the
// open policy it stays open.
func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.enforceRead(w, r, id) {
		return
	}
	ns, canNotify := s.store.(notifyStore)
	q := r.URL.Query()
	wantEnv, wantPresence := true, false
	if q.Has("types") {
		raw := q.Get("types")
		if len(raw) > maxSSETypesLen {
			http.Error(w, "types too long", http.StatusBadRequest)
			return
		}
		wantEnv = false
		for _, t := range strings.Split(raw, ",") {
			switch strings.TrimSpace(t) {
			case sseTypeEnv:
				wantEnv = true
			case sseTypePresence:
				wantPresence = canNotify
			}
		}
		if !wantEnv && !wantPresence {
			http.Error(w, "types: no requested event type is served here (see GET /v1/capabilities)", http.StatusBadRequest)
			return
		}
	}
	device := ""
	if q.Has("device") {
		device = q.Get("device")
		if device == "" || len(device) > maxDeviceIDLen {
			http.Error(w, "device must be 1 to 256 bytes", http.StatusBadRequest)
			return
		}
		if !s.enforceWrite(w, r, id) {
			return
		}
	}

	// Cap concurrent streams so an attacker can't exhaust goroutines/FDs by
	// opening SSE connections without bound. The slot is held for the stream's
	// lifetime and released on return (client disconnect / context cancel).
	release, ok := s.sseLimiter.acquire()
	if !ok {
		http.Error(w, "too many concurrent streams", http.StatusServiceUnavailable)
		return
	}
	defer release()
	// And per client (the token subject when there is one, else the
	// client address), so one client can't hold every slot.
	releaseClient, ok := s.sseClient.acquire(writerTag(r.Context(), clientKey(r)))
	if !ok {
		refuse(w, http.StatusTooManyRequests, refSSEStreams, "too many concurrent streams from this client", retrySSE)
		return
	}
	defer releaseClient()

	// CRITICAL: the global http.Server.WriteTimeout (30s) would sever this
	// long-lived stream mid-flight. Clear the per-connection write (and read)
	// deadline so only the client disconnect / request context ends it. This
	// touches ONLY this connection — the server-wide timeouts that protect the
	// poll/JSON routes are unchanged. (SetWriteDeadline is unsupported on some
	// ResponseWriters, e.g. httptest.ResponseRecorder; ignore that error.)
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	_ = rc.SetReadDeadline(time.Time{})

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no") // ask nginx et al. not to buffer the stream
	w.WriteHeader(http.StatusOK)

	// Subscribe before announcing the stream and before reading the head seq,
	// so a change racing this setup is either counted in the head seq (or in
	// what a GET /presence right after `: connected` returns) or delivered on
	// the subscription: never lost.
	var sub *wsSub
	var wake <-chan struct{}
	if canNotify {
		var unsubscribe func()
		sub, unsubscribe = ns.notifier().subscribe(id, wantEnv, wantPresence)
		defer unsubscribe()
		wake = sub.wake
	}

	// Count the device's stream before the client can see it open, so a
	// client that reads `: connected` knows the relay has announced it.
	if canNotify && device != "" {
		s.streamOpened(ns.notifier(), id, device)
		defer s.streamClosed(ns.notifier(), id, device)
	}

	// Announce liveness immediately so the client knows the stream is open.
	if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
		return
	}
	_ = rc.Flush()

	if canNotify && wantEnv {
		if seq, err := ns.latestSeq(r.Context(), id); err == nil {
			if _, err := fmt.Fprintf(w, "data: {\"seq\":%d}\n\n", seq); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
	keepAlive := time.NewTicker(sseKeepAlive)
	defer keepAlive.Stop()
	ctx := r.Context()
	for {
		select {
		case <-ctx.Done(): // client disconnected — close cleanly
			return
		case <-wake: // something is pending (wake is nil if the store can't notify → only keep-alives)
			if writeSubFrames(w, sub) != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		case <-keepAlive.C:
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

// writeSubFrames writes what sub has pending: the env nudge first, then the
// presence events in order.
func writeSubFrames(w io.Writer, sub *wsSub) error {
	seq, envDue, pres := sub.take()
	if envDue {
		if _, err := fmt.Fprintf(w, "data: {\"seq\":%d}\n\n", seq); err != nil {
			return err
		}
	}
	for _, pe := range pres {
		b, err := json.Marshal(pe) // compact: one data: line
		if err != nil {
			continue
		}
		if _, err := fmt.Fprintf(w, "event: presence\ndata: %s\n\n", b); err != nil {
			return err
		}
	}
	return nil
}

// streamOpened counts an event stream that named its device and announces
// "connected" when it is the device's first on this relay process.
func (s *Server) streamOpened(n *wsNotifier, workspace, device string) {
	k := workspace + "\x00" + device
	s.streamMu.Lock()
	if s.streamDevs == nil {
		s.streamDevs = map[string]int{}
	}
	s.streamDevs[k]++
	first := s.streamDevs[k] == 1
	s.streamMu.Unlock()
	if first {
		n.publishPresence(workspace, presenceEvent{DeviceID: device, State: presenceConnected})
	}
}

// streamClosed is streamOpened's undo: "disconnected" when the device's last
// stream on this relay process closes.
func (s *Server) streamClosed(n *wsNotifier, workspace, device string) {
	k := workspace + "\x00" + device
	s.streamMu.Lock()
	s.streamDevs[k]--
	last := s.streamDevs[k] <= 0
	if last {
		delete(s.streamDevs, k)
	}
	s.streamMu.Unlock()
	if last {
		n.publishPresence(workspace, presenceEvent{DeviceID: device, State: presenceDisconnected})
	}
}
