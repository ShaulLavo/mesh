# Loads the Mesh launchd job for scripts/install.sh and scripts/install/darwin.sh.
# install.Command runs it with bash in POSIX mode.
# The caller defines activation_failed MESSAGE, which must exit,
# mark_activation_pending, which sets activation_required to 1, and
# clear_activation_pending.
#
# shellcheck shell=sh
# shellcheck disable=SC2034,SC2154 # activation_required and activation_changed are shared with the caller

# The switch must outlast a slow stop, because running out leaves Mesh unloaded.
# launchd kills a daemon that has not stopped after five seconds. Teardown and
# transient bootstrap errors share these ten seconds.
activation_attempts=40
retry_activation() {
	activation_attempts=$((activation_attempts - 1))
	[ "$activation_attempts" -gt 0 ] || switch_failed "$1"
	sleep 0.25
}

# The installer's output may be gone, so the reason also goes to the daemon's log.
switch_failed() {
	{
		printf '%s mesh installer: %s\n' "$(date '+%Y/%m/%d %H:%M:%S')" "$1" \
			>>"$HOME/.local/state/mesh/daemon.err.log"
	} 2>/dev/null || :
	activation_failed "$1"
}

bootout_service() {
	if bootout_error=$(launchctl bootout "$1" 2>&1); then
		:
	else
		switch_failed "launchctl bootout failed for $1: $bootout_error"
	fi
	while launchctl print "$1" >/dev/null 2>&1; do
		retry_activation "launchctl bootout timed out for $1"
	done
}

# A stopping daemon ends its `mesh ssh` commands before it exits. If the installer
# is one of them, it dies after bootout and nobody runs bootstrap. A process group
# of its own lets the switch finish.
switch_launchd_job() {
	set -m
	(
		trap '' HUP
		replace_launchd_job
	) </dev/null &
	set +m
	wait "$!"
}

replace_launchd_job() {
	if [ "$other_loaded" -eq 1 ]; then
		bootout_service "$other_service"
	fi
	if [ "$launchd_reload" -eq 1 ] && [ "$loaded" -eq 1 ]; then
		bootout_service "$service"
		loaded=0
	fi
	# Bootstrap starts the daemon. Killing that one would cost ten seconds, because
	# launchd delays the next start. A job that stayed loaded, which preserves its
	# registration and KeepAlive, needs kickstart for a new binary or key.
	if [ "$loaded" -eq 0 ]; then
		while ! bootstrap_error=$(launchctl bootstrap "$domain" "$launchd_plist" 2>&1); do
			retry_activation "launchctl bootstrap failed for $launchd_plist: $bootstrap_error"
		done
	elif [ "$activation_required" -eq 1 ]; then
		if kickstart_error=$(launchctl kickstart -k "$service" 2>&1); then
			:
		else
			switch_failed "launchctl kickstart failed for $service: $kickstart_error"
		fi
	fi
	launchctl print "$service" >/dev/null 2>&1 || switch_failed "$service is not loaded"
	clear_activation_pending
}

# activate_launchd_service UID PLIST RELOAD loads PLIST and makes sure that a new
# daemon runs if activation_required is 1. RELOAD is 1 when launchd may hold an older plist.
# It sets activation_changed to 1 when the job was not loaded where it belongs.
activate_launchd_service() {
	launchd_uid=$1
	launchd_plist=$2
	launchd_reload=$3
	activation_changed=0
	gui_domain=gui/$launchd_uid
	user_domain=user/$launchd_uid
	gui_service=$gui_domain/dev.shaulavo.mesh
	user_service=$user_domain/dev.shaulavo.mesh
	if launchctl print "$gui_service" >/dev/null 2>&1; then
		gui_loaded=1
	else
		gui_loaded=0
	fi
	if launchctl print "$user_service" >/dev/null 2>&1; then
		user_loaded=1
	else
		user_loaded=0
	fi
	if launchctl print "$gui_domain" >/dev/null 2>&1; then
		domain=$gui_domain
		service=$gui_service
		loaded=$gui_loaded
		other_service=$user_service
		other_loaded=$user_loaded
	elif launchctl print "$user_domain" >/dev/null 2>&1; then
		domain=$user_domain
		service=$user_service
		loaded=$user_loaded
		other_service=$gui_service
		other_loaded=$gui_loaded
	else
		activation_failed "launchd has no user domain for UID $launchd_uid"
	fi

	if [ "$other_loaded" -eq 1 ]; then
		mark_activation_pending
		activation_changed=1
	fi
	if [ "$loaded" -eq 0 ]; then
		activation_changed=1
	fi
	switch_launchd_job
}
