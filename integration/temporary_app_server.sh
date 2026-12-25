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
TEST_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/as.XXXXXX")
ORIGIN_STATE="$TEST_ROOT/state"
WORKLOAD="$TEST_ROOT/w"
SOURCE="$TEST_ROOT/src"
MESH_APP=${MESH_INTEGRATION_BINARY:-$TEST_ROOT/mesh}
DAEMON_PID=""
APP_ID=""
ORDINARY_PID=""

cleanup() {
  if [ -n "$APP_ID" ] && [ -n "$DAEMON_PID" ]; then
    MESH_STATE_DIR="$ORIGIN_STATE" timeout 5s "$MESH_APP" app delete local "$APP_ID" >/dev/null 2>&1 || true
  fi
  for pid in "$DAEMON_PID" "$ORDINARY_PID"; do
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

# One launch left a log. Another stopped while staging its reservation.
mkdir -p "$ORIGIN_STATE/s/7CMQ" "$ORIGIN_STATE/s/J1HM" || fail 'create abandoned session directories'
touch "$ORIGIN_STATE/s/7CMQ/worker.log" "$ORIGIN_STATE/s/J1HM/.barrier" "$ORIGIN_STATE/s/J1HM/.tmp-partial" || fail 'stage failed launches'
touch -t 200001010000 "$ORIGIN_STATE/s/7CMQ" "$ORIGIN_STATE/s/J1HM" || fail 'age failed launches'

MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app create local "$SOURCE" --run './server' --setup 'printf setup-complete >setup.txt' --port "$BACKEND_PORT" --json >"$TEST_ROOT/create.json" || fail 'create HTTP app'
APP_ID=$(python3 - "$TEST_ROOT/create.json" <<'PY'
import json, sys
with open(sys.argv[1]) as source:
    app = json.load(source)['app']
if 'visibility' in app or app['kind'] != 'server' or not app['ready']:
    raise SystemExit(f'invalid new app: {app}')
print(app['id'])
PY
) || fail 'private creation result'

MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app download local "$APP_ID" "$TEST_ROOT/source.tar.gz" --json >/dev/null || fail 'download app source'
tar -tzf "$TEST_ROOT/source.tar.gz" >"$TEST_ROOT/source.list" || fail 'downloaded archive is not a tarball'
grep -qx server "$TEST_ROOT/source.list" || fail 'downloaded archive misses the app source'

APP_ENDPOINT="$(app_endpoint)"
private_app_denies_outsiders || fail 'private app owner authorization'
private_app_rejects_sharing_commands || fail 'removed sharing commands'
python3 "$REPO_ROOT/integration/helpers/mesh_control.py" --expect-type error upsert \
  "$ORIGIN_STATE/daemon.sock" alias proxy "$BACKEND_PORT" >"$TEST_ROOT/alias.out" || fail 'app port alias refusal'
grep -Eq 'temporary app|port' "$TEST_ROOT/alias.out" || fail "ordinary proxy bypassed private app gate: $(cat "$TEST_ROOT/alias.out")"
python3 "$REPO_ROOT/integration/helpers/mesh_control.py" --expect-type error upsert \
  "$ORIGIN_STATE/daemon.sock" source-alias files "$WORKLOAD" >"$TEST_ROOT/source-alias.out" || fail 'app source alias refusal'
grep -Eq 'temporary app|overlaps' "$TEST_ROOT/source-alias.out" || fail "ordinary file route exposed private app source: $(cat "$TEST_ROOT/source-alias.out")"

app_curl --fail "$APP_ENDPOINT/" >"$TEST_ROOT/index.html" || fail 'private HTML'
grep -Eq 'APP_LABELLED_WORKER' "$TEST_ROOT/index.html" || fail 'server HTML missing'
PYTHONPATH="$REPO_ROOT/integration/helpers" python3 - "$ORIGIN_STATE/daemon.sock" <<'PYAPP' || fail 'private HTTPS/app readiness'
import sys
from mesh_control import round_trip

reply = round_trip(sys.argv[1], {"type": "host.info", "requestId": "private-app-ready"})
if reply["host"].get("ready") is not True:
    raise SystemExit("host.info did not report readiness with a serving HTTPS app")
PYAPP
if grep -Eq '/.mesh-app/' "$TEST_ROOT/index.html"; then fail 'Mesh injected a widget into app HTML'; fi
app_curl --fail "$APP_ENDPOINT/api" >"$TEST_ROOT/api.json" || fail 'private API'
app_curl --fail "$APP_ENDPOINT/mesh" >"$TEST_ROOT/mesh.json" || fail 'whole-host /mesh API'
app_curl --fail --location "$APP_ENDPOINT/redirect" >"$TEST_ROOT/redirect.json" || fail 'root-relative redirect'
private_app_fixture websocket "$TEST_ROOT" "$PROXY_PORT" "$APP_ID" >"$TEST_ROOT/socket.out" || fail 'HTTP app WebSocket'

python3 - "$TEST_ROOT" "$WORKLOAD" <<'PY'
import json, sys
root, workload = sys.argv[1:]
with open(root + '/api.json') as source:
    api = json.load(source)
with open(root + '/mesh.json') as source:
    mesh = json.load(source)
with open(root + '/redirect.json') as source:
    redirected = json.load(source)
if api['pid'] != mesh['pid'] or api['pid'] != redirected['pid'] or mesh['path'] != '/mesh':
    raise SystemExit('paths or redirect reached a different worker')
if not api['cwd'].startswith(workload + '/apps/'):
    raise SystemExit('server is outside managed workload')
with open(api['cwd'] + '/setup.txt') as source:
    if source.read() != 'setup-complete':
        raise SystemExit('setup worker did not complete')
PY
[ $? -eq 0 ] || fail 'server process/workspace validation'

# Verify running app worker survives daemon restart through shared service_runtime adoption!
kill -TERM "$DAEMON_PID"
wait "$DAEMON_PID" || fail 'daemon shutdown'
DAEMON_PID=""
start_daemon
app_curl --fail --retry 5 --retry-delay 1 --retry-max-time 5 "$APP_ENDPOINT/api" >"$TEST_ROOT/restarted.json" || fail 'app after daemon restart'
python3 - "$TEST_ROOT/api.json" "$TEST_ROOT/restarted.json" <<'PY'
import json, sys
with open(sys.argv[1]) as source:
    original = json.load(source)
with open(sys.argv[2]) as source:
    restarted = json.load(source)
if original['pid'] != restarted['pid'] or original['cwd'] != restarted['cwd']:
    raise SystemExit('daemon restart replaced the running app worker')
PY
[ $? -eq 0 ] || fail 'running worker adoption'

# Also create a static app, renew, download, and verify ordinary session survival on app delete.
STATIC_SOURCE="$TEST_ROOT/static"
mkdir -p "$STATIC_SOURCE"
printf 'static app' >"$STATIC_SOURCE/index.html"
MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app create local "$STATIC_SOURCE" --json >"$TEST_ROOT/static.json" || fail 'create static app'
STATIC_ID=$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["app"]["id"])' "$TEST_ROOT/static.json") || fail 'static app result'
SERVER_APP_ID="$APP_ID"
APP_ID="$STATIC_ID"
app_curl --fail "$(app_endpoint)/" >"$TEST_ROOT/static.html" || fail 'private static HTML'
cmp "$STATIC_SOURCE/index.html" "$TEST_ROOT/static.html" || fail 'static HTML changed'
WIDGET_STATUS=$(app_curl -o "$TEST_ROOT/widget.body" -w '%{http_code}' "$(app_endpoint)/.mesh-app/pill.js") || fail 'retired widget asset request'
[ "$WIDGET_STATUS" = 404 ] || fail "retired widget asset returned $WIDGET_STATUS"
private_app_denies_outsiders / || fail 'static app owner authorization'
MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app renew local "$STATIC_ID" --json >/dev/null || fail 'renew private static app'
MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app download local "$STATIC_ID" "$TEST_ROOT/static-source.tar.gz" --json >/dev/null || fail 'download static source'
tar -xOzf "$TEST_ROOT/static-source.tar.gz" index.html >"$TEST_ROOT/static-source.html" || fail 'read downloaded static source'
cmp "$STATIC_SOURCE/index.html" "$TEST_ROOT/static-source.html" || fail 'download changed static source'
APP_ID="$SERVER_APP_ID"

