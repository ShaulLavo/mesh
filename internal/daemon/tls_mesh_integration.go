//go:build mesh_integration

package daemon

import (
	"context"
	"fmt"
	"os"
)

func seedIntegrationTLS(ctx context.Context, cachePEM func(context.Context, []byte, []byte) (string, error)) (bool, error) {
	certPath := os.Getenv("MESH_INTEGRATION_TLS_CERT")
	keyPath := os.Getenv("MESH_INTEGRATION_TLS_KEY")
	if certPath == "" || keyPath == "" {
		return false, nil
	}
	certPEM, err := os.ReadFile(certPath) //nolint:gosec // integration-only fixture path
	if err != nil {
		return false, fmt.Errorf("daemon: read integration TLS cert: %w", err)
	}
	keyPEM, err := os.ReadFile(keyPath) //nolint:gosec // integration-only fixture path
	if err != nil {
		return false, fmt.Errorf("daemon: read integration TLS key: %w", err)
	}
	if _, err := cachePEM(ctx, certPEM, keyPEM); err != nil {
		return false, fmt.Errorf("daemon: load integration TLS cert: %w", err)
	}
	return true, nil
}
