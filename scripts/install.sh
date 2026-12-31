#!/bin/sh
# Install a checksum-verified Mesh release and its per-user daemon service.
set -eu

repository_url=https://github.com/ShaulLavo/mesh

fail() {
	printf 'mesh installer: %s\n' "$1" >&2
	exit 1
}

need() {
	command -v "$1" >/dev/null 2>&1 || fail "$1 is required"
}

sha256_file() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1}'
		return
	fi
	if command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | awk '{print $1}'
		return
	fi
	fail "sha256sum or shasum is required"
}

verify_checksum() {
	file=$1
	want=$2
	label=$3
	got=$(sha256_file "$file")
	[ "$got" = "$want" ] || fail "$label checksum mismatch: got $got, want $want"
}

download() {
	url=$1
	destination=$2
	title=$3
	if [ "${MESH_INSTALL_YES:-0}" = 1 ]; then
		curl -fL --retry 3 --proto '=https' --proto-redir '=https' --tlsv1.2 -o "$destination" "$url"
	else
		gum spin --title "$title" -- \
			curl -fL --retry 3 --proto '=https' --proto-redir '=https' --tlsv1.2 -o "$destination" "$url"
	fi
}

detect_target() {
	case $(uname -s) in
		Linux) target_os=linux ;;
		Darwin) target_os=darwin ;;
		*) fail "only Linux and macOS are supported" ;;
	esac
	case $(uname -m) in
		x86_64 | amd64) target_arch=amd64 ;;
		aarch64 | arm64) target_arch=arm64 ;;
		*) fail "unsupported architecture $(uname -m)" ;;
	esac
	if [ "$target_os/$target_arch" = darwin/amd64 ]; then
		fail "macOS releases require Apple silicon (arm64)"
	fi
}

# scripts/install/login.sh holds the same function for the other installers.
#
# launchd runs Mesh in the domain of the login on the Mac's screen. It refuses the
# service file in the user domain, which needs no such login.
#
# launchctl exits with 112 when that domain does not exist, and with 125 for root,
# who has none. Any other failure says nothing about the login.
gui_login_missing() {
	gui_login_uid=$(id -u) || return 1
	gui_login_status=0
	launchctl print "gui/$gui_login_uid" </dev/null >/dev/null 2>&1 || gui_login_status=$?
	case $gui_login_status:$gui_login_uid in
		112:* | 125:0) ;;
		*) return 1 ;;
	esac
	login_problem="nobody is logged in as $(id -un) on this Mac's screen, and Mesh runs only during such a login; log in there and install again as that user, without sudo (Mesh was not changed)"
}

check_service_login() {
	if [ "$target_os" = darwin ] && [ "${MESH_SKIP_SERVICE:-0}" != 1 ] && gui_login_missing; then
		fail "$login_problem"
	fi
}

resolve_version() {
	if [ -n "${MESH_VERSION:-}" ]; then
		version=$MESH_VERSION
	else
		latest_url=$(curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 -o /dev/null \
			-w '%{url_effective}' "$repository_url/releases/latest") ||
			fail "cannot resolve the latest Mesh release"
		version=${latest_url##*/}
	fi
	case $version in
		*[!A-Za-z0-9._-]* | '') fail "invalid release version $version" ;;
	esac
}

copy_or_download_release() {
	if [ -n "${MESH_RELEASE_DIR:-}" ]; then
		cp "$MESH_RELEASE_DIR/checksums.txt" "$checksums"
		cp "$MESH_RELEASE_DIR/$archive_name" "$archive"
		return
	fi
	release_url=$repository_url/releases/download/$version
	download "$release_url/checksums.txt" "$checksums" "Downloading Mesh checksums"
	download "$release_url/$archive_name" "$archive" "Downloading $archive_name"
}

fetch_service_file() {
	if [ -n "${MESH_SERVICE_ASSET_DIR:-}" ]; then
		cp "$MESH_SERVICE_ASSET_DIR/$1" "$2"
		return
	fi
	asset_root=https://raw.githubusercontent.com/ShaulLavo/mesh/$version/scripts/install/assets
	download "$asset_root/$1" "$2" "Downloading $1"
}

fetch_service_asset() {
	service_asset_name=$1
	service_asset=$2
	fetch_service_file "$service_asset_name" "$service_asset"
	service_checksum_count=$(awk -v file="$service_asset_name" '$2 == file { count++ } END { print count + 0 }' "$service_checksums")
	[ "$service_checksum_count" -eq 1 ] || fail "service checksums do not name exactly one $service_asset_name"
	service_asset_checksum=$(awk -v file="$service_asset_name" '$2 == file { print $1 }' "$service_checksums")
	[ "${#service_asset_checksum}" -eq 64 ] || fail "service checksums contain an invalid checksum for $service_asset_name"
	case $service_asset_checksum in
		*[!0-9a-fA-F]* | '') fail "service checksums contain an invalid checksum for $service_asset_name" ;;
	esac
	verify_checksum "$service_asset" "$service_asset_checksum" "$service_asset_name"
}

