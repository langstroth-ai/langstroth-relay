package relay

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Built-in backups of the SQLite store (LANGSTROTH_RELAY_DATA_DIR).
//
// A backup is a consistent copy of relay.db taken with VACUUM INTO on its
// own connection (a read transaction: writes carry on meanwhile), gzipped
// to <backup dir>/relay-backup-<UTC time>.db.gz, mode 0600, rotated with
// the same rules as the snapshot backups (backup.go). An empty database and
// a copy identical to the newest backup are skipped.
//
// At startup, when relay.db is missing (and there is no relay-state.json to
// import), the newest backup that passes its checks is restored: a .db.gz
// is decompressed (bounded), opened and integrity-checked before it becomes
// relay.db; a .json.gz (a snapshot from before the SQLite store) becomes
// relay-state.json and is imported. The checks on backup files and the
// directory are backup.go's.

const sqliteBackupSuffix = ".db.gz"

func sqliteBackupName(t time.Time) string {
	return backupFilePrefix + t.UTC().Format(backupTimeLayout) + sqliteBackupSuffix
}

func isSQLiteBackup(name string) bool { return strings.HasSuffix(name, sqliteBackupSuffix) }

// backupsOfKind keeps the SQLite backups (db) or the snapshot backups.
func backupsOfKind(list []backupEntry, db bool) []backupEntry {
	var out []backupEntry
	for _, b := range list {
		if isSQLiteBackup(b.Name) == db {
			out = append(out, b)
		}
	}
	return out
}

