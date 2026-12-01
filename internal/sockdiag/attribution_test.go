package sockdiag

import (
	"errors"
	"net/netip"
	"testing"
)

func TestVerifyAttributedListenersRejectsAmbiguousCompetingIdentities(t *testing.T) {
	v4 := netip.MustParseAddrPort("127.0.0.1:18080")
	v6 := netip.MustParseAddrPort("[::1]:18080")

	// Two distinct listener identities competing on the same IPv4 endpoint MUST be rejected.
	_, err := VerifyAttributedListeners(18080, []AttributedListener{
		{Address: v4, Own: true, Identity: 1001},
		{Address: v4, Own: true, Identity: 1002},
	})
	if !errors.Is(err, ErrAmbiguousListener) || !errors.Is(err, ErrIncompleteObservation) {
		t.Fatalf("competing IPv4 identities = %v, want ErrAmbiguousListener", err)
	}

	// Two distinct listener identities competing on the same IPv6 endpoint MUST be rejected.
	_, err = VerifyAttributedListeners(18080, []AttributedListener{
		{Address: v6, Own: true, Identity: 2001},
		{Address: v6, Own: true, Identity: 2002},
	})
	if !errors.Is(err, ErrAmbiguousListener) || !errors.Is(err, ErrIncompleteObservation) {
		t.Fatalf("competing IPv6 identities = %v, want ErrAmbiguousListener", err)
	}

	// Duplicate observation of the exact same kernel identity (e.g. inherited FD) is valid.
	got, err := VerifyAttributedListeners(18080, []AttributedListener{
		{Address: v6, Own: true, Identity: 3001},
		{Address: v6, Own: true, Identity: 3001},
	})
	if err != nil || got.Address != v6 || got.Identity != 3001 {
		t.Fatalf("duplicate same-identity IPv6 = %+v, err=%v", got, err)
	}
}
