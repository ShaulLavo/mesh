package local

import "golang.org/x/sys/unix"

// CLOCK_MONOTONIC keeps counting while a Mac sleeps.
const awakeClock = unix.CLOCK_UPTIME_RAW
