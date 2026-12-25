#!/usr/bin/env bash
source "$(dirname -- "${BASH_SOURCE[0]}")/helpers/isolate.sh" || exit 1
set -uo pipefail
export PYTHONDONTWRITEBYTECODE=1
source "$(dirname -- "${BASH_SOURCE[0]}")/helpers/private_app_fixture.sh" || exit 1
if [[ $(uname -s) != Linux ]]; then
  echo "SKIP: private app PROXY ingress requires Linux socket UID authentication"
  exit 0
fi

REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
TEST_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/au.XXXXXX")
ORIGIN_STATE="$TEST_ROOT/state"
WORKLOAD="$TEST_ROOT/w"
SOURCE="$TEST_ROOT/src"
MESH_APP=${MESH_INTEGRATION_BINARY:-$TEST_ROOT/mesh}
DAEMON_PID=""
APP_ID=""
UPDATE_CLIENT=""

cleanup() {
  if [ -n "$APP_ID" ] && [ -n "$DAEMON_PID" ]; then
    MESH_STATE_DIR="$ORIGIN_STATE" timeout 5s "$MESH_APP" app delete local "$APP_ID" >/dev/null 2>&1 || true
  fi
  for pid in "$UPDATE_CLIENT" "$DAEMON_PID"; do
    [ -z "$pid" ] || kill -TERM "$pid" 2>/dev/null || true
  done
  [ -z "$DAEMON_PID" ] || wait "$DAEMON_PID" 2>/dev/null || true
  python3 - "$ORIGIN_STATE/s" <<'PY'
import glob, json, os, signal, sys
for path in glob.glob(sys.argv[1] + '/*/meta.json'):
    try:
        with open(path) as source:
            meta = json.load(source)
        pid = meta.get('pid', 0)
        if meta.get('label', '').startswith(('app ', 'app-setup ')) and pid > 1 and os.getpgid(pid) == pid:
            os.killpg(pid, signal.SIGTERM)
    except (OSError, ValueError):
        pass
PY
  rm -rf -- "$TEST_ROOT"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  [ ! -f "$TEST_ROOT/daemon.log" ] || tail -30 "$TEST_ROOT/daemon.log" >&2
  exit 1
}

mkdir -p "$TEST_ROOT/bin" "$ORIGIN_STATE" "$SOURCE"
cat >"$TEST_ROOT/bin/tailscale" <<'SH'
#!/bin/sh
if [ "$1" = "serve" ] && [ "$2" = "status" ]; then
  exec /bin/cat "$MESH_FAKE_SERVE_STATUS"
fi
exec "$MESH_FAKE_TAILSCALE_BIN" "$@"
SH
chmod 0700 "$TEST_ROOT/bin/tailscale"

if [ -z "${MESH_INTEGRATION_BINARY:-}" ]; then
  (cd "$REPO_ROOT" && go build -tags mesh_integration -o "$MESH_APP" ./cmd/mesh) || fail 'build integration Mesh'
fi
(cd "$REPO_ROOT" && go build -o "$SOURCE/server" ./integration/helpers/temporary_app_server.go) || fail 'build HTTP server fixture'

private_app_fixture configure "$TEST_ROOT" "$$" || fail 'fixture configuration'
mapfile -t PORTS <"$TEST_ROOT/ports"
CONTROL_PORT=${PORTS[0]}
PROXY_PORT=${PORTS[1]}
BACKEND_PORT=${PORTS[2]}

start_daemon() {
  env MESH_STATE_DIR="$ORIGIN_STATE" \
    MESH_FAKE_TAILSCALE_BIN="$REPO_ROOT/integration/helpers/fake_tailscale" \
    MESH_FAKE_TAILSCALE_STATUS="$TEST_ROOT/status.json" \
    MESH_FAKE_SERVE_STATUS="$TEST_ROOT/serve-status.json" \
    MESH_INTEGRATION_TLS_CERT="$TEST_ROOT/tls.pem" \
    MESH_INTEGRATION_TLS_KEY="$TEST_ROOT/tls.key" \
    PATH="$TEST_ROOT/bin:$PATH" \
    "$MESH_APP" daemon --tailnet-port "$CONTROL_PORT" --https-port "$PROXY_PORT" --tailscale-serve-proxy-protocol \
      --tls-config "$TEST_ROOT/tls-config.json" --apps --app-data-root "$WORKLOAD" >>"$TEST_ROOT/daemon.log" 2>&1 &
  DAEMON_PID=$!
  wait_for_app_daemon "$DAEMON_PID" "$ORIGIN_STATE" "$PROXY_PORT" || fail 'daemon startup'
}

start_daemon

