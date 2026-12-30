#!/bin/sh
set -eu

fail() {
	printf 'MESH_BOOTSTRAP_ERROR=%s\n%s\n' "$1" "$2" >&2
	exit 1
}

if [ "$#" -lt 6 ]; then
	fail service_install "macOS installer requires binary, control port, SSH port, WebSocket path, authorized key, service asset, and optional controller IDs"
fi

source_binary=$1
daemon_port=$2
ssh_port=$3
websocket_path=$4
authorized_key_b64=$5
service_b64=$6
shift 6

# An empty source binary means the adopter checked the digest and skipped the
# upload; there is nothing staged to clean up.
if [ -n "$source_binary" ]; then
	trap 'rm -f -- "$source_binary"' EXIT HUP INT TERM
fi

[ -n "${HOME:-}" ] || fail service_install "HOME is not set"
command -v launchctl >/dev/null 2>&1 || fail service_install "launchctl is not installed"

remote_uid=$(id -u) || fail service_install "cannot determine the remote user ID"
# install.go puts login.sh and assets/launchd.sh in front of this script. Its callers
# have already checked the login, but it can end while they prepare the host.
# shellcheck disable=SC2154 # login.sh sets login_problem
if gui_login_missing; then
	fail no_gui_login "$login_problem"
fi
state_dir=$HOME/.local/state/mesh
binary_dir=$HOME/.local/bin
agent_dir=$HOME/Library/LaunchAgents
binary_path=$binary_dir/mesh
plist_path=$agent_dir/dev.shaulavo.mesh.plist
activation_pending=$state_dir/activation.pending

umask 077
mkdir -p "$state_dir" "$binary_dir" "$agent_dir"
chmod 0700 "$state_dir" "$binary_dir" "$agent_dir"

if [ -f "$activation_pending" ]; then
	activation_required=1
	changed=1
else
	activation_required=0
	changed=0
fi
# A previous failure may have published a plist that launchd has not loaded yet.
reload_required=$activation_required
mark_activation_pending() {
	if [ "$activation_required" -eq 0 ]; then
		: >"$activation_pending" || fail service_install "cannot mark the service activation pending"
		activation_required=1
	fi
}
clear_activation_pending() {
	rm -f "$activation_pending" || fail service_install "cannot clear the service activation marker"
}
if [ -z "$source_binary" ]; then
	[ -x "$binary_path" ] ||
		fail service_install "the upload was skipped but $binary_path is missing"
elif [ ! -f "$binary_path" ] || ! cmp -s "$source_binary" "$binary_path"; then
	binary_tmp=$binary_dir/.mesh.$$
	install -m 0755 "$source_binary" "$binary_tmp" || fail service_install "cannot install $binary_path"
	mark_activation_pending
	mv -f "$binary_tmp" "$binary_path" || fail service_install "cannot publish $binary_path"
	changed=1
fi

if authorized_key=$(printf '%s' "$authorized_key_b64" | base64 -d 2>/dev/null); then
	:
elif authorized_key=$(printf '%s' "$authorized_key_b64" | base64 -D 2>/dev/null); then
	:
else
	fail service_install "cannot decode the adopter public key"
fi
approve_device() {
	approval_failure=$1
	shift
	approval_result=$(MESH_STATE_DIR="$state_dir" "$binary_path" device approve --allow-root --json "$@") ||
		fail service_install "$approval_failure"
	case "$approval_result" in
		'{"changed":true}') mark_activation_pending; changed=1 ;;
		'{"changed":false}') ;;
		*) fail service_install "device approval returned an invalid change result" ;;
	esac
}
approve_device "cannot approve the adopter device key" --public-key -- "$authorized_key"
for controller in "$@"; do
	approve_device "cannot approve the selected controller key" -- "$controller"
done

plist_tmp=$agent_dir/.dev.shaulavo.mesh.plist.$$
if printf '%s' "$service_b64" | base64 -d >"$plist_tmp" 2>/dev/null; then
	:
elif printf '%s' "$service_b64" | base64 -D >"$plist_tmp" 2>/dev/null; then
	:
else
	fail service_install "cannot decode the launchd service asset"
fi
grep -Fq -- "--tailnet-port=$daemon_port --ssh-port=$ssh_port --websocket-path=$websocket_path" "$plist_tmp" ||
	fail service_install "launchd service does not match the requested daemon endpoint"
grep -Fq '<key>AbandonProcessGroup</key>' "$plist_tmp" ||
	fail service_install "launchd service would stop detached session workers"
chmod 0644 "$plist_tmp"
if [ ! -f "$plist_path" ] || ! cmp -s "$plist_tmp" "$plist_path"; then
	reload_required=1
	mark_activation_pending
	mv -f "$plist_tmp" "$plist_path"
	changed=1
else
	rm -f "$plist_tmp"
fi

activation_failed() {
	fail service_install "$1"
}
activate_launchd_service "$remote_uid" "$plist_path" "$reload_required"
# shellcheck disable=SC2154 # launchd.sh sets activation_changed
if [ "$activation_changed" -eq 1 ]; then
	changed=1
fi

if [ "$changed" -eq 1 ]; then
	printf 'MESH_INSTALL_RESULT=configured\n'
else
	printf 'MESH_INSTALL_RESULT=unchanged\n'
fi
