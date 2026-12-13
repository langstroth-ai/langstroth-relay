package relay

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// langstroth-relay — the rendezvous + envelope-forwarding server.
//
// Address resolution (cloud-friendly), most specific first:
//  1. $PORT (set by most PaaS hosts) → 0.0.0.0:$PORT
//  2. $LANGSTROTH_RELAY_ADDR (full host:port)
//  3. default 0.0.0.0:8443
//
// Storage (storeKindFromEnv):
//   - $DATABASE_URL set                 → shared Postgres store (several relays, HA).
//   - else $LANGSTROTH_RELAY_DATA_DIR   → embedded SQLite at <dir>/relay.db (one relay).
//   - else LANGSTROTH_RELAY_STORE=memory → in-memory only (throwaway dev and test relays).
//   - else                               → refuse to start (state would silently vanish).
//
// $LANGSTROTH_RELAY_FRIEND_CAP (optional) caps accepted friends per account.

// Serve runs the relay server until SIGINT or SIGTERM: it checks the
// configuration, opens the store, serves HTTP and flushes on the way out. It
// exits the process on a configuration error. cmd/langstroth-relay sets up
// logging and handles the operator subcommands before calling it.
func Serve() {
	// Before anything reads a setting: a variable under a name from before
	// the Langstroth rename (HIVE_RELAY_*, LIGUS_RELAY_*; no longer read), or
	// an unreadable secret file (either would read as unset: push or the
	// tunnel off, an open access gate, the memory store), stops the relay.
	fatalIf(removedEnvError(os.Environ()))
	fatalIf(secretFilesConfigError(os.Getenv))
	fatalIf(entitlementConfigError())
	fatalIf(tenancyConfigError())
	fatalIf(evictionConfigError())
	fatalIf(routesConfigError(getenv))
	fatalIf(apnsWithoutTunnelError(getenv))
	fatalIf(backupConfigError())
	fatalIf(mailboxesConfigError())
	fatalIf(storeConfigError())

	// Built-in backups of the SQLite store (backup_sqlite.go). Before the
	// store opens: a missing relay.db is restored from the newest good
	// backup.
	bkCfg, _ := backupConfigFromEnv()
	var backups *backupRunner
	if bkCfg.applies() {
		if err := prepareSQLiteDataDir(bkCfg); err != nil {
			os.Exit(reportError(os.Stderr, io.Discard, err, "", false))
		}
		if bkCfg.enabled {
			backups = newBackupRunner(bkCfg)
			slog.Info("backups on", "dir", bkCfg.dir, "interval", bkCfg.interval.String(), "keep", bkCfg.keep, "restore_on_boot", bkCfg.restore)
		} else {
			slog.Warn("backups off (LANGSTROTH_RELAY_BACKUP=off)")
		}
	} else if getenv("DATABASE_URL") != "" && strings.TrimSpace(getenv("LANGSTROTH_RELAY_BACKUP")) != "" {
		slog.Warn("LANGSTROTH_RELAY_BACKUP has no effect with DATABASE_URL: back up Postgres with its own tooling (langstroth-relay help backup)")
	}

	store, err := buildStore(context.Background())
	fatalIf(err)
	defer store.Close()

	// Stop on Ctrl-C or SIGTERM (a redeploy from the orchestrator).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := New(Options{Store: store, FriendCap: friendCapFromEnv()})

	if backups != nil {
		if db, ok := store.(*sqliteStore); ok {
			backups.db = db
		} else {
			backups = nil
		}
	}

	// Periodically snapshot durable state so an unexpected crash loses at most a
	// few seconds; a graceful shutdown flushes once more below.
	stopFlush := make(chan struct{})
	if store.PersistenceEnabled() {
		go flushLoop(store, stopFlush)
	}
	if backups != nil {
		go backups.run(stopFlush)
	}

	// Bound envelope growth on backends that don't prune inline (Postgres). The
	// in-memory store already enforces the same caps at write time.
	if pruner, ok := store.(housekeepingPruner); ok {
		go pruneLoop(pruner, stopFlush)
	}
	// Idle rooms (LANGSTROTH_RELAY_ROOM_RETENTION_DAYS): a whole room at a
	// time, never envelopes out of a room in use (docs/tenancy.md).
	lim := communityLimitsFromEnv()
	lim.log()
	if rs, ok := store.(roomStore); ok && lim.roomRetention > 0 {
		go roomRetentionLoop(rs, lim.roomRetention, stopFlush)
	}
	// Expired attachment blobs (LANGSTROTH_RELAY_BLOB_RETENTION_DAYS).
	bcfg := blobConfigFromEnv()
	bcfg.log()
	if bs, ok := store.(blobStore); ok && bcfg.enabled {
		go blobRetentionLoop(bs, stopFlush)
	}
	// Expired contact records and old drops, on every backend (the memory
	// store also hides expired records on access).
	if cs, ok := store.(ContactStore); ok {
		go contactPruneLoop(cs, stopFlush)
	}

	// Approval mailboxes: expire requests nobody touches (mailboxes.go).
	go srv.mailboxSweepLoop(stopFlush)

	addr := resolveAddr()
	// Timeouts bound how long a single connection can tie up resources, which
	// defends against Slowloris (trickled headers/body) and stuck peers. The
	// relay is poll-based, not long-lived streaming, so modest read/write
	// deadlines are safe.
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           restrictRoutes(srv.Handler(), getenv),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	// Tunnel WebSockets are hijacked (Shutdown doesn't see them): close them
	// with shutting_down so clients reconnect with backoff.
	httpServer.RegisterOnShutdown(srv.ShutdownTunnels)

	go func() {
		fmt.Printf("langstroth-relay listening on %s\n", addr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "langstroth-relay: serve error: %v\n", err)
			stop()
		}
	}()

	<-ctx.Done()
	close(stopFlush)

	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutCtx)

	// Final flush on the way out so a planned redeploy never loses state.
	if err := store.Flush(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "langstroth-relay: final flush failed: %v\n", err)
	}
	// Then one more backup, so a planned redeploy leaves a backup of the
	// state it stopped with.
	if backups != nil {
		if _, err := backups.backupOnce(); err != nil {
			slog.Error("shutdown backup failed", "dir", bkCfg.dir, "error", err)
		}
	}
}

