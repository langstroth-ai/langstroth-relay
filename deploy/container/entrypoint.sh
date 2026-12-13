#!/bin/sh
# Make the data dir writable by the unprivileged user, then drop privileges
# to run the relay. Hosts mount volumes root-owned, so we chown once at boot.
# DATABASE_URL (Postgres) takes precedence over the data dir.
set -e

# Image default: the SQLite store in /data unless LANGSTROTH_RELAY_DATA_DIR is
# set (even empty) or the memory store is asked for.
if [ -z "${LANGSTROTH_RELAY_DATA_DIR+x}" ] && [ "${LANGSTROTH_RELAY_STORE:-}" != "memory" ]; then
  export LANGSTROTH_RELAY_DATA_DIR=/data
fi
DATA_DIR="$LANGSTROTH_RELAY_DATA_DIR"
if [ -n "$DATA_DIR" ]; then
  mkdir -p "$DATA_DIR" 2>/dev/null || true
  chown -R langstroth:langstroth "$DATA_DIR" 2>/dev/null || true
fi

# Platforms whose secrets are env vars only (Fly): a base64 FCM service-account
# key in LANGSTROTH_RELAY_FCM_CREDENTIALS_B64 is written to a 0600 file the
# relay user owns, then removed from the environment the relay sees. An
# explicit LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE always wins.
if [ -n "${LANGSTROTH_RELAY_FCM_CREDENTIALS_B64:-}" ] && [ -z "${LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE:-}" ]; then
  umask 077
  mkdir -p /run/langstroth-relay
  f=/run/langstroth-relay/fcm-service-account.json
  if printf '%s' "$LANGSTROTH_RELAY_FCM_CREDENTIALS_B64" | base64 -d > "$f" 2>/dev/null && [ -s "$f" ]; then
    chown langstroth:langstroth /run/langstroth-relay "$f" 2>/dev/null || true
    chmod 700 /run/langstroth-relay; chmod 600 "$f"
    export LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE="$f"
  else
    rm -f "$f"
    echo "LANGSTROTH_RELAY_FCM_CREDENTIALS_B64 is not valid base64; FCM stays off" >&2
  fi
  umask 022
fi
unset LANGSTROTH_RELAY_FCM_CREDENTIALS_B64

# Drop to `langstroth` (UID 1000). Prefer su-exec (alpine), then setpriv
# (util-linux), then su.
if command -v su-exec >/dev/null 2>&1; then
  exec su-exec langstroth:langstroth /usr/local/bin/langstroth-relay "$@"
elif command -v setpriv >/dev/null 2>&1; then
  exec setpriv --reuid=langstroth --regid=langstroth --init-groups /usr/local/bin/langstroth-relay "$@"
else
  exec su langstroth -c "/usr/local/bin/langstroth-relay $*"
fi
