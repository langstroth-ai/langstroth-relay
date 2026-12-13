package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Cross-process event fan-out for the Postgres store (LISTEN/NOTIFY).
//
// Every relay process sharing one database wakes the others' event streams:
// a process publishes each event (new envelope, presence change, token-cache
// invalidation) on the channel pgNotifyChannel, and listens on it to deliver
// what the others publish to its own streams. Local subscribers are woken
// directly, never through the database, so a process skips its own
// notifications (each carries the sender's random origin id).
//
// Sending is off the write path: an event is queued, coalesced per workspace
// (only the newest seq; the latest presence event per device and kind), and a
// sender goroutine flushes the queue in one round trip. A failed send costs
// the other processes a wake-up (their clients still pull on their own
// schedule), never a write.
//
// Listening needs a session connection. Behind a transaction-pooling
// PgBouncer, LISTEN on the pooled DSN never receives anything, so the
// listener proves the link with a probe it sends itself before it reports the
// backend as "postgres"; until the probe arrives (or when it never does) the
// relay reports "inprocess" in GET /v1/capabilities and logs why.
// LANGSTROTH_RELAY_NOTIFY_DATABASE_URL names a direct (session) connection
// for the listener in that case. After any gap in listening, every local
// stream is woken (head seq, presence "resync"), since events may have been
// missed.

const (
	pgNotifyChannel = "langstroth_relay_events"
	// pgNotifyMaxPayload keeps a payload under Postgres's 8000-byte limit.
	pgNotifyMaxPayload = 7900
	// pgFanoutMaxPending bounds queued presence events across workspaces;
	// past it a workspace's events collapse into one "resync".
	pgFanoutMaxPending = 4096
	// pgListenBackoffMax caps the wait between listener reconnects.
	pgListenBackoffMax = 30 * time.Second
	// pgSendTimeout bounds one flush of the send queue.
	pgSendTimeout = 5 * time.Second
)

// pgProbeTimeout is how long the listener waits for its own probe (a
// variable so tests can shorten it).
var pgProbeTimeout = 5 * time.Second

// notifyModeFromEnv reads LANGSTROTH_RELAY_NOTIFY: "postgres" (the default
// with the Postgres store) or "inprocess" (no cross-process fan-out).
func notifyModeFromEnv() (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(getenv("LANGSTROTH_RELAY_NOTIFY"))); v {
	case "", "postgres":
		return "postgres", nil
	case "inprocess":
		return "inprocess", nil
	default:
		return "", fmt.Errorf("LANGSTROTH_RELAY_NOTIFY=%q: use postgres or inprocess", v)
	}
}

// pgWire is one NOTIFY payload. Exactly one of S (with W), P (with W),
// R (with W), C or Probe is set.
type pgWire struct {
	O     string         `json:"o"`           // origin: the sending process
	W     string         `json:"w,omitempty"` // workspace
	S     uint64         `json:"s,omitempty"` // env: newest seq
	P     *presenceEvent `json:"p,omitempty"` // a presence event
	R     bool           `json:"r,omitempty"` // presence resync for W
	C     bool           `json:"c,omitempty"` // drop cached token admissions
	Probe string         `json:"probe,omitempty"`
}

type pgPendingWS struct {
	seq    uint64
	pres   []presenceEvent
	key    map[string]int
	resync bool
}

type pgFanout struct {
	pool    *pgxpool.Pool
	listen  *pgx.ConnConfig // the listener's connection settings
	hub     *wsNotifier
	latest  func(context.Context, string) (uint64, error)
	origin  string
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	healthy atomic.Bool // listening, and the probe came back

	mu         sync.Mutex
	pending    map[string]*pgPendingWS
	nPres      int
	invalidate bool
	kick       chan struct{}

	sent, received, sendErrors atomic.Uint64 // for tests and logs
}

