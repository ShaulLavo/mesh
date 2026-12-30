package sockdiag

import (
	"net/netip"
	"slices"
	"testing"
)

// The columns follow Apple's netstat -an -l -p tcp. The last two listeners are
// what it prints without -l: the address stops after 16 characters.
const darwinNetstat = `Active Internet connections (including servers)
Proto Recv-Q Send-Q  Local Address          Foreign Address        (state)    
tcp4       0      0  192.0.2.10.50112                              198.51.100.7.443                              ESTABLISHED
tcp6       0      0  2001:db8:a1e0:ab12:4843:cd96:6265:618b.8443   *.*                                           LISTEN     
tcp6       0      0  fe80::1cdb:8c92:ab34:cd56%en0.7000            *.*                                           LISTEN     
tcp4       0      0  127.0.0.1.3000                                *.*                                           LISTEN     
tcp6       0      0  ::1.3000                                      *.*                                           LISTEN     
tcp4       0      0  *.22                                          *.*                                           LISTEN     
tcp46      0      0  *.5000                                        *.*                                           LISTEN     
tcp6       0      0  2001:db8:a1e0:ab.9443  *.*                    LISTEN     
tcp6       0      0  fe80::1cdb:8c92:.9000  *.*                    LISTEN     
`

func TestParseNetstatDarwinListeners(t *testing.T) {
	for _, test := range []struct {
		name string
		port int
		want []string
	}{
		{"both loopbacks beside an unreadable address", 3000, []string{"127.0.0.1", "::1"}},
		{"full IPv6 address", 8443, []string{"2001:db8:a1e0:ab12:4843:cd96:6265:618b"}},
		{"scoped address", 7000, []string{"fe80::1cdb:8c92:ab34:cd56"}},
		{"IPv4 wildcard", 22, []string{"0.0.0.0"}},
		{"dual-stack wildcard", 5000, []string{"::"}},
		{"established connection", 50112, nil},
		{"free port", 3001, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseNetstatDarwinListeners([]byte(darwinNetstat), test.port)
			if err != nil {
				t.Fatal(err)
			}
			want := make([]netip.Addr, 0, len(test.want))
			for _, address := range test.want {
				want = append(want, netip.MustParseAddr(address))
			}
			if !slices.Equal(got, want) {
				t.Fatalf("listeners on %d = %v, want %v", test.port, got, want)
			}
		})
	}
}

func TestParseNetstatDarwinListenersRefusesUnreadableTarget(t *testing.T) {
	if got, err := parseNetstatDarwinListeners([]byte(darwinNetstat), 9000); err == nil {
		t.Fatalf("a cut address on the wanted port was accepted: %v", got)
	}
	const unknownPort = "tcp4       0      0  127.0.0.1.http  *.*  LISTEN\n"
	if got, err := parseNetstatDarwinListeners([]byte(unknownPort), 80); err == nil {
		t.Fatalf("a listener with an unreadable port was accepted: %v", got)
	}
}
