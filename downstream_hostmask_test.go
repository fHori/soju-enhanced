package soju

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/config"
)

type testAddr string

func (a testAddr) Network() string { return "tcp" }
func (a testAddr) String() string  { return string(a) }

type remoteIRCConn struct {
	ircConn
	remote net.Addr
}

func (c remoteIRCConn) RemoteAddr() net.Addr {
	return c.remote
}

type capturingLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *capturingLogger) Printf(format string, v ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, v...))
}

func (l *capturingLogger) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.lines))
	copy(out, l.lines)
	return out
}

func createTestDownstreamWithAddr(t *testing.T, srv *Server, remote string) ircConn {
	t.Helper()
	c1, c2 := net.Pipe()
	go srv.serveConn(remoteIRCConn{
		ircConn: newNetIRCConn(c1),
		remote:  testAddr(remote),
	})
	return newNetIRCConn(c2)
}

func connectBouncerDownstream(t *testing.T, srv *Server, remote, caps string) (ircConn, []*irc.Message) {
	t.Helper()
	dc := createTestDownstreamWithAddr(t, srv, remote)

	if caps != "" {
		dc.WriteMessage(&irc.Message{
			Command: "CAP",
			Params:  []string{"LS", "302"},
		})
		expectMessage(t, dc, "CAP")
		dc.WriteMessage(&irc.Message{
			Command: "CAP",
			Params:  []string{"REQ", caps},
		})
		ack := expectMessage(t, dc, "CAP")
		if len(ack.Params) < 3 || ack.Params[1] != "ACK" {
			t.Fatalf("expected CAP ACK, got %v", ack)
		}
	}

	dc.WriteMessage(&irc.Message{
		Command: "PASS",
		Params:  []string{testPassword},
	})
	dc.WriteMessage(&irc.Message{
		Command: "NICK",
		Params:  []string{testUsername},
	})
	dc.WriteMessage(&irc.Message{
		Command: "USER",
		Params:  []string{testUsername, "0", "*", testUsername},
	})
	if caps != "" {
		dc.WriteMessage(&irc.Message{
			Command: "CAP",
			Params:  []string{"END"},
		})
	}

	return dc, roundtrip(t, dc)
}

