#!/usr/bin/env bash

# The socket can exist before startup finishes or survive a previous daemon.
# Require a reply from this fixture's catalog, including after a restart.
wait_for_fixture_daemon() {
  local pid=$1 deadline=$((SECONDS + 30)) remaining
  while kill -0 "$pid" 2>/dev/null; do
    remaining=$((deadline - SECONDS))
    (( remaining > 0 )) || return 1
    if [[ -S $MESH_STATE_DIR/daemon.sock ]] &&
      timeout --kill-after=1s "${remaining}s" "$MESH" ls --daemon --timeout "${remaining}s" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.05
  done
  return 1
}
