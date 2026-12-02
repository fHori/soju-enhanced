package soju

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/database"
	"codeberg.org/emersion/soju/ext/seedpool"
)

func registerUpstreamWithCaps(t *testing.T, c ircConn, advertisedCaps string) {
	t.Helper()

	msg := expectMessage(t, c, "CAP")
	if len(msg.Params) < 1 || msg.Params[0] != "LS" {
		t.Fatalf("invalid CAP LS: got %v", msg)
	}
	msg = expectMessage(t, c, "NICK")
	nick := msg.Params[0]
	if nick != testUsername {
		t.Fatalf("invalid NICK: want %q, got %v", testUsername, msg)
	}
	expectMessage(t, c, "USER")

	c.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: "CAP",
		Params:  []string{nick, "LS", advertisedCaps},
	})

	req := expectMessage(t, c, "CAP")
	if len(req.Params) < 2 || req.Params[0] != "REQ" {
		t.Fatalf("expected CAP REQ, got %v", req)
	}
	c.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: "CAP",
		Params:  []string{nick, "ACK", req.Params[1]},
	})

	end := expectMessage(t, c, "CAP")
	if len(end.Params) < 1 || end.Params[0] != "END" {
		t.Fatalf("expected CAP END, got %v", end)
	}

	c.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.RPL_WELCOME,
		Params:  []string{nick, "Welcome!"},
	})
	c.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.RPL_YOURHOST,
		Params:  []string{nick, "Your host is soju-test-server"},
	})
	c.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.RPL_CREATED,
		Params:  []string{nick, "Who cares when the server was created?"},
	})
	c.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.RPL_MYINFO,
		Params:  []string{nick, testServerPrefix.Name, "soju", "aiwroO", "OovaimnqpsrtklbeI"},
	})
	c.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.ERR_NOMOTD,
		Params:  []string{nick, "No MOTD"},
	})
}

func registerDownstreamWithCaps(t *testing.T, c ircConn, network *database.Network, requestEnhanced bool) []*irc.Message {
	t.Helper()

	c.WriteMessage(&irc.Message{
		Command: "CAP",
		Params:  []string{"LS", "302"},
	})
	ls := expectMessage(t, c, "CAP")
	if len(ls.Params) < 3 || ls.Params[1] != "LS" {
		t.Fatalf("expected CAP LS reply, got %v", ls)
	}
	if !strings.Contains(ls.Params[2], seedpool.EnhancedCap) {
		t.Fatalf("expected %q in CAP LS, got %q", seedpool.EnhancedCap, ls.Params[2])
	}

	if requestEnhanced {
		c.WriteMessage(&irc.Message{
			Command: "CAP",
			Params:  []string{"REQ", seedpool.EnhancedCap},
		})
		ack := expectMessage(t, c, "CAP")
		if len(ack.Params) < 3 || ack.Params[1] != "ACK" {
			t.Fatalf("expected CAP ACK, got %v", ack)
		}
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
		Params:  []string{testUsername + "/" + network.Name, "0", "*", testUsername},
	})
	c.WriteMessage(&irc.Message{
		Command: "CAP",
		Params:  []string{"END"},
	})

	return roundtrip(t, c)
}

func findMessages(msgs []*irc.Message, cmd string) []*irc.Message {
	var out []*irc.Message
	for _, m := range msgs {
		if m.Command == cmd {
			out = append(out, m)
		}
	}
	return out
}

