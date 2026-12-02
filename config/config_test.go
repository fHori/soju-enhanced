package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func loadTestConfig(t *testing.T, content string) *Server {
	t.Helper()
	path := filepath.Join(t.TempDir(), "soju.conf")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	srv, err := Load(path)
	if err != nil {
		t.Fatalf("Load(%q): %v", path, err)
	}
	return srv
}

func TestDownstreamHostmaskResolution(t *testing.T) {
	cfg := loadTestConfig(t, `
downstream-hostmask 0.0.0.0/0 client.example.org
downstream-hostmask 100.64.0.0/10 tailscale.example.org
downstream-hostmask 203.0.113.0/24 net24.example.org
downstream-hostmask 203.0.113.34 home.example.org
downstream-hostmask 203.0.113.34 second.example.org
downstream-hostmask 10.1.0.0/16 first16.example.org
downstream-hostmask 10.1.0.0/16 second16.example.org
downstream-hostmask 2001:db8::42 v6.example.org
downstream-hostmask ::ffff:192.0.2.50 mapped-rule.example.org
downstream-hostmask ::ffff:198.51.100.0/120 mapped-cidr.example.org
`)

	cases := []struct {
		name string
		addr string
		want string
	}{
		{name: "exact IPv4 /32 beats /24 and /0 and tie-breaks first", addr: "203.0.113.34", want: "home.example.org"},
		{name: "IPv4 /24 beats /0", addr: "203.0.113.99", want: "net24.example.org"},
		{name: "CIDR 100.64.0.0/10", addr: "100.100.1.2", want: "tailscale.example.org"},
		{name: "equal prefix tie-break first rule", addr: "10.1.2.3", want: "first16.example.org"},
		{name: "exact IPv6 /128", addr: "2001:db8::42", want: "v6.example.org"},
		{name: "IPv4-mapped IPv6 matches IPv4 /32", addr: "::ffff:203.0.113.34", want: "home.example.org"},
		{name: "IPv4-mapped IPv6 matches IPv4 CIDR", addr: "::ffff:100.64.10.20", want: "tailscale.example.org"},
		{name: "IPv4 matches IPv4-mapped rule", addr: "192.0.2.50", want: "mapped-rule.example.org"},
		{name: "IPv4 matches IPv4-mapped CIDR rule", addr: "198.51.100.42", want: "mapped-cidr.example.org"},
		{name: "IPv4 catch-all /0", addr: "8.8.8.8", want: "client.example.org"},
		{name: "unmatched IPv6 falls back to raw IP", addr: "2001:db8::99", want: "2001:db8::99"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := netip.MustParseAddr(tc.addr)
			if got := cfg.ResolveDownstreamHost(addr); got != tc.want {
				t.Fatalf("ResolveDownstreamHost(%q) = %q, want %q", tc.addr, got, tc.want)
			}
		})
	}
}

func TestDownstreamHostmaskPrecedenceOrderIndependent(t *testing.T) {
	// Most specific rule placed last, catch-all first.
	cfg := loadTestConfig(t, `
downstream-hostmask 0.0.0.0/0 catchall.example.org
downstream-hostmask 10.0.0.0/8 slash8.example.org
downstream-hostmask 10.20.0.0/16 slash16.example.org
downstream-hostmask 10.20.30.0/24 slash24.example.org
downstream-hostmask 10.20.30.40 slash32.example.org
`)

	if got := cfg.ResolveDownstreamHost(netip.MustParseAddr("10.20.30.40")); got != "slash32.example.org" {
		t.Fatalf("got %q, want slash32.example.org", got)
	}
	if got := cfg.ResolveDownstreamHost(netip.MustParseAddr("10.20.30.41")); got != "slash24.example.org" {
		t.Fatalf("got %q, want slash24.example.org", got)
	}
	if got := cfg.ResolveDownstreamHost(netip.MustParseAddr("10.20.99.1")); got != "slash16.example.org" {
		t.Fatalf("got %q, want slash16.example.org", got)
	}
	if got := cfg.ResolveDownstreamHost(netip.MustParseAddr("10.99.0.1")); got != "slash8.example.org" {
		t.Fatalf("got %q, want slash8.example.org", got)
	}
	if got := cfg.ResolveDownstreamHost(netip.MustParseAddr("1.1.1.1")); got != "catchall.example.org" {
		t.Fatalf("got %q, want catchall.example.org", got)
	}
}