// Store kinds storeKindFromEnv selects.
const (
	storePostgres = "postgres"
	storeSQLite   = "sqlite"
	storeMemory   = "memory"
)

// storeKindFromEnv picks the backend: DATABASE_URL → Postgres, else
// LANGSTROTH_RELAY_DATA_DIR → SQLite, else LANGSTROTH_RELAY_STORE=memory →
// memory. Anything else is a configuration error: a relay with nowhere to
// keep state must not start and quietly lose it on the next restart.
//
// The public production relay sets LANGSTROTH_RELAY_REQUIRE_DB=1 so it
// refuses to start on anything but Postgres: a missing or misspelled
// DATABASE_URL there must not fall back to a local store.
func storeKindFromEnv() (string, error) {
	dsn := getenv("DATABASE_URL")
	dir := strings.TrimSpace(getenv("LANGSTROTH_RELAY_DATA_DIR"))
	mode := strings.ToLower(strings.TrimSpace(getenv("LANGSTROTH_RELAY_STORE")))
	switch mode {
	case "", storeMemory:
	default:
		return "", fmt.Errorf("LANGSTROTH_RELAY_STORE=%q: the only value is memory (a throwaway relay); leave it unset to use DATABASE_URL or LANGSTROTH_RELAY_DATA_DIR", mode)
	}
	if mode == storeMemory && (dsn != "" || dir != "") {
		return "", fmt.Errorf("LANGSTROTH_RELAY_STORE=memory conflicts with DATABASE_URL or LANGSTROTH_RELAY_DATA_DIR: unset one (memory keeps nothing across restarts)")
	}
	switch {
	case envBool("LANGSTROTH_RELAY_REQUIRE_DB") && dsn == "":
		return "", fmt.Errorf("LANGSTROTH_RELAY_REQUIRE_DB is set but DATABASE_URL is empty: refusing to start on a local store")
	case dsn != "":
		return storePostgres, nil
	case dir != "":
		return storeSQLite, nil
	case mode == storeMemory:
		return storeMemory, nil
	default:
		return "", fmt.Errorf("no storage configured: set LANGSTROTH_RELAY_DATA_DIR (SQLite, one relay) or DATABASE_URL (Postgres); " +
			"LANGSTROTH_RELAY_STORE=memory runs a throwaway relay that loses everything on restart")
	}
}