render_service() {
	asset=$1
	destination=$2
	if [ "$target_os" = linux ]; then
		sed \
			-e "s|@MESH_BINARY@|$binary_path|g" \
			-e "s|@MESH_BINARY_DIR@|$binary_dir|g" \
			-e 's|@MESH_PORT@|7337|g' \
			-e 's|@MESH_SSH_PORT@|2222|g' \
			-e 's|@MESH_WEBSOCKET_PATH@|/mesh|g' \
			"$asset" >"$destination"
	else
		sed \
			-e "s|@MESH_BINARY@|$binary_path|g" \
			-e "s|@MESH_BINARY_DIR@|$binary_dir|g" \
			-e 's|@MESH_PORT@|7337|g' \
			-e 's|@MESH_SSH_PORT@|2222|g' \
			-e 's|@MESH_WEBSOCKET_PATH@|/mesh|g' \
			-e 's|@MESH_STDOUT@|${HOME}/.local/state/mesh/daemon.log|g' \
			-e 's|@MESH_STDERR@|${HOME}/.local/state/mesh/daemon.err.log|g' \
			"$asset" >"$destination"
	fi
	if grep -q '@MESH_' "$destination"; then
		fail "service asset contains an unresolved template token"
	fi
}

[ -n "${HOME:-}" ] || fail "HOME is not set"
detect_target
check_service_login
need awk
need cmp
need curl
need grep
need install
need sed
need tar
if [ "${MESH_INSTALL_YES:-0}" != 1 ]; then
	need gum
	case $(gum --version 2>/dev/null) in
		*v2.* | *" 2."*) ;;
		*) fail "Gum v2 is required (https://github.com/charmbracelet/gum)" ;;
	esac
	if ! gum confirm "Install Mesh and start its user daemon?" </dev/tty; then
		fail "cancelled"
	fi
fi

resolve_version
binary_dir=${MESH_BIN_DIR:-$HOME/.local/bin}
if [ "${MESH_SKIP_SERVICE:-0}" != 1 ] && [ "$binary_dir" != "$HOME/.local/bin" ]; then
	fail 'the Mesh service uses ~/.local/bin/mesh. Set MESH_SKIP_SERVICE=1 to install only a command in MESH_BIN_DIR.'