// sqliteBackupOnceLocked takes one backup of r.db. Caller holds r.mu.
func (r *backupRunner) sqliteBackupOnceLocked() (string, error) {
	ctx := context.Background()
	empty, err := r.db.empty(ctx)
	if err != nil {
		return "", err
	}
	if empty {
		return "", nil // a wiped relay must not rotate good backups away
	}
	if err := ensureBackupDir(r.cfg.dir); err != nil {
		return "", err
	}
	size, err := r.db.usedBytes(ctx)
	if err != nil {
		return "", err
	}
	// A backup needs room for the uncompressed copy and the .db.gz next to
	// it, plus headroom so it never takes the space the store's own writes
	// need: a full volume fails pushes (and the next backups) instead.
	if free, ok := backupDiskFree(r.cfg.dir); ok && free < 2*uint64(size)+backupHeadroom {
		return "", fmt.Errorf("not enough free space in %s for a backup: %d bytes free, a backup of this %d-byte database needs about %d "+
			"(grow the volume, lower LANGSTROTH_RELAY_BACKUP_KEEP or LANGSTROTH_RELAY_MAX_STORE_BYTES, or set LANGSTROTH_RELAY_BACKUP_DIR to another volume)",
			r.cfg.dir, free, size, 2*uint64(size)+backupHeadroom)
	}
	name := sqliteBackupName(r.now())
	tmp, err := r.db.copyTo(ctx, r.cfg.dir, name)
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp)
	f, err := os.Open(tmp)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// A backup larger than a restore accepts would only look usable.
	if fi, err := f.Stat(); err != nil {
		return "", err
	} else if limit := restoreLimit(); fi.Size() > limit {
		return "", fmt.Errorf("the database copy is %d bytes, more than a restore accepts (%d); no backup written "+
			"(set LANGSTROTH_RELAY_MAX_STORE_BYTES: a restore accepts four times it plus 256 MiB)", fi.Size(), limit)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	if r.lastHash == ([sha256.Size]byte{}) {
		r.lastHash = r.newestHash()
	}
	if sum == r.lastHash {
		return "", nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	n, err := writeGzipAtomic(r.cfg.dir, name, f)
	if err != nil {
		return "", err
	}
	r.lastHash = sum
	if err := rotateBackups(r.cfg.dir, r.cfg.keep, name, r.now()); err != nil {
		slog.Warn("backup rotation failed", "dir", r.cfg.dir, "error", err)
	}
	cleanStaleTemps(r.cfg.dir, r.now())
	slog.Info("backup written", "dir", r.cfg.dir, "name", name, "bytes", n)
	return name, nil
}

// backupHeadroom is the free space a backup leaves for the store's writes.
const backupHeadroom = 32 << 20

// backupDiskFree measures free space for backups (a variable so tests can
// fake a full volume).
var backupDiskFree = diskFree

// usedBytes is the size of the database's used pages, about what VACUUM
// INTO writes.
func (s *sqliteStore) usedBytes(ctx context.Context) (int64, error) {
	var pages, free, size int64
	if err := s.r.QueryRowContext(ctx, `SELECT page_count, freelist_count, page_size FROM pragma_page_count(), pragma_freelist_count(), pragma_page_size()`).Scan(&pages, &free, &size); err != nil {
		return 0, err
	}
	return (pages - free) * size, nil
}

// copyTo writes a consistent copy of the database into a new temp file in
// dir (mode 0600) and returns its path. VACUUM INTO runs on a connection of
// its own, not the writer: it is a read transaction, so writes go on.
func (s *sqliteStore) copyTo(ctx context.Context, dir, name string) (string, error) {
	f, err := os.CreateTemp(dir, ".tmp-"+name+"-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	db, err := sql.Open("sqlite", sqliteURI(s.path, fmt.Sprintf("_pragma=busy_timeout(%d)", sqliteBusyTimeout.Milliseconds())))
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	defer db.Close()
	// VACUUM INTO accepts an empty existing file, so the copy keeps the
	// owner-only mode set above.
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?1`, tmp); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("copy the database: %w", err)
	}
	return tmp, nil
}

// ── Restoring ────────────────────────────────────────────────────────────────

// prepareSQLiteDataDir runs before the SQLite store opens. When relay.db is
// missing and there is no relay-state.json to import, it restores the newest
// backup that passes its checks (if restore is on). Like prepareDataDir it
// refuses to start when there are backups but none passes: starting empty
// would leave every roster unclaimed.
func prepareSQLiteDataDir(cfg backupConfig) error {
	if _, err := os.Lstat(filepath.Join(cfg.dataDir, snapshotFile)); err == nil {
		return nil // imported when the store opens
	}
	if fi, err := os.Stat(filepath.Join(cfg.dataDir, sqliteFile)); err == nil && fi.Size() > 0 {
		return nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil // can't read it (permissions): opening the store reports that
	}
	if !cfg.enabled || !cfg.restore {
		return nil
	}
	b, err := restoreNewestSQLite(cfg, time.Now())
	if err != nil {
		return &problem{Code: "restore", Message: sqliteFile + " is missing and no backup could be restored: " + err.Error(),
			Why: "starting empty would leave every workspace roster unclaimed",
			Fix: "fix the backups' owner or mode (owned by the relay's user, chmod 600; the directory not writable by others), " +
				"or restore one by hand (langstroth-relay restore --from PATH), or set LANGSTROTH_RELAY_BACKUP_RESTORE=off to start empty",
			exit: exitFailed}
	}
	if b.Name != "" {
		slog.Warn("restored state from backup", "dir", cfg.dir, "name", b.Name, "age", time.Since(b.Taken).Round(time.Second).String(),
			"note", sqliteFile+" was missing; changes since this backup (including revocations and removed members) are undone: check them",
			"off", "LANGSTROTH_RELAY_BACKUP_RESTORE=off starts empty instead")
	}
	return nil
}

// restoreNewestSQLite installs the newest usable backup of either kind,
// trying older ones when the newest fails a check. It returns the backup, or
// a zero entry when there are none.
func restoreNewestSQLite(cfg backupConfig, now time.Time) (backupEntry, error) {
	if _, err := os.Lstat(cfg.dir); errors.Is(err, fs.ErrNotExist) {
		return backupEntry{}, nil
	}
	list, err := listBackups(cfg.dir)
	if err != nil {
		return backupEntry{}, err
	}
	if len(list) == 0 {
		return backupEntry{}, nil
	}
	if err := checkBackupDir(cfg.dir); err != nil {
		return backupEntry{}, err
	}
	list, future := usable(list, now)
	var errs []error
	for _, b := range future {
		slog.Warn("skipping backup named in the future", "name", b.Name)
		errs = append(errs, fmt.Errorf("%s is named in the future (check the clock)", b.Name))
	}
	for i := len(list) - 1; i >= 0; i-- {
		path := filepath.Join(cfg.dir, list[i].Name)
		var ierr error
		if isSQLiteBackup(list[i].Name) {
			_, ierr = installSQLiteBackup(cfg.dataDir, path)
		} else {
			var raw []byte
			if raw, ierr = readBackup(path, restoreLimit()); ierr == nil {
				ierr = installSnapshot(cfg.dataDir, raw)
			}
		}
		if ierr != nil {
			slog.Warn("skipping backup", "name", list[i].Name, "error", ierr)
			errs = append(errs, ierr)
			continue
		}
		return list[i], nil
	}
	return backupEntry{}, fmt.Errorf("every backup failed a check: %w", errors.Join(errs...))
}

// installSQLiteBackup checks a .db.gz backup and makes it the data dir's
// relay.db. The current relay.db and its -wal and -shm files (a stale WAL
// must never be replayed into another database) are moved aside to
// <name>.before-restore-<time>; it returns relay.db's new name ("" when
// there was none).
func installSQLiteBackup(dataDir, path string) (string, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	tmp, err := unpackSQLiteBackup(dataDir, path, restoreLimit())
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp) // no-op after the rename
	aside, undo, err := moveSQLiteAside(dataDir)
	if err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(dataDir, sqliteFile)); err != nil {
		return "", undoAside(err, undo, aside)
	}
	syncDir(dataDir)
	return aside, nil
}

// moveSQLiteAside renames relay.db and its -wal and -shm files to
// <name>.before-restore-<time> (a stale WAL must never be replayed into
// another database) and returns relay.db's new name ("" when there was none)
// and an undo that moves them back. A rename that fails midway puts back
// the files already moved.
func moveSQLiteAside(dataDir string) (string, func() error, error) {
	stamp := ".before-restore-" + time.Now().UTC().Format(backupTimeLayout)
	aside := ""
	var moved [][2]string
	undo := func() error {
		var errs []error
		for i := len(moved) - 1; i >= 0; i-- {
			if err := os.Rename(moved[i][1], moved[i][0]); err != nil {
				errs = append(errs, err)
			}
		}
		moved = nil
		return errors.Join(errs...)
	}
	fail := func(err error) (string, func() error, error) {
		if uerr := undo(); uerr != nil {
			return "", nil, fmt.Errorf("%w; moving the database back also failed (%v): its files are named *%s in %s", err, uerr, stamp, dataDir)
		}
		return "", nil, err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		p := filepath.Join(dataDir, sqliteFile+suffix)
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fail(err)
		}
		if !fi.Mode().IsRegular() {
			return fail(fmt.Errorf("%w: %s is not a regular file", errUnsafe, p))
		}
		if err := os.Rename(p, p+stamp); err != nil {
			return fail(err)
		}
		moved = append(moved, [2]string{p, p + stamp})
		if suffix == "" {
			aside = p + stamp
		}
	}
	return aside, undo, nil
}

// undoAside runs an undo from moveSQLiteAside after a later step failed,
// returning err, extended with where the database is if it stayed aside.
func undoAside(err error, undo func() error, aside string) error {
	if uerr := undo(); uerr != nil {
		return fmt.Errorf("%w; moving the database back also failed (%v): it is at %s", err, uerr, aside)
	}
	return err
}

// unpackSQLiteBackup decompresses a .db.gz backup (at most limit bytes) to a
// temp file in dir and checks it is a relay database this build can open:
// SQLite's integrity check passes and its schema is not newer than ours. It
// returns the temp file's path; the caller removes or renames it.
func unpackSQLiteBackup(dir, path string, limit int64) (string, error) {
	f, err := openBackup(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("%s is not a gzip file: %w", filepath.Base(path), err)
	}
	defer gz.Close()
	out, err := os.CreateTemp(dir, ".tmp-restore-"+sqliteFile+"-*")
	if err != nil {
		return "", err
	}
	tmp := out.Name()
	fail := func(err error) (string, error) {
		out.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := out.Chmod(0o600); err != nil {
		return fail(err)
	}
	n, err := io.Copy(out, io.LimitReader(gz, limit+1))
	if err != nil {
		return fail(fmt.Errorf("%s is damaged: %w", filepath.Base(path), err))
	}
	if n > limit {
		return fail(fmt.Errorf("%s decompresses to more than %d bytes; refusing it (raise LANGSTROTH_RELAY_MAX_STORE_BYTES if the store is really this large)", filepath.Base(path), limit))
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := checkSQLiteFile(tmp); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return tmp, nil
}

// checkSQLiteFile opens path read-only and checks it is a sound relay
// database. Its errors never quote stored values.
func checkSQLiteFile(path string) error {
	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro&immutable=1"))
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	var res string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&res); err != nil {
		return errors.New("not a SQLite database")
	}
	if res != "ok" {
		return errors.New("the SQLite integrity check failed")
	}
	var v int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v < 1 {
		return errors.New("not a relay database")
	}
	if v > sqliteSchemaVersion {
		return fmt.Errorf("written by a newer relay (schema %d, this relay knows %d)", v, sqliteSchemaVersion)
	}
	return nil
}