// startPGFanout wires hub to the database: events published on hub are sent
// to the other processes, and theirs are delivered to hub. listenDSN, when
// non-empty, is the connection the listener uses instead of the pool's.
func startPGFanout(pool *pgxpool.Pool, listenDSN string, hub *wsNotifier, latest func(context.Context, string) (uint64, error)) (*pgFanout, error) {
	cfg := pool.Config().ConnConfig.Copy()
	if listenDSN != "" {
		c, err := pgx.ParseConfig(listenDSN)
		if err != nil {
			return nil, fmt.Errorf("LANGSTROTH_RELAY_NOTIFY_DATABASE_URL: %w", err)
		}
		cfg = c
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &pgFanout{
		pool: pool, listen: cfg, hub: hub, latest: latest,
		origin: hex.EncodeToString(id[:]), ctx: ctx, cancel: cancel,
		pending: map[string]*pgPendingWS{}, kick: make(chan struct{}, 1),
	}
	hub.forward = f.enqueue
	f.wg.Add(2)
	go f.sendLoop()
	go f.listenLoop()
	return f, nil
}

// stop ends both loops; queued events not yet sent are dropped.
func (f *pgFanout) stop() {
	f.cancel()
	f.wg.Wait()
}

// enqueue queues an event published on this process for the others.
func (f *pgFanout) enqueue(workspace string, ev hubEvent) {
	f.mu.Lock()
	switch {
	case ev.invalidate:
		f.invalidate = true
	case ev.env || ev.presence != nil:
		p := f.pending[workspace]
		if p == nil {
			p = &pgPendingWS{}
			f.pending[workspace] = p
		}
		if ev.env {
			p.seq = max(p.seq, ev.seq)
		} else if ev.presence.State == presenceResync {
			p.resync = true
		} else if !p.resync {
			k := presenceKind(ev.presence.State) + "\x00" + ev.presence.DeviceID
			if i, ok := p.key[k]; ok {
				p.pres[i] = *ev.presence
			} else if f.nPres >= pgFanoutMaxPending {
				f.nPres -= len(p.pres)
				p.pres, p.key, p.resync = nil, nil, true
			} else {
				if p.key == nil {
					p.key = map[string]int{}
				}
				p.key[k] = len(p.pres)
				p.pres = append(p.pres, *ev.presence)
				f.nPres++
			}
		}
	}
	f.mu.Unlock()
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

// drain takes the queue and renders it as NOTIFY payloads.
func (f *pgFanout) drain() []string {
	f.mu.Lock()
	pending, inval := f.pending, f.invalidate
	f.pending, f.invalidate, f.nPres = map[string]*pgPendingWS{}, false, 0
	f.mu.Unlock()
	var out []string
	add := func(w pgWire) {
		w.O = f.origin
		b, err := json.Marshal(w)
		if err != nil {
			return
		}
		if len(b) > pgNotifyMaxPayload && w.P != nil && w.P.Data != nil {
			p := *w.P
			p.Data = nil // too big to carry: the client reads GET /presence
			w.P = &p
			if b, err = json.Marshal(w); err != nil {
				return
			}
		}
		if len(b) <= pgNotifyMaxPayload {
			out = append(out, string(b))
		}
	}
	if inval {
		add(pgWire{C: true})
	}
	for ws, p := range pending {
		if p.seq > 0 {
			add(pgWire{W: ws, S: p.seq})
		}
		if p.resync {
			add(pgWire{W: ws, R: true})
			continue
		}
		for i := range p.pres {
			add(pgWire{W: ws, P: &p.pres[i]})
		}
	}
	return out
}

func (f *pgFanout) sendLoop() {
	defer f.wg.Done()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-f.kick:
		}
		payloads := f.drain()
		if len(payloads) == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(f.ctx, pgSendTimeout)
		_, err := f.pool.Exec(ctx,
			`SELECT pg_notify($1, p) FROM unnest($2::text[]) AS p`, pgNotifyChannel, payloads)
		cancel()
		if err != nil {
			f.sendErrors.Add(1)
			if f.ctx.Err() == nil {
				slog.Warn("event fan-out: NOTIFY failed; other relay processes miss these wake-ups (their clients still pull)", "events", len(payloads), "err", err)
			}
			continue
		}
		f.sent.Add(uint64(len(payloads)))
	}
}

func (f *pgFanout) listenLoop() {
	defer f.wg.Done()
	backoff := time.Second
	for f.ctx.Err() == nil {
		err := f.listenOnce()
		f.healthy.Store(false)
		if f.ctx.Err() != nil {
			return
		}
		slog.Warn("event fan-out: listener stopped; streams here hear only this process's writes until it reconnects", "err", err, "retry_in", backoff)
		select {
		case <-f.ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, pgListenBackoffMax)
	}
}

// listenOnce holds one LISTEN connection until it fails or the fan-out
// stops. It returns only with an error (or on stop).
func (f *pgFanout) listenOnce() error {
	conn, err := pgx.ConnectConfig(f.ctx, f.listen)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(f.ctx, "LISTEN "+pgNotifyChannel); err != nil {
		return err
	}
	// Prove the link: a probe sent through the pool must come back here.
	nonce := f.origin + "-" + fmt.Sprint(time.Now().UnixNano())
	probe, _ := json.Marshal(pgWire{O: f.origin, Probe: nonce})
	if _, err := f.pool.Exec(f.ctx, `SELECT pg_notify($1, $2)`, pgNotifyChannel, string(probe)); err != nil {
		return fmt.Errorf("send probe: %w", err)
	}
	deadline := time.Now().Add(pgProbeTimeout)
	for !f.healthy.Load() {
		wctx, cancel := context.WithDeadline(f.ctx, deadline)
		n, err := conn.WaitForNotification(wctx)
		cancel()
		if err != nil {
			if f.ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return errors.New("LISTEN received nothing (a transaction-pooling PgBouncer in front of the database?); " +
					"set LANGSTROTH_RELAY_NOTIFY_DATABASE_URL to a direct connection, or LANGSTROTH_RELAY_NOTIFY=inprocess")
			}
			return err
		}
		var w pgWire
		if json.Unmarshal([]byte(n.Payload), &w) == nil && w.O == f.origin && w.Probe == nonce {
			f.healthy.Store(true)
			break
		}
		f.handle(n.Payload)
	}
	// Anything published by others while this process wasn't listening is
	// lost: wake every local stream so its client re-reads.
	f.hub.resyncLocal(f.ctx, f.latest)
	for {
		n, err := conn.WaitForNotification(f.ctx)
		if err != nil {
			return err
		}
		f.handle(n.Payload)
	}
}

// handle delivers one notification from another process to local streams.
func (f *pgFanout) handle(payload string) {
	var w pgWire
	if err := json.Unmarshal([]byte(payload), &w); err != nil || w.O == f.origin || w.O == "" || w.Probe != "" {
		return
	}
	f.received.Add(1)
	switch {
	case w.C:
		f.hub.invalidateLocal()
	case w.W == "" || len(w.W) > maxWorkspaceIDLen:
		return
	case w.S > 0:
		f.hub.deliver(w.W, hubEvent{env: true, seq: w.S})
	case w.R:
		f.hub.deliver(w.W, hubEvent{presence: &presenceEvent{State: presenceResync}})
	case w.P != nil:
		pe := *w.P
		switch pe.State {
		case presenceUpdated, presenceConnected, presenceDisconnected:
		default:
			return
		}
		if pe.DeviceID == "" || len(pe.DeviceID) > maxDeviceIDLen || len(pe.Data) > presenceInlineMax {
			return
		}
		f.hub.deliver(w.W, hubEvent{presence: &pe})
	}
}