// storeConfigError is the startup check for the storage settings.
func storeConfigError() error {
	if _, err := storeKindFromEnv(); err != nil {
		return err
	}
	_, err := notifyModeFromEnv()
	return err
}

// buildStore opens the backend storeKindFromEnv selects.
func buildStore(ctx context.Context) (Store, error) {
	kind, err := storeKindFromEnv()
	if err != nil {
		return nil, err
	}
	switch kind {
	case storePostgres:
		return newPostgresStore(ctx, getenv("DATABASE_URL"))
	case storeSQLite:
		s, err := openSQLiteStore(ctx, strings.TrimSpace(getenv("LANGSTROTH_RELAY_DATA_DIR")))
		if err != nil {
			return nil, err // not a typed nil inside a non-nil Store
		}
		return s, nil
	default:
		slog.Warn("memory store (LANGSTROTH_RELAY_STORE=memory): everything is lost when the relay stops")
		return newMemoryStore(), nil
	}
}

func resolveAddr() string {
	if port := getenv("PORT"); port != "" {
		return "0.0.0.0:" + port
	}
	if addr := getenv("LANGSTROTH_RELAY_ADDR"); addr != "" {
		return addr
	}
	return "0.0.0.0:8443"
}

func friendCapFromEnv() *int {
	if v := getenv("LANGSTROTH_RELAY_FRIEND_CAP"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return &n
		}
	}
	return nil
}

func flushLoop(store Store, stop <-chan struct{}) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			if err := store.Flush(context.Background()); err != nil {
				fmt.Fprintf(os.Stderr, "langstroth-relay: snapshot flush failed: %v\n", err)
			}
		}
	}
}

// housekeepingPruner is implemented by backends whose side tables need
// periodic pruning (Postgres): the inbox and terminal friend requests
// (P2-13). Workspace envelopes are never pruned out of a room (eviction.go);
// the keyring is bounded by refusing rotations past its caps.
type housekeepingPruner interface {
	PruneInbox(ctx context.Context, maxRows int, maxAge time.Duration) (int64, error)
	PruneFriendRequests(ctx context.Context, maxAge time.Duration) (int64, error)
}

func pruneLoop(pruner housekeepingPruner, stop <-chan struct{}) {
	inboxAge := daysEnv("LANGSTROTH_RELAY_INBOX_RETENTION_DAYS", defaultInboxMaxAgeDays)
	friendReqAge := daysEnv("LANGSTROTH_RELAY_FRIEND_REQ_RETENTION_DAYS", defaultFriendReqMaxAgeDays)
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			runPrune("inbox", func() (int64, error) {
				return pruner.PruneInbox(context.Background(), defaultInboxMaxRows, inboxAge)
			})
			runPrune("friend_requests", func() (int64, error) {
				return pruner.PruneFriendRequests(context.Background(), friendReqAge)
			})
		}
	}
}

func contactPruneLoop(cs ContactStore, stop <-chan struct{}) {
	cfg := contactConfigFromEnv()
	dropAge, hold := cfg.dropMaxAge, cfg.limits.ReclaimHold
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			runPrune("contacts", func() (int64, error) {
				return cs.PruneContacts(context.Background(), nowUnix(), dropAge, hold)
			})
		}
	}
}

// runPrune executes one prune step and logs the outcome.
func runPrune(what string, fn func() (int64, error)) {
	n, err := fn()
	if err != nil {
		slog.Warn("prune failed", "table", what, "error", err)
	} else if n > 0 {
		slog.Info("pruned rows", "table", what, "deleted", n)
	}
}

// daysEnv reads a non-negative day count from env, else the default (0 disables).
func daysEnv(name string, def int) time.Duration {
	observeDefault(name, float64(def))
	d := def
	if v := getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			d = n
		}
	}
	return time.Duration(d) * 24 * time.Hour
}

func fatalIf(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "langstroth-relay: %v\n", err)
		os.Exit(1)
	}
}
