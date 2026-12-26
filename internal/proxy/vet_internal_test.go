package proxy

import (
	"context"
	"net"
	"slices"
	"testing"
)

func TestVettedAddrsKeepsOutsideTargets(t *testing.T) {
	own := func() ([]net.Addr, error) {
		_, n, _ := net.ParseCIDR("10.89.0.5/24")
		return []net.Addr{n}, nil
	}
	got, err := vettedAddrs(context.Background(), "93.184.216.34:443", own)
	if err != nil || !slices.Equal(got, []string{"93.184.216.34:443"}) {
		t.Fatalf("got %q err %v", got, err)
	}
}
