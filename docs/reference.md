# Relay reference

Configuration, storage, limits and every route of `langstroth-relay`, in detail.
Start with the [README](../README.md) for what the relay is and how to deploy it.

## Configuration (env)

`langstroth-relay help config` prints every setting below from the binary
(a test keeps that list in step with the code), and `langstroth-relay check`
validates a configuration without serving.

Settings are read only under their `LANGSTROTH_RELAY_*` names. The relay
refuses to start while any `HIVE_RELAY_*` or `LIGUS_RELAY_*` variable is set
(except the Ligus client's `LIGUS_RELAY_URL`, which the relay never read): the
error names each one with its `LANGSTROTH_RELAY_*` name, never its value.
Rates are tokens per
second per client; a client is the TCP peer, or the address a trusted proxy
names (`LANGSTROTH_RELAY_TRUSTED_PROXIES`), with IPv6 keyed on its /64.

**Core and access**

| Var | Default | Meaning |
|---|---|---|
| `PORT` / `LANGSTROTH_RELAY_ADDR` | `0.0.0.0:8443` | bind address (`$PORT` wins) |
| `DATABASE_URL` | empty | shared **Postgres** store → horizontal scaling / HA (no data migration) |
| `LANGSTROTH_RELAY_DATA_DIR` | empty | embedded SQLite store (`relay.db`) here, one relay process per directory. Ignored if `DATABASE_URL` is set. An older `relay-state.json` here is imported once into an empty database |
| `LANGSTROTH_RELAY_STORE` | empty | `memory`: keep everything in memory (lost on restart), for tests and throwaway relays. Refused together with `DATABASE_URL` or `LANGSTROTH_RELAY_DATA_DIR`. With none of the three set the relay refuses to start |
| `LANGSTROTH_RELAY_REQUIRE_DB` | off | `1`: refuse to start without `DATABASE_URL` instead of falling back to memory |
| `LANGSTROTH_RELAY_NOTIFY` | `postgres` | With `DATABASE_URL`: `postgres` wakes event streams on every relay sharing the database over `LISTEN/NOTIFY`; `inprocess` only those of the relay that took the write. Another value stops the relay. See [Live push](#live-push-server-sent-events) |
| `LANGSTROTH_RELAY_NOTIFY_DATABASE_URL` | `DATABASE_URL` | a direct (session) connection for `LISTEN`, when `DATABASE_URL` goes through a transaction-pooling PgBouncer (where `LISTEN` hears nothing). A secret: use `_FILE` or the secrets directory |
| `LANGSTROTH_RELAY_BACKUP` | `on` | SQLite store: copy the database, gzipped, into the backup directory every interval and on shutdown. No effect with `DATABASE_URL`. A value other than on/off stops the relay. See [Built-in backups](#built-in-backups-sqlite-store) |
| `LANGSTROTH_RELAY_BACKUP_DIR` | `<data dir>/backups` | Where backups go (created mode `0700`); refused when it is a symlink or writable by others |
| `LANGSTROTH_RELAY_BACKUP_INTERVAL` | `1h` | Go duration, at least `1m`. An unchanged or empty state is skipped |
| `LANGSTROTH_RELAY_BACKUP_KEEP` | `24` | Backups kept (1 to 10000); older ones are deleted |
| `LANGSTROTH_RELAY_BACKUP_RESTORE` | `on` | At startup, restore the newest good backup when `relay.db` is missing; `off` starts empty |
| `LANGSTROTH_RELAY_TOKEN_PUBKEY` | empty | Ed25519 public key → require **signed** access tokens. A key that doesn't parse denies every token |
| `LANGSTROTH_RELAY_ACCESS_TOKENS` | empty | comma-separated static allowlist (coarse gate) |
| `LANGSTROTH_RELAY_WORKSPACE_SCOPE` | `off` | `off`, `claims` or `strict`: confine signed tokens to the workspace ids in their `workspaces` claim. See [Optional access gating](#optional-access-gating) |
| `LANGSTROTH_RELAY_TOKEN_PUBKEY_NEXT` | empty | A second issuer public key accepted next to `LANGSTROTH_RELAY_TOKEN_PUBKEY` while the issuer rotates its key. Needs `LANGSTROTH_RELAY_TOKEN_PUBKEY`; a key that doesn't parse denies every token |
| `LANGSTROTH_RELAY_TENANTS` | unset | Comma-separated tenant ids. When set, a signed token must carry a `tid` claim in this list (tokens without one get `401`). Needs `LANGSTROTH_RELAY_TOKEN_PUBKEY` and `LANGSTROTH_RELAY_WORKSPACE_SCOPE=strict` (the relay refuses to start otherwise, because `tid` alone does not keep one tenant out of another's workspaces). See [Sign-in with your identity provider](#sign-in-with-your-identity-provider-langstroth-auth) |
| `LANGSTROTH_RELAY_MEMBERSHIP` | off | `1`: relay-managed team membership (roster, claim, invites, join). Deprecated for Ligus workspaces (below); still supported for other clients |
| `LANGSTROTH_RELAY_MEMBERSHIP_PUBKEY` | empty | Ed25519 key whose signed tokens identify callers for membership on an otherwise open relay |
| `LANGSTROTH_RELAY_METRICS_TOKEN` | empty | bearer required on `/metrics` (empty = open) |
| `LANGSTROTH_RELAY_CONTACTS` | on | `off`: unregister `/v1/contacts/*` (404, as on a v0.2 relay). See [Contacts](#contacts-v1contacts) |
| `LANGSTROTH_RELAY_MAILBOXES` | on | `on`, `off` (every `/v1/mailboxes/*` route answers `404`) or `token` (a put also needs a valid access token; needs an access gate). Any other value, or `token` on a relay with no access gate, stops the relay. See [Approval mailboxes](#approval-mailboxes-v1mailboxes) |
| `LANGSTROTH_RELAY_GITHUB_ROUTES` | off | **Deprecated, removed in v0.4.** `on`: register the GitHub social routes (directory, account, friends) for older clients; every response then carries a `Deprecation` header. `LANGSTROTH_RELAY_GITHUB_SOCIAL=1` is accepted too. See [GitHub social routes](#github-social-routes-deprecated-off-by-default) |
| `LANGSTROTH_RELAY_FRIEND_CAP` | none | max accepted friends per account (GitHub routes only) |
| `LANGSTROTH_RELAY_INVITE_REQUIRE_FRIEND` | off | `1`: `POST /v1/account/invites` only reaches existing friends (GitHub routes only) |
| `LANGSTROTH_RELAY_TRUSTED_PROXIES` | empty | comma-separated CIDRs/IPs of reverse proxies whose forwarding header names the client (empty = use the TCP peer, ignore every forwarding header). Set it behind an ingress or load balancer, or every client shares one rate-limit bucket. Some platforms' edges are recognized when it is unset; see [Running on a PaaS](deploy.md#running-on-a-paas) |
| `LANGSTROTH_RELAY_CLIENT_IP_HEADER` | `X-Forwarded-For` | header read from a trusted proxy (walked right to left past trusted hops), or a single-address header such as `X-Real-IP` |

**Storage, retention and size bounds**

| Var | Default | Meaning |
|---|---|---|
| `LANGSTROTH_RELAY_MAX_ENVELOPES` | removed | **Removed.** Evicting a room's oldest envelopes dropped its seed and broke every device that joined later. The relay refuses to start while it is set to anything but `0`; use `LANGSTROTH_RELAY_ROOM_MAX_ENVELOPES` (refuses with `507`) |
| `LANGSTROTH_RELAY_RETENTION_DAYS` | removed | **Removed**, for the same reason; refused unless `0`. Use `LANGSTROTH_RELAY_ROOM_RETENTION_DAYS` (whole idle rooms) |
| `LANGSTROTH_RELAY_MAX_STORE_BYTES` | `0` (unbounded) | memory store: cap on workspace bytes held across all workspaces (envelope bodies, keyring rows, candidate and presence blobs, per-workspace overhead). SQLite store: cap on room bytes plus attachment bytes on disk. Writes past it answer `507`. Set it below your memory limit (or disk) on any relay reachable by untrusted clients |
| `LANGSTROTH_RELAY_MAX_BODY_BYTES` | `4194304` (4 MiB) | max JSON request-body size |
| `LANGSTROTH_RELAY_MAX_LIST_BYTES` | `16777216` (16 MiB) | bound on one `GET …/keyring`, `…/candidates` or `…/presence` response, by stored blob bytes (`0` = unbounded). At least one row is always returned |
| `LANGSTROTH_RELAY_MAX_KEYRING_PER_WS` | `2000` | key rotations stored per workspace. Past it a new rotation gets `507`; stored rotations are never evicted |
| `LANGSTROTH_RELAY_MAX_KEYRING_BYTES_PER_WS` | `16777216` (16 MiB) | stored keyring bytes per workspace; `507` past it. Keep it at or below `LANGSTROTH_RELAY_MAX_LIST_BYTES` so `GET …/keyring` always returns the whole keyring |
| `LANGSTROTH_RELAY_MAX_ROTATION_BYTES` | `262144` (256 KiB) | one key rotation's size; `413` past it (`0` = only the body cap) |
| `LANGSTROTH_RELAY_MAX_DEVICE_BLOBS_PER_WS` | `1000` | candidate and presence device entries per workspace |
| `LANGSTROTH_RELAY_MAX_PAIRINGS` | `50000` | live pairing codes per instance (`503` past it) |
| `LANGSTROTH_RELAY_MAX_PAIRINGS_PER_CLIENT` | `20` | live pairing codes one client may hold (address; IPv6 by /64, and each IPv6 /48 gets 16x in total); `429` `pair_codes` past it (`0` = off) |
| `LANGSTROTH_RELAY_MAX_PAIRING_BYTES` | `33554432` (32 MiB) | payload bytes all live pairing codes hold in memory (`503` past it; `0` = off) |
| `LANGSTROTH_RELAY_INBOX_MAX_ROWS` | `5000` | account-inbox rows per recipient (oldest evicted) |
| `LANGSTROTH_RELAY_INBOX_RETENTION_DAYS` | `30` | Postgres: prune inbox rows older than N days (`0` = off) |
| `LANGSTROTH_RELAY_FRIEND_REQ_RETENTION_DAYS` | `30` | Postgres: prune answered friend requests older than N days (`0` = off) |
| `LANGSTROTH_RELAY_CONTACT_MAX_RECORD_BYTES` | `65536` (64 KiB) | one contact record's size; `413` past it |
| `LANGSTROTH_RELAY_CONTACT_MAX_DROP_BYTES` | `65536` (64 KiB) | one sealed drop's size; `413` past it |
| `LANGSTROTH_RELAY_CONTACT_TTL_DAYS` | `30` | a record expires N days after its last write (clients re-publish on heartbeat); an expired record and its drop box are deleted |
| `LANGSTROTH_RELAY_CONTACT_RECLAIM_HOLD_DAYS` | `180` | after a record expires, only its old write key may create the cid again for N days (`403` for any other key); then the cid is free. `0` = free at once |
| `LANGSTROTH_RELAY_CONTACT_DROP_MAX_ROWS` | `5000` | drops per box (same as the inbox cap); see eviction under Contacts |
| `LANGSTROTH_RELAY_CONTACT_DROP_MAX_BOX_BYTES` | `4194304` (4 MiB) | drop bytes per box; see eviction under Contacts |
| `LANGSTROTH_RELAY_CONTACT_DROP_RETENTION_DAYS` | `30` | delete drops older than N days, hourly (`0` = off) |
| `LANGSTROTH_RELAY_MAX_CONTACTS` | `100000` | memory store: live contact records (`507` past it; `0` = unbounded). Records and drops also count toward `LANGSTROTH_RELAY_MAX_STORE_BYTES` |
| `LANGSTROTH_RELAY_MAX_MAILBOXES` | `10000` | approval mailboxes registered per process (`507` `mailboxes_full` past it; `0` = unbounded) |
| `LANGSTROTH_RELAY_MAX_MAILBOXES_PER_CLIENT` | `20` | approval mailboxes one client address may register (`429` `mailbox_register`; an IPv6 /48 gets 16 times as many; `0` = off) |
| `LANGSTROTH_RELAY_MAX_MAILBOXES_PER_TENANT` | `1000` | tenancy: approval mailboxes one tenant may register (`429` `mailbox_register`; `0` = off) |
| `LANGSTROTH_RELAY_MAILBOX_MAX_BYTES_PER_CLIENT` | `8388608` (8 MiB) | blob bytes all the mailboxes registered from one client address (IPv4 address or IPv6 /48) may hold (`507` `mailbox_storage`; `0` = off); one mailbox holds at most 4 MiB |
| `LANGSTROTH_RELAY_MAILBOX_MAX_BYTES` | `67108864` (64 MiB) | request and message blob bytes all live approval requests hold (`507` `mailbox_storage`; `0` = off) |
| `LANGSTROTH_RELAY_MAX_CONTACT_BYTES` | `0` (off) | Postgres: record plus drop bytes across the relay (re-read every 10 s). New records and drops past it get `507` `contacts_full`; an existing record can still be refreshed. Without it, Postgres is bounded only by its disk and the rate limits |

**Blobs** (encrypted attachments; see [blobs.md](blobs.md))

| Var | Default | Meaning |
|---|---|---|
| `LANGSTROTH_RELAY_BLOBS` | `on` | `off` → the blob routes answer `404` |
| `LANGSTROTH_RELAY_BLOB_MAX_BYTES` | `26214400` (25 MiB) | one blob; `413 blob_too_large` past it (`0` keeps the default) |
| `LANGSTROTH_RELAY_BLOB_ROOM_MAX_BYTES` / `_ROOM_MAX_COUNT` | `536870912` / `2000` | blob bytes and blobs per workspace (`0` = off); `507 blob_room_bytes` / `blob_room_count` |
| `LANGSTROTH_RELAY_BLOB_WRITER_MAX_BYTES` / `_WRITER_MAX_COUNT` | 128 MiB / `500` (`0` = off) | per uploader (token subject, else address) per workspace; `507 blob_writer_*` |
| `LANGSTROTH_RELAY_BLOB_TOTAL_MAX_BYTES` | `0` (off) | blob bytes across the relay; `507 blob_total_bytes` |
| `LANGSTROTH_RELAY_BLOB_RETENTION_DAYS` | `30` | a blob expires N days after upload or its last renewal (`0` = keep until deleted) |
| `LANGSTROTH_RELAY_BLOB_MAX_AGE_DAYS` | `365` | a renewal (`POST …/blobs/{blob}/retain`) never keeps a blob past N days after its upload (`0` = no cap). Below the retention it only stops renewals |
| `LANGSTROTH_RELAY_BLOB_RATE` / `_BURST` | `1` / `20` | uploads per second per uploader per workspace; `429 blob_rate` |
| `LANGSTROTH_RELAY_BLOB_MAX_INFLIGHT` / `_WRITER_INFLIGHT` | `16` / `4` | uploads being received at once, relay-wide and per uploader (`0` = off); `429 blob_inflight` |
| `LANGSTROTH_RELAY_BLOB_DOWNLOAD_RATE` / `_BURST` | `0.5` / `100` | downloads per second of one blob (`0` = off); `429 blob_download_rate` |
| `LANGSTROTH_RELAY_BLOB_CLIENT_DOWNLOAD_RATE` / `_BURST` | `2` / `60` | blob downloads per second per downloader (token subject, else address; `0` = off); `429 blob_download_rate` |
| `LANGSTROTH_RELAY_BLOB_DOWNLOAD_INFLIGHT` / `_CLIENT_DOWNLOAD_INFLIGHT` | `8` / `2` | downloads being written at once, relay-wide and per downloader (`0` = off); `429 blob_inflight`. A download holds its whole blob in memory, and one that stalls is cut off |

**Community limits** (all off by default; see [Community limits](#community-limits))

| Var | Default | Meaning |
|---|---|---|
| `LANGSTROTH_RELAY_ROOM_MAX_BYTES` | `0` (off) | stored bytes per room (envelope bodies + key rotations); `507` past it |
| `LANGSTROTH_RELAY_ROOM_MAX_ENVELOPES` | `0` (off) | stored envelopes per room; `507` past it |
| `LANGSTROTH_RELAY_MAX_TOTAL_ROOM_BYTES` | `0` (off) | room bytes across the relay, both stores (Postgres re-reads the sum every 10 s); `507` |
| `LANGSTROTH_RELAY_MAX_ROOMS_PER_CLIENT` | `0` (off) | rooms a client may create (token subject, else address; IPv6 /64); `429` past it. A room is created by its first write of any kind. A client that rotates addresses gets a fresh count per address, so pair it with `LANGSTROTH_RELAY_MAX_ROOMS` |
| `LANGSTROTH_RELAY_MAX_ROOMS` | `0` (off) | rooms across the relay, both stores (Postgres re-reads the count every 10 s); `507` `total_rooms` past it. The bound that holds when clients rotate addresses, and the only one on rooms that hold no envelopes |
| `LANGSTROTH_RELAY_ROOM_RETENTION_DAYS` | `0` (off) | delete a room's envelopes, key rotations and device blobs once nothing has been appended to it for N days; its sequence and roster stay |
| `LANGSTROTH_RELAY_IP_RATE` / `_BURST` | off / 2x rate | every request per client (except `/`, `/v1/health`, `/metrics`); `429` with `Retry-After`. A batch push is one request, whatever its size |
| `LANGSTROTH_RELAY_ROOM_RATE` / `_BURST` | off / 2x rate | every request to one room, all clients together; `429` with `Retry-After`. A batch push is one request (up to 100 envelopes), so this bounds requests, not envelopes; `LANGSTROTH_RELAY_WS_WRITER_RATE` bounds envelopes per writer |
| `LANGSTROTH_RELAY_MAX_INFLIGHT_PER_CLIENT` | `0` (off) | ordinary requests one client (address; IPv6 by /64, and each /48 gets 16x in total) may hold open at once; `429` `client_inflight` past it. Event streams, tunnel WebSockets and blob transfers have their own caps and don't count. Each request in progress can hold a few MiB (a 4 MiB body, a page of envelopes), so this bounds what one address can pin in memory |
| `LANGSTROTH_RELAY_TUNNEL_PUSH_RATE` / `_BURST` / `_PER_DAY` | `1` / `5` / `2000` | pushes per tunnel host (`0` = no limit) |
| `LANGSTROTH_RELAY_TENANCY` | unset | tenancy config JSON, normally from `LANGSTROTH_RELAY_TENANCY_FILE`; see [Tenancy](#tenancy-several-organisations-on-one-relay) |
| `LANGSTROTH_RELAY_METRICS_MAX_TENANTS` | `50` | tenants reported under their own metrics label; the rest are `tenant="_other"` |

**Rate and concurrency limits** (a rate of `0` disables that limit)

| Var | Default | Meaning |
|---|---|---|
| `LANGSTROTH_RELAY_PUSH_RATE` / `_BURST` | `100` / `300` | every unauthenticated write (envelopes, keyring, presence, candidates, pairing) per client; a batch push costs one per envelope. A burst below 100 lowers `batchMaxEnvelopes` to it |
| `LANGSTROTH_RELAY_WS_WRITER_RATE` / `_BURST` | `20` / `200` | envelope appends per (workspace, writer); a batch push costs one per envelope. A burst below 100 lowers `batchMaxEnvelopes` to it |
| `LANGSTROTH_RELAY_READ_RATE` / `_BURST` | `100` / `400` | workspace reads (envelopes, keyring, presence, candidates, members, SSE connects) per client; `429` past it |
| `LANGSTROTH_RELAY_MAX_SSE` | `2000` | concurrent SSE streams per instance (`503` past it; `0` = unlimited) |
| `LANGSTROTH_RELAY_MAX_SSE_PER_CLIENT` | `100` | concurrent SSE streams per client (token subject, else address; `429` past it; `0` = unlimited) |
| `LANGSTROTH_RELAY_GITHUB_RATE` / `_BURST` | `30` / `120` | GitHub-backed routes (directory, account, friends) per client |
| `LANGSTROTH_RELAY_INVITE_RATE` / `_BURST` | `0.05` / `10` | account invites per (sender, recipient) |
| `LANGSTROTH_RELAY_CONTACT_DROP_RATE` / `_BURST` | `0.05` / `10` | contact drops per (sender, cid); the account-invite defaults |
| `LANGSTROTH_RELAY_CONTACT_DROP_CID_RATE` / `_BURST` | `1` / `60` | contact drops per cid, all senders together |
| `LANGSTROTH_RELAY_CONTACT_WRITE_RATE` / `_BURST` | `0.2` / `10` | contact record updates per cid (counted only after the key matches) |
| `LANGSTROTH_RELAY_CONTACT_CREATE_RATE` / `_BURST` | `0.01` / `20` | new contact records per client (token subject, else address; IPv6 by /64, and each IPv6 /48 also gets 16x this rate and burst in total) |

**Relay tunnel and push**

| Var | Default | Meaning |
|---|---|---|
| `LANGSTROTH_RELAY_TUNNEL` | `off` | relay tunnel (phone ↔ home host): `off` (`/v1/tunnel/*` → 404), `open` (any host may register), `allowlist` (only `LANGSTROTH_RELAY_TUNNEL_HOSTS`). See [Relay tunnel](#relay-tunnel-hive-tunnel1) |
| `LANGSTROTH_RELAY_TUNNEL_HOSTS` | empty | comma-separated `host_id`s admitted when `LANGSTROTH_RELAY_TUNNEL=allowlist` |
| `LANGSTROTH_RELAY_APNS_KEY_FILE` | empty | APNs auth key (`AuthKey_<KEYID>.p8`) for the built-in push sender; or `LANGSTROTH_RELAY_APNS_KEY` with the PEM inline (`\n` escapes allowed). Push is **off** unless the key and the three vars below are all set. See [Push from your own relay](#push-from-your-own-relay) |
| `LANGSTROTH_RELAY_APNS_KEY_ID` / `LANGSTROTH_RELAY_APNS_TEAM_ID` | empty | the key's Key ID and your Apple developer Team ID |
| `LANGSTROTH_RELAY_APNS_TOPIC` | empty | bundle id of the iPhone app build you publish (the default APNs topic) |
| `LANGSTROTH_RELAY_APNS_TOPICS` | empty | more bundle ids this relay may push to, comma-separated (for example the App Store build and a dev build). Either this or `LANGSTROTH_RELAY_APNS_TOPIC` is enough; without `LANGSTROTH_RELAY_APNS_TOPIC` the first one is the default |
| `LANGSTROTH_RELAY_APNS_ENV` | `auto` | `auto` (the environment each phone reports with its token: `development` → sandbox, `production` → production), `sandbox` or `production` |
| `LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE` | empty | path of the Firebase service-account JSON key for Android push (FCM). Owner-only (`chmod 600`; a file others can read, or group can write, is refused); there is no inline form. FCM push is **off** unless this and `LANGSTROTH_RELAY_FCM_APPS` are set. See [Push from your own relay](#push-from-your-own-relay) |
| `LANGSTROTH_RELAY_FCM_PROJECT_ID` | the key's `project_id` | the Firebase project the Android app build is registered in |
| `LANGSTROTH_RELAY_FCM_APPS` | empty | Android package names this relay may push to, comma-separated (for example the release and a debug build) |

Storage selection: `DATABASE_URL` → Postgres; else `LANGSTROTH_RELAY_DATA_DIR` →
SQLite (`relay.db`); else `LANGSTROTH_RELAY_STORE=memory` → in memory only;
else the relay refuses to start.

**Pod roles.** `LANGSTROTH_RELAY_ROUTES=tunnel` serves only `/v1/tunnel/*`,
`/v1/health` and `/metrics` (the Helm chart sets it on the tunnel pod, so
pairing has one store, on relay-sync). With several relay-sync replicas the
chart splits the rest: `LANGSTROTH_RELAY_ROUTES=pairing` serves only the
routes whose state lives in the process (`/v1/pair`, `/v1/pair/*`,
`/v1/mailboxes/*`, `/v1/link-codes/*`) plus `/v1/health` and `/metrics`, on
one pod; `LANGSTROTH_RELAY_ROUTES=sync` serves everything else and answers
those with `404`. Push keys (APNs settings,
`LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE`) on a process whose tunnel is off are
refused at startup: push only goes out through the tunnel, so keep the keys on
the tunnel pod alone.

**Settings from files.** Any setting `X` above (and `DATABASE_URL`) that is
unset in the environment is read from the file named by `X_FILE` (for example
`DATABASE_URL_FILE`, `LANGSTROTH_RELAY_ACCESS_TOKENS_FILE`), else from the file
`$LANGSTROTH_RELAY_SECRETS_DIR/X` (a file under a `HIVE_RELAY_*` or
`LIGUS_RELAY_*` name there stops the relay at startup), so secrets can be mounted
files instead of environment variables. The environment wins over
`X_FILE`, which wins over the directory; one trailing newline is trimmed.
`LANGSTROTH_RELAY_APNS_KEY_FILE` and `LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE` keep
their own meaning (the path of the key). The
relay refuses to start when any `LANGSTROTH_RELAY_*_FILE` or `DATABASE_URL_FILE`
it is given, or any file in `LANGSTROTH_RELAY_SECRETS_DIR`, can't be read or is
empty: an unreadable file would otherwise read as unset, and an unset
`LANGSTROTH_RELAY_TOKEN_PUBKEY` means an open relay.

## Persistence & scaling

- **Single instance:** mount a volume at `/data` and set `LANGSTROTH_RELAY_DATA_DIR=/data`
  (embedded SQLite store; survives restarts, each write is on disk before it
  is acknowledged). The relay keeps rotated backups of the database on that
  volume ([Built-in backups](#built-in-backups-sqlite-store)). Use a local
  disk, not NFS.
- **Multiple instances:** set `DATABASE_URL` to a shared Postgres — it takes
  precedence over `LANGSTROTH_RELAY_DATA_DIR`, so every instance shares stored state (no
  migration), and event streams wake across instances over `LISTEN/NOTIFY`
  ([Live push](#live-push-server-sent-events)). Short pairing codes,
  approval mailboxes and link codes stay in one process, so send
  `/v1/pair`, `/v1/mailboxes` and `/v1/link-codes` to a single instance
  (`LANGSTROTH_RELAY_ROUTES=pairing`; the others run
  `LANGSTROTH_RELAY_ROUTES=sync`), as the Helm chart does with
  `sync.replicas` above 1. Rate limits, stream caps and the cached room and
  contact totals (re-read every 10 s) are per instance, so N instances
  admit up to N times the configured rates. SQLite and memory relays are
  one instance each: the Helm chart refuses `sync.replicas` above 1 unless
  `database.mode` is a Postgres one.
- **On Kubernetes** the chart's `database.mode` picks the Postgres: `external`
  (managed), `cnpg` (a CloudNativePG cluster in the release namespace, HA and
  PITR) or `bundled` (one hardened pod with TLS and nightly dumps, no HA).
  See `deploy/helm/langstroth-relay/README.md`, "Database".

### Built-in backups (SQLite store)

With `LANGSTROTH_RELAY_DATA_DIR` set (and no `DATABASE_URL`), the relay copies
its database (`VACUUM INTO`, consistent while it serves) every hour and on
shutdown to `<data dir>/backups/relay-backup-<UTC time>.db.gz` (gzipped,
mode `0600`, directory `0700`, attachments included) and keeps the newest
24. A database that is empty, or unchanged since the newest backup, is
skipped, so a wiped or idle relay never rotates good backups away. Backups
taken by older relays (`.json.gz`, the memory store's snapshot) are kept,
rotated with the rest and can still be restored.

At startup, when `relay.db` is missing, the newest backup that passes its
checks becomes `relay.db` (a `.json.gz` becomes `relay-state.json` and is
imported) and the log says `restored state from backup`. A database that
exists is never replaced.
When there are backups but none passes its checks, the relay refuses to
start rather than serve an empty store (every roster unclaimed); with no
backups at all it starts empty. A restore undoes everything since that
backup, including removed members, revoked tunnel hosts and deleted tokens:
repeat those after a restore. A backup named more than 10 minutes in the
future (a wrong clock) is never restored or rotated away.
To restore an older backup, stop the relay and run
`langstroth-relay restore --from relay-backup-<time>.db.gz` (no `--from`:
the newest; it refuses while a relay holds the data directory); the current
database moves to `relay.db.before-restore-<time>`. `langstroth-relay check`
reports the backups on its `backup` line.

A restore reads only a regular file (not a symlink) with an exact backup
name, owned by the relay's user and not writable by group or others, from a
directory others can't write; it bounds the decompressed size (4 GiB, or
4 x `LANGSTROTH_RELAY_MAX_STORE_BYTES` + 256 MiB) and checks the result (SQLite's
`quick_check` and the schema version for a `.db.gz`, a snapshot parse for a
`.json.gz`) before changing anything.

Limits: backups share the data volume unless `LANGSTROTH_RELAY_BACKUP_DIR`
points elsewhere, so copy that directory off the host to survive losing the
volume. Postgres relays
use the database's own backups. `langstroth-relay help backup` has the
details.

### Envelope retention

The relay never removes envelopes from a room it still holds. A Ligus client
rebuilds a workspace by folding its whole envelope log from the founder's
signed seed (seq 1) and does not backfill from peers, so trimming the front of
a room's log permanently breaks every device that joins afterwards. The
per-envelope bounds `LANGSTROTH_RELAY_MAX_ENVELOPES` (once on by default at
50 000) and `LANGSTROTH_RELAY_RETENTION_DAYS` are removed; the relay refuses to
start while either is set to anything but `0`.

Bound storage instead with the room quotas (`507` refusals, never eviction),
`LANGSTROTH_RELAY_MAX_STORE_BYTES` on the memory store, and whole-room expiry
(`LANGSTROTH_RELAY_ROOM_RETENTION_DAYS`); see [Community limits](#community-limits).

## Community limits

For a relay anyone may use (a public relay on one machine). Every limit is
off by default; `deploy/compose/langstroth-relay/.env.example` has a
commented community profile with values for one small machine (see
[deploy.md](deploy.md#a-relay-for-the-public)), and the Helm chart sets them
under `limits.*`. The project's community relay runs that profile on
Postgres.

- **Quotas refuse, they don't evict.** A Ligus client rebuilds a workspace by
  folding its whole envelope log from the founder's seed, and the relay
  can't tell a seed or a roster change from a chat message (all are
  ciphertext). So a full room answers `507` to new writes and stays
  readable; nothing is pushed out. A re-push of an envelope already stored
  still gets its seq.
- **Retention is per room.** `LANGSTROTH_RELAY_ROOM_RETENTION_DAYS` expires a
  whole room that nobody has appended to for N days. A room in use keeps
  every envelope however old. An expired room keeps its sequence counter
  (returning devices' cursors stay valid) and, with membership, its roster.
- Quotas are checked atomically with the write (the memory store's lock;
  the SQLite or Postgres append transaction, with per-room usage in
  `relay_rooms`).
- Every refusal is counted in `hive_relay_limit_rejections_total{limit}`;
  `hive_relay_rooms` and `hive_relay_room_bytes` report usage.

### Refusals: 429 and 507

Every `429` and `507` the relay sends (any route, any limit) carries a
`Retry-After` header in whole seconds (at least 1) and a JSON body with a
stable code:

```json
{"error": "room_bytes", "message": "room storage quota reached", "retryAfter": 3600}
```

`error` is the contract; `message` is for people and may change. Clients
should switch on `error`, and treat an unknown code by its status.

| Status | `error` | Meaning | What a client should do |
|---|---|---|---|
| 429 | `ip_rate`, `room_rate`, `tenant_rate`, `write_rate`, `read_rate`, `room_writer_rate`, `contact_create_rate`, `contact_write_rate`, `contact_drop_rate`, `rate_limited` | a request rate | wait `Retry-After` (the time until a token is free), then retry the same request; keep the outbox |
| 429 | `client_inflight` | too many requests in progress from this client | wait `Retry-After` (a second), then retry |
| 429 | `sse_streams` | too many open event streams from this client | close a stream; retry after `Retry-After` |
| 429 | `pair_lockout` | too many failed pairing-code guesses | stop guessing until `Retry-After` |
| 429 | `pair_codes` | this client holds its quota of live pairing codes | wait `Retry-After` (a minute) or until one of its codes is used or expires |
| 429 | `client_rooms` | this client created its quota of rooms | don't retry automatically: tell the user; it clears when one of its rooms expires or is deleted |
| 429 | `too_many_pending` | GitHub routes: too many pending friend requests | as `client_rooms` |
| 507 | `room_bytes`, `room_envelopes` | this room is full | stop writing to this room and tell the user; the room stays readable; `Retry-After` is an hour |
| 507 | `keyring` | the room's key-rotation log is full | as `room_bytes` |
| 507 | `tenant_bytes`, `tenant_rooms` | the tenant's quota (tenancy) | tell the user to contact their admin; `Retry-After` is an hour |
| 507 | `store_bytes`, `total_bytes`, `contacts_full` | the relay itself is full | back off and retry after `Retry-After` (ten minutes) |
| 429 | `blob_rate` | attachment uploads per uploader per workspace | wait `Retry-After`, then retry the upload |
| 429 | `blob_inflight` | too many attachment uploads or downloads in progress (relay-wide or this client's) | as `blob_rate` |
| 429 | `blob_download_rate` | this attachment, or this client, is downloading too often | wait `Retry-After`, then retry the download |
| 507 | `blob_room_bytes`, `blob_room_count`, `blob_writer_bytes`, `blob_writer_count` | the workspace's (or this uploader's) attachment quota | don't retry automatically: tell the user; it clears as attachments expire or are deleted. Messages are unaffected |
| 507 | `blob_tenant_bytes`, `blob_tenant_count` | the tenant's attachment quota | as `tenant_bytes` |
| 507 | `blob_total_bytes` | the relay's attachment storage is full | as `total_bytes` |
| 429 | `mailbox_put_rate` | too many approval-mailbox puts from this client, its network or into this mailbox | wait `Retry-After`, then put again |
| 429 | `mailbox_full` | the approval mailbox holds 64 live requests | wait `Retry-After` (until the oldest expires); meanwhile paste still works |
| 429 | `too_many_messages` | the approval request holds 10 messages | the exchange is over; start a new request |
| 429 | `mailbox_register` | this client registered its quota of approval mailboxes | don't retry automatically; it clears when one is forgotten |
| 429 | `mailbox_polls` | too many mailbox long polls in progress (relay-wide or this client's) | wait `Retry-After`, then poll again |
| 507 | `mailboxes_full`, `mailbox_storage` | the relay's approval-mailbox capacity is full | as `total_bytes` |

A refused write stored nothing, so retrying it later is always safe; an
envelope re-push keeps its idempotency key and gets its original seq.

## Tenancy: several organisations on one relay

Off by default. With `LANGSTROTH_RELAY_TENANCY` (JSON, normally read from a
file through `LANGSTROTH_RELAY_TENANCY_FILE`) one process serves several
tenants that don't trust each other. Design and rules: [tenancy.md](tenancy.md).

```json
{"defaults": {"max_bytes": 10737418240, "rate": 200, "burst": 400},
 "tenants": [
   {"id": "acme", "issuer_pubkeys": ["<acme's langstroth-auth public key>"], "shared_issuer": false,
    "admin_token_sha256": "<sha256 hex of acme's admin token>", "limits": {"max_rooms": 500}},
   {"id": "home"}]}
```

- **The tenant comes only from a verified token**: a signed `hrt1` token
  whose `tid` names a configured tenant, signed by that tenant's
  `issuer_pubkeys` or (when `shared_issuer` is on, the default) by
  `LANGSTROTH_RELAY_TOKEN_PUBKEY`. A token from tenant A's issuer that names
  tenant B gets `401`; headers and query parameters never name a tenant.
  The open policy and `LANGSTROTH_RELAY_ACCESS_TOKENS` can't be used.
- **Isolation:** rooms and contacts are stored under `<tenant>/<id>`, so two
  tenants using the same workspace id get unrelated rooms; pairing codes are
  drawn and resolved per tenant; a tunnel host is bound to the tenant of its
  registration token, for good.
- **Per-tenant limits:** `max_bytes` and `max_rooms` (`507`),
  `room_max_bytes`, `room_max_envelopes`, `rate`/`burst` (`429`),
  `max_pairings`, `max_hosts`, `push_per_day`, and for attachments
  `blob_max_bytes`, `blob_max_count`, `blob_room_max_bytes`,
  `blob_room_max_count` ([blobs.md](blobs.md)).
- **Tenant admin** (only with tenancy): `GET /v1/tenant` (usage and limits),
  `GET /v1/tenant/rooms?after=&limit=` (the tenant's rooms), `DELETE
  /v1/tenant/rooms/{id}` (purge one), admitted by a tenant token with the
  `tenant_admin` cap or the tenant's static admin token.
- **Metrics** per tenant (`hive_relay_tenant_requests_total`,
  `hive_relay_tenant_limit_rejections_total`, `hive_relay_tenant_bytes`,
  `hive_relay_tenant_rooms`), labelled by configured tenant id only and
  capped by `LANGSTROTH_RELAY_METRICS_MAX_TENANTS`.
- Still one process (single replica): this is logical isolation, not HA.
  The operator still sees every tenant's metadata. Turning tenancy on for a
  relay that already holds rooms hides them (they aren't under a tenant).

## Envelope paging

`GET /v1/workspaces/{id}/envelopes?after=<seq>[&limit=<n>]` returns one bounded
page, oldest first: at most `limit` envelopes (default and maximum 1000) and, past
the first envelope, at most 4 MiB of stored body bytes. The body is the same bare
JSON array as always; two response headers describe the page:

- `X-Hive-Next-After: <seq>` — the cursor for the next request (the last seq in
  the page, or `after` when the page is empty);
- `X-Hive-More: true` — present only when envelopes past this page exist.

A client loops `after = X-Hive-Next-After` until `X-Hive-More` is absent. A client
that ignores the headers still converges: it sets its cursor to the highest seq it
received and its next poll continues from there.

## Capabilities

`GET /v1/capabilities` tells a client which optional features this relay
serves, so it doesn't have to probe routes for a `404`. Like `/v1/health` it
needs no token and says nothing about any workspace or caller:

```json
{"apiVersion":"v1","sseTypes":["env","presence"],"batchPush":true,"notify":"postgres",
 "limits":{"maxBodyBytes":4194304,"envelopePageMaxCount":1000,
           "envelopePageMaxBytes":4194304,"batchMaxEnvelopes":100}}
```

`sseTypes` lists the event types `GET /events?types=` delivers (`env`: the
`data: {"seq":N}` nudge; `presence`: `event: presence` frames; see
[Live push](#live-push-server-sent-events)); `batchPush` says
`POST /envelopes:batch` is served; `notify` says which writes wake a stream:
`postgres` (writes through any relay sharing this database; reported only
while this relay's `LISTEN` link is up and has proven itself), `inprocess`
(writes through this relay process only) or `none` (streams carry only
keep-alives; poll). `limits` are the request body cap and the
paging and batch bounds; `batchMaxEnvelopes` is 100, or the push or
per-writer burst when an operator sets one lower (a bigger batch could never
pass those rates). Fields may be added; ignore unknown ones. A relay
older than this route answers `404`: treat that as no optional features.

## Batch push

`POST /v1/workspaces/{id}/envelopes:batch` appends up to `batchMaxEnvelopes`
(from `GET /v1/capabilities`; 100 by default) envelopes in one request, and in
one store transaction. A bigger batch gets `400`: split it.

```json
{"envelopes":[{"body":{...},"idempotencyKey":"evt-1"},{"body":{...}}]}
→ {"results":[{"seq":7,"duplicate":false},{"seq":3,"duplicate":true}]}
```

Each item is one `POST /envelopes`: `body` is that request's body and
`idempotencyKey` its `Idempotency-Key` header (absent: the body's SHA-256),
scoped to the writer the same way, so a batch and single pushes dedup
against each other. The request is checked as that many single pushes would
be: the same token and write guard, the request body cap for the whole
batch, and the client write rate and per-(room, writer) quota charged one
token per item (duplicates included). Either every new item is stored, with
consecutive seqs in item order, or none is and the request fails as a single
push would (`429`/`507` with the same codes). Request-level limits (the
per-client and per-room request rates, tenant request rates and in-flight
caps) count a batch as one request. `duplicate: true` marks an item
already stored, or repeated earlier in the batch; its `seq` is the stored one.

## Idempotent push

`POST /v1/workspaces/{id}/envelopes` drops a re-push instead of appending it
twice and answers with the original `seq`. A re-push is recognized by the
client's `Idempotency-Key` (or `X-Hive-Event-Id`) header, scoped to the writer
(the token subject, else the client address), so one writer can't claim a key
another writer will use; without a header, by the SHA-256 of the sealed body.

## Live push (Server-Sent Events)

`GET /v1/workspaces/{id}/events` (`Content-Type: text/event-stream`) lets a
client wake instantly on new traffic instead of polling on a timer. It is a
content-blind **nudge** channel — never envelope bodies:

- on connect: `: connected` (a comment), then `data: {"seq":<head>}`;
- on every new envelope appended to the workspace: `data: {"seq":<newSeq>}` —
  the client pulls with its own `?after=` cursor over `GET /envelopes`
  (nudges coalesce: a slow reader gets the newest seq once);
- every ~25s idle: a `: keep-alive` comment to survive proxy idle timeouts.

That is the whole stream without `?types=`, unchanged since it shipped:
older clients treat any `data:` line as "pull now", so nothing else is
sent to them.

**Typed events (opt-in).** `?types=` takes a comma-separated list of the
types `GET /v1/capabilities` lists in `sseTypes`. Unknown types are ignored;
a list with none this relay serves gets `400`.

- `env`: the envelope nudge above, unchanged (no `event:` line). Leave it
  out and the stream carries no envelope nudges and no head seq.
- `presence`: frames `event: presence` with one JSON object in `data:`:

  ```
  event: presence
  data: {"deviceId":"phone-1","state":"updated","data":{...}}
  ```

  `state` is `updated` (the device published a presence slot that differs
  from the one stored; `data` is the slot as published, compacted, when it
  is at most 4096 bytes, else absent and `GET /presence` has it),
  `connected` (a stream naming the device opened and it had none open on
  that relay process), `disconnected` (its last such stream closed), or
  `resync` (no `deviceId`: events may have been missed, because the client
  read too slowly or a relay lost its link to the others; re-read
  `GET /presence`). Re-publishing an unchanged slot sends nothing.
  Per device, a later event replaces an earlier one of the same kind that
  the client has not read yet.

`?device=<id>` (1 to 256 bytes) names the device holding the stream, so the
relay announces it `connected` and `disconnected`. That changes what other
members see, so it needs write access to the workspace (the write guard) on
top of read access (`403` otherwise). A relay that stops without closing
its streams announces nothing on its own: with Postgres fan-out the other
relays announce its devices `disconnected` once it has been silent for 60 s;
keep a timeout on presence as the backstop.

To start from a complete picture, open the stream, wait for `: connected`,
then `GET /presence` and `GET /envelopes?after=`: a change made after the
stream opened is in those answers or arrives as a frame, never neither.

Read-authorized exactly like the other workspace reads (`enforceRead`), and
counted against the read rate. Each client may hold at most
`LANGSTROTH_RELAY_MAX_SSE_PER_CLIENT` streams (`429` past it), and the instance at
most `LANGSTROTH_RELAY_MAX_SSE` (`503`).

**Across relay instances.** With `DATABASE_URL`, every relay sharing the
database wakes the others' streams over Postgres `LISTEN/NOTIFY` (channel
`langstroth_relay_events`), on by default (`LANGSTROTH_RELAY_NOTIFY`).
Notifications carry only what the frames carry (workspace id, seq, device
id, state and inline slot), are sent off the write path (coalesced, one
round trip per batch) and never delay or fail a write; a lost one costs a
wake-up, not data. The listener holds one connection of its own, outside
the pool, so count one more per relay against `max_connections`. Each
relay proves its listener with a probe before
`/v1/capabilities` says `postgres`. `LISTEN` needs a session connection:
behind a transaction-pooling PgBouncer it hears nothing, the probe fails
(logged, retried with backoff) and the relay reports `inprocess`; set
`LANGSTROTH_RELAY_NOTIFY_DATABASE_URL` to a direct connection for the
listener. After any gap in listening, every local stream gets its head seq
and a presence `resync`. A token revocation through one relay's admin API
also drops the others' token caches over the same channel. `connected` and
`disconnected` follow the device across instances: each relay tracks which
instances hold a stream naming the device, so `connected` comes when the
first opens and `disconnected` only when none is left (a phone that
reconnects through another instance is not reported offline when the one it
left notices the dead socket later). Relays send a heartbeat every 20 s; an
instance silent for 60 s (it crashed) loses its streams, which are then
announced `disconnected`. A relay that (re)connects its listener asks the
others to re-announce theirs.

## Pairing codes

`POST /v1/pair` `{payload, ttl_secs?}` stores a payload behind a short code
(`ttl_secs` 30–3600, default 600) and `GET /v1/pair/{code}` returns it. The
broker keeps payloads in cleartext in the relay's memory, so it takes only
payloads that are safe for the relay operator to read:

- a public peer friend code: `hive_` + base64url of a 32-byte public key, or
  the legacy `hivepeer1:` + 64 hex characters;
- a sealed payload: `sealed1:` + base64url of at least 32 bytes of ciphertext.
  The relay can't check that it is really encrypted; the prefix is the
  client's statement that it is.

Anything else gets `422`, including `hivews1:` / `ligusws1:` workspace
invites, which carry the workspace's end-to-end key: share those over a
channel you trust. A code is **single-use**: the first successful resolve
consumes it, and a second resolve gets `404`. Unresolved codes still expire at
their TTL. Failed resolves are capped per client (10 per minute, then `429`),
so the code space can't be enumerated.

## Blobs (`/v1/workspaces/{id}/blobs`)

End-to-end encrypted file attachments: the relay stores and returns opaque
ciphertext and never sees a file's contents, name or type; clients check
each download against the signed event that refers to it. On by default
(`LANGSTROTH_RELAY_BLOBS=off` → `404`).

| Method | Path | Request | Response |
|---|---|---|---|
| `POST` | `/v1/workspaces/{id}/blobs` | raw ciphertext body (≤ `LANGSTROTH_RELAY_BLOB_MAX_BYTES`, 25 MiB) | `201 {"id":"<43 chars>","size":n,"sha256":"<hex>","expiresAt":<unix s, 0 = never>}` |
| `GET` | `/v1/workspaces/{id}/blobs/{blob}` | | `200 application/octet-stream` (`Content-Disposition: attachment`, `nosniff`, `no-store`) |
| `DELETE` | `/v1/workspaces/{id}/blobs/{blob}` | | `204` (also when absent); `403 blob_not_yours` when it was uploaded by another token subject and the caller isn't a workspace Admin on the relay roster |
| `POST` | `/v1/workspaces/{id}/blobs/{blob}/retain` | no body | `200 {"id":"<43 chars>","expiresAt":<unix s, 0 = never>}`: the blob now expires `LANGSTROTH_RELAY_BLOB_RETENTION_DAYS` from now, but never later than `LANGSTROTH_RELAY_BLOB_MAX_AGE_DAYS` after its upload, and never earlier than it already did. `404 blob_not_found` for an unknown or expired blob (and on relays older than this route) |

Ids are 32 random bytes minted by the relay (base64url, no padding); there
is no listing route. An unknown, expired or other workspace's blob is `404
blob_not_found`; an upload to a workspace that holds nothing is `404
no_workspace` (blobs never create rooms). Per-blob, per-workspace,
per-uploader, per-tenant and relay-wide quotas, an upload rate, 30-day
retention, renewal and deletion: [blobs.md](blobs.md).

The retain route takes the same access as a download (any member on a
roster-gated relay, any client on an open one) and counts toward the write
rate (`LANGSTROTH_RELAY_PUSH_RATE`) as well as the read rate. A renewed blob
still counts toward every blob quota. Repeating it is harmless: the expiry
only moves forward.

## Contacts (`/v1/contacts/*`)

A contact is an opaque, client-signed record stored under a random contact id
(`cid`), plus a sealed drop box for that `cid`, so people can reach each other
without a provider-keyed directory. The relay does **no cryptography** on
contacts: it can't verify a record and doesn't try. Clients verify the record's
signature chain against the account fingerprint they got out of band (invite
link or QR code), and seal drops to the recipient's key-agreement keys.

Ownership is a capability: on the first write the client sends a `writeKey`
(32 random bytes, base64url without padding); the relay stores only its
SHA-256 and compares hashes. Whoever holds the key may update or delete the
record and read or empty the drop box. Anyone who knows the `cid` may read the
record and drop into the box. Every route goes through the access gate.

| Method | Path | Auth | Request | Response |
|---|---|---|---|---|
| `PUT` | `/v1/contacts/{cid}` | first write: `writeKey` in the body (or the header); later: `X-Ligus-Contact-Key` (or the same `writeKey` in the body) | `{"record": <JSON ≤ 64 KiB>, "writeKey": "<b64url 32 bytes>"}` | `200 {"created":bool,"updatedAt":<unix s>,"expiresAt":<unix s>}` |
| `GET` | `/v1/contacts/{cid}` | gate only | | `200 {"record": <as published>, "updatedAt": <unix s>}` |
| `DELETE` | `/v1/contacts/{cid}` | `X-Ligus-Contact-Key` | | `200 {"ok":true}`; the drop box goes too |
| `POST` | `/v1/contacts/{cid}/drop` | gate only (rate-limited) | `{"blob": <JSON ≤ 64 KiB, sealed client-side>}` | `200 {"ok":true}` (no sequence, so senders can't measure the box) |
| `GET` | `/v1/contacts/{cid}/drop?after=<seq>&limit=<n>` | `X-Ligus-Contact-Key` | | `200 {"items":[{"seq":n,"blob":<as sent>,"createdAt":<unix s>}],"more":bool}` |
| `DELETE` | `/v1/contacts/{cid}/drop?through=<seq>` | `X-Ligus-Contact-Key` | | `200 {"ok":true,"deleted":n}` |

- `cid` must be base64url (no padding) of exactly 16 bytes, and a write key of
  exactly 32 bytes; anything else gets `400`.
- Errors: `400` malformed (or header and body keys differ), `401` key missing,
  `403` key doesn't match, `404` no live record (also for a drop to an unknown
  `cid`), `413` too large, `429` rate-limited, `507` capacity.
- Records and blobs are stored and returned byte for byte (any JSON value but
  `null`), on every store, across restarts of a durable one (SQLite, Postgres).
- Reading the drop box doesn't delete anything, so each device of an account
  can keep its own `after` cursor; the owner deletes what all its devices have
  processed with `DELETE …/drop?through=<seq>`. Past the row or byte cap the
  relay evicts drops it has already served to the owner first (oldest first),
  then the unread drops of the heaviest sender in the box (most bytes, then
  most rows; an unverified sender before one with a relay-token subject on a
  tie), oldest first. A sender is the relay-token subject, else the client
  address (IPv6 /64); it is stored only as a salted hash. So a flood from a few
  addresses that know the cid evicts its own drops, not an unread invite from
  someone else. `limit` defaults to 100 (max 1000) and a page is
  also bounded by `LANGSTROTH_RELAY_MAX_LIST_BYTES`.
- A request on these routes that carries a forge token (any
  `X-*-Github-Token`, `X-*-Gitlab-Token`, `X-*-Forge-Token`, ... header, or a
  `ghp_` / `github_pat_` / `glpat-` style bearer) is refused with `400`; the
  token is never verified, logged or forwarded.
- A relay without contacts (v0.2, or `LANGSTROTH_RELAY_CONTACTS=off`) answers
  `404`, and clients fall back to links and QR codes.

**What the relay still sees:** which `cid`s exist, when records change, drop
timing and sizes, and client addresses. It can withhold or replay an old
record; clients reject a record older than the newest they've seen for that
`cid`.

## Approval mailboxes (`/v1/mailboxes/*`)

The transport for Ligus code-match approval (Ligus 0.4): a new box, computer
or phone asks to join a workspace by putting a sealed request into the
workspace's approval mailbox; an Admin's device and the requester trade a
few sealed messages under that request and compare a short code on both
screens. The relay is content-blind here too: every blob is sealed
client-side (`b64u(ephemeralPublic ‖ ciphertext)`), and the relay checks
only signatures, hashes and limits. On by default
(`LANGSTROTH_RELAY_MAILBOXES=off` → every route answers `404`, and Ligus
falls back to pasting codes).

Mailbox ids and request ids (`rid`) are 32 lowercase hex characters (16
bytes); `b64u` is base64url without padding; times are Unix milliseconds.

| Method | Path | Auth | Request | Response |
|---|---|---|---|---|
| `GET` | `/v1/mailboxes/{mailbox}` | none | | `200 {"mailbox","counter"}`, `404 mailbox_unknown` |
| `PUT` | `/v1/mailboxes/{mailbox}` | self-certifying (below); on a gated relay also the access token | `{"authPub":"<b64u 32>","putCapHash":"<b64u 32>","counter":N,"sig":"<b64u 64>"}` | `201` new, `200` same registration or a reset to the next counter: `{"mailbox","counter"}`; `400 mailbox_mismatch`; `409 stale_counter` (with `counter`, the current one) |
| `PUT` | `/v1/mailboxes/{mailbox}/requests/{rid}` | `X-Ligus-Put-Cap` (and a token with `token` mode) | `{"blob":"<b64u ≤ 8 KiB>","readKeyHash":"<b64u 32>"}` | `201 {"rid","putAt","expiresAt"}`; `403 bad_put_cap`, `404 mailbox_unknown`, `409 rid_exists`, `429 mailbox_put_rate`, `429 mailbox_full` |
| `GET` | `/v1/mailboxes/{mailbox}/requests` | member | | `200 {"requests":[{"rid","blob","putAt","expiresAt","msgCount"}]}`, live ones only, oldest first |
| `POST` | `/v1/mailboxes/{mailbox}/requests/{rid}/msgs` | member or requester | `{"blob":"<b64u ≤ 32 KiB>","to":"members"\|"requester"\|"approver"}` | `201 {"seq":N}`; `404 request_unknown` (unknown, expired or deleted); `409 duplicate_message` (the same blob is already on this rid); `429 too_many_messages` |
| `GET` | `/v1/mailboxes/{mailbox}/requests/{rid}/msgs?after=N&wait=S` | member or requester | | `200 {"msgs":[{"seq","blob","to","from","at"}]}`, the messages after `N`; with `wait` the relay holds the request up to `min(S, 25)` s while there are none |
| `DELETE` | `/v1/mailboxes/{mailbox}/requests/{rid}` | requester | | `204`; the request and its messages are gone |

**Auth.**

- **Register and reset** are self-certifying: the relay checks
  `mailbox == hex(SHA256(authPub)[:16])` and an Ed25519 signature by
  `authPub` over `"ligus-mailbox-register-v1\0" ‖ mailbox(16) ‖ putCapHash(32) ‖ u32le(counter)`.
  Only a holder of the workspace key (from which members derive the mailbox
  key) can claim or reset a mailbox, on any relay. A body whose `authPub`
  doesn't hash to the mailbox id is `400 mailbox_mismatch`; a signature that
  doesn't verify is `403 bad_signature`. Counter rules: a new mailbox →
  `201`; the same counter and hash again → `200`; the next counter (the
  registered one plus 1) → `200` and the old put cap stops working at once
  (Reset address); anything else (lower, a jump past the next one, or the
  same counter with another hash) → `409 stale_counter`, which carries the
  current `counter` so a member can sign `counter + 1`. Only the next
  counter is accepted so that no key holder can pin the counter at
  2^32-1 and leave nothing for an honest reset.
- **A member** sends `X-Ligus-Mailbox-Auth: <ts ms>.<b64u signature>`, an
  Ed25519 signature by the registered `authPub` over
  `"ligus-mailbox-member-v1\0" ‖ method ‖ 0x00 ‖ path ‖ 0x00 ‖ i64le(ts) ‖ SHA256(body)`,
  where `path` has no query string and `body` is empty for `GET` and
  `DELETE`. A `ts` more than 300 s from the relay's clock is refused. On a
  token-gated relay a member also sends its usual `Authorization: Bearer`
  access token (any valid token: mailboxes aren't bound to rooms).
- **A requester** has no token. `X-Ligus-Read-Key: <b64u 16>`, whose SHA-256
  is the `readKeyHash` it put, opens its own `rid` only (messages, delete).
- **A put** sends `X-Ligus-Put-Cap: <b64u 16>`, whose SHA-256 is the
  mailbox's current `putCapHash`; with `LANGSTROTH_RELAY_MAILBOXES=token`
  it also needs a valid access token. The put cap is in the workspace's
  approval address, which is not a secret, so this is the one write the
  relay takes without a signature or a token, on an open relay and on a
  gated one (`token` mode closes it on a gated relay). Anyone with the
  address can put requests until an Admin resets it; the limits below bound
  what that costs.

None of these routes goes through the access gate: each checks the auth
above itself.

Every key holder can open a request (it is sealed to the members' shared
key) and so learns its read key: any member, including a device revoked
before the last key rotation that still derives an old epoch's mailbox,
can read that request's messages, post as its requester, or delete it. That
is a property of the design, not a gap in the relay: it gives a denial of
service on that request at most, since the code the two people compare and
the requester's checks on the grant stop anything more.

A captured member call stays valid for its 300 s window. The relay refuses
the same message blob twice on one `rid` (`409 duplicate_message`; an
honest message is sealed to a fresh key every time), so a replay can't
fill a request's 10 slots.

**Tenancy.** On a relay with `LANGSTROTH_RELAY_TENANCY`, a mailbox belongs
to the tenant of the token that registered it: a member call, register or
reset with another tenant's token answers `404 mailbox_unknown`. Each
tenant may register `LANGSTROTH_RELAY_MAX_MAILBOXES_PER_TENANT` (1000)
mailboxes, and a put into a tenant's mailbox spends that tenant's request
rate.

**Limits.** 64 live requests per mailbox (`429 mailbox_full`, `Retry-After`
until the oldest expires); 10 messages per request (`429
too_many_messages`); a request and its messages expire 15 minutes after the
put; 10 puts a minute per client address (an IPv6 /64), 160 per IPv6 /48
and 64 in a burst then one a second per mailbox, all counted before the cap
is checked (`429 mailbox_put_rate`); a request blob of at most 8 KiB and a
message blob of at most 32 KiB (`413 too_large`). A `rid` is never overwritten, and a
deleted or expired `rid` stays taken until 15 minutes after its expiry
(`409 rid_exists`). Registrations are bounded per client address
(`LANGSTROTH_RELAY_MAX_MAILBOXES_PER_CLIENT`, 20) and per process
(`LANGSTROTH_RELAY_MAX_MAILBOXES`, 10000). Blob bytes are capped three
ways (`507 mailbox_storage`): 4 MiB per mailbox, 8 MiB for all the
mailboxes registered from one client address, IPv4 address or IPv6 /48
(`LANGSTROTH_RELAY_MAILBOX_MAX_BYTES_PER_CLIENT`), and 64 MiB in all
(`LANGSTROTH_RELAY_MAILBOX_MAX_BYTES`), so mailboxes a stranger registers
on an open relay can't fill the relay for every workspace. A mailbox with
no live request and no member call for 24 hours is forgotten (members
register it again when they see `mailbox_unknown`). Long polls: 16 per
client and 64 per IPv6 /48 (past those, `429 mailbox_polls`); once one
mailbox holds 160 or the relay 900 of its 1000, a long poll answers at once
as if `wait=0`, so nobody can lock honest pollers out.

**Errors** are JSON problem documents:
`{"error":"<code>","code":"<code>","message":"..."}` (both fields carry the
code, so this is the relay's refusal shape too), plus `retryAfter` and
`Retry-After` on a `429` or `507`. Codes: `mailbox_unknown`,
`request_unknown`, `stale_counter`, `rid_exists`, `mailbox_full`,
`too_many_messages`, `duplicate_message`, `mailbox_put_rate`, `mailbox_register`,
`mailboxes_full`, `mailbox_storage`, `mailbox_polls`, `bad_put_cap`,
`bad_read_key`, `bad_member_auth`, `auth_required`, `token_required`,
`bad_signature`, `mailbox_mismatch`, `invalid_request`, `too_large`. With
mailboxes off, every route is a plain `404` with no problem document.

**Reading a `404`** (the rule Ligus 0.4 clients follow):
`mailbox_unknown` means no mailbox at that id (members register it again,
counter 0); `request_unknown` means the `rid` is unknown, expired or
deleted (the request is dead); a `404` without a mailbox problem document
(mailboxes off, an older relay, or the tunnel-only pod) means the relay has
no mailbox routes, and the client falls back to pasting codes. A client
also reads any `404` from register (`PUT /v1/mailboxes/{mailbox}`) as "no
routes", which is what a reset across tenants gets too.

**Storage.** Mailboxes live in the relay process only, like pairing codes:
they are in no store (SQLite or Postgres). A restart forgets every
registration and live request; Ligus members register again when a call
answers `mailbox_unknown`, and a request lives 15 minutes at most anyway.
This matches the Helm chart, which serves them from one process: relay-sync,
or relay-pairing when relay-sync has several replicas (those answer `404`
here, `LANGSTROTH_RELAY_ROUTES=sync`), and the tunnel-only pod
(`LANGSTROTH_RELAY_ROUTES=tunnel`) answers `404` here.

**Metrics.** `hive_relay_mailboxes`, `hive_relay_mailbox_requests`,
`hive_relay_mailbox_bytes` (gauges) and
`hive_relay_mailbox_refusals_total{code}`.

**What the relay still sees:** which mailboxes exist, when requests are put
and messages posted, their sizes, and client addresses. It can't link a
mailbox to a room, and it can withhold or delay requests; it can't read or
forge one, and the code the two people compare catches a relay that
substitutes keys.

## Short link codes (`/v1/mailboxes/{mailbox}/codes/*`, `/v1/link-codes/*`)

Ligus 0.5 links a person's new device by a short code instead of a pasted
approval address: the device the person already uses shows `K7Q-4MX`, and
the new device types it. The relay maps the code to the mailbox and to the
address sealed by the client, and stays content-blind: it never sees the
short code or the address. On with the approval mailboxes and off with them
(`LANGSTROTH_RELAY_MAILBOXES=off`: every route is a plain `404`, and Ligus
falls back to the pasted address). Additive: no existing route changes.

**What the client sends.** The short code is 6 Crockford base32 symbols
(30 bits). The client stretches it with Argon2id (64 MiB, 3 passes, 1 lane,
48 bytes out; salt `"ligus-link-code-v1\0"` followed by the relay's base
URL), takes the first 16 bytes as the **lookup id** (`{code}` below, 32
lowercase hex) and the other 32 as the key that seals the approval address
(ChaCha20-Poly1305). The relay checks only that the lookup id is 32 hex
characters and the blob is base64url; it can't tell a code from the lookup
id, and finding the code from it takes up to 2^30 Argon2id guesses.

| Method | Path | Auth | Request | Response |
|---|---|---|---|---|
| `PUT` | `/v1/mailboxes/{mailbox}/codes/{code}` | member | `{"blob":"<b64u ≤ 2 KiB>","ttlSecs":60..600}` (`ttlSecs` optional, default 600) | `201 {"code","expiresAt","used":false}` new; `200` the same mailbox posting it again while live and unused (the blob is replaced, the expiry kept); `409 code_taken` (another mailbox holds it), `409 code_used`, `429 link_codes_full`, `429 link_code_rate` |
| `GET` | `/v1/mailboxes/{mailbox}/codes/{code}` | member | | `200 {"code","expiresAt","used"}`; `404 code_unknown` (expired, deleted, another mailbox's, or the relay restarted) |
| `DELETE` | `/v1/mailboxes/{mailbox}/codes/{code}` | member | | `204`, also when it is already gone |
| `POST` | `/v1/link-codes/{code}` | none (a token with `token` mode) | | `200 {"mailbox","blob","expiresAt"}` and the code is used; `404 code_unknown` (mistyped, expired or already used); `429 link_code_attempts` |

"Member" is the mailbox member auth above (`X-Ligus-Mailbox-Auth` signed
over the body, plus the access token on a gated relay), so only a holder of
the workspace key can post a code for its mailbox. A resolve needs no token,
like a put: the new device has none yet. These routes skip the access gate
and check their own auth.

**Single-use.** The first resolve uses the code: the entry keeps no blob
after that and stays, marked used, until it expires, so the device showing
the code can tell "used" (a request should arrive) from `code_unknown`.

**Restarts.** Codes live in the relay process with the mailboxes, never in
the SQLite or Postgres store. After a restart the status call answers
`code_unknown`; the device that shows the code registers its mailbox again
and posts the same code again (`201`), so the person keeps the code they
were given.

**Limits.** 10 minutes at most; 4 live, unused codes per mailbox (`429
link_codes_full`); 10 posts a minute per mailbox (`429 link_code_rate`); 32 codes held, used
ones included, for the codes posted from one IPv4 address or IPv6 /48 (`429
link_codes_full`: anyone can register a mailbox, so one network can't fill
the pool);
10 000 codes per process, used ones included until they expire (`507
link_codes_full`); a blob of at most 2 KiB (`413 too_large`). Every resolve,
found or not, spends the client's budget: 10 a minute per client address
(an IPv6 /64) and 160 per IPv6 /48 (`429 link_code_attempts` with
`Retry-After`).

**How hard is guessing?** One address gets at most 100 lookups in a code's
10 minutes: a 1 in 10 million chance (100 / 2^30) of hitting one given live
code, and a thousand addresses together get 1 in 10 000, each lookup
costing the guesser one 64 MiB Argon2id run. A hit gives the guesser only
the approval address, which is not a secret and grants nothing (the person
still compares a code on both screens and confirms with a passkey), and
uses the code up, so the real device sees `code_unknown` and the person
asks for a new code.

**Errors** are the mailbox problem documents above. Codes: `code_unknown`,
`code_taken`, `code_used`, `link_codes_full`, `link_code_rate`,
`link_code_attempts`, plus the mailbox ones for auth and bodies
(`mailbox_unknown`, `auth_required`, `bad_member_auth`, `token_required`,
`invalid_request`, `too_large`). A `404` without a problem document means
the relay has no code routes (an older relay, mailboxes off, or the
tunnel-only pod).

**Metrics.** `hive_relay_link_codes` (gauge), and the `link_codes_full`,
`link_code_rate` and `link_code_attempts` refusals in
`hive_relay_mailbox_refusals_total{code}`.

## GitHub social routes (deprecated, off by default)

The identity directory, account and friends routes (`/v1/directory/*`,
`/v1/account/*`, `/v1/friends/*`, keyed by `github:<id>`) need the relay to
see each caller's GitHub token. Current Ligus clients don't use them. Since v0.3 they are
**not registered** (404) unless `LANGSTROTH_RELAY_GITHUB_ROUTES=on`, which exists
only for older clients; when on, every response carries
`Deprecation: @1794614400` and `Link: <…CHANGELOG.md>; rel="deprecation"`.
**v0.4 removes them**, together with their tables and the GitHub verifier.

When enabled, they identify the caller by a GitHub token sent in
`X-Hive-Github-Token` (or `X-Ligus-Github-Token`), verified against
`api.github.com/user` and cached briefly by the token's hash. Only that header
is used: the `Authorization` bearer carries the relay access token and is never
sent to GitHub, so a request with only a bearer gets `401`. The relay operator
can see the GitHub tokens sent to these routes; enable them only on a relay
you trust.

## Optional access gating

Open by default (self-host — the URL isn't a secret). To gate:

- **Allowlist:** `LANGSTROTH_RELAY_ACCESS_TOKENS=tokA,tokB` (opaque bearer tokens).
- **Signed tokens:** set `LANGSTROTH_RELAY_TOKEN_PUBKEY=<hex>` and mint per-subject
  tokens with `langstroth-relay keygen` / `langstroth-relay issue` — keep the issuer private
  key off the relay host (the relay only ever verifies).
- **Durable users + tokens:** manage per-person access over the admin API
  (below) instead of an env list — no redeploy, survives restarts, instant
  revocation. Pair it with `StoreEntitlementVerifier` to make the store the
  access gate. `NewStoreEntitlementVerifier` adds a bounded cache of admitted
  tokens (30 s, 4096 tokens), so a busy client isn't a database lookup per
  request: a revocation or user disable through this relay's admin API
  applies at once; on other replicas sharing a Postgres store as soon as
  the event fan-out delivers it, and within the 30 s at worst.

Workspace keyrings are bounded by refusal, not eviction: past
`LANGSTROTH_RELAY_MAX_KEYRING_PER_WS` rotations or `LANGSTROTH_RELAY_MAX_KEYRING_BYTES_PER_WS`
bytes, a new rotation gets `507` and the stored ones stay, so a flood of junk
rotations can't push a workspace's real rotations out. One rotation is capped at
`LANGSTROTH_RELAY_MAX_ROTATION_BYTES`.

Gating applies symmetrically to **reads and writes**: both `GET`
(envelopes / keyring / presence / candidates) and `POST` on a workspace require
the same access token (`enforceRead` mirrors `enforceWrite`). Under a token-gated
policy an unauthenticated read is `401`; under the open policy reads stay open,
just like writes. This is a coarse, content-blind token gate — it checks the
presented token, never the body — so workspace ciphertext + keyring are no
longer readable by anyone who merely learns a workspace id. Clients already send
their access token on every request, so no client change is needed.

**Per-workspace token scope (opt-in, `LANGSTROTH_RELAY_WORKSPACE_SCOPE`).** The
token gate is coarse: any admitted caller may read and write any workspace.
Signed tokens can carry an optional `workspaces` claim (`langstroth-relay issue …
--workspace <id> [--workspace <id>]`, `*` = any). With
`LANGSTROTH_RELAY_WORKSPACE_SCOPE=claims` a token that carries the claim is confined
to those ids on every `/v1/workspaces/{id}/…` route (envelopes, events,
keyring, presence, candidates, and the membership routes); tokens without it
keep coarse access. `strict` requires the claim on every workspace route (so
it needs signed tokens; the open policy and static allowlist get `403`). `off`
(default) ignores the claim. The claim lives inside the signed claims JSON, so
the `hrt1` format is unchanged, but a relay that doesn't enforce it (older, or
`off`) ignores it: a scoped token is only confined where the operator turns
this on. Relay-managed membership (`LANGSTROTH_RELAY_MEMBERSHIP=1`) is the
alternative when the roster, not the issuer, should decide.

**The relay roster and Ligus.** For Ligus workspaces the relay roster is
deprecated as of Ligus 0.4. Ligus keeps its own roster as signed events
inside the workspace log and never reads the relay's, so a relay roster on
a Ligus workspace is a second list that can drift from the real one (a
member removed in Ligus can stay on it, and the other way round). The relay
can't check it against the signed roster, because it holds no workspace
keys. Gate a Ligus relay with signed tokens and workspace scope instead.
Relay membership stays a supported feature for other clients that want the
relay to keep their roster.

**Deferred (known, needs a design decision — not implemented here):**
- *High-entropy workspace ids.* Clients today derive a workspace id from a
  possibly-guessable room *name*. Making ids high-entropy (so an id can't be
  guessed at all) is a client-side + invite-model change, not a relay change.

## Sign-in with your identity provider (langstroth-auth)

`langstroth-auth` (`cmd/langstroth-auth`, image `deploy/container/Dockerfile.langstroth-auth`,
chart `deploy/helm/langstroth-auth`) is an optional, separate service that lets
people sign in with any OIDC provider (Pocket ID, Dex, Keycloak, Authentik,
Okta, Entra ID, ...) and receive short-lived relay tokens. It never runs
inside the relay; the relay only needs its public key.

- **Flows:** authorization code + PKCE for apps with a browser (loopback
  redirect on the desktop, the system browser on iOS) and the device
  authorization grant (RFC 8628) for `ligus serve`, workers and the CLI.
- **Tokens:** ordinary `hrt1` tokens, signed with the langstroth-auth issuer key.
  `sub` is `<tenant>:<user>`, `exp` is at most an hour away (15 minutes by
  default), and three claims are added, each omitted when empty: `tid`
  (tenant), `uid` (a hash of the IdP subject) and `did` (the device id whose
  Ed25519 key signed the token request). `workspaces` comes from group grants
  and is never empty, so set `LANGSTROTH_RELAY_WORKSPACE_SCOPE=strict`.
  Refresh tokens are opaque, rotate on every use (reuse revokes the session)
  and only work from the device key they were issued to.
- **SCIM 2.0** at `/t/<tenant>/scim/v2` (Users, Groups) for provisioning and
  deprovisioning: deactivating a user revokes their refresh tokens at once;
  access tokens lapse within the access TTL.
- **Membership is not granted.** A token only says which workspaces a person
  may reach on the relay. It carries no workspace key and writes no roster
  entry: joining a workspace still takes an invite (the end-to-end key) and an
  Admin's signed `MemberAdded`, and governance events from outside the signed
  roster are refused by every client, whatever the relay forwards.
- **Tenants** each have their own IdP, SCIM token and workspaces. A workspace
  belongs to one tenant; grants can name only the tenant's own workspaces, and
  `LANGSTROTH_RELAY_TENANTS` makes the relay refuse other tenants' tokens.

```sh
langstroth-auth keygen --out /etc/langstroth-auth/signing-key   # prints only the public key
LANGSTROTH_RELAY_TOKEN_PUBKEY=<that key> LANGSTROTH_RELAY_WORKSPACE_SCOPE=strict \
  LANGSTROTH_RELAY_TENANTS=home langstroth-relay
langstroth-auth serve --config /etc/langstroth-auth/config.json
```

Examples: `deploy/compose/langstroth-auth-pocket-id` (home lab, passkeys) and
`deploy/compose/langstroth-auth-dex` (federation; Kubeflow shops can reuse their
Dex). Full setup guides: [langstroth-auth](https://docs.langstroth.ai/operate/deploy/ligus-auth/),
[with Pocket ID](https://docs.langstroth.ai/operate/deploy/ligus-auth-pocket-id/) and
[with Dex](https://docs.langstroth.ai/operate/deploy/ligus-auth-dex/).

## User/token admin API (`/v1/admin/*`)

The relay has a durable user + token store (both backends implement it) and a
management API, gated by the `AdminAuthorizer` seam. It's **disabled by
default** (no authorizer → `404`); supply one via `Options{AdminAuth: …}` to
enable it. The open `langstroth-relay` binary has no environment switch for it
(there is no `LANGSTROTH_RELAY_ADMIN_LOGINS`): it needs a downstream build. Tokens are stored only as SHA-256 hashes; the raw value is returned
once at creation.

- `POST /v1/admin/users` `{name, login?}` → create user + first token (raw once)
- `GET /v1/admin/users` → users + their tokens (no hashes)
- `POST /v1/admin/users/{id}/tokens` `{label?}` → another token (raw once)
- `POST /v1/admin/users/{id}/disabled` `{disabled}` → enable/disable a user
- `DELETE /v1/admin/tokens/{id}` → revoke a token

Admin request bodies are capped at 16 KiB (`413`). Store errors are logged, not
returned: a failing store answers `500 internal error`.

## Status page

`GET /` serves a small public HTML status page ("Langstroth relay · online") so a
human who opens the URL sees an intentional page rather than a `401`. `GET
/v1/health` round-trips the store and returns `200 ok`, or `503` if the backend
is unreachable — wire it to your orchestrator's liveness/readiness probe.
Everything else is token-gated.

## Relay tunnel (`hive-tunnel/1`)

Lets the Ligus iPhone app reach a `ligus serve` home host through the relay —
no VPN, no inbound port on the host. The relay checks **who may connect** and
then forwards opaque bytes: phone and host run a Noise IK session end to end
through it, so the relay can't read, alter or forge traffic, and can't
impersonate either side. The protocol is open; the spec lives in the
[Ligus repo](https://github.com/langstroth-ai/ligus) (`docs/relay-tunnel.md`, with golden vectors in `docs/relay-tunnel/`).

**Off by default.** A relay upgraded to this version does not become a public
tunnel provider. Enable it with `LANGSTROTH_RELAY_TUNNEL=open` (any host may
register) or `LANGSTROTH_RELAY_TUNNEL=allowlist` + `LANGSTROTH_RELAY_TUNNEL_HOSTS=<host_id>,…`.
When the relay's access gate is configured (`LANGSTROTH_RELAY_TOKEN_PUBKEY` /
`LANGSTROTH_RELAY_ACCESS_TOKENS`), a host's first registration must also present a
token that passes it (`ligus remote enable --reg-token …`).

Endpoints (WebSockets require the subprotocol `hive-tunnel.1`, else `426`;
they authenticate themselves, so they bypass the bearer-token gate):

| Route | Who | What |
|---|---|---|
| `GET /v1/tunnel/info` | anyone | `{"versions":[1],"push":bool,"billing":"none","pushProviders":[…]}` (`404` when off). `pushProviders` lists the push services this relay can deliver to: `"apns"`, `"fcm"`, both or none (`[]`); a phone offers push only when its own service is listed |
| `GET /v1/tunnel/host` | host | control socket: Ed25519-signed challenge; `host_id = H(host key)`, registered implicitly on first connect |
| `GET /v1/tunnel/accept?sid=…` | host | one data socket per phone session (`sid` is single-use, valid 10 s) |
| `GET /v1/tunnel/connect?host=…` | phone | host-signed `hpc1` credential + proof-of-possession signature (or a pairing-window tag to enroll), then a 1:1 splice to the host |
| `POST /v1/tunnel/revoke` | host | revoke one phone without the control socket: `{"v":1,hostId,pid,exp,ts,nonce,sig}`, `sig` = Ed25519 by the registered host key over `ctx("host-revoke", hostId, pid, u64be(exp), u64be(ts), nonce)`; `ts` within ±300 s (else `401 {"error":"clock_skew","now"}`), each nonce once (`409 replayed`). Records the revocation, drops the push token, closes live sessions with `4003`, and answers `{"ok":true,"pid","revokedUntil","sessionsClosed","pushTokenRemoved"}`. Idempotent; a host can only name its own `hostId` |

What the relay stores (SQLite and Postgres; part of the database):
registered hosts `(host_id, pub, created_at, last_seen)`, revoked phones
`(host_id, pid, exp)` until their credentials would have expired, and push
tokens (one per phone: an APNs device token, or an FCM registration token and
its package name). It never holds a key that opens session traffic.

Limits (spec defaults): 8 KiB text / 65 535 B binary messages; 8 concurrent
sessions per host and 3 per phone; 60 sessions opened per host per minute; 30
connects per IP per minute, and 10 failed auths per minute blocks the IP for
5 minutes (counted apart for phones, on connect and revoke, and for hosts, on
host and accept, so a phone failing from a box's network doesn't lock the box
out); 2 enrollment windows per host (≤ 15 min, 5 attempts each);
enrollment sessions capped at 5 min / 4 MiB; 20 control messages per second.
Every tunnel socket is pinged every 20 s and closed after 60 s of silence; the
`http.Server` read/write timeouts are cleared on upgrade. On shutdown every
tunnel socket is closed with `4011 shutting_down` (wired via
`http.Server.RegisterOnShutdown(srv.ShutdownTunnels)`).

**One instance per host.** Live control connections are kept in process: run a
single relay instance for the tunnel, or route `/v1/tunnel/connect?host=H` and
`/v1/tunnel/accept` to the instance holding H's control connection.

**Self-hosting the tunnel.** `LANGSTROTH_RELAY_TUNNEL=open` turns on remote access
on your own relay: every registered host is `active`. `GET /v1/tunnel/info`
then reports `"billing":"none"`, and the Ligus app shows "ask the relay
operator" when a session is refused with `4006`. The `billing` field is a
protocol value kept for wire compatibility; this relay always reports
`"none"`.

**Push on a self-hosted relay.** Without a `PushSender` host pushes are acked
`push_unavailable`, and `ligus serve` falls back to ntfy when it's configured.
APNs only accepts a push signed with a key from the Apple developer team that
publishes the app, and FCM only one from a service account of the Firebase
project the Android app is registered in, so a relay can push only to builds
of the Ligus apps its operator publishes (see below). It can't push to someone else's App Store
build. Proposed (not built): an optional push gateway run by the app's
publisher that accepts the same end-to-end encrypted `ct` from a self-hosted
relay and forwards it to APNs, so the gateway sees only ciphertext plus the
device token. It would need its own abuse controls (a per-relay key and rate
limits).

## Push from your own relay

Your relay can push to app builds you publish yourself: iPhone builds signed
under your Apple developer account (APNs) and Android builds registered in
your Firebase project (FCM). Either or both. Payloads stay end-to-end
encrypted: the relay forwards the host's ciphertext and routing ids only.

### iPhone (APNs)

If you build and sign the iPhone app under your own Apple developer account,
your relay can push to it with the built-in APNs sender:

1. In the Apple developer portal (Certificates, Identifiers & Profiles → Keys)
   create a key with **Apple Push Notifications service (APNs)** enabled.
   Download the `.p8` once and keep it secret; note its Key ID and your Team ID.
2. Run the relay with the tunnel on and the key configured:

   ```sh
   LANGSTROTH_RELAY_TUNNEL=open \
   LANGSTROTH_RELAY_APNS_KEY_FILE=/secrets/AuthKey_ABC123DEFG.p8 \
   LANGSTROTH_RELAY_APNS_KEY_ID=ABC123DEFG \
   LANGSTROTH_RELAY_APNS_TEAM_ID=<your team id> \
   LANGSTROTH_RELAY_APNS_TOPIC=<your app's bundle id> \
   LANGSTROTH_RELAY_APNS_TOPICS=<your dev build's bundle id> \
   langstroth-relay
   ```

   The relay logs `tunnel push via APNs (topics …; default …; env auto)`, and
   `GET /v1/tunnel/info` and the host's `welcome` report `"push": true`. An
   incomplete configuration or a key that doesn't parse is logged and leaves
   push off; the relay still starts.
3. Build the app with push enabled (see the Ligus iPhone app's build instructions), pair the phone with a
   host that uses this relay, and allow notifications.

The relay forwards the host's ciphertext untouched in the spec §14 payload
(`{"aps":{"alert":{"title":"Ligus","body":"New activity on your host"},"mutable-content":1},"hive":{…,"ct":…}}`)
with `apns-push-type: alert`, priority 10 (`high`) or 5 (`normal`),
`apns-expiration` now + 1 h and the host's opaque collapse id. When APNs says
a device token is dead (`410 Unregistered`, `BadDeviceToken`,
`DeviceTokenNotForTopic` for the topic the phone reported) the relay forgets
it; the phone sends a fresh one on its next connect.

A dev build and an App Store build have different bundle ids. The app reports
its bundle id with its token (`apns.topic` in the phone's `auth`), and the
relay pushes with that topic when it is `LANGSTROTH_RELAY_APNS_TOPIC` or listed in
`LANGSTROTH_RELAY_APNS_TOPICS`; any other topic is refused (the token is kept, so
adding the topic and restarting is enough). A phone that doesn't report one
(an older app) gets the default topic, and `DeviceTokenNotForTopic` for it
leaves its token alone: the relay's default was wrong, not the token. With
`LANGSTROTH_RELAY_APNS_ENV=auto` a debug build from Xcode (sandbox token) and a
TestFlight/App Store build (production token) both work.

Every push the relay handles is logged at info as `tunnel push` with
`result` (`sent`, `no_push_token`, `push_failed`, `rate_limited`, `revoked`,
`push_unavailable`), and for APNs the `env`, `topic`, HTTP `status`, `reason`
and `apns_id`. Never the device token or the ciphertext. A host can ask for
that same detail in the ack (`"diag": true` on its `push`; `ligus remote
push-test` does): the ack then carries `"detail"`. Without `diag` acks are
unchanged.

### Android (FCM)

If you build the Android app with your own Firebase project (your
`google-services.json`), your relay can push to it with the built-in FCM
sender. It can run next to the APNs sender.

1. In the Firebase console open that project, then **Project settings →
   Service accounts → Generate new private key**. Copy the JSON to the relay
   host only, owner-only (`chmod 600`; in Kubernetes a Secret mounted `0400`).
   Never commit it, paste it into a workspace or put it in the environment;
   the relay reads it from the file and refuses one that others can read.
   On platforms whose secrets are environment variables only (Fly), the
   container image accepts the key base64-encoded in
   `LANGSTROTH_RELAY_FCM_CREDENTIALS_B64`: its entrypoint writes it to a
   `0600` file owned by the relay user under `/run/langstroth-relay/`, points
   `LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE` at it and removes the variable
   before the relay starts. Set it without putting the key on a command line:
   `printf 'LANGSTROTH_RELAY_FCM_CREDENTIALS_B64=%s\n' "$(base64 < key.json | tr -d '\n')" | fly secrets import --stage`.
2. Run the relay with the tunnel on and the key configured:

   ```sh
   LANGSTROTH_RELAY_TUNNEL=open \
   LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE=/secrets/fcm-service-account.json \
   LANGSTROTH_RELAY_FCM_APPS=<your app's package name> \
   langstroth-relay
   ```

   The relay logs `tunnel push via FCM (project …; apps …)`, and
   `GET /v1/tunnel/info` reports `"push": true` and `"fcm"` in
   `pushProviders`. `LANGSTROTH_RELAY_FCM_PROJECT_ID` overrides the key's
   `project_id`. An incomplete configuration, or a key that doesn't parse or
   that others can read, is logged and leaves FCM off; the relay still starts.
3. Allow egress to `fcm.googleapis.com` and `oauth2.googleapis.com` on 443
   (the Helm chart: `networkPolicy.extraEgress`). Those two hosts are fixed:
   a key file whose `token_uri` names anything else is refused, and the
   sender never follows redirects.

**Registration (phone → relay).** The phone's `auth` message carries an
optional `push` member next to `apns`:

```json
"push": {"provider": "fcm", "token": "<FCM registration token>", "app": "<package name>"}
```

`provider` is `fcm`; `token` is 1–4096 printable ASCII characters with no
spaces; `app` is an Android package name. `null` clears the phone's token;
absent leaves it as it is. A phone sends `apns` or `push`, never both (both
present, or a malformed `push`, closes the connection with `4000 protocol`).
The relay keeps the last token received per `(host_id, pid)`, whatever its
service, so a phone that switches is routed by its newest token. Older relays
ignore `push`: they just never push to Android.

**What goes to Google.** A data-only message (no `notification` block, so
Google never has a title or text to show):

```json
{"message": {"token": "<registration token>",
  "data": {"v": "1", "hid": "<host_id>", "pid": "<pid>", "ct": "<b64u ct>"},
  "android": {"priority": "HIGH" | "NORMAL", "ttl": "3600s",
              "collapse_key": "<collapse>", "restricted_package_name": "<app>"}}}
```

`ct` is the host's end-to-end encrypted payload, forwarded untouched (at most
2,048 bytes, inside FCM's 4 KB data limit); `prio` `high` → `HIGH`, otherwise
`NORMAL`; `collapse` passes through as given and is left out when empty.
`restricted_package_name` pins the message to the package the phone reported.

**Answers.** FCM `UNREGISTERED` (HTTP 404): the relay forgets the token and
acks `push_failed` (a 404 without that code, as a wrong project id gives,
keeps the token); later pushes ack `no_push_token` until the phone
reconnects with a new one. 429 / `RESOURCE_EXHAUSTED` / `QUOTA_EXCEEDED`: the
relay acks `rate_limited`, keeps the token and doesn't call FCM for that phone
again until `Retry-After` (at most 1 h) has passed, or, without one, 30 s,
doubling up to 15 min. A package not in `LANGSTROTH_RELAY_FCM_APPS` acks
`push_failed` (`"app not allowed on this relay"`) and keeps the token. A
phone whose token is for a service this relay has no sender for (FCM on an
APNs-only relay, or the reverse) acks `push_failed` for that phone only,
never `push_unavailable`, which hosts take to mean "no push on this relay at
all". Anything else is `push_failed` with FCM's status and error code. The
`tunnel push` log line has `service fcm`, the `topic` (the package), HTTP
`status`, `reason` (FCM's error code) and `fcm_id`; never the registration
token, the ciphertext, the key or the access token.

### Your own policy or sender

A downstream build can inject its own `TunnelPolicy` (host admission: hosts
can be `pending` — enrollment works, sessions get `4006`; pending hosts unseen
for 30 days are forgotten) and a `PushSender` through
`New(Options{...})` (below).

## Extending (seams)

The relay package (`internal/relay`) is a complete relay on its own. It also
exposes extension points (see `internal/relay/seams.go`) so another binary
under `cmd/` in this module can add custom behavior via `New(Options{...})`.
The package is internal: code outside this module can't import it.

Seams:

- **`Store`** — durable backend (embedded SQLite, Postgres, or a throwaway in-memory one built in);
  includes the user/token store behind the admin API.
- **`EntitlementVerifier`** — admission policy (open / allowlist / signed from
  env, `StoreEntitlementVerifier` for tokens managed over the admin API, or
  your own).
- **`AdminAuthorizer`** — gates `/v1/admin/*` user management (`nil` = disabled).
- **`WriteGuard`** — optional pre-write authorization hook (`nil` = content-blind).
- **`Hooks`** — optional lifecycle observers (e.g. audit / metrics; no-op by
  default).
- **`TunnelPolicy`** / **`PushSender`** — relay-tunnel host admission and
  access (`nil` = `LANGSTROTH_RELAY_TUNNEL` env policy), and end-to-end
  encrypted push delivery (`nil` = the built-in APNs and/or FCM senders when
  `LANGSTROTH_RELAY_APNS_*` / `LANGSTROTH_RELAY_FCM_*` are set, else
  unavailable). The senders are the `internal/apns` and `internal/fcm`
  packages; a sender that wraps `relay.ErrPushTokenGone` makes the relay
  forget that phone's token, one that wraps `relay.ErrPushRateLimited` acks
  `rate_limited`, and one that wraps `relay.ErrPushProviderUnavailable` acks
  `push_failed` for that phone. A sender without a `PushProviders() []string`
  method is listed as `["apns"]` in `pushProviders`. A `Store` that also implements
  `TunnelStore` keeps tunnel state durable (both built-in backends do).

