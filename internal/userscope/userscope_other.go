//go:build !linux

package userscope

// Join is a no-op where systemd scopes do not exist.
func Join(Scope) error { return nil }
