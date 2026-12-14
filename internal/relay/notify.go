package relay

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// wsNotifier is the per-workspace pub-sub behind GET /v1/workspaces/{id}/events.
// It wakes event streams the instant something changes, so clients pull on a
// nudge instead of on a timer:
//
//   - env: a new envelope was stored (the seq of the newest one);
//   - presence: a device's presence slot changed, or a device's event stream
//     opened or closed on a relay (see presenceEvent).
//
// Delivery is local first: a publish wakes this process's subscribers at once.
// A forwarder (set by the Postgres store, notify_postgres.go) also carries each
// event to the other relay processes sharing the database, which deliver it to
// theirs. Without one, only writes made through this process wake its streams.
//
// Every subscriber holds at most one pending env nudge (the newest seq) and a
// bounded set of pending presence events (the latest per device and kind), so
// a slow reader never stalls a write and never grows without bound.
type wsNotifier struct {
	mu   sync.Mutex
	subs map[string]map[*wsSub]struct{} // workspace → its subscribers

	// forward, when set, carries an event published here to the other relay
	// processes (never called for events that arrived from them).
	forward func(workspace string, ev hubEvent)
	// onInvalidate, when set, drops this process's cached token admissions;
	// called when another process announces a revocation. Guarded by mu.
	onInvalidate func()

	// holders tracks, per workspace and device, which relay processes hold a
	// stream that named the device (localOrigin for this one), and when each
	// last confirmed it. Subscribers hear "connected" when the first holder
	// appears and "disconnected" only when the last one goes, so a device
	// that reconnects through another relay is not reported offline when the
	// relay it left notices the dead socket later. Guarded by mu.
	holders map[string]map[string]map[string]time.Time
	// originSeen is when each other relay process was last heard from; one
	// silent for too long (it crashed) loses its holds. Guarded by mu.
	originSeen map[string]time.Time
}

// localOrigin names this relay process in holders.
const localOrigin = ""

// setOnInvalidate registers what a revocation announced by another relay
// process runs here.
func (n *wsNotifier) setOnInvalidate(f func()) {
	n.mu.Lock()
	n.onInvalidate = f
	n.mu.Unlock()
}

// invalidateLocal runs the registered invalidation, if any.
func (n *wsNotifier) invalidateLocal() {
	n.mu.Lock()
	f := n.onInvalidate
	n.mu.Unlock()
	if f != nil {
		f()
	}
}

// hubEvent is one published event: an env nudge, a presence event (a resync
// included), or, between relay processes only, a token-cache invalidation.
type hubEvent struct {
	env        bool
	seq        uint64
	presence   *presenceEvent
	invalidate bool
}

// presenceEvent is the body of an `event: presence` frame. State is one of:
//
//   - "updated": the device published a presence slot that differs from the
//     one stored before; Data carries the new slot when it is at most
//     presenceInlineMax bytes (otherwise GET /presence returns it);
//   - "connected" / "disconnected": a relay saw the device's first event
//     stream open, or its last one close (the device named itself with
//     ?device= on the stream);
//   - "resync": events may have been missed (a backlog overflowed, or the
//     relay lost its link to the other relays); re-read GET /presence.
type presenceEvent struct {
	DeviceID string          `json:"deviceId,omitempty"`
	State    string          `json:"state"`
	Data     json.RawMessage `json:"data,omitempty"`
}

const (
	presenceUpdated      = "updated"
	presenceConnected    = "connected"
	presenceDisconnected = "disconnected"
	presenceResync       = "resync"

	// presenceInlineMax bounds the slot bytes carried in an "updated" frame.
	// A bigger slot is announced without its data. It also keeps a forwarded
	// event inside a Postgres NOTIFY payload (8000 bytes).
	presenceInlineMax = 4096
	// subPresenceMax bounds the presence events one subscriber holds while it
	// is slow to read; past it they collapse into one "resync".
	subPresenceMax = 256
)

func newWSNotifier() *wsNotifier {
	return &wsNotifier{subs: map[string]map[*wsSub]struct{}{}}
}

// wsSub is one event stream's subscription.
type wsSub struct {
	wake     chan struct{} // depth 1: "something is pending"
	env      bool          // wants env nudges
	presence bool          // wants presence events

	mu       sync.Mutex
	envSeq   uint64
	envDue   bool
	pres     []presenceEvent
	presKey  map[string]int // device+kind → index in pres
	resync   bool
	overflow bool
}

