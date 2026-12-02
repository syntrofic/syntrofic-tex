package remotefiles

import (
	"errors"
	"net/netip"
	"testing"
)

func TestRejectsNonPublicAddresses(t *testing.T) {
	for _, address := range []string{
		"127.0.0.1", "10.0.0.5", "169.254.1.1", "100.64.0.1", "198.18.1.1", "192.0.2.1",
		"::1", "::ffff:192.168.0.1", "fd00::1", "64:ff9b::a00:1", "2001:db8::1",
	} {
		if publicAddress(netip.MustParseAddr(address)) {
			t.Fatalf("accepted nonpublic address %s", address)
		}
	}
	for _, address := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !publicAddress(netip.MustParseAddr(address)) {
			t.Fatalf("rejected public address %s", address)
		}
	}
	for _, target := range []string{
		"http://localhost:8080/source", "http://127.0.0.1/source", "http://[::1]/source",
		"file:///tmp/source", "http://user@public.example/source", "http://a.local/source",
	} {
		if _, err := Fetch(t.Context(), target, 5); !errors.Is(err, ErrAddress) {
			t.Fatalf("Fetch(%s) returned %v", target, err)
		}
	}
	if _, err := dialPublic(t.Context(), "tcp", "localhost:8080"); !errors.Is(err, ErrAddress) {
		t.Fatalf("dial tried a hostname resolving to a local address: %v", err)
	}
}
