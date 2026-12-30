# Finds out whether somebody is logged in on this Mac's screen.
# scripts/install.sh holds a copy of everything below the first empty line.
# shellcheck shell=sh
# shellcheck disable=SC2034 # the caller reads login_problem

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
