// Package userscope isolates Mesh processes in systemd user scopes.
package userscope

// Scope names a transient unit in app.slice, independent of any job slice.
type Scope struct {
	Unit        string
	Description string
}
