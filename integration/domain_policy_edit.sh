#!/usr/bin/env bash
source "$(dirname -- "${BASH_SOURCE[0]}")/helpers/isolate.sh" || exit 1
# Editing domains.json and restarting opens a new catalog generation, so service
# listings keep working on a client and the daemon's own catalog advances on restart.
set -uo pipefail
export NO_COLOR=1

REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
TEST_ROOT=$(mktemp -d)
MESH_INTEGRATION=${MESH_INTEGRATION_BINARY:-$TEST_ROOT/mesh-integration}
ORIGIN_STATE="$TEST_ROOT/origin-state"
ORIGIN_HOME="$TEST_ROOT/origin-home"
ORIGIN_CONFIG="$TEST_ROOT/origin-config"
CLIENT_STATE="$TEST_ROOT/client-state"
CLIENT_CONFIG="$TEST_ROOT/client-config"
ORIGIN_PID=""
EDITED='{"primary":"mesh.test","aliases":["old.test","new.test"],"legacyCertificateDomain":"mesh.test"}'

cleanup() {
  if [ -n "$ORIGIN_PID" ]; then
    kill "$ORIGIN_PID" 2>/dev/null || true
    wait "$ORIGIN_PID" 2>/dev/null || true
  fi
  rm -rf -- "$TEST_ROOT"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

process_alive() {
  kill -0 "$1" 2>/dev/null || return 1
  [ "$(awk '{print $3}' "/proc/$1/stat" 2>/dev/null)" != Z ]
}

identity_id() {
  ssh-keygen -y -f "$1" 2>/dev/null | python3 -c '
import base64, sys
blob = base64.b64decode(sys.stdin.read().split()[1])
print(base64.urlsafe_b64encode(blob[-32:]).decode().rstrip("="))
'
}

start_origin() {
  local log=$1
  env HOME="$ORIGIN_HOME" MESH_STATE_DIR="$ORIGIN_STATE" MESH_CONFIG_DIR="$ORIGIN_CONFIG" \
    MESH_FAKE_TAILSCALE_STATUS="$ORIGIN_STATUS" PATH="$TEST_ROOT/bin:$PATH" \
    "$MESH_INTEGRATION" daemon --tailnet-port "$CONTROL_PORT" --websocket-path /mesh >"$log" 2>&1 &
  ORIGIN_PID=$!
  for _ in $(seq 200); do
    process_alive "$ORIGIN_PID" || break
    [ -S "$ORIGIN_STATE/daemon.sock" ] && curl --noproxy '*' --silent --max-time 1 --output /dev/null \
      "http://127.0.0.11:$CONTROL_PORT/" && return 0
    sleep 0.05
  done
  sed 's/^/  /' "$log" >&2
  fail "origin daemon did not start"
}

stop_origin() {
  kill "$ORIGIN_PID" 2>/dev/null || true
  wait "$ORIGIN_PID" 2>/dev/null || true
  ORIGIN_PID=""
}

catalog_generation() {
  python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["generation"])' "$1/catalog-policy.json"
}

expect_listed() {
  local label=$1
  shift
  "$@" serve ls --timeout 2s >"$TEST_ROOT/$label.out" 2>"$TEST_ROOT/$label.err" ||
    fail "$label: serve ls failed: $(<"$TEST_ROOT/$label.err")"
  if grep -Fq 'domain policy changed' "$TEST_ROOT/$label.err"; then
    fail "$label: catalog kept the previous policy: $(<"$TEST_ROOT/$label.err")"
  fi
  grep -Eq '^/blog[[:space:]]+blog[[:space:]]+pc[[:space:]]+static' "$TEST_ROOT/$label.out" ||
    fail "$label: the route is missing from the listing: $(<"$TEST_ROOT/$label.out") $(<"$TEST_ROOT/$label.err")"
}

for tool in curl go python3 ssh-keygen; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"
done

mkdir -p "$TEST_ROOT/bin" "$ORIGIN_STATE" "$ORIGIN_HOME/site" "$ORIGIN_CONFIG" "$CLIENT_STATE" "$CLIENT_CONFIG"
ln -s "$REPO_ROOT/integration/helpers/fake_tailscale" "$TEST_ROOT/bin/tailscale"
printf 'DOMAIN_POLICY_MARKER' >"$ORIGIN_HOME/site/index.html"
cp "$MESH_CONFIG_DIR/domains.json" "$ORIGIN_CONFIG/domains.json"
cp "$MESH_CONFIG_DIR/domains.json" "$CLIENT_CONFIG/domains.json"
grep -Fq '"old.test"' "$CLIENT_CONFIG/domains.json" || fail "fixture policy lost its alias"

if [[ -z ${MESH_INTEGRATION_BINARY:-} ]]; then
  (cd "$REPO_ROOT" && go build -tags mesh_integration -o "$MESH_INTEGRATION" ./cmd/mesh) || fail "build tagged Mesh binary"
fi

