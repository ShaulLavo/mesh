package sockdiag

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// parseNetstatDarwinListeners reads macOS netstat output on every platform so
// that its test does too. Only a listener on port has to have a readable address.
func parseNetstatDarwinListeners(data []byte, port int) ([]netip.Addr, error) {
	var addresses []netip.Addr
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[5] != "LISTEN" || !strings.HasPrefix(fields[0], "tcp") {
			continue
		}
		host, listenedPort, ok := splitNetstatEndpoint(fields[3])
		if !ok {
			return nil, fmt.Errorf("cannot parse macOS listener %q", fields[3])
		}
		if listenedPort != port {
			continue
		}
		addr, err := parseNetstatHost(host, strings.Contains(fields[0], "6"))
		if err != nil {
			return nil, fmt.Errorf("cannot parse macOS listener %q: %w", fields[3], err)
		}
		addresses = append(addresses, addr)
	}
	return addresses, nil
}

func splitNetstatEndpoint(endpoint string) (string, int, bool) {
	sep := strings.LastIndexByte(endpoint, '.')
	if sep <= 0 {
		return "", 0, false
	}
	port, err := strconv.Atoi(endpoint[sep+1:])
	if err != nil || port < 1 || port > 65535 {
		return "", 0, false
	}
	return endpoint[:sep], port, true
}

func parseNetstatHost(host string, ipv6 bool) (netip.Addr, error) {
	if host == "*" && ipv6 {
		return netip.IPv6Unspecified(), nil
	}
	if host == "*" {
		return netip.IPv4Unspecified(), nil
	}
	host, _, _ = strings.Cut(host, "%")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("read listener address: %w", err)
	}
	return addr.Unmap(), nil
}