fi
case $binary_dir in
	/*) ;;
	*) fail "binary directory must be an absolute path" ;;
esac
case $binary_dir in
	*[!A-Za-z0-9_./-]*) fail "binary directory contains a character unsupported by service files" ;;
esac
binary_path=$binary_dir/mesh
archive_name=mesh_${target_os}_${target_arch}.tar.gz
work_dir=$(mktemp -d "${TMPDIR:-/tmp}/mesh-install.XXXXXX")
cleanup() {
	rm -rf -- "$work_dir"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
archive=$work_dir/$archive_name
checksums=$work_dir/checksums.txt
copy_or_download_release

checksum_count=$(awk -v file="$archive_name" '$2 == file { count++ } END { print count + 0 }' "$checksums")
[ "$checksum_count" -eq 1 ] || fail "checksums.txt does not name exactly one $archive_name"
archive_checksum=$(awk -v file="$archive_name" '$2 == file { print $1 }' "$checksums")
[ "${#archive_checksum}" -eq 64 ] || fail "checksums.txt contains an invalid checksum for $archive_name"
case $archive_checksum in
	*[!0-9a-fA-F]* | '')
		fail "checksums.txt contains an invalid checksum for $archive_name"
		;;
esac
verify_checksum "$archive" "$archive_checksum" "$archive_name"

archive_entries=$(tar -tzf "$archive") || fail "cannot read $archive_name"
[ "$archive_entries" = mesh ] || fail "$archive_name must contain exactly one file named mesh"
tar -xzf "$archive" -C "$work_dir"
extracted_binary=$work_dir/mesh
[ -f "$extracted_binary" ] && [ ! -L "$extracted_binary" ] || fail "$archive_name does not contain a regular mesh binary"

launchd_script=
if [ "${MESH_SKIP_SERVICE:-0}" != 1 ]; then
	service_checksums=$work_dir/service-checksums.txt
	fetch_service_file checksums.txt "$service_checksums"
	service_template=$work_dir/service-template
	if [ "$target_os" = linux ]; then
		fetch_service_asset mesh.service "$service_template"
	else
		fetch_service_asset dev.shaulavo.mesh.plist "$service_template"
		launchd_script=$work_dir/launchd.sh
		fetch_service_asset launchd.sh "$launchd_script"
	fi
	rendered_service=$work_dir/rendered-service
	render_service "$service_template" "$rendered_service"
fi

# The login can end during confirmation or download. Check before install-locked
# can create the binary directory or its lock file.
check_service_login

# Pass the verified archive's executable the installer body on stdin so it can
# keep the kernel lock in the shell through activation.
"$extracted_binary" install-locked "$binary_path" "" "" \
	"$binary_dir" "$binary_path" "$extracted_binary" "${rendered_service:-}" "$target_os" "$version" "$target_arch" "$launchd_script" <<'MESH_INSTALL'
set -eu

binary_dir=$1 binary_path=$2 extracted_binary=$3 rendered_service=$4 target_os=$5 version=$6 target_arch=$7 launchd_script=$8

fail() {
	printf 'mesh installer: %s\n' "$1" >&2
	exit 1
}

need() {
	command -v "$1" >/dev/null 2>&1 || fail "$1 is required"
}

prepare_activation() {
	state_dir=$HOME/.local/state/mesh
	activation_pending=$state_dir/activation.pending
	mkdir -p "$state_dir"
	chmod 0700 "$state_dir"
	if [ -f "$activation_pending" ]; then
		activation_required=1
	fi
}

mark_activation_pending() {
	if [ "${MESH_SKIP_SERVICE:-0}" = 1 ]; then
		# A client upgrade can replace the executable of an installed service.
		[ "$binary_dir" -ef "$HOME/.local/bin" ] || return 0
		[ -f "$service_path" ] || return 0
		prepare_activation
	fi
	if [ "$activation_required" -eq 0 ]; then
		: >"$activation_pending" || fail "cannot mark the service activation pending"
		activation_required=1
	fi
}

clear_activation_pending() {
	rm -f "$activation_pending" || fail "cannot clear the service activation marker"
}

install_binary() {
	if [ ! -d "$binary_dir" ]; then
		mkdir -p "$binary_dir"
		if [ -z "${MESH_BIN_DIR:-}" ]; then
			chmod 0700 "$binary_dir"
		fi
	fi
	if [ -f "$binary_path" ] && cmp -s "$extracted_binary" "$binary_path"; then
		binary_changed=0
		return
	fi
	mark_activation_pending
	binary_tmp=$binary_dir/.mesh.$$
	install -m 0755 "$extracted_binary" "$binary_tmp"
	mv -f "$binary_tmp" "$binary_path"
	binary_changed=1
}

install_systemd_service() {
	need systemctl
	need loginctl
	user=$(id -un)
	linger=$(loginctl show-user "$user" --property=Linger --value 2>/dev/null || true)
	if [ "$linger" != yes ]; then
		loginctl enable-linger "$user" >/dev/null 2>&1 ||
			fail "cannot enable user lingering; run: loginctl enable-linger $user"
	fi
	mkdir -p "$service_dir"
	chmod 0700 "$service_dir"
	if [ ! -f "$service_path" ] || ! cmp -s "$rendered_service" "$service_path"; then
		mark_activation_pending
		unit_tmp=$service_dir/.mesh.service.$$
		install -m 0644 "$rendered_service" "$unit_tmp"
		mv -f "$unit_tmp" "$service_path"
	fi
	if [ "$activation_required" -eq 1 ]; then
		systemctl --user daemon-reload >/dev/null
	fi
	systemctl --user enable mesh.service >/dev/null
	if systemctl --user is-active --quiet mesh.service; then
		if [ "$activation_required" -eq 1 ]; then
			systemctl --user restart mesh.service >/dev/null
		fi
	else
		systemctl --user start mesh.service >/dev/null
	fi
	systemctl --user is-active --quiet mesh.service || fail "mesh.service did not start"
	clear_activation_pending
}

activation_failed() {
	fail "$1"
}

install_launchd_service() {
	need launchctl
	uid=$(id -u)
	mkdir -p "$HOME/.local/state/mesh" "$service_dir"
	chmod 0700 "$HOME/.local/state/mesh" "$service_dir"
	if [ ! -f "$service_path" ] || ! cmp -s "$rendered_service" "$service_path"; then
		reload_required=1
		mark_activation_pending
		plist_tmp=$service_dir/.dev.shaulavo.mesh.plist.$$
		install -m 0644 "$rendered_service" "$plist_tmp"
		mv -f "$plist_tmp" "$service_path"
	fi
	activate_launchd_service "$uid" "$service_path" "$reload_required"
}

if [ "$target_os" = linux ]; then
	service_dir=$HOME/.config/systemd/user
	service_path=$service_dir/mesh.service
else
	service_dir=$HOME/Library/LaunchAgents
	service_path=$service_dir/dev.shaulavo.mesh.plist
fi

activation_required=0
if [ "${MESH_SKIP_SERVICE:-0}" != 1 ]; then
	prepare_activation
fi
# A previous failure may have published a plist that launchd has not loaded yet.
reload_required=$activation_required
if [ -n "$launchd_script" ]; then
	. "$launchd_script"
fi

install_binary
if [ "${MESH_SKIP_SERVICE:-0}" != 1 ]; then
	if [ "$target_os" = linux ]; then
		install_systemd_service
	else
		install_launchd_service
	fi
fi

if [ "$binary_changed" -eq 1 ] || [ "$activation_required" -eq 1 ]; then
	result=installed
else
	result=unchanged
fi
"$binary_path" daemon installation-check >&2
printf 'Mesh %s (%s/%s) %s at %s\n' "$version" "$target_os" "$target_arch" "$result" "$binary_path"
MESH_INSTALL
