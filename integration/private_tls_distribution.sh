#!/usr/bin/env bash
source "$(dirname -- "${BASH_SOURCE[0]}")/helpers/isolate.sh" || exit 1
# Native private TLS verifies Tailscale Serve PROXY ingress, keeps staging
# non-advertising, serves private machine names and custom domains on one
# listener, and rejects terminal upgrades on the HTTPS surface.
if [[ $(uname -s) != Linux ]]; then
  echo "SKIP: private PROXY ingress requires Linux socket UID authentication"
  exit 0
fi
set -uo pipefail

REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
MESH_BIN=${MESH_INTEGRATION_BINARY:-$PWD/mesh-integration-tls}
if [ -z "${MESH_INTEGRATION_BINARY:-}" ]; then
  (cd "$REPO_ROOT" && go build -tags mesh_integration -o "$MESH_BIN" ./cmd/mesh) || { echo "FAIL: build" >&2; exit 1; }
fi
for tool in openssl python3 curl; do
  command -v "$tool" >/dev/null 2>&1 || { echo "FAIL: $tool is required" >&2; exit 1; }
done

TEST_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/mesh-private-tls.XXXXXX")
export MESH_STATE_DIR="$TEST_ROOT/state"
PRIVATE_NAME=pc.mesh.mesh.test
DAEMON_PID=""

cleanup() {
  if [ -n "$DAEMON_PID" ]; then
    kill "$DAEMON_PID" 2>/dev/null || true
    wait "$DAEMON_PID" 2>/dev/null || true
  fi
  [ -n "${MESH_INTEGRATION_BINARY:-}" ] || rm -f -- "$MESH_BIN"
  rm -rf -- "$TEST_ROOT"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; [ ! -f "$TEST_ROOT/daemon.log" ] || tail -20 "$TEST_ROOT/daemon.log" >&2; exit 1; }

wait_for_socket() {
  for _ in $(seq 200); do
    kill -0 "$DAEMON_PID" 2>/dev/null || return 1
    if host_private_name >/dev/null 2>&1 \
      && python3 -c 'import socket,sys; socket.create_connection(("127.0.0.1", int(sys.argv[1])), 0.2).close()' "$HTTPS_PORT" 2>/dev/null; then
      return 0
    fi
    sleep 0.05
  done
  return 1
}

create_certificate() {
  local serial=$1 certificate=$2 private_key=$3
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -sha256 -nodes -days 30 \
    -set_serial "$serial" -subj '/CN=*.mesh.mesh.test' \
    -addext 'subjectAltName=DNS:*.mesh.mesh.test,DNS:fregat.old.test' \
    -keyout "$private_key" -out "$certificate" >/dev/null 2>&1 || fail "generate certificate $serial"
}

upsert_service() {
  python3 "$REPO_ROOT/integration/helpers/mesh_control.py" upsert \
    "$MESH_STATE_DIR/daemon.sock" site static "$SITE_ROOT" >/dev/null
}

host_private_name() {
  python3 - "$MESH_STATE_DIR/daemon.sock" <<'PY'
import sys
from mesh_control import round_trip
reply = round_trip(sys.argv[1], {"type": "host.info", "requestId": "private-name-check"})
if reply.get("type") != "host.info.result":
    raise SystemExit(f"unexpected reply: {reply!r}")
print(reply.get("host", {}).get("privateName", ""))
PY
}

mkdir -p "$MESH_STATE_DIR" "$TEST_ROOT/bin" "$TEST_ROOT/site"
SITE_ROOT="$TEST_ROOT/site"
printf PRIVATE_TLS_MARKER >"$SITE_ROOT/index.html"

TOKEN_FILE="$TEST_ROOT/cf.token"
printf 'integration-token\n' >"$TOKEN_FILE"
chmod 0600 "$TOKEN_FILE"

cat >"$TEST_ROOT/tls-staging.json" <<JSON
{
  "environment": "staging",
  "email": "integration@mesh.test",
  "acceptTerms": true,
  "sans": ["*.mesh.mesh.test", "fregat.old.test"],
  "privateNames": ["$PRIVATE_NAME"],
  "zones": [
    {"domain": "mesh.test", "tokenFile": "$TOKEN_FILE"},
    {"domain": "old.test", "tokenFile": "$TOKEN_FILE"}
  ]
}
JSON

cat >"$TEST_ROOT/tls-live.json" <<JSON
{
  "environment": "live",
  "email": "integration@mesh.test",
  "acceptTerms": true,
  "sans": ["*.mesh.mesh.test", "fregat.old.test"],
  "privateNames": ["$PRIVATE_NAME"],
  "zones": [
    {"domain": "mesh.test", "tokenFile": "$TOKEN_FILE"},
    {"domain": "old.test", "tokenFile": "$TOKEN_FILE"}
  ]
}
JSON

HTTPS_PORT=${MESH_INTEGRATION_PORTS:?fixture owner did not reserve a port}
TAILSCALE_STATUS="$TEST_ROOT/tailscale-serve.json"
cat >"$TEST_ROOT/bin/tailscale" <<'SH'
#!/bin/sh
if [ "$*" != "serve status --json" ]; then
  echo "unexpected tailscale arguments: $*" >&2
  exit 2
