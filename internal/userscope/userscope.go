// Package userscope moves a process out of the systemd unit that launched it.
package userscope

// SharedSlice outlives every job. The user manager creates it on demand and
// stops it only when the manager itself ends.
const SharedSlice = "app.slice"

// Scope names the transient systemd scope a process moves into.
type Scope struct {
	Unit        string
	Description string
	// Slice holds the scope. Empty keeps the slice of the launching unit, so
	// stopping that slice stops the scope too.
	Slice string
}
