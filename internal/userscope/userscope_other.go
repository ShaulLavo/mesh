//go:build !linux

package userscope

import "context"

// InUserJob reports no systemd placement requirement on other hosts.
func InUserJob() bool { return false }

// Place is a no-op where systemd scopes do not exist.
func Place(context.Context, Scope, int) error { return nil }