// subscribe registers a stream for a workspace's events and returns its
// subscription plus the unsubscribe func the caller must defer.
func (n *wsNotifier) subscribe(workspace string, env, presence bool) (*wsSub, func()) {
	sub := &wsSub{wake: make(chan struct{}, 1), env: env, presence: presence}
	n.mu.Lock()
	m := n.subs[workspace]
	if m == nil {
		m = map[*wsSub]struct{}{}
		n.subs[workspace] = m
	}
	m[sub] = struct{}{}
	n.mu.Unlock()

	return sub, func() {
		n.mu.Lock()
		if m := n.subs[workspace]; m != nil {
			delete(m, sub)
			if len(m) == 0 {
				delete(n.subs, workspace)
			}
		}
		n.mu.Unlock()
	}
}

// publish nudges every env subscriber of workspace with a new seq, here and
// (through the forwarder) on the other relay processes. Non-blocking.
func (n *wsNotifier) publish(workspace string, seq uint64) {
	ev := hubEvent{env: true, seq: seq}
	n.deliver(workspace, ev)
	if n.forward != nil {
		n.forward(workspace, ev)
	}
}

// publishPresence delivers a presence event to every presence subscriber of
// workspace, here and on the other relay processes. Non-blocking. A
// "connected" or "disconnected" is always sent to the other processes (they
// track holders per process) but reaches local subscribers only when it
// changes whether any process holds the device.
func (n *wsNotifier) publishPresence(workspace string, pe presenceEvent) {
	if len(pe.Data) > presenceInlineMax {
		pe.Data = nil
	}
	ev := hubEvent{presence: &pe}
	if presenceKind(pe.State) != "stream" || n.hold(workspace, pe.DeviceID, localOrigin, pe.State == presenceConnected, time.Now()) {
		n.deliver(workspace, ev)
	}
	if n.forward != nil {
		n.forward(workspace, ev)
	}
}

// deliverRemote hands a presence event from another relay process (origin)
// to local subscribers, gating "connected"/"disconnected" on the holders.
func (n *wsNotifier) deliverRemote(workspace, origin string, pe presenceEvent, now time.Time) {
	if presenceKind(pe.State) == "stream" && !n.hold(workspace, pe.DeviceID, origin, pe.State == presenceConnected, now) {
		return
	}
	n.deliver(workspace, hubEvent{presence: &pe})
}

// hold records that origin now holds (or no longer holds) a stream naming
// device, and reports whether that changed if any process holds it.
func (n *wsNotifier) hold(workspace, device, origin string, on bool, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	devs := n.holders[workspace]
	set := devs[device]
	before := len(set) > 0
	if on {
		if n.holders == nil {
			n.holders = map[string]map[string]map[string]time.Time{}
		}
		if devs == nil {
			devs = map[string]map[string]time.Time{}
			n.holders[workspace] = devs
		}
		if set == nil {
			set = map[string]time.Time{}
			devs[device] = set
		}
		set[origin] = now
	} else if set != nil {
		delete(set, origin)
		if len(set) == 0 {
			delete(devs, device)
			if len(devs) == 0 {
				delete(n.holders, workspace)
			}
		}
	}
	return before != (len(set) > 0)
}

// seen notes that another relay process was heard from, and reports whether
// it is new (never heard from, or dropped as silent).
func (n *wsNotifier) seen(origin string, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.originSeen == nil {
		n.originSeen = map[string]time.Time{}
	}
	_, known := n.originSeen[origin]
	n.originSeen[origin] = now
	return !known
}

// confirmHolds marks every hold origin has in workspace ("" for all
// workspaces) as confirmed now: it asked for a resync, so what it holds
// there is unknown and is kept rather than dropped.
func (n *wsNotifier) confirmHolds(workspace, origin string, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for ws, devs := range n.holders {
		if workspace != "" && ws != workspace {
			continue
		}
		for _, set := range devs {
			if _, ok := set[origin]; ok {
				set[origin] = now
			}
		}
	}
}

// pruneHolds drops the holds of other relay processes that are gone: one not
// heard from since silentBefore, or a hold not confirmed since staleBefore
// (zero: none). Subscribers hear "disconnected" for every device that no
// process holds any more.
func (n *wsNotifier) pruneHolds(silentBefore, staleBefore time.Time) {
	type wd struct{ ws, dev string }
	var gone []wd
	n.mu.Lock()
	for o, t := range n.originSeen {
		if t.Before(silentBefore) {
			delete(n.originSeen, o)
		}
	}
	for ws, devs := range n.holders {
		for dev, set := range devs {
			for o, t := range set {
				if o == localOrigin {
					continue
				}
				if _, alive := n.originSeen[o]; !alive || t.Before(staleBefore) {
					delete(set, o)
				}
			}
			if len(set) == 0 {
				delete(devs, dev)
				gone = append(gone, wd{ws, dev})
			}
		}
		if len(devs) == 0 {
			delete(n.holders, ws)
		}
	}
	n.mu.Unlock()
	for _, g := range gone {
		n.deliver(g.ws, hubEvent{presence: &presenceEvent{DeviceID: g.dev, State: presenceDisconnected}})
	}
}