func TestDownstreamHostmaskIntegration(t *testing.T) {
	db := createTempSqliteDB(t)
	user := createTestUser(t, db)
	network, upstreamLn := createTestUpstream(t, db, user)
	defer upstreamLn.Close()

	srv := NewServer(db)
	logCap := &capturingLogger{}
	srv.Logger = &DebugLogger{logger: logCap}

	cfg := *srv.Config()
	cfg.DownstreamHostmasks = []config.HostmaskRule{
		{Prefix: netip.MustParsePrefix("203.0.113.34/32"), Host: "home.example.org"},
		{Prefix: netip.MustParsePrefix("100.64.0.0/10"), Host: "tailscale.example.org"},
	}
	cfg.DefaultDownstreamHostmask = "guest.example.org"
	srv.SetConfig(&cfg)

	if err := srv.Start(); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer srv.Shutdown()

	uc := mustAccept(t, upstreamLn)
	defer uc.Close()
	registerUpstreamConn(t, uc)

	// Make upstream join #room without emitting a user hostmask, so uc.hostname stays empty
	// and synthetic JOIN on client attach uses the downstream hostmask.
	uc.WriteMessage(&irc.Message{
		Prefix:  &irc.Prefix{Name: testUsername},
		Command: "JOIN",
		Params:  []string{"#room"},
	})
	uc.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.RPL_ENDOFNAMES,
		Params:  []string{testUsername, "#room", "End of /NAMES list"},
	})
	roundtrip(t, uc)

	t.Run("bouncer RPL_LOGGEDIN WHOIS and BouncerServ echo masked", func(t *testing.T) {
		dc, msgs := connectBouncerDownstream(t, srv, "203.0.113.34:54321", "sasl echo-message")
		defer dc.Close()

		loggedIn := findMessages(msgs, irc.RPL_LOGGEDIN)
		if len(loggedIn) != 1 {
			t.Fatalf("expected 1 RPL_LOGGEDIN, got %v", loggedIn)
		}
		if !strings.Contains(loggedIn[0].Params[1], "@home.example.org") || strings.Contains(loggedIn[0].Params[1], "203.0.113.34") {
			t.Fatalf("unexpected RPL_LOGGEDIN hostmask: %v", loggedIn[0])
		}

		dc.WriteMessage(&irc.Message{
			Command: "WHOIS",
			Params:  []string{testUsername},
		})
		whoisMsgs := roundtrip(t, dc)
		whoisUser := findMessages(whoisMsgs, irc.RPL_WHOISUSER)
		if len(whoisUser) != 1 || whoisUser[0].Params[3] != "home.example.org" {
			t.Fatalf("expected WHOIS host home.example.org, got %v", whoisUser)
		}

		dc.WriteMessage(&irc.Message{
			Command: "PRIVMSG",
			Params:  []string{"BouncerServ", "help"},
		})
		echoMsgs := roundtrip(t, dc)
		var echoed *irc.Message
		for _, m := range echoMsgs {
			if m.Command == "PRIVMSG" && m.Params[0] == "BouncerServ" {
				echoed = m
				break
			}
		}
		if echoed == nil || echoed.Prefix == nil || echoed.Prefix.Host != "home.example.org" {
			t.Fatalf("expected BouncerServ echo prefix host home.example.org, got %v", echoed)
		}
	})

	t.Run("network attach synthetic JOIN masked", func(t *testing.T) {
		dc := createTestDownstreamWithAddr(t, srv, "203.0.113.34:54322")
		defer dc.Close()
		registerDownstreamConn(t, dc, network)

		msgs := roundtrip(t, dc)
		joins := findMessages(msgs, "JOIN")
		if len(joins) != 1 {
			t.Fatalf("expected 1 synthetic JOIN, got %v", joins)
		}
		if joins[0].Prefix == nil || joins[0].Prefix.Host != "home.example.org" {
			t.Fatalf("expected synthetic JOIN host home.example.org, got %v", joins[0])
		}
	})

	t.Run("ipv4-mapped ipv6 matches ipv4 rule", func(t *testing.T) {
		dc, msgs := connectBouncerDownstream(t, srv, "[::ffff:203.0.113.34]:54323", "sasl")
		defer dc.Close()

		loggedIn := findMessages(msgs, irc.RPL_LOGGEDIN)
		if len(loggedIn) != 1 || !strings.Contains(loggedIn[0].Params[1], "@home.example.org") {
			t.Fatalf("expected IPv4-mapped IPv6 to resolve to home.example.org, got %v", loggedIn)
		}
	})

	t.Run("guest visitor hits default hostmask", func(t *testing.T) {
		dc, msgs := connectBouncerDownstream(t, srv, "198.51.100.77:43210", "sasl")
		defer dc.Close()

		loggedIn := findMessages(msgs, irc.RPL_LOGGEDIN)
		if len(loggedIn) != 1 {
			t.Fatalf("expected 1 RPL_LOGGEDIN, got %v", loggedIn)
		}
		if !strings.Contains(loggedIn[0].Params[1], "@guest.example.org") || strings.Contains(loggedIn[0].Params[1], "198.51.100.77") {
			t.Fatalf("expected default guest.example.org hostmask, got %v", loggedIn[0])
		}
	})

	t.Run("failed PASS preserves real IP in server logs", func(t *testing.T) {
		before := len(logCap.snapshot())

		dc := createTestDownstreamWithAddr(t, srv, "203.0.113.34:54399")
		defer dc.Close()
		dc.WriteMessage(&irc.Message{
			Command: "PASS",
			Params:  []string{"wrongpassword"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "NICK",
			Params:  []string{testUsername},
		})
		dc.WriteMessage(&irc.Message{
			Command: "USER",
			Params:  []string{testUsername, "0", "*", testUsername},
		})

		// Read until server closes or returns ERR_PASSWDMISMATCH.
		for {
			msg, err := dc.ReadMessage()
			if err != nil {
				break
			}
			if msg.Command == irc.ERR_PASSWDMISMATCH {
				break
			}
		}

		lines := logCap.snapshot()[before:]
		foundRealIP := false
		for _, line := range lines {
			if strings.Contains(line, `downstream "203.0.113.34:54399":`) && strings.Contains(line, "PASS authentication error") {
				foundRealIP = true
			}
			if strings.Contains(line, "home.example.org") || strings.Contains(line, "guest.example.org") {
				t.Fatalf("server log leaked masked hostmask instead of real IP: %q", line)
			}
		}
		if !foundRealIP {
			t.Fatalf("expected server log with real IP 203.0.113.34:54399 and PASS auth error, got %v", lines)
		}
	})

	t.Run("config reload updates hostmask for new connections", func(t *testing.T) {
		updated := *srv.Config()
		updated.DownstreamHostmasks = []config.HostmaskRule{
			{Prefix: netip.MustParsePrefix("203.0.113.34/32"), Host: "reloaded.example.org"},
		}
		srv.SetConfig(&updated)

		dc, msgs := connectBouncerDownstream(t, srv, "203.0.113.34:54400", "sasl")
		defer dc.Close()

		loggedIn := findMessages(msgs, irc.RPL_LOGGEDIN)
		if len(loggedIn) != 1 || !strings.Contains(loggedIn[0].Params[1], "@reloaded.example.org") {
			t.Fatalf("expected reloaded.example.org after SetConfig, got %v", loggedIn)
		}
	})
}
