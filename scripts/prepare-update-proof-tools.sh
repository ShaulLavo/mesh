#!/usr/bin/env bash
set -euo pipefail
if [[ $# -lt 2 || $# -gt 3 ]]; then
  echo 'usage: prepare-update-proof-tools.sh OUTPUT VERSION [FINAL-ARCHIVE]' >&2
  exit 2
fi
output=$(python3 -c 'from pathlib import Path; import sys; print(Path(sys.argv[1]).resolve())' "$1")
version=$2
repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
mkdir -p "$output"
python3 "$repo_root/scripts/fixtures/noindex_paths.py" "$output"
cd "$repo_root"
source_commit=$(git -C "$MESH_BRIDGE_CHECKOUT" rev-parse HEAD)
test "$source_commit" = "$MESH_BRIDGE_SOURCE"
test "$(git rev-parse HEAD)" = "$MESH_LEGACY_TOOL_SHA"
if [[ -n $(git -C "$MESH_BRIDGE_CHECKOUT" status --porcelain) ]]; then
  echo 'native proof preparation requires a clean checkout' >&2
  exit 1
fi
if [[ $# == 3 ]]; then
  tar -xzf "$3" -C "$output" mesh
  mv "$output/mesh" "$output/candidate"
else
  CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -buildid= -X github.com/shaul/mesh/internal/release.Version=$version" -o "$output/candidate" ./cmd/mesh
fi
chmod 0755 "$output/candidate"
python3 scripts/fixtures/release_transition.py startup-overlay "$MESH_BRIDGE_CHECKOUT" "$output/startup-overlay"
(
  cd "$MESH_BRIDGE_CHECKOUT"
  CGO_ENABLED=0 go build -trimpath -overlay "$output/startup-overlay/overlay.json" \
    -ldflags "-s -w -buildid= -X github.com/shaul/mesh/internal/release.Version=$version" \
    -o "$output/startup-fault-candidate" ./cmd/mesh
)
for tool in boundary worker-probe legacy-helper; do
  test -x "$output/$tool"
done
python3 scripts/fixtures/release_transition.py startup-identity "$output/candidate" "$output/candidate" "$output/startup-fault-candidate"
python3 scripts/record-update-preparation.py "$output" "$source_commit"