# Start an ordinary personal session and prove deleting the app never touches it.
# shellcheck disable=SC2016
MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" local --daemon -- sh -c 'echo $$ >"$1"; exec sleep 600' sh "$TEST_ROOT/ordinary.pid" \
  </dev/null >/dev/null 2>&1 &
ORDINARY_CLIENT=$!
for _ in $(seq 100); do
  [ -s "$TEST_ROOT/ordinary.pid" ] && break
  sleep 0.05
done
[ -s "$TEST_ROOT/ordinary.pid" ] || fail 'ordinary session start'
ORDINARY_PID=$(cat "$TEST_ROOT/ordinary.pid")
kill -KILL "$ORDINARY_CLIENT" 2>/dev/null || true
wait "$ORDINARY_CLIENT" 2>/dev/null || true

MESH_STATE_DIR="$ORIGIN_STATE" "$MESH_APP" app delete local "$APP_ID" --json >"$TEST_ROOT/deleted.json" || fail 'delete running app'
DELETED_STATUS=$(app_curl -o "$TEST_ROOT/deleted.body" -w '%{http_code}' "$APP_ENDPOINT/api") || fail 'deleted host request'
[ "$DELETED_STATUS" = 303 ] || fail "deleted host returned $DELETED_STATUS"
PYTHONPATH="$REPO_ROOT/integration/helpers" python3 - "$TEST_ROOT/restarted.json" "$SOURCE/server" "$ORIGIN_STATE/mesh.db" "$APP_ID" <<'PY'
import json, os, sqlite3, sys
from failed_fixture import process_identity
api_path, source_binary, db_path, app_id = sys.argv[1:]
with open(api_path) as source:
    app = json.load(source)
