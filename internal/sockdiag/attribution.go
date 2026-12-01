package sockdiag

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
)

// AttributedListener is one listening TCP socket with positive ownership and
// kernel socket identity (inode on Linux, inpcb gencnt on Darwin).
type AttributedListener struct {
	Address  netip.AddrPort
	Own      bool
	Identity uint64
}

// ErrNoListener reports that no verified listening socket was found on the target port.
var ErrNoListener = errors.New("sockdiag: no server listener found on the configured port")

// ErrIncompleteObservation reports missing or ambiguous kernel attribution evidence.
// Callers must keep the route unready and never treat incomplete evidence as owned.
var ErrIncompleteObservation = errors.New("sockdiag: listener observation incomplete")

// ListenerFault describes a listener policy violation (non-loopback or foreign holder).
type ListenerFault string

func (f ListenerFault) Error() string { return string(f) }

// VerifyManagedListeners inspects kernel TCP listeners for target port and all
// listeners held by processes(), requiring loopback-only bindings and positive
// ownership. Returns the single loopback upstream and its kernel socket identity.
func VerifyManagedListeners(ctx context.Context, port int, processes func() ([]int, error)) (AttributedListener, error) {
	if port < 1 || port > 65535 {
		return AttributedListener{}, errors.New("sockdiag: server port must be from 1 to 65535")
	}
	if processes == nil {
		return AttributedListener{}, ErrIncompleteObservation
	}
	sockets, err := attributedListeners(ctx, port, processes)
	if err != nil {
		return AttributedListener{}, err
	}
	return VerifyAttributedListeners(port, sockets)
}

// VerifyAttributedListeners applies the shared loopback and ownership rules to
// an observed set of attributed listeners.
func VerifyAttributedListeners(port int, sockets []AttributedListener) (AttributedListener, error) {
	var upstream AttributedListener
	for _, socket := range sockets {
		address := socket.Address.Addr().Unmap()
		if socket.Own && !isLoopbackAddr(address) {
			return AttributedListener{}, ListenerFault(fmt.Sprintf("app listens on %s beyond loopback; bind only 127.0.0.1 or ::1", socket.Address))
		}
		if int(socket.Address.Port()) != port {
			continue
		}
		if !socket.Own {
			return AttributedListener{}, ListenerFault(fmt.Sprintf("port %d is held by a process outside the app", port))
		}
		if socket.Identity == 0 {
			return AttributedListener{}, ErrIncompleteObservation
		}
		if address.Is4() || !upstream.Address.IsValid() {
			upstream = AttributedListener{
				Address:  netip.AddrPortFrom(address, socket.Address.Port()),
				Own:      true,
				Identity: socket.Identity,
			}
		}
	}
	if !upstream.Address.IsValid() {
		return AttributedListener{}, ErrNoListener
	}
	return upstream, nil
}

func isLoopbackAddr(address netip.Addr) bool {
	return address == netip.MustParseAddr("127.0.0.1") || address == netip.IPv6Loopback()
}
