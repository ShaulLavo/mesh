//go:build !linux

package userscope

import "context"

// Join is a no-op where systemd scopes do not exist.
func Join(context.Context, Scope) error { return nil }

// PlaceChild is a no-op where systemd scopes do not exist.
func PlaceChild(context.Context, Scope, int) error { return nil }