if os.path.exists(app['cwd']):
    raise SystemExit('deleted app workspace remains')
if process_identity(app['pid']) is not None:
    raise SystemExit('deleted app process remains')
if not os.path.isfile(source_binary):
    raise SystemExit('delete removed caller source')
with sqlite3.connect(db_path) as database:
    retired = database.execute('SELECT active FROM app_registry_hostnames WHERE hostname = ?', (app_id + '.mesh.test',)).fetchone()
    if retired != (0,):
        raise SystemExit(f'used hostname not retained as retired: {retired}')
    label_row = database.execute('SELECT final_status FROM app_registry_labels WHERE label = ?', (app_id,)).fetchone()
    if label_row != ('deleted',):
        raise SystemExit(f'label terminal status wrong: {label_row}')
PY
[ $? -eq 0 ] || fail 'process and payload cleanup'
APP_ID=""
kill -0 "$ORDINARY_PID" 2>/dev/null || fail 'app deletion killed an ordinary session'

# Advance the stored static deadline with the daemon stopped and verify sweep expires + cleans up.
kill -TERM "$DAEMON_PID"
wait "$DAEMON_PID" || fail 'daemon shutdown before static expiry'
DAEMON_PID=""
private_app_fixture expire "$TEST_ROOT" "$STATIC_ID" || fail 'expire persisted static deadline'
start_daemon
APP_ID="$STATIC_ID"
for _ in $(seq 100); do
  [ ! -e "$WORKLOAD/apps/$STATIC_ID" ] && break
  sleep 0.1
done
[ ! -e "$WORKLOAD/apps/$STATIC_ID" ] || fail 'expired static app kept its managed source'
[ -f "$STATIC_SOURCE/index.html" ] || fail 'static expiry deleted caller source'
EXPIRED_STATUS=$(app_curl -o "$TEST_ROOT/expired.body" -w '%{http_code}' "$(app_endpoint)/") || fail 'expired static request'
[ "$EXPIRED_STATUS" = 303 ] || fail "expired static app returned $EXPIRED_STATUS"
APP_ID=""
echo 'PASS: unified single-daemon private apps serve static/HTTP/WebSocket routes, adopt running workers across restart, protect ordinary sessions, and retire hostnames on delete and expiry'