func TestServer_seedpoolEnhanced(t *testing.T) {
	db := createTempSqliteDB(t)
	user := createTestUser(t, db)
	network, upstream := createTestUpstream(t, db, user)
	defer upstream.Close()

	srv := NewServer(db)
	srv.Logger = newDebugLogger(t)
	if err := srv.Start(); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer srv.Shutdown()

	uc := mustAccept(t, upstream)
	defer uc.Close()
	registerUpstreamWithCaps(t, uc, "multi-prefix "+seedpool.EnhancedCap)

	// Connect one enhanced downstream and one plain downstream.
	dcEnhanced := createTestDownstream(t, srv)
	defer dcEnhanced.Close()
	initEnhanced := registerDownstreamWithCaps(t, dcEnhanced, network, true)
	for _, m := range findMessages(initEnhanced, "CAP") {
		if len(m.Params) >= 3 && m.Params[1] == "DEL" && strings.Contains(m.Params[2], seedpool.EnhancedCap) {
			t.Fatalf("unexpected CAP DEL for %s when upstream supports it: %v", seedpool.EnhancedCap, m)
		}
	}

	dcPlain := createTestDownstream(t, srv)
	defer dcPlain.Close()
	registerDownstreamWithCaps(t, dcPlain, network, false)

	// Upstream joins #seedpool and sends NAMES + SPGROUPS.
	uc.WriteMessage(&irc.Message{
		Prefix:  &irc.Prefix{Name: testUsername, User: testUsername, Host: "seedpool.org"},
		Command: "JOIN",
		Params:  []string{"#seedpool"},
	})
	uc.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.RPL_NAMREPLY,
		Params:  []string{testUsername, "=", "#seedpool", testUsername + " admin"},
	})
	uc.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.RPL_ENDOFNAMES,
		Params:  []string{testUsername, "#seedpool", "End of /NAMES list"},
	})
	seedServPrefix := &irc.Prefix{Name: "SeedServ", User: "SeedServ", Host: "irc.seedpool.org"}
	uc.WriteMessage(&irc.Message{
		Prefix:  seedServPrefix,
		Command: "SPGROUPS",
		Params:  []string{"#seedpool", `{"groups":[{"name":"Sysop","position":100,"users":["admin"]},{"name":"User","position":10,"users":["` + testUsername + `"]}]}`},
	})
	// Another user joins via JOIN + SPJOIN, then changes nick and admin parts.
	uc.WriteMessage(&irc.Message{
		Prefix:  &irc.Prefix{Name: "alice", User: "alice", Host: "seedpool.org"},
		Command: "JOIN",
		Params:  []string{"#seedpool"},
	})
	uc.WriteMessage(&irc.Message{
		Prefix:  seedServPrefix,
		Command: "SPJOIN",
		Params:  []string{"#seedpool", "alice", "VIP"},
	})
	roundtrip(t, uc)

	enhancedMsgs := roundtrip(t, dcEnhanced)
	plainMsgs := roundtrip(t, dcPlain)

	if got := findMessages(enhancedMsgs, "SPGROUPS"); len(got) != 1 {
		t.Fatalf("enhanced downstream expected 1 live SPGROUPS, got %d: %v", len(got), enhancedMsgs)
	}
	if got := findMessages(enhancedMsgs, "SPJOIN"); len(got) != 1 || got[0].Params[1] != "alice" || got[0].Params[2] != "VIP" {
		t.Fatalf("enhanced downstream expected 1 live SPJOIN for alice/VIP, got %v", got)
	}
	if got := findMessages(plainMsgs, "SPGROUPS"); len(got) != 0 {
		t.Fatalf("plain downstream should not receive SPGROUPS, got %v", got)
	}
	if got := findMessages(plainMsgs, "SPJOIN"); len(got) != 0 {
		t.Fatalf("plain downstream should not receive SPJOIN, got %v", got)
	}

	// Update channel membership state via NICK and PART before a third client connects.
	uc.WriteMessage(&irc.Message{
		Prefix:  &irc.Prefix{Name: "alice", User: "alice", Host: "seedpool.org"},
		Command: "NICK",
		Params:  []string{"alice2"},
	})
	uc.WriteMessage(&irc.Message{
		Prefix:  &irc.Prefix{Name: "admin", User: "admin", Host: "seedpool.org"},
		Command: "PART",
		Params:  []string{"#seedpool"},
	})
	roundtrip(t, uc)

	// New enhanced downstream connects after channel is already joined:
	// forwardChannel -> sendNames must replay synthesized SPGROUPS after 366.
	dcReconnected := createTestDownstream(t, srv)
	defer dcReconnected.Close()
	reconnectMsgs := registerDownstreamWithCaps(t, dcReconnected, network, true)

	spgroups := findMessages(reconnectMsgs, "SPGROUPS")
	if len(spgroups) != 1 {
		t.Fatalf("reconnected enhanced downstream expected 1 SPGROUPS, got %d: %v", len(spgroups), reconnectMsgs)
	}
	var payload seedpool.GroupsPayload
	if err := json.Unmarshal([]byte(spgroups[0].Params[1]), &payload); err != nil {
		t.Fatalf("invalid synthesized SPGROUPS JSON: %v", err)
	}
	want := seedpool.GroupsPayload{
		Groups: []seedpool.GroupJSON{
			{Name: "User", Position: 10, Users: []string{testUsername}},
			{Name: "VIP", Position: 9, Users: []string{"alice2"}},
		},
	}
	if !reflect.DeepEqual(payload, want) {
		t.Fatalf("synthesized SPGROUPS mismatch: got %+v, want %+v", payload, want)
	}

	// Explicit NAMES #seedpool should also emit SPGROUPS after EndOfNames.
	dcReconnected.WriteMessage(&irc.Message{
		Command: "NAMES",
		Params:  []string{"#seedpool"},
	})
	namesMsgs := roundtrip(t, dcReconnected)
	if got := findMessages(namesMsgs, "SPGROUPS"); len(got) != 1 {
		t.Fatalf("NAMES #seedpool expected 1 SPGROUPS, got %d: %v", len(got), namesMsgs)
	}
}

func TestServer_seedpoolEnhancedUnsupportedUpstream(t *testing.T) {
	db := createTempSqliteDB(t)
	user := createTestUser(t, db)
	network, upstream := createTestUpstream(t, db, user)
	defer upstream.Close()

	srv := NewServer(db)
	srv.Logger = newDebugLogger(t)
	if err := srv.Start(); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer srv.Shutdown()

	uc := mustAccept(t, upstream)
	defer uc.Close()
	registerUpstreamWithCaps(t, uc, "multi-prefix")

	dc := createTestDownstream(t, srv)
	defer dc.Close()
	msgs := registerDownstreamWithCaps(t, dc, network, true)

	foundDel := false
	for _, m := range findMessages(msgs, "CAP") {
		if len(m.Params) >= 3 && m.Params[1] == "DEL" && strings.Contains(m.Params[2], seedpool.EnhancedCap) {
			foundDel = true
			break
		}
	}
	if !foundDel {
		t.Fatalf("expected CAP DEL %s when upstream does not support it, got %v", seedpool.EnhancedCap, msgs)
	}
}