json_field() {
  python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))[sys.argv[2]])' "$@"
}
process_is() {
  PYTHONPATH="$REPO_ROOT/integration/helpers" python3 - "$1" "$2" <<'PY'
import sys
from failed_fixture import process_identity
actual = "running" if process_identity(int(sys.argv[1])) is not None else "stopped"
raise SystemExit(0 if actual == sys.argv[2] else 1)
PY
}
setup_pid() {
  PYTHONPATH="$REPO_ROOT/integration/helpers" python3 - "$ORIGIN_STATE/s" "app-setup $APP_ID" <<'PY'
import glob, json, sys
from failed_fixture import process_identity
for path in glob.glob(sys.argv[1] + '/*/meta.json'):
    try:
        with open(path) as source:
            meta = json.load(source)
        if meta.get('label') == sys.argv[2] and meta.get('pid', 0) > 1 and process_identity(meta['pid']) is not None:
            print(meta['pid'])
    except (OSError, ValueError):
        pass
PY
}
workspaces() {
  find "$WORKLOAD/apps/$APP_ID" -mindepth 1 -maxdepth 1 -type d | wc -l
}

MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app create local "$SOURCE" --run './server' --port "$BACKEND_PORT" --json >"$TEST_ROOT/create.json" || fail 'create HTTP app'
APP_ID=$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["app"]["id"])' "$TEST_ROOT/create.json") || fail 'creation result'
APP_ENDPOINT="$(app_endpoint)"
private_app_denies_outsiders || fail 'private app owner authorization'
app_curl --fail "$APP_ENDPOINT/api" >"$TEST_ROOT/before.json" || fail 'app before update'
OLD_PID=$(json_field "$TEST_ROOT/before.json" pid)
OLD_CWD=$(json_field "$TEST_ROOT/before.json" cwd)

MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app update local "$APP_ID" "$SOURCE" --run './server' --port "$BACKEND_PORT" --setup 'sleep 60' \
  >/dev/null 2>"$TEST_ROOT/interrupted.err" &
UPDATE_CLIENT=$!
SETUP_PID=""
for _ in $(seq 100); do
  SETUP_PID=$(setup_pid)
  [ -n "$SETUP_PID" ] && break
  sleep 0.05
done
[ -n "$SETUP_PID" ] || fail 'update setup did not start'

kill -KILL "$DAEMON_PID"
wait "$DAEMON_PID" 2>/dev/null || true
DAEMON_PID=""
process_is "$OLD_PID" running || fail 'daemon crash killed the serving app worker'
process_is "$SETUP_PID" running || fail 'daemon crash ended the setup worker before recovery could'
start_daemon
wait "$UPDATE_CLIENT" 2>/dev/null && fail 'update reported success although its daemon crashed'
UPDATE_CLIENT=""

for _ in $(seq 100); do
  process_is "$SETUP_PID" stopped && [ "$(workspaces)" = 1 ] && break
  sleep 0.1
done
process_is "$SETUP_PID" stopped || fail 'recovery left the interrupted setup worker running'
[ "$(workspaces)" = 1 ] || fail 'recovery left an extra workspace'
app_curl --fail "$APP_ENDPOINT/api" >"$TEST_ROOT/recovered.json" || fail 'app after recovery'
[ "$(json_field "$TEST_ROOT/recovered.json" pid)" = "$OLD_PID" ] || fail 'recovery replaced the serving app worker'
[ "$(json_field "$TEST_ROOT/recovered.json" cwd)" = "$OLD_CWD" ] || fail 'recovery switched workspaces'

MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app update local "$APP_ID" "$SOURCE" --setup 'printf updated >setup.txt' \
  --json >"$TEST_ROOT/updated.json" 2>"$TEST_ROOT/updated.err" || fail "update after recovery: $(cat "$TEST_ROOT/updated.err")"
app_curl --fail "$APP_ENDPOINT/api" >"$TEST_ROOT/after.json" || fail 'app after update'
NEW_PID=$(json_field "$TEST_ROOT/after.json" pid)
NEW_CWD=$(json_field "$TEST_ROOT/after.json" cwd)
[ "$NEW_PID" != "$OLD_PID" ] && [ "$NEW_CWD" != "$OLD_CWD" ] || fail 'update did not replace the app worker'
[ "$(cat "$NEW_CWD/setup.txt" 2>/dev/null)" = updated ] || fail 'update served without its setup'
process_is "$OLD_PID" stopped || fail 'previous app worker survived its replacement'
[ ! -e "$OLD_CWD" ] || fail 'previous workspace survived the update'
[ "$(workspaces)" = 1 ] || fail 'update left extra workspaces'

printf 'static revision' >"$SOURCE/index.html"
MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app update local "$APP_ID" "$SOURCE" --static --json >/dev/null || fail 'switch to static files'
[ "$(app_curl --fail "$APP_ENDPOINT/")" = 'static revision' ] || fail 'static revision was not served'
process_is "$NEW_PID" stopped || fail 'server survived the switch to static files'

MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app delete local "$APP_ID" --json >/dev/null || fail 'delete app'
APP_ID=""
echo 'PASS: an update interrupted by a daemon crash during setup is rolled back on restart, and the re-run update replaces the worker once'
