package soju

import (
	"strings"
	"testing"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/database"
)

type testCapValueExt struct {
	name string
	caps []string
	fn   func(capName, upstreamValue string) (string, bool)
}

func (e *testCapValueExt) Name() string   { return e.name }
func (e *testCapValueExt) Caps() []string { return e.caps }
func (e *testCapValueExt) CapValue(capName, upstreamValue string) (string, bool) {
	if e.fn != nil {
		return e.fn(capName, upstreamValue)
	}
	return upstreamValue, true
}

func registerTempExtForTest(t *testing.T, e *testCapValueExt) {
	t.Helper()
	registerExtensionCaps(e)
	t.Cleanup(func() {
		for _, capName := range e.Caps() {
			capName = strings.ToLower(capName)
			delete(permanentUpstreamCaps, capName)
			delete(passthroughDownstreamCaps, capName)
			delete(extCapOwners, capName)
		}
	})
}

func registerDownstreamCAP302(t *testing.T, c ircConn, network *database.Network, reqCaps string) (lsCaps string, initMsgs []*irc.Message) {
	t.Helper()

	c.WriteMessage(&irc.Message{
		Command: "CAP",
		Params:  []string{"LS", "302"},
	})
	ls := expectMessage(t, c, "CAP")
	if len(ls.Params) < 3 || ls.Params[1] != "LS" {
		t.Fatalf("expected CAP LS reply, got %v", ls)
	}
	lsCaps = ls.Params[2]

	if reqCaps != "" {
		c.WriteMessage(&irc.Message{
			Command: "CAP",
			Params:  []string{"REQ", reqCaps},
		})
		ack := expectMessage(t, c, "CAP")
		if len(ack.Params) < 3 || ack.Params[1] != "ACK" {
			t.Fatalf("expected CAP ACK for %q, got %v", reqCaps, ack)
		}
	}

	userParam := testUsername
	if network != nil {
		userParam += "/" + network.Name
	}

	c.WriteMessage(&irc.Message{
		Command: "PASS",
		Params:  []string{testPassword},
	})
	c.WriteMessage(&irc.Message{
		Command: "NICK",
		Params:  []string{testUsername},
	})
	c.WriteMessage(&irc.Message{
		Command: "USER",
		Params:  []string{userParam, "0", "*", testUsername},
	})
	c.WriteMessage(&irc.Message{
		Command: "CAP",
		Params:  []string{"END"},
	})

	return lsCaps, roundtrip(t, c)
}

func hasCapNotification(msgs []*irc.Message, subCmd, token string) bool {
	for _, m := range findMessages(msgs, "CAP") {
		if len(m.Params) < 3 || m.Params[1] != subCmd {
			continue
		}
		for _, field := range strings.Fields(m.Params[2]) {
			if field == token {
				return true
			}
		}
	}
	return false
}

