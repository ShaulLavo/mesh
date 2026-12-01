//go:build darwin

package sockdiag

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"

	"golang.org/x/sys/unix"
)

// Verified against Apple XNU net.inet.tcp.pcblist_n on darwin/arm64.
const (
	xsoKindSocket = 0x01
	xsoKindInPCB  = 0x10
	xsoKindTCPCB  = 0x20

	darwinTCPEstablished = 4
	darwinINPIPv4        = 0x01
	darwinINPIPv6        = 0x02

	sizeofXinpgen = 24

	minXInPCBLen    = 80
	offXInPCBFPort  = 16
	offXInPCBLPort  = 18
	offXInPCBVFlag  = 44
	offXInPCBFAddr6 = 48
	offXInPCBFAddr4 = 60
	offXInPCBLAddr6 = 64
	offXInPCBLAddr4 = 76

	minXSocketLen    = 84
	offXSocketToken  = 8
	offXSocketProto  = 36
	offXSocketUID    = 64
	offXSocketGenCnt = 76

	minXTCPCBLen  = 40
	offXTCPCBStat = 36
)

// PeerUID identifies the kernel owner UID of the live established client TCP
// socket connecting from peer to local using net.inet.tcp.pcblist_n (CGO_ENABLED=0).
func PeerUID(peer, local netip.AddrPort) (uint32, error) {
	peer = netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
	local = netip.AddrPortFrom(local.Addr().Unmap(), local.Port())
	if !peer.IsValid() || !local.IsValid() || peer.Addr().Is4() != local.Addr().Is4() {
		return 0, errors.New("peer and local socket addresses must have the same valid family")
	}
	raw, err := unix.SysctlRaw("net.inet.tcp.pcblist_n")
	if err != nil {
		return 0, fmt.Errorf("read net.inet.tcp.pcblist_n: %w", err)
	}
	return findDarwinPeerUID(raw, peer, local)
}

type darwinPCBGroup struct {
	inp  []byte
	sock []byte
	tcp  []byte
}

func roundup64(n int) int {
	return (n + 7) &^ 7
}

func findDarwinPeerUID(raw []byte, peer, local netip.AddrPort) (uint32, error) {
	if len(raw) < sizeofXinpgen*2 {
		return 0, errors.New("truncated Darwin TCP PCB list")
	}
	headerLen := int(binary.LittleEndian.Uint32(raw[0:4]))
	if headerLen < sizeofXinpgen || headerLen > len(raw) {
		return 0, errors.New("invalid Darwin TCP PCB header length")
	}
	off := roundup64(headerLen)
	var cur darwinPCBGroup
	footerSeen := false
	for off+4 <= len(raw) {
		rlen := int(binary.LittleEndian.Uint32(raw[off : off+4]))
		if rlen < 4 || off+rlen > len(raw) {
			return 0, errors.New("malformed Darwin TCP PCB record")
		}
		if rlen == headerLen && off+rlen == len(raw) {
			footerSeen = true
			break
		}
		if rlen < 8 {
			return 0, errors.New("short Darwin TCP PCB record")
		}
		rkind := binary.LittleEndian.Uint32(raw[off+4 : off+8])
		chunk := raw[off : off+rlen]
		if rkind == xsoKindInPCB && cur.inp != nil {
			if uid, ok := matchDarwinPeerGroup(cur, peer, local); ok {
				return uid, nil
			}
			cur = darwinPCBGroup{}
		}
		assignDarwinPCBRecord(&cur, rkind, chunk)
		off += roundup64(rlen)
	}
	if !footerSeen {
		return 0, errors.New("incomplete Darwin TCP PCB snapshot")
	}
	if uid, ok := matchDarwinPeerGroup(cur, peer, local); ok {
		return uid, nil
	}
	return 0, errors.New("live established peer socket owner not found")
}

func assignDarwinPCBRecord(g *darwinPCBGroup, kind uint32, chunk []byte) {
	switch kind {
	case xsoKindInPCB:
		g.inp = chunk
	case xsoKindSocket:
		g.sock = chunk
	case xsoKindTCPCB:
		g.tcp = chunk
	}
}

func matchDarwinPeerGroup(g darwinPCBGroup, peer, local netip.AddrPort) (uint32, bool) {
	if len(g.inp) < minXInPCBLen || len(g.sock) < minXSocketLen || len(g.tcp) < minXTCPCBLen {
		return 0, false
	}
	if binary.LittleEndian.Uint32(g.sock[offXSocketProto:offXSocketProto+4]) != unix.IPPROTO_TCP {
		return 0, false
	}
	if int32(binary.LittleEndian.Uint32(g.tcp[offXTCPCBStat:offXTCPCBStat+4])) != darwinTCPEstablished { //nolint:gosec // kernel TCP state
		return 0, false
	}
	genCnt := binary.LittleEndian.Uint64(g.sock[offXSocketGenCnt : offXSocketGenCnt+8])
	sockToken := binary.LittleEndian.Uint64(g.sock[offXSocketToken : offXSocketToken+8])
	if genCnt == 0 && sockToken == 0 {
		return 0, false
	}
	fport := binary.BigEndian.Uint16(g.inp[offXInPCBFPort : offXInPCBFPort+2])
	lport := binary.BigEndian.Uint16(g.inp[offXInPCBLPort : offXInPCBLPort+2])
	if lport != peer.Port() || fport != local.Port() {
		return 0, false
	}
	laddr, faddr, ok := parseDarwinPCBAddrs(g.inp)
	if !ok || laddr != peer.Addr() || faddr != local.Addr() {
		return 0, false
	}
	return binary.LittleEndian.Uint32(g.sock[offXSocketUID : offXSocketUID+4]), true
}

func parseDarwinPCBAddrs(inp []byte) (netip.Addr, netip.Addr, bool) {
	vflag := inp[offXInPCBVFlag]
	if vflag&darwinINPIPv4 != 0 {
		laddr := netip.AddrFrom4([4]byte(inp[offXInPCBLAddr4 : offXInPCBLAddr4+4]))
		faddr := netip.AddrFrom4([4]byte(inp[offXInPCBFAddr4 : offXInPCBFAddr4+4]))
		return laddr, faddr, true
	}
	if vflag&darwinINPIPv6 != 0 {
		laddr := netip.AddrFrom16([16]byte(inp[offXInPCBLAddr6 : offXInPCBLAddr6+16])).Unmap()
		faddr := netip.AddrFrom16([16]byte(inp[offXInPCBFAddr6 : offXInPCBFAddr6+16])).Unmap()
		return laddr, faddr, true
	}
	return netip.Addr{}, netip.Addr{}, false
}