fi
exec /bin/cat "$MESH_TEST_TAILSCALE_STATUS"
SH
chmod 0700 "$TEST_ROOT/bin/tailscale"
export MESH_TEST_TAILSCALE_STATUS="$TAILSCALE_STATUS"
export PATH="$TEST_ROOT/bin:$PATH"
export PYTHONPATH="$REPO_ROOT/integration/helpers"

create_certificate 101 "$TEST_ROOT/live-one.crt" "$TEST_ROOT/live-one.key"

# Missing Tailscale Serve forward must be refused with clear remediation.
printf '{}\n' >"$TAILSCALE_STATUS"
if MESH_INTEGRATION_TLS_CERT="$TEST_ROOT/live-one.crt" MESH_INTEGRATION_TLS_KEY="$TEST_ROOT/live-one.key" \
  "$MESH_BIN" daemon --tailscale-serve-proxy-protocol --https-port "$HTTPS_PORT" --tls-config "$TEST_ROOT/tls-live.json" >"$TEST_ROOT/missing-forward.log" 2>&1; then
  fail "daemon accepted private HTTPS without a Tailscale Serve forward"
fi
REMEDIATION="tailscale serve --bg --yes --tcp=443 tcp://127.0.0.1:$HTTPS_PORT"
MISSING_FORWARD_DIAGNOSTIC=$(tr '\n' ' ' <"$TEST_ROOT/missing-forward.log" | tr -s ' ')
grep -F "$REMEDIATION" <<<"$MISSING_FORWARD_DIAGNOSTIC" >/dev/null ||
  fail "missing-forward diagnostic omitted $REMEDIATION: $(<"$TEST_ROOT/missing-forward.log")"

# Staging must stay non-advertising for live private names.
printf '{"TCP":{"443":{"TCPForward":"127.0.0.1:%s","ProxyProtocol":1}}}\n' "$HTTPS_PORT" >"$TAILSCALE_STATUS"
MESH_INTEGRATION_TLS_CERT="$TEST_ROOT/live-one.crt" MESH_INTEGRATION_TLS_KEY="$TEST_ROOT/live-one.key" \
  "$MESH_BIN" daemon --tailscale-serve-proxy-protocol --https-port "$HTTPS_PORT" --tls-config "$TEST_ROOT/tls-staging.json" >"$TEST_ROOT/staging.log" 2>&1 &
DAEMON_PID=$!
wait_for_socket || fail "staging daemon did not start: $(<"$TEST_ROOT/staging.log")"
STAGING_PRIVATE_NAME=$(host_private_name) || fail "query host.info in staging"
[ -z "$STAGING_PRIVATE_NAME" ] || fail "staging exposed private name $STAGING_PRIVATE_NAME"
kill "$DAEMON_PID" || true
wait "$DAEMON_PID" || true
DAEMON_PID=""

# Live environment advertises private name after ingress verification and serves HTTPS services.
MESH_INTEGRATION_TLS_CERT="$TEST_ROOT/live-one.crt" MESH_INTEGRATION_TLS_KEY="$TEST_ROOT/live-one.key" \
  "$MESH_BIN" daemon --tailscale-serve-proxy-protocol --https-port "$HTTPS_PORT" --tls-config "$TEST_ROOT/tls-live.json" >"$TEST_ROOT/daemon.log" 2>&1 &
DAEMON_PID=$!
wait_for_socket || fail "live daemon did not start: $(<"$TEST_ROOT/daemon.log")"
upsert_service || fail "service upsert"
LIVE_PRIVATE_NAME=""
for _ in $(seq 100); do
  LIVE_PRIVATE_NAME=$(host_private_name) || fail "query host.info in live"
  [ -n "$LIVE_PRIVATE_NAME" ] && break
  sleep 0.05
done
[ "$LIVE_PRIVATE_NAME" = "$PRIVATE_NAME" ] || fail "verified private name was $LIVE_PRIVATE_NAME"
BODY=$(curl --haproxy-clientip 100.64.0.9 --noproxy '*' --fail --silent --max-time 2 --cacert "$TEST_ROOT/live-one.crt" \
  --resolve "$PRIVATE_NAME:$HTTPS_PORT:127.0.0.1" "https://$PRIVATE_NAME:$HTTPS_PORT/site/") || fail "HTTPS service request"
[ "$BODY" = PRIVATE_TLS_MARKER ] || fail "HTTPS service body was $BODY"
TERMINAL_STATUS=$(curl --haproxy-clientip 100.64.0.9 --noproxy '*' --silent --max-time 2 --cacert "$TEST_ROOT/live-one.crt" \
  --resolve "$PRIVATE_NAME:$HTTPS_PORT:127.0.0.1" \
  --header 'Connection: Upgrade' --header 'Upgrade: websocket' \
  --output /dev/null --write-out '%{http_code}' "https://$PRIVATE_NAME:$HTTPS_PORT/mesh") || fail "HTTPS terminal isolation request"
[ "$TERMINAL_STATUS" = 404 ] || fail "HTTPS /mesh returned $TERMINAL_STATUS instead of service-only 404"

echo "PASS: native private TLS verifies Tailscale PROXY ingress, keeps staging non-advertising, serves HTTPS routes, and isolates /mesh"
