//go:build !mesh_integration

package daemon

import "context"

func seedIntegrationTLS(_ context.Context, _ func(context.Context, []byte, []byte) (string, error)) (bool, error) {
	return false, nil
}