func TestCapValueForwarding(t *testing.T) {
	const (
		verbatimCap = "example.org/verbatim"
		customCap   = "example.org/custom"
	)

	registerTempExtForTest(t, &testCapValueExt{
		name: "test-verbatim",
		caps: []string{verbatimCap},
	})
	registerTempExtForTest(t, &testCapValueExt{
		name: "test-custom",
		caps: []string{customCap},
		fn: func(capName, upstreamValue string) (string, bool) {
			if upstreamValue == "withdraw" {
				return "", false
			}
			var out []string
			for _, part := range strings.Split(upstreamValue, ",") {
				if strings.HasPrefix(part, "secret=") {
					continue
				}
				if part != "" {
					out = append(out, part)
				}
			}
			return strings.Join(out, ","), true
		},
	})

	db := createTempSqliteDB(t)
	user := createTestUser(t, db)
	network, upstreamLn := createTestUpstream(t, db, user)
	defer upstreamLn.Close()

	srv := NewServer(db)
	srv.Logger = newDebugLogger(t)
	if err := srv.Start(); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer srv.Shutdown()

	uc := mustAccept(t, upstreamLn)
	defer uc.Close()
	registerUpstreamWithCaps(t, uc, strings.Join([]string{
		"batch",
		"message-tags",
		"draft/multiline=max-bytes=4096,max-lines=100",
		verbatimCap + "=mode=fast,v=2",
		customCap + "=public=1,secret=hidden",
	}, " "))

	dc := createTestDownstream(t, srv)
	defer dc.Close()
	_, initMsgs := registerDownstreamCAP302(t, dc, network, "batch message-tags draft/multiline "+verbatimCap+" "+customCap)

	// CAP NEW should carry exact upstream values (and transformed custom ext value).
	if !hasCapNotification(initMsgs, "NEW", "draft/multiline=max-bytes=4096,max-lines=100") {
		t.Fatalf("expected CAP NEW draft/multiline=max-bytes=4096,max-lines=100, got %v", findMessages(initMsgs, "CAP"))
	}
	if !hasCapNotification(initMsgs, "NEW", verbatimCap+"=mode=fast,v=2") {
		t.Fatalf("expected CAP NEW %s=mode=fast,v=2, got %v", verbatimCap, findMessages(initMsgs, "CAP"))
	}
	if !hasCapNotification(initMsgs, "NEW", customCap+"=public=1") {
		t.Fatalf("expected CAP NEW %s=public=1, got %v", customCap, findMessages(initMsgs, "CAP"))
	}

	// Post-registration CAP LS 302 should also advertise the full cap=value tokens.
	dc.WriteMessage(&irc.Message{
		Command: "CAP",
		Params:  []string{"LS", "302"},
	})
	lsMsgs := roundtrip(t, dc)
	if !hasCapNotification(lsMsgs, "LS", "draft/multiline=max-bytes=4096,max-lines=100") {
		t.Fatalf("expected post-reg CAP LS to include draft/multiline value, got %v", findMessages(lsMsgs, "CAP"))
	}
	if !hasCapNotification(lsMsgs, "LS", verbatimCap+"=mode=fast,v=2") {
		t.Fatalf("expected post-reg CAP LS to include %s value, got %v", verbatimCap, findMessages(lsMsgs, "CAP"))
	}
	if !hasCapNotification(lsMsgs, "LS", customCap+"=public=1") {
		t.Fatalf("expected post-reg CAP LS to include %s transformed value, got %v", customCap, findMessages(lsMsgs, "CAP"))
	}

	// Dynamic upstream CAP NEW with updated values propagates immediately to downstream.
	uc.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: "CAP",
		Params:  []string{testUsername, "NEW", "draft/multiline=max-bytes=8192,max-lines=50 " + customCap + "=withdraw"},
	})
	roundtrip(t, uc)
	updateMsgs := roundtrip(t, dc)

	if !hasCapNotification(updateMsgs, "NEW", "draft/multiline=max-bytes=8192,max-lines=50") {
		t.Fatalf("expected dynamic CAP NEW for updated draft/multiline limits, got %v", findMessages(updateMsgs, "CAP"))
	}
	if !hasCapNotification(updateMsgs, "DEL", customCap) {
		t.Fatalf("expected dynamic CAP DEL when CapValueHandler returns ok=false, got %v", findMessages(updateMsgs, "CAP"))
	}

	// Dynamic upstream CAP DEL removes the capability downstream.
	uc.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: "CAP",
		Params:  []string{testUsername, "DEL", verbatimCap},
	})
	roundtrip(t, uc)
	delMsgs := roundtrip(t, dc)
	if !hasCapNotification(delMsgs, "DEL", verbatimCap) {
		t.Fatalf("expected CAP DEL %s after upstream CAP DEL, got %v", verbatimCap, findMessages(delMsgs, "CAP"))
	}

	// Bouncer connection (no network bound) must withdraw draft/multiline.
	dcBouncer := createTestDownstream(t, srv)
	defer dcBouncer.Close()
	_, bouncerInit := registerDownstreamCAP302(t, dcBouncer, nil, "batch message-tags draft/multiline")
	if !hasCapNotification(bouncerInit, "DEL", "draft/multiline") {
		t.Fatalf("expected CAP DEL draft/multiline on bouncer connection, got %v", findMessages(bouncerInit, "CAP"))
	}
}

func TestCapValueForwarding_UnsupportedOrInvalidMultiline(t *testing.T) {
	cases := []struct {
		name         string
		upstreamCaps string
	}{
		{
			name:         "upstream lacks draft/multiline",
			upstreamCaps: "batch message-tags",
		},
		{
			name:         "upstream invalid draft/multiline missing max-bytes",
			upstreamCaps: "batch message-tags draft/multiline=max-lines=10",
		},
		{
			name:         "upstream draft/multiline without batch",
			upstreamCaps: "message-tags draft/multiline=max-bytes=4096",
		},
		{
			name:         "upstream draft/multiline without message-tags",
			upstreamCaps: "batch draft/multiline=max-bytes=4096",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := createTempSqliteDB(t)
			user := createTestUser(t, db)
			network, upstreamLn := createTestUpstream(t, db, user)
			defer upstreamLn.Close()

			srv := NewServer(db)
			srv.Logger = newDebugLogger(t)
			if err := srv.Start(); err != nil {
				t.Fatalf("failed to start server: %v", err)
			}
			defer srv.Shutdown()

			uc := mustAccept(t, upstreamLn)
			defer uc.Close()
			registerUpstreamWithCaps(t, uc, tc.upstreamCaps)

			dc := createTestDownstream(t, srv)
			defer dc.Close()
			_, initMsgs := registerDownstreamCAP302(t, dc, network, "batch message-tags draft/multiline")

			if !hasCapNotification(initMsgs, "DEL", "draft/multiline") {
				t.Fatalf("expected CAP DEL draft/multiline for %q, got %v", tc.upstreamCaps, findMessages(initMsgs, "CAP"))
			}
		})
	}
}