func TestDownstreamHostmaskDefaultFallback(t *testing.T) {
	cfg := loadTestConfig(t, `
downstream-hostmask default guest.example.org
downstream-hostmask 0.0.0.0/0 v4-catchall.example.org
downstream-hostmask 203.0.113.34 home.example.org
`)

	if got := cfg.ResolveDownstreamHost(netip.MustParseAddr("203.0.113.34")); got != "home.example.org" {
		t.Fatalf("exact IP got %q, want home.example.org", got)
	}
	// Explicit /0 still beats default even when default appeared earlier.
	if got := cfg.ResolveDownstreamHost(netip.MustParseAddr("198.51.100.77")); got != "v4-catchall.example.org" {
		t.Fatalf("IPv4 /0 got %q, want v4-catchall.example.org", got)
	}
	// Unmatched IPv6 hits default.
	if got := cfg.ResolveDownstreamHost(netip.MustParseAddr("2001:db8::1234")); got != "guest.example.org" {
		t.Fatalf("unmatched IPv6 got %q, want guest.example.org", got)
	}
	// Non-IP remoteAddr (e.g. pipe or unix socket) hits default.
	if got := cfg.ResolveDownstreamAddr("pipe"); got != "guest.example.org" {
		t.Fatalf("non-IP addr got %q, want guest.example.org", got)
	}
	if got := cfg.ResolveDownstreamAddr(""); got != "guest.example.org" {
		t.Fatalf("empty addr got %q, want guest.example.org", got)
	}
}

func TestDownstreamHostmaskNoRulesFallback(t *testing.T) {
	cfg := loadTestConfig(t, "")

	cases := []struct {
		in   string
		want string
	}{
		{"203.0.113.34:12345", "203.0.113.34"},
		{"[2001:db8::42]:12345", "2001:db8::42"},
		{"[::ffff:203.0.113.34]:12345", "203.0.113.34"},
		{"203.0.113.34", "203.0.113.34"},
		{"[2001:db8::42]", "2001:db8::42"},
		{"pipe", "pipe"},
	}

	for _, tc := range cases {
		if got := cfg.ResolveDownstreamAddr(tc.in); got != tc.want {
			t.Errorf("ResolveDownstreamAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDownstreamHostmaskResolveAddrFormats(t *testing.T) {
	cfg := loadTestConfig(t, `
downstream-hostmask 203.0.113.34 home.example.org
downstream-hostmask 2001:db8::42 v6.example.org
`)

	cases := []struct {
		in   string
		want string
	}{
		{"203.0.113.34:54321", "home.example.org"},
		{"203.0.113.34", "home.example.org"},
		{"[::ffff:203.0.113.34]:54321", "home.example.org"},
		{"[::ffff:203.0.113.34]", "home.example.org"},
		{"[2001:db8::42]:6697", "v6.example.org"},
		{"[2001:db8::42]", "v6.example.org"},
		{"2001:db8::42", "v6.example.org"},
		{"pipe", "pipe"},
	}

	for _, tc := range cases {
		if got := cfg.ResolveDownstreamAddr(tc.in); got != tc.want {
			t.Errorf("ResolveDownstreamAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDownstreamHostmaskInvalidConfigs(t *testing.T) {
	cases := []struct {
		name string
		conf string
	}{
		{name: "missing hostmask", conf: "downstream-hostmask 203.0.113.34\n"},
		{name: "extra parameter", conf: "downstream-hostmask 203.0.113.34 a b\n"},
		{name: "empty hostmask", conf: "downstream-hostmask 203.0.113.34 \"\"\n"},
		{name: "hostmask with space", conf: "downstream-hostmask 203.0.113.34 \"bad host\"\n"},
		{name: "hostmask with tab", conf: "downstream-hostmask 203.0.113.34 \"bad\thost\"\n"},
		{name: "hostmask with bang", conf: "downstream-hostmask 203.0.113.34 bad!host\n"},
		{name: "hostmask with at", conf: "downstream-hostmask 203.0.113.34 bad@host\n"},
		{name: "hostmask with colon", conf: "downstream-hostmask 203.0.113.34 bad:host\n"},
		{name: "hostmask with cr", conf: "downstream-hostmask 203.0.113.34 \"bad\rhost\"\n"},
		{name: "hostmask with lf", conf: "downstream-hostmask 203.0.113.34 \"bad\nhost\"\n"},
		{name: "hostmask with nul", conf: "downstream-hostmask 203.0.113.34 \"bad\x00host\"\n"},
		{name: "malformed ip", conf: "downstream-hostmask not-an-ip home.example.org\n"},
		{name: "malformed cidr", conf: "downstream-hostmask 203.0.113.34/33 home.example.org\n"},
		{name: "ip with zone", conf: "downstream-hostmask fe80::1%eth0 link.example.org\n"},
		{name: "duplicate default", conf: "downstream-hostmask default a.example.org\ndownstream-hostmask default b.example.org\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "soju.conf")
			if err := os.WriteFile(path, []byte(tc.conf), 0600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			if _, err := Load(path); err == nil {
				t.Fatalf("expected Load error for %s, got nil", tc.name)
			}
		})
	}
}
