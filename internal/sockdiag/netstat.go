package sockdiag

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

func parseNetstatDarwinListeners(data []byte, port int) ([]netip.Addr, error) {
	var addresses []netip.Addr
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[5] != "LISTEN" || !strings.HasPrefix(fields[0], "tcp") {
			continue
		}
		addr, listenedPort, ok := parseNetstatEndpoint(fields[3], strings.Contains(fields[0], "6"))
		if !ok {
			return nil, fmt.Errorf("cannot parse macOS listener %q", fields[3])
		}
		if listenedPort == port {
			addresses = append(addresses, addr)
		}
	}
	return addresses, nil
}

func parseNetstatEndpoint(endpoint string, ipv6 bool) (netip.Addr, int, bool) {
	sep := strings.LastIndexByte(endpoint, '.')
	if sep <= 0 {
		return netip.Addr{}, 0, false
	}
	port, err := strconv.Atoi(endpoint[sep+1:])
	if err != nil || port < 1 || port > 65535 {
		return netip.Addr{}, 0, false
	}
	host := endpoint[:sep]
	if host == "*" {
		if ipv6 {
			return netip.IPv6Unspecified(), port, true
		}
		return netip.AddrFrom4([4]byte{}), port, true
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, 0, false
	}
	return addr.Unmap(), port, true
}
