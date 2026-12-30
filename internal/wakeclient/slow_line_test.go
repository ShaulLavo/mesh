package wakeclient

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/wake"
)

// A connection takes several round trips. On a slow line they add up to more
// than a second although the machine is awake and its identity is right.
func TestWakeFindsAnAwakeTargetOnASlowLine(t *testing.T) {
	client, _, target := rememberedClient(t)
	peer := newAuthenticatedPeer(t, func(_ context.Context, id string, request protocol.Control) (protocol.Control, error) {
		return testHostInfo(request, id, "pc", nil), nil
	})
	target.ID = peer.id
	target.Endpoint = delayedLine(t, peer.address, 175*time.Millisecond)
	client.exchange = peer.exchange
	client.sender = stubSender{
		probe: func(context.Context, wake.Grant) (wake.State, error) { return wake.Reachable, nil },
		send: func(context.Context, wake.Grant) (bool, error) {
			t.Error("sent a wake packet to an awake target")
			return true, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := client.Wake(ctx, target)
	if err != nil || !result.AlreadyOnline {
		t.Fatalf("Wake = %+v, %v; want already online", result, err)
	}
}

// Silence is not a refusal, whichever step it interrupts.
func TestUnansweredExchangeDoesNotReportAChangedIdentity(t *testing.T) {
	blocked := func(ctx context.Context, _ string, _ protocol.Control) (protocol.Control, error) {
		<-ctx.Done()
		return protocol.Control{}, ctx.Err()
	}
	for _, test := range []struct {
		name string
		line func(*testing.T, string) string
	}{
		{"during sign-in", silentAfterUpgrade},
		{"during the identity request", func(_ *testing.T, address string) string { return "ws://" + address + "/mesh" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer := newAuthenticatedPeer(t, blocked)
			endpoint := test.line(t, peer.address)
			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			defer cancel()
			_, _, err := peer.exchange(ctx, endpoint, "", protocol.Control{})
			if err == nil || errors.Is(err, ErrIdentityChanged) {
				t.Fatalf("unanswered exchange = %v, want a failure that doesn't claim a changed identity", err)
			}
		})
	}
}

type authenticatedPeer struct {
	address, id string
	clientKey   ed25519.PrivateKey
}

func newAuthenticatedPeer(t *testing.T, handle func(context.Context, string, protocol.Control) (protocol.Control, error)) authenticatedPeer {
	t.Helper()
	_, serverKey, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, clientKey, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := base64.RawURLEncoding.EncodeToString(serverKey.Public().(ed25519.PublicKey))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		options := transport.ServeOptions{Auth: &transport.Authentication{Key: serverKey, Authorize: func(string) bool { return true }}}
		_ = transport.ServeWithOptions(w, r, options, func(ctx context.Context, conn transport.Conn) error {
			return serveTestControls(ctx, conn, func(ctx context.Context, request protocol.Control) (protocol.Control, error) {
				return handle(ctx, id, request)
			})
		})
	}))
	t.Cleanup(server.Close)
	return authenticatedPeer{address: strings.TrimPrefix(server.URL, "http://"), id: id, clientKey: clientKey}
}

func (p authenticatedPeer) exchange(ctx context.Context, endpoint, _ string, request protocol.Control) (protocol.HostInfo, protocol.Control, error) {
	return exchange(ctx, endpoint, "", request, &transport.Authentication{Key: p.clientKey, ExpectedIdentity: p.id})
}

// delayedLine carries every byte late by delay without limiting how much is
// under way, as distance does.
func delayedLine(t *testing.T, address string, delay time.Duration) string {
	return relayLine(t, address, func(destination io.Writer, source io.Reader) {
		type piece struct {
			due  time.Time
			data []byte
		}
		pieces := make(chan piece, 256)
		go func() {
			defer close(pieces)
			for {
				data := make([]byte, 32<<10)
				n, err := source.Read(data)
				if n > 0 {
					pieces <- piece{time.Now().Add(delay), data[:n]}
				}
				if err != nil {
					return
				}
			}
		}()
		for next := range pieces {
			time.Sleep(time.Until(next.due))
			_, _ = destination.Write(next.data)
		}
	}, nil)
}

// silentAfterUpgrade lets the HTTP upgrade through and drops what follows.
func silentAfterUpgrade(t *testing.T, address string) string {
	return relayLine(t, address, func(destination io.Writer, source io.Reader) {
		_, _ = io.Copy(destination, source)
	}, func(destination io.Writer, source io.Reader) {
		data := make([]byte, 32<<10)
		n, _ := source.Read(data)
		_, _ = destination.Write(data[:n])
		_, _ = io.Copy(io.Discard, source)
	})
}

// relayLine forwards connections to address. answer carries the way back, and
// is the same as request when nil.
func relayLine(t *testing.T, address string, request, answer func(io.Writer, io.Reader)) string {
	t.Helper()
	if answer == nil {
		answer = request
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			near, err := listener.Accept()
			if err != nil {
				return
			}
			go relayConnection(near, address, request, answer)
		}
	}()
	return "ws://" + listener.Addr().String() + "/mesh"
}

func relayConnection(near net.Conn, address string, request, answer func(io.Writer, io.Reader)) {
	defer near.Close() //nolint:errcheck // test resource cleanup
	far, err := net.Dial("tcp", address)
	if err != nil {
		return
	}
	defer far.Close() //nolint:errcheck // test resource cleanup
	go func() {
		answer(near, far)
		_ = near.Close()
	}()
	request(far, near)
}
