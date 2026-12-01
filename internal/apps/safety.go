package apps

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

const minimumAppFreeBytes uint64 = 128 << 20

// validateDataRoot checks the destination filesystem before uploads or setup.
func validateDataRoot(root string) error {
	if !filepath.IsAbs(root) {
		return errors.New("app: workload root must be an absolute directory")
	}
	parent, err := existingDirectory(root)
	if err != nil {
		return fmt.Errorf("app: inspect workload directory: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return fmt.Errorf("app: resolve workload directory: %w", err)
	}
	if err := validateDataMount(filepath.Clean(root), resolved); err != nil {
		return err
	}
	free, err := availableDataBytes(resolved)
	if err != nil {
		return fmt.Errorf("app: inspect workload free space: %w", err)
	}
	return checkDataFreeBytes(free)
}

func existingDirectory(path string) (string, error) {
	for {
		info, err := os.Stat(path)
		if err == nil {
			if !info.IsDir() {
				return "", errors.New("workload path is not a directory")
			}
			return path, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat %s: %w", path, err)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", fmt.Errorf("stat %s: %w", path, err)
		}
		path = parent
	}
}

func checkDataFreeBytes(free uint64) error {
	if free < minimumAppFreeBytes {
		return errors.New("app: workload filesystem needs at least 128 MiB free before uploading or setup")
	}
	return nil
}

// ProbePortAvailable is a preflight check before starting a server app.
// Positive socket attribution after startup remains authoritative.
func ProbePortAvailable(port int) error {
	if err := validServerPort(port); err != nil {
		return err
	}
	ipv4, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return errors.New("app: server port is unavailable on IPv4 loopback")
	}
	defer func() { _ = ipv4.Close() }()
	ipv6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
	if errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EPROTONOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL) {
		return nil
	}
	if err != nil {
		return errors.New("app: server port is unavailable on IPv6 loopback")
	}
	if err := ipv6.Close(); err != nil {
		return fmt.Errorf("app: close probe socket: %w", err)
	}
	return nil
}

func validServerPort(port int) error {
	if port < 1 || port > 65535 {
		return errors.New("app: server port must be from 1 to 65535")
	}
	return nil
}

func statAvailableBytes(blocks, blockSize uint64) uint64 {
	if blocks == 0 || blockSize == 0 {
		return 0
	}
	if blocks > ^uint64(0)/blockSize {
		return ^uint64(0)
	}
	return blocks * blockSize
}