ssh-keygen -q -t ed25519 -N "" -C "" -f "$ORIGIN_STATE/identity.key" >/dev/null 2>&1 || fail "generate daemon identity"
rm -f "$ORIGIN_STATE/identity.key.pub"
chmod 0600 "$ORIGIN_STATE/identity.key"
ORIGIN_ID=$(identity_id "$ORIGIN_STATE/identity.key") || fail "derive origin identity"
CLIENT_ID=$(env MESH_STATE_DIR="$CLIENT_STATE" MESH_CONFIG_DIR="$CLIENT_CONFIG" "$MESH_INTEGRATION" device identity --json |
  python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])') || fail "create fixture client"
env MESH_STATE_DIR="$ORIGIN_STATE" MESH_CONFIG_DIR="$ORIGIN_CONFIG" "$MESH_INTEGRATION" device approve --allow-root -- "$CLIENT_ID" >/dev/null ||
  fail "approve fixture client"
read -ra PORTS <<<"${MESH_INTEGRATION_PORTS:?fixture owner did not reserve ports}"
CONTROL_PORT=${PORTS[0]}

ORIGIN_STATUS="$TEST_ROOT/origin-status.json"
python3 - "$ORIGIN_STATUS" "$CLIENT_CONFIG/hosts.json" "$ORIGIN_ID" "$CONTROL_PORT" <<'PY'
import json, os, sys
status_path, hosts_path, origin_id, control_port = sys.argv[1:]
name, address = "pc.fixture.test", "127.0.0.11"
with open(status_path, "w") as output:
    json.dump({"BackendState": "Running", "Self": {"DNSName": name + ".", "TailscaleIPs": [address], "Online": True}, "Peer": {}}, output)
with open(hosts_path, "w") as output:
    json.dump({"version": 1, "hosts": [{"id": origin_id, "meshIdentity": origin_id, "tailscaleName": name,
               "addresses": [address], "endpoint": f"ws://{address}:{control_port}/mesh"}]}, output)
os.chmod(hosts_path, 0o600)
PY

cp "$CLIENT_CONFIG/hosts.json" "$ORIGIN_CONFIG/hosts.json"
CLI=(env "MESH_STATE_DIR=$CLIENT_STATE" "MESH_CONFIG_DIR=$CLIENT_CONFIG" NO_COLOR=1 "$MESH_INTEGRATION")
# A command on the daemon's host shares its state directory and catalog.
ORIGIN_CLI=(env "HOME=$ORIGIN_HOME" "MESH_STATE_DIR=$ORIGIN_STATE" "MESH_CONFIG_DIR=$ORIGIN_CONFIG"
  "MESH_FAKE_TAILSCALE_STATUS=$ORIGIN_STATUS" "PATH=$TEST_ROOT/bin:$PATH" NO_COLOR=1 "$MESH_INTEGRATION")

start_origin "$TEST_ROOT/origin.log"
"${CLI[@]}" ls --all --timeout 1s >/dev/null 2>&1 || fail "adopt origin declaration"
"${CLI[@]}" serve pc ./site --at /blog >"$TEST_ROOT/serve.out" 2>"$TEST_ROOT/serve.err" ||
  fail "publish static route: $(<"$TEST_ROOT/serve.err")"
expect_listed client-before "${CLI[@]}"
# Any catalog read on the daemon's host pins the catalog to the current policy.
"${ORIGIN_CLI[@]}" serve ls --timeout 1s >/dev/null 2>&1 || true
CLIENT_GENERATION=$(catalog_generation "$CLIENT_STATE") || fail "client catalog was not seeded"
ORIGIN_GENERATION=$(catalog_generation "$ORIGIN_STATE") || fail "origin catalog was not seeded"

# The client adds an alias between commands. Help publishes nothing.
printf '%s\n' "$EDITED" >"$CLIENT_CONFIG/domains.json"
"${CLI[@]}" serve ls --help >/dev/null 2>&1 || fail "serve ls --help failed after an edit"
[ "$(catalog_generation "$CLIENT_STATE")" = "$CLIENT_GENERATION" ] || fail "serve ls --help published a generation"
expect_listed client-edited "${CLI[@]}"
expect_listed client-edited-again "${CLI[@]}"
[ "$(catalog_generation "$CLIENT_STATE")" = $((CLIENT_GENERATION + 1)) ] || fail "the client edit did not open one generation"

# The origin adds the same alias and restarts; its daemon opens the generation.
stop_origin
printf '%s\n' "$EDITED" >"$ORIGIN_CONFIG/domains.json"
# Startup accepts a world-readable policy file; publication must accept it too.
chmod 0644 "$ORIGIN_CONFIG/domains.json"
start_origin "$TEST_ROOT/origin-restarted.log"
[ "$(catalog_generation "$ORIGIN_STATE")" = $((ORIGIN_GENERATION + 1)) ] || fail "the restarted daemon did not open a generation"
[ "$(curl --noproxy '*' --silent --max-time 2 "http://127.0.0.11:$CONTROL_PORT/blog/")" = DOMAIN_POLICY_MARKER ] ||
  fail "the restarted origin did not restore the route"
expect_listed client-after-restart "${CLI[@]}"

echo "PASS: an edited domain policy keeps client service listings and advances the restarted daemon's catalog"