// localHolds lists the workspace and device of every stream this process
// holds that named its device, for re-announcing to the other processes.
func (n *wsNotifier) localHolds() [][2]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out [][2]string
	for ws, devs := range n.holders {
		for dev, set := range devs {
			if _, ok := set[localOrigin]; ok {
				out = append(out, [2]string{ws, dev})
			}
		}
	}
	return out
}

// publishInvalidate tells the other relay processes to drop their cached
// token admissions (a revocation through this process's admin API).
func (n *wsNotifier) publishInvalidate() {
	if n.forward != nil {
		n.forward("", hubEvent{invalidate: true})
	}
}

// deliver hands an event to this process's subscribers only.
func (n *wsNotifier) deliver(workspace string, ev hubEvent) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for sub := range n.subs[workspace] {
		sub.offer(ev)
	}
}

// subscribedWorkspaces lists the workspaces with a live subscriber here.
func (n *wsNotifier) subscribedWorkspaces() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]string, 0, len(n.subs))
	for ws := range n.subs {
		out = append(out, ws)
	}
	return out
}

// resyncLocal wakes every local subscriber after events from the other relay
// processes may have been lost: env subscribers get the workspace's current
// head seq (from latest), presence subscribers a "resync".
func (n *wsNotifier) resyncLocal(ctx context.Context, latest func(context.Context, string) (uint64, error)) {
	for _, ws := range n.subscribedWorkspaces() {
		if seq, err := latest(ctx, ws); err == nil {
			n.deliver(ws, hubEvent{env: true, seq: seq})
		}
		n.deliver(ws, hubEvent{presence: &presenceEvent{State: presenceResync}})
	}
}

// offer queues ev for this subscriber, coalescing, and wakes it.
func (s *wsSub) offer(ev hubEvent) {
	s.mu.Lock()
	switch {
	case ev.env:
		if !s.env {
			s.mu.Unlock()
			return
		}
		if !s.envDue || ev.seq > s.envSeq {
			s.envSeq = ev.seq
		}
		s.envDue = true
	case ev.presence != nil:
		if !s.presence {
			s.mu.Unlock()
			return
		}
		pe := *ev.presence
		if pe.State == presenceResync {
			s.resync = true
			break
		}
		if s.overflow {
			break
		}
		key := presenceKind(pe.State) + "\x00" + pe.DeviceID
		if i, ok := s.presKey[key]; ok {
			s.pres[i] = pe // the latest state of this device and kind wins
			break
		}
		if len(s.pres) >= subPresenceMax {
			s.pres, s.presKey, s.overflow, s.resync = nil, nil, true, true
			break
		}
		if s.presKey == nil {
			s.presKey = map[string]int{}
		}
		s.presKey[key] = len(s.pres)
		s.pres = append(s.pres, pe)
	default:
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// presenceKind groups states that replace each other: a slot update, or the
// stream being up or down.
func presenceKind(state string) string {
	if state == presenceUpdated {
		return "slot"
	}
	return "stream"
}

// take returns and clears what is pending: the env nudge (if due) and the
// presence events in arrival order, a "resync" replacing any that overflowed.
func (s *wsSub) take() (seq uint64, envDue bool, pres []presenceEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seq, envDue = s.envSeq, s.envDue
	s.envDue = false
	if s.resync {
		pres = append(pres, presenceEvent{State: presenceResync})
	}
	pres = append(pres, s.pres...)
	s.pres, s.presKey, s.resync, s.overflow = nil, nil, false, false
	return seq, envDue, pres
}

// notifyStore is the optional capability a Store exposes when it can push
// per-workspace events. The SSE handler type-asserts the Store to this; a
// store that doesn't implement it still serves the stream (preamble +
// keep-alives), just without instant push. Every built-in store implements it.
type notifyStore interface {
	notifier() *wsNotifier
	latestSeq(ctx context.Context, workspace string) (uint64, error)
}

// notifyBackendReporter is implemented by a store whose event fan-out reaches
// beyond this process; notifyBackend names how ("postgres"), or returns ""
// while that link is down.
type notifyBackendReporter interface {
	notifyBackend() string
}

// notifyBackendOf reports how event streams on this relay learn of changes:
// "postgres" (writes through any relay process sharing the database),
// "inprocess" (writes through this process only) or "none".
func notifyBackendOf(st Store) string {
	if _, ok := st.(notifyStore); !ok {
		return "none"
	}
	if r, ok := st.(notifyBackendReporter); ok {
		if b := r.notifyBackend(); b != "" {
			return b
		}
	}
	return "inprocess"
}
