package soju

import (
	"slices"
	"testing"

	"gopkg.in/irc.v4"
)

func metadataParams(msgs []*irc.Message, cmd, key string) [][]string {
	var l [][]string
	for _, msg := range findMessages(msgs, cmd) {
		if len(msg.Params) > 2 && (msg.Params[1] == key || msg.Params[2] == key) {
			l = append(l, msg.Params)
		}
	}
	return l
}

func TestUpstreamMetadata(t *testing.T) {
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
	registerUpstreamWithCaps(t, uc, "batch message-tags labeled-response draft/metadata-2=before-connect,max-subs=2,max-keys=9")

	sub := expectMessage(t, uc, "METADATA")
	if !slices.Equal(sub.Params, []string{"*", "SUB", "avatar", "display-name"}) {
		t.Fatalf("unexpected upstream subscription: %v", sub)
	}
	expectMessage(t, uc, "METADATA") // LIST

	send := func(raw ...string) {
		t.Helper()
		for _, s := range raw {
			uc.WriteMessage(irc.MustParseMessage(s))
		}
		roundtrip(t, uc)
	}

	send(
		":srv 770 "+testUsername+" avatar display-name",
		":"+testUsername+"!u@h JOIN #chan",
		":srv 353 "+testUsername+" = #chan :"+testUsername+" alice bob",
		":srv 366 "+testUsername+" #chan :End",
		":srv BATCH +1 metadata #chan",
		"@batch=1 :srv 761 * alice avatar * https://example.org/alice.png",
		"@batch=1 :srv METADATA bob avatar * https://example.org/bob.png",
		"@batch=1 :srv METADATA bob example.org/other * ignored",
		":srv BATCH -1",
	)

	dc := createTestDownstream(t, srv)
	defer dc.Close()
	registerDownstreamCAP302(t, dc, network, "batch message-tags cap-notify draft/metadata-2")
	other := createTestDownstream(t, srv)
	defer other.Close()
	registerDownstreamCAP302(t, other, network, "batch message-tags draft/metadata-2")

	do := func(c ircConn, params ...string) []*irc.Message {
		t.Helper()
		c.WriteMessage(&irc.Message{Command: "METADATA", Params: params})
		return roundtrip(t, c)
	}

	// The cache is sent on subscription
	msgs := do(dc, "*", "SUB", "avatar", "nope")
	if l := metadataParams(msgs, "METADATA", "avatar"); len(l) != 2 {
		t.Fatalf("expected two avatars, got %v", msgs)
	}
	if len(findMessages(msgs, "770")) != 1 || len(findMessages(msgs, "FAIL")) != 1 {
		t.Fatalf("expected one accepted and one refused key, got %v", msgs)
	}

	// Live changes only reach subscribed clients; the cache follows nicks
	send(
		":alice!u@h NICK carol",
		":srv 761 * carol avatar * https://example.org/carol.png",
		":srv 766 * bob avatar :key not set",
	)
	msgs = roundtrip(t, dc)
	l := metadataParams(msgs, "METADATA", "avatar")
	if len(l) != 2 || !slices.Equal(l[0], []string{"carol", "avatar", "*", "https://example.org/carol.png"}) || !slices.Equal(l[1], []string{"bob", "avatar", "*"}) {
		t.Fatalf("unexpected updates: %v", l)
	}
	if msgs = roundtrip(t, other); len(findMessages(msgs, "METADATA")) != 0 {
		t.Fatalf("unsubscribed client got metadata: %v", msgs)
	}

	// Metadata sent in response to a client's JOIN is for everyone
	dc.WriteMessage(&irc.Message{Command: "JOIN", Params: []string{"#two"}})
	join := expectMessage(t, uc, "JOIN")
	send(
		"@label="+join.Tags["label"]+" :srv BATCH +2 labeled-response",
		"@batch=2 :"+testUsername+"!u@h JOIN #two",
		"@batch=2 :srv BATCH +3 metadata #two",
		"@batch=3 :srv 761 * dave avatar * https://example.org/dave.png",
		":srv BATCH -3",
		"@batch=2 :srv 353 "+testUsername+" = #two :"+testUsername+" dave",
		"@batch=2 :srv 366 "+testUsername+" #two :End",
		":srv BATCH -2",
		":dave!u@h QUIT :bye",
	)
	l = metadataParams(roundtrip(t, dc), "METADATA", "avatar")
	if !slices.ContainsFunc(l, func(params []string) bool { return params[0] == "dave" }) {
		t.Fatalf("expected the avatar of a user in the joined channel, got %v", l)
	}

	// Known users are answered from the cache
	msgs = do(other, "carol", "GET", "avatar", "display-name")
	if len(metadataParams(msgs, "761", "avatar")) != 1 || len(metadataParams(msgs, "766", "display-name")) != 1 {
		t.Fatalf("unexpected GET reply: %v", msgs)
	}

	// Keys the server refused to subscribe us to are looked up upstream
	other.WriteMessage(&irc.Message{Command: "METADATA", Params: []string{"carol", "GET", "pronouns"}})
	pronouns := expectMessage(t, uc, "METADATA")
	if !slices.Equal(pronouns.Params, []string{"carol", "GET", "pronouns"}) {
		t.Fatalf("unexpected upstream GET: %v", pronouns)
	}
	send("@label=" + pronouns.Tags["label"] + " :srv 761 " + testUsername + " carol pronouns * she/her")
	if msgs = roundtrip(t, other); len(metadataParams(msgs, "761", "pronouns")) != 1 {
		t.Fatalf("expected a reply to GET, got %v", msgs)
	}

	// Setting a key goes upstream; the other clients are told about it
	other.WriteMessage(&irc.Message{Command: "METADATA", Params: []string{"*", "SET", "avatar", "https://example.org/me.png"}})
	set := expectMessage(t, uc, "METADATA")
	if !slices.Equal(set.Params, []string{"*", "SET", "avatar", "https://example.org/me.png"}) || set.Tags["label"] == "" {
		t.Fatalf("unexpected upstream SET: %v", set)
	}
	send("@label=" + set.Tags["label"] + " :srv 761 " + testUsername + " " + testUsername + " avatar * https://example.org/me.png")
	if msgs = roundtrip(t, other); len(metadataParams(msgs, "761", "avatar")) != 1 {
		t.Fatalf("expected a reply to SET, got %v", msgs)
	}
	if msgs = roundtrip(t, dc); len(metadataParams(msgs, "METADATA", "avatar")) != 1 {
		t.Fatalf("expected the other client to hear about SET, got %v", msgs)
	}

	// soju's own keys never go upstream
	do(dc, "bob", "SET", "soju.im/muted", "1")
	if msgs = roundtrip(t, uc); len(findMessages(msgs, "METADATA")) != 0 {
		t.Fatalf("soju.im key sent upstream: %v", msgs)
	}

	// Strangers are looked up upstream, and not kept
	dc.WriteMessage(&irc.Message{Command: "METADATA", Params: []string{"zed", "GET", "avatar"}})
	get := expectMessage(t, uc, "METADATA")
	send("@label=" + get.Tags["label"] + " :srv 761 " + testUsername + " zed avatar * https://example.org/zed.png")
	if msgs = roundtrip(t, dc); len(metadataParams(msgs, "761", "avatar")) != 1 {
		t.Fatalf("expected a reply to GET, got %v", msgs)
	}
	// Neither are users who left
	send(":carol!u@h QUIT :bye")
	roundtrip(t, dc)
	do(dc, "*", "UNSUB", "avatar")
	msgs = do(dc, "*", "SUB", "avatar")
	if l := metadataParams(msgs, "METADATA", "avatar"); len(l) != 1 || l[0][0] != testUsername {
		t.Fatalf("expected only our own avatar to be left, got %v", l)
	}

	// Users who are only monitored are looked up, and forgotten once offline
	send(":srv 730 "+testUsername+" :erin!u@h", ":srv METADATA erin avatar * https://example.org/erin.png")
	send(":srv 731 " + testUsername + " :erin")
	roundtrip(t, dc)
	dc.WriteMessage(&irc.Message{Command: "METADATA", Params: []string{"erin", "GET", "avatar"}})
	get = expectMessage(t, uc, "METADATA")
	if !slices.Equal(get.Params, []string{"erin", "GET", "avatar"}) {
		t.Fatalf("unexpected upstream GET: %v", get)
	}
	do(dc, "*", "UNSUB", "avatar")
	msgs = do(dc, "*", "SUB", "avatar")
	if l := metadataParams(msgs, "METADATA", "avatar"); len(l) != 1 {
		t.Fatalf("expected the offline user to be forgotten, got %v", l)
	}

	// Clients hear that everything is gone when the connection is lost
	uc.Close()
	var removed *irc.Message
	for removed == nil || removed.Command != "METADATA" {
		var err error
		if removed, err = dc.ReadMessage(); err != nil {
			t.Fatalf("expected our avatar to be removed: %v", err)
		}
	}
	if !slices.Equal(removed.Params, []string{testUsername, "avatar", "*"}) {
		t.Fatalf("expected our avatar to be removed, got %v", removed)
	}
}

func TestUpstreamMetadata_syncLater(t *testing.T) {
	db := createTempSqliteDB(t)
	user := createTestUser(t, db)
	_, upstreamLn := createTestUpstream(t, db, user)
	defer upstreamLn.Close()

	srv := NewServer(db)
	srv.Logger = newDebugLogger(t)
	if err := srv.Start(); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer srv.Shutdown()

	uc := mustAccept(t, upstreamLn)
	defer uc.Close()
	registerUpstreamWithCaps(t, uc, "batch message-tags draft/metadata-2")
	expectMessage(t, uc, "METADATA")
	expectMessage(t, uc, "METADATA")
	expectMessage(t, uc, "AWAY")

	uc.WriteMessage(irc.MustParseMessage(":srv 774 " + testUsername + " *ALL 0"))
	msg := expectMessage(t, uc, "METADATA")
	if !slices.Equal(msg.Params, []string{"*ALL", "SYNC"}) {
		t.Fatalf("expected a sync, got %v", msg)
	}
}
