package main

import (
	"context"
	"net"
	"slices"
	"testing"
)

// recordListenConfig records the addresses it is asked to listen on.
type recordListenConfig struct {
	addrs []string
}

func (lc *recordListenConfig) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	lc.addrs = append(lc.addrs, network+" "+address)
	ln := newMockListener()
	close(ln.blockClose) // Close returns right away
	return ln, nil
}

func TestListenAll_wildcard(t *testing.T) {
	listen := func(address string) []string {
		t.Helper()
		var lc recordListenConfig
		ln, err := listenAll(context.Background(), &lc, "tcp", address)
		if err != nil {
			t.Fatalf("listenAll(%q): %v", address, err)
		}
		ln.Close()
		return lc.addrs
	}

	want := listen(":6697")
	if got := listen("[::]:6697"); !slices.Equal(got, want) {
		t.Errorf("[::] listens on %v, want the same as an empty host: %v", got, want)
	}
	if got := listen("[::1]:6697"); !slices.Equal(got, []string{"tcp6 [::1]:6697"}) {
		t.Errorf("[::1] listens on %v", got)
	}
}
