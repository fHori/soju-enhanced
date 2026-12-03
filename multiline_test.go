package soju

import (
	"context"
	"strings"
	"testing"
	"time"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/config"
	"codeberg.org/emersion/soju/database"
	"codeberg.org/emersion/soju/msgstore"
	"codeberg.org/emersion/soju/xirc"
)

func readBatchMessages(t *testing.T, c ircConn) (openMsg *irc.Message, body []*irc.Message, closeMsg *irc.Message) {
	t.Helper()
	for {
		msg, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("failed to read batch opener: %v", err)
		}
		if msg.Command == "BATCH" && len(msg.Params) >= 1 && strings.HasPrefix(msg.Params[0], "+") {
			openMsg = msg
			break
		}
	}
	ref := strings.TrimPrefix(openMsg.Params[0], "+")
	for {
		msg, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("failed to read batch body/close: %v", err)
		}
		if msg.Command == "BATCH" && len(msg.Params) >= 1 && msg.Params[0] == "-"+ref {
			closeMsg = msg
			return openMsg, body, closeMsg
		}
		body = append(body, msg)
	}
}

func assertNoInternalMultilineTag(t *testing.T, msgs []*irc.Message) {
	t.Helper()
	for _, m := range msgs {
		if _, ok := m.Tags[xirc.MultilineInternalTag]; ok {
			t.Fatalf("internal tag %s leaked to client in message: %v", xirc.MultilineInternalTag, m)
		}
	}
}

func joinChannelUpstream(t *testing.T, uc ircConn, channel string) {
	t.Helper()
	uc.WriteMessage(&irc.Message{
		Prefix:  &irc.Prefix{Name: testUsername, User: testUsername, Host: "example.org"},
		Command: "JOIN",
		Params:  []string{channel},
	})
	uc.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.RPL_NAMREPLY,
		Params:  []string{testUsername, "=", channel, testUsername + " alice"},
	})
	uc.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: irc.RPL_ENDOFNAMES,
		Params:  []string{testUsername, channel, "End of /NAMES list"},
	})
	roundtrip(t, uc)
}

func TestMultiline_EndToEnd_UpstreamWithEcho(t *testing.T) {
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
	registerUpstreamWithCaps(t, uc, "batch message-tags server-time echo-message labeled-response draft/multiline=max-bytes=4096,max-lines=100")
	joinChannelUpstream(t, uc, "#room")

	// Client A: capable with echo-message & labeled-response.
	dcCapable := createTestDownstream(t, srv)
	defer dcCapable.Close()
	registerDownstreamCAP302(t, dcCapable, network, "batch message-tags server-time echo-message labeled-response draft/multiline")

	// Client B: legacy without draft/multiline (has message-tags & server-time).
	dcLegacy := createTestDownstream(t, srv)
	defer dcLegacy.Close()
	registerDownstreamCAP302(t, dcLegacy, network, "message-tags server-time")

	// Client C: capable with labeled-response, WITHOUT echo-message.
	dcNoEcho := createTestDownstream(t, srv)
	defer dcNoEcho.Close()
	registerDownstreamCAP302(t, dcNoEcho, network, "batch message-tags server-time labeled-response draft/multiline")

	t.Run("capable client PRIVMSG with blank line concat and labeled echo", func(t *testing.T) {
		dcCapable.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "lbl1", "+reply": "prev-id"},
			Command: "BATCH",
			Params:  []string{"+c1", "draft/multiline", "#room"},
		})
		dcCapable.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "c1"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "hello"},
		})
		dcCapable.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "c1"},
			Command: "PRIVMSG",
			Params:  []string{"#room", ""},
		})
		dcCapable.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "c1"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "part1"},
		})
		dcCapable.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "c1", "draft/multiline-concat": ""},
			Command: "PRIVMSG",
			Params:  []string{"#room", "part2"},
		})
		dcCapable.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-c1"},
		})

		uOpen, uBody, uClose := readBatchMessages(t, uc)
		if len(uOpen.Params) != 3 || uOpen.Params[1] != "draft/multiline" || uOpen.Params[2] != "#room" {
			t.Fatalf("unexpected upstream BATCH opener: %v", uOpen)
		}
		if uOpen.Tags["+reply"] != "prev-id" {
			t.Fatalf("expected +reply=prev-id forwarded upstream, got tags %v", uOpen.Tags)
		}
		uLabel := uOpen.Tags["label"]
		if !strings.HasSuffix(uLabel, "-lbl1") {
			t.Fatalf("expected upstream label ending in -lbl1, got %q", uLabel)
		}
		if len(uBody) != 4 {
			t.Fatalf("expected 4 upstream lines, got %d: %v", len(uBody), uBody)
		}
		if uBody[0].Params[1] != "hello" || uBody[1].Params[1] != "" || uBody[2].Params[1] != "part1" || uBody[3].Params[1] != "part2" {
			t.Fatalf("unexpected upstream body lines: %v", uBody)
		}
		if _, hasConcat := uBody[3].Tags["draft/multiline-concat"]; !hasConcat {
			t.Fatalf("expected draft/multiline-concat on line 3 upstream, got %v", uBody[3])
		}
		if uClose == nil {
			t.Fatalf("expected upstream BATCH close")
		}

		// Upstream echoes the multiline batch back with label, time, msgid, and client tag.
		selfPrefix := &irc.Prefix{Name: testUsername, User: testUsername, Host: "example.org"}
		uc.WriteMessage(&irc.Message{
			Tags: irc.Tags{
				"label":  uLabel,
				"time":   "2026-01-01T10:00:00.000Z",
				"msgid":  "m100",
				"+reply": "prev-id",
			},
			Prefix:  selfPrefix,
			Command: "BATCH",
			Params:  []string{"+u1", "draft/multiline", "#room"},
		})
		for _, m := range uBody {
			copyMsg := m.Copy()
			copyMsg.Prefix = selfPrefix
			copyMsg.Tags["batch"] = "u1"
			uc.WriteMessage(copyMsg)
		}
		uc.WriteMessage(&irc.Message{
			Prefix:  selfPrefix,
			Command: "BATCH",
			Params:  []string{"-u1"},
		})
		roundtrip(t, uc)

		// Verify Client A receives a single draft/multiline batch with @label=lbl1 directly on the opener.
		aMsgs := roundtrip(t, dcCapable)
		assertNoInternalMultilineTag(t, aMsgs)

		batches := findMessages(aMsgs, "BATCH")
		if len(batches) != 2 {
			t.Fatalf("expected exactly 2 BATCH messages (open+close, no labeled-response wrapper), got %d: %v", len(batches), aMsgs)
		}
		if batches[0].Params[1] != "draft/multiline" || batches[0].Params[2] != "#room" {
			t.Fatalf("unexpected Client A BATCH opener: %v", batches[0])
		}
		if batches[0].Tags["label"] != "lbl1" {
			t.Fatalf("expected @label=lbl1 directly on draft/multiline opener, got %v", batches[0].Tags)
		}
		if batches[0].Tags["msgid"] != "m100" || batches[0].Tags["+reply"] != "prev-id" {
			t.Fatalf("missing opener tags on Client A: %v", batches[0].Tags)
		}
		aRef := strings.TrimPrefix(batches[0].Params[0], "+")
		if batches[1].Params[0] != "-"+aRef {
			t.Fatalf("mismatched Client A BATCH closer: %v", batches[1])
		}
		aPriv := findMessages(aMsgs, "PRIVMSG")
		if len(aPriv) != 4 {
			t.Fatalf("expected 4 PRIVMSG lines inside Client A batch, got %d: %v", len(aPriv), aPriv)
		}
		if aPriv[0].Params[1] != "hello" || aPriv[1].Params[1] != "" || aPriv[2].Params[1] != "part1" || aPriv[3].Params[1] != "part2" {
			t.Fatalf("unexpected Client A line texts: %v", aPriv)
		}
		if _, ok := aPriv[3].Tags["draft/multiline-concat"]; !ok {
			t.Fatalf("expected draft/multiline-concat on Client A line 3, got %v", aPriv[3])
		}

		// Verify Client B (legacy) receives only the 3 non-blank PRIVMSG lines with msgid on line 0 only.
		bMsgs := roundtrip(t, dcLegacy)
		assertNoInternalMultilineTag(t, bMsgs)
		if got := findMessages(bMsgs, "BATCH"); len(got) != 0 {
			t.Fatalf("legacy client must not receive BATCH, got %v", got)
		}
		bPriv := findMessages(bMsgs, "PRIVMSG")
		if len(bPriv) != 3 {
			t.Fatalf("expected 3 non-blank fallback PRIVMSG lines for legacy client, got %d: %v", len(bPriv), bPriv)
		}
		wantFallback := []string{"hello", "part1", "part2"}
		for i, want := range wantFallback {
			if bPriv[i].Params[1] != want {
				t.Errorf("legacy line %d = %q, want %q", i, bPriv[i].Params[1], want)
			}
			if _, hasConcat := bPriv[i].Tags["draft/multiline-concat"]; hasConcat {
				t.Errorf("legacy line %d leaked draft/multiline-concat: %v", i, bPriv[i])
			}
		}
		if bPriv[0].Tags["msgid"] != "m100" {
			t.Fatalf("expected msgid=m100 on first legacy fallback line, got %v", bPriv[0].Tags)
		}
		if bPriv[1].Tags["msgid"] != "" || bPriv[2].Tags["msgid"] != "" {
			t.Fatalf("msgid must not be repeated on subsequent legacy fallback lines: %v, %v", bPriv[1].Tags, bPriv[2].Tags)
		}

		// Drain Client C (received from Client A as another connected client).
		cMsgs := roundtrip(t, dcNoEcho)
		if len(findMessages(cMsgs, "PRIVMSG")) != 4 {
			t.Fatalf("expected Client C to receive 4 multiline PRIVMSG lines from Client A, got %v", cMsgs)
		}
	})

	t.Run("labeled multiline without echo-message returns ACK to sender", func(t *testing.T) {
		dcNoEcho.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "noecho1"},
			Command: "BATCH",
			Params:  []string{"+ne1", "draft/multiline", "#room"},
		})
		dcNoEcho.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "ne1"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "line A"},
		})
		dcNoEcho.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "ne1"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "line B"},
		})
		dcNoEcho.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-ne1"},
		})

		uOpen, uBody, _ := readBatchMessages(t, uc)
		uLabel := uOpen.Tags["label"]

		selfPrefix := &irc.Prefix{Name: testUsername, User: testUsername, Host: "example.org"}
		uc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": uLabel, "time": "2026-01-01T10:01:00.000Z"},
			Prefix:  selfPrefix,
			Command: "BATCH",
			Params:  []string{"+u2", "draft/multiline", "#room"},
		})
		for _, m := range uBody {
			copyMsg := m.Copy()
			copyMsg.Prefix = selfPrefix
			copyMsg.Tags["batch"] = "u2"
			uc.WriteMessage(copyMsg)
		}
		uc.WriteMessage(&irc.Message{
			Prefix:  selfPrefix,
			Command: "BATCH",
			Params:  []string{"-u2"},
		})
		roundtrip(t, uc)

		cMsgs := roundtrip(t, dcNoEcho)
		acks := findMessages(cMsgs, "ACK")
		if len(acks) != 1 || acks[0].Tags["label"] != "noecho1" {
			t.Fatalf("expected @label=noecho1 ACK for non-echo sender, got %v", cMsgs)
		}
		if len(findMessages(cMsgs, "PRIVMSG")) != 0 {
			t.Fatalf("non-echo sender must not receive echoed PRIVMSG, got %v", cMsgs)
		}

		// Other clients still receive the message.
		aMsgs := roundtrip(t, dcCapable)
		if len(findMessages(aMsgs, "PRIVMSG")) != 2 {
			t.Fatalf("expected Client A to receive 2 lines, got %v", aMsgs)
		}
		bMsgs := roundtrip(t, dcLegacy)
		if len(findMessages(bMsgs, "PRIVMSG")) != 2 {
			t.Fatalf("expected Client B to receive 2 fallback lines, got %v", bMsgs)
		}
	})

	t.Run("upstream NOTICE multiline fans out to capable and legacy clients", func(t *testing.T) {
		alicePrefix := &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"}
		uc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"time": "2026-01-01T10:02:00.000Z", "msgid": "n200"},
			Prefix:  alicePrefix,
			Command: "BATCH",
			Params:  []string{"+un1", "draft/multiline", "#room"},
		})
		uc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "un1"},
			Prefix:  alicePrefix,
			Command: "NOTICE",
			Params:  []string{"#room", "notice one"},
		})
		uc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "un1"},
			Prefix:  alicePrefix,
			Command: "NOTICE",
			Params:  []string{"#room", ""},
		})
		uc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "un1"},
			Prefix:  alicePrefix,
			Command: "NOTICE",
			Params:  []string{"#room", "notice two"},
		})
		uc.WriteMessage(&irc.Message{
			Prefix:  alicePrefix,
			Command: "BATCH",
			Params:  []string{"-un1"},
		})
		roundtrip(t, uc)

		aMsgs := roundtrip(t, dcCapable)
		assertNoInternalMultilineTag(t, aMsgs)
		aNotices := findMessages(aMsgs, "NOTICE")
		if len(aNotices) != 3 || aNotices[0].Params[1] != "notice one" || aNotices[1].Params[1] != "" || aNotices[2].Params[1] != "notice two" {
			t.Fatalf("expected 3 NOTICE lines in Client A multiline batch, got %v", aMsgs)
		}

		bMsgs := roundtrip(t, dcLegacy)
		assertNoInternalMultilineTag(t, bMsgs)
		bNotices := findMessages(bMsgs, "NOTICE")
		if len(bNotices) != 2 || bNotices[0].Params[1] != "notice one" || bNotices[1].Params[1] != "notice two" {
			t.Fatalf("expected 2 non-blank NOTICE lines for legacy client, got %v", bMsgs)
		}
		if bNotices[0].Tags["msgid"] != "n200" || bNotices[1].Tags["msgid"] != "" {
			t.Fatalf("unexpected msgid distribution on NOTICE fallback: %v, %v", bNotices[0].Tags, bNotices[1].Tags)
		}

		roundtrip(t, dcNoEcho)
	})
}

func TestMultiline_UpstreamWithoutEchoMessage(t *testing.T) {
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
	// Upstream supports draft/multiline, batch, message-tags, server-time, but NOT echo-message.
	registerUpstreamWithCaps(t, uc, "batch message-tags server-time draft/multiline=max-bytes=4096,max-lines=100")
	joinChannelUpstream(t, uc, "#room")

	dcCapable := createTestDownstream(t, srv)
	defer dcCapable.Close()
	registerDownstreamCAP302(t, dcCapable, network, "batch message-tags server-time echo-message draft/multiline")

	dcLegacy := createTestDownstream(t, srv)
	defer dcLegacy.Close()
	registerDownstreamCAP302(t, dcLegacy, network, "message-tags server-time")

	dcCapable.WriteMessage(&irc.Message{
		Command: "BATCH",
		Params:  []string{"+s1", "draft/multiline", "#room"},
	})
	dcCapable.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"batch": "s1"},
		Command: "PRIVMSG",
		Params:  []string{"#room", "local line 1"},
	})
	dcCapable.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"batch": "s1"},
		Command: "PRIVMSG",
		Params:  []string{"#room", ""},
	})
	dcCapable.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"batch": "s1"},
		Command: "PRIVMSG",
		Params:  []string{"#room", "local line 2"},
	})
	dcCapable.WriteMessage(&irc.Message{
		Command: "BATCH",
		Params:  []string{"-s1"},
	})

	uOpen, uBody, _ := readBatchMessages(t, uc)
	if uOpen.Params[1] != "draft/multiline" || len(uBody) != 3 {
		t.Fatalf("unexpected upstream batch: open=%v body=%v", uOpen, uBody)
	}

	// Without upstream echo-message, soju synthesizes local echo and fans out immediately.
	aMsgs := roundtrip(t, dcCapable)
	assertNoInternalMultilineTag(t, aMsgs)
	if len(findMessages(aMsgs, "BATCH")) != 2 || len(findMessages(aMsgs, "PRIVMSG")) != 3 {
		t.Fatalf("expected synthesized draft/multiline echo for Client A, got %v", aMsgs)
	}

	bMsgs := roundtrip(t, dcLegacy)
	assertNoInternalMultilineTag(t, bMsgs)
	bPriv := findMessages(bMsgs, "PRIVMSG")
	if len(findMessages(bMsgs, "BATCH")) != 0 || len(bPriv) != 2 || bPriv[0].Params[1] != "local line 1" || bPriv[1].Params[1] != "local line 2" {
		t.Fatalf("expected 2 non-blank fallback lines for legacy client, got %v", bMsgs)
	}
}

func TestMultiline_ValidationErrors(t *testing.T) {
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
	registerUpstreamWithCaps(t, uc, "batch message-tags server-time echo-message labeled-response draft/multiline=max-bytes=12,max-lines=3")
	joinChannelUpstream(t, uc, "#room")

	dc := createTestDownstream(t, srv)
	defer dc.Close()
	registerDownstreamCAP302(t, dc, network, "batch message-tags server-time echo-message labeled-response draft/multiline")

	expectFail := func(t *testing.T, label, wantCode string, extraParams ...string) {
		t.Helper()
		msgs := roundtrip(t, dc)
		fails := findMessages(msgs, "FAIL")
		if len(fails) != 1 {
			t.Fatalf("expected 1 FAIL message (%s), got %d: %v", wantCode, len(fails), msgs)
		}
		f := fails[0]
		if len(f.Params) < 2 || f.Params[0] != "BATCH" || f.Params[1] != wantCode {
			t.Fatalf("got FAIL %v, want FAIL BATCH %s", f, wantCode)
		}
		if label != "" && f.Tags["label"] != label {
			t.Fatalf("expected @label=%s on FAIL, got tags %v", label, f.Tags)
		}
		for i, p := range extraParams {
			if len(f.Params) <= 2+i || f.Params[2+i] != p {
				t.Fatalf("FAIL param[%d] = %v, want %q (full: %v)", 2+i, f.Params, p, f)
			}
		}
	}

	t.Run("max-bytes exceeded including newline and UTF-8 bytes", func(t *testing.T) {
		// "日本語" is 9 UTF-8 bytes; +1 newline + "ab" (2 bytes) = 12 (OK); +1 newline + "c" = 14 (>12 FAIL).
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-bytes"},
			Command: "BATCH",
			Params:  []string{"+b1", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b1"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "日本語"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b1"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "ab"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b1"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "c"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-b1"},
		})
		expectFail(t, "e-bytes", "MULTILINE_MAX_BYTES", "12")
	})

	t.Run("max-lines exceeded", func(t *testing.T) {
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-lines"},
			Command: "BATCH",
			Params:  []string{"+b2", "draft/multiline", "#room"},
		})
		for _, text := range []string{"a", "b", "c", "d"} {
			dc.WriteMessage(&irc.Message{
				Tags:    irc.Tags{"batch": "b2"},
				Command: "PRIVMSG",
				Params:  []string{"#room", text},
			})
		}
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-b2"},
		})
		expectFail(t, "e-lines", "MULTILINE_MAX_LINES", "3")
	})

	t.Run("target mismatch", func(t *testing.T) {
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-target"},
			Command: "BATCH",
			Params:  []string{"+b3", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b3"},
			Command: "PRIVMSG",
			Params:  []string{"#other", "oops"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-b3"},
		})
		expectFail(t, "e-target", "MULTILINE_INVALID_TARGET", "#room", "#other")
	})

	t.Run("blank line with draft/multiline-concat", func(t *testing.T) {
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-concat"},
			Command: "BATCH",
			Params:  []string{"+b4", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b4"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "hi"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b4", "draft/multiline-concat": ""},
			Command: "PRIVMSG",
			Params:  []string{"#room", ""},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-b4"},
		})
		expectFail(t, "e-concat", "MULTILINE_INVALID")
	})

	t.Run("mixed PRIVMSG and NOTICE", func(t *testing.T) {
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-mix"},
			Command: "BATCH",
			Params:  []string{"+b5", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b5"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "hi"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b5"},
			Command: "NOTICE",
			Params:  []string{"#room", "no"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-b5"},
		})
		expectFail(t, "e-mix", "MULTILINE_INVALID")
	})

	t.Run("disallowed tag on member line", func(t *testing.T) {
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-tag"},
			Command: "BATCH",
			Params:  []string{"+b6", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b6", "+client/tag": "bad"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "hi"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-b6"},
		})
		expectFail(t, "e-tag", "MULTILINE_INVALID")
	})

	t.Run("empty and all-blank batches", func(t *testing.T) {
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-empty"},
			Command: "BATCH",
			Params:  []string{"+b7", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-b7"},
		})
		expectFail(t, "e-empty", "MULTILINE_INVALID")

		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-blank"},
			Command: "BATCH",
			Params:  []string{"+b8", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "b8"},
			Command: "PRIVMSG",
			Params:  []string{"#room", ""},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-b8"},
		})
		expectFail(t, "e-blank", "MULTILINE_INVALID")
	})

	t.Run("invalid ref tag and unknown batch type", func(t *testing.T) {
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-ref"},
			Command: "BATCH",
			Params:  []string{"+bad!ref", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-bad!ref"},
		})
		expectFail(t, "e-ref", "INVALID_REFTAG", "bad!ref")

		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "e-type"},
			Command: "BATCH",
			Params:  []string{"+b9", "example/unknown", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-b9"},
		})
		expectFail(t, "e-type", "UNKNOWN_TYPE", "b9", "example/unknown")
	})

	t.Run("invalid targets rejected", func(t *testing.T) {
		for i, badTarget := range []string{"BouncerServ", "#a,#b", "$*"} {
			ref := "bt" + string(rune('1'+i))
			dc.WriteMessage(&irc.Message{
				Command: "BATCH",
				Params:  []string{"+" + ref, "draft/multiline", badTarget},
			})
			dc.WriteMessage(&irc.Message{
				Command: "BATCH",
				Params:  []string{"-" + ref},
			})
			expectFail(t, "", "MULTILINE_INVALID")
		}
	})

	t.Run("concat does not add newline byte and valid batch succeeds after failures", func(t *testing.T) {
		// 6 bytes + concat 6 bytes = 12 bytes (exact max-bytes, succeeds because no '\n').
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "ok-concat"},
			Command: "BATCH",
			Params:  []string{"+ok1", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "ok1"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "123456"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "ok1", "draft/multiline-concat": ""},
			Command: "PRIVMSG",
			Params:  []string{"#room", "789012"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-ok1"},
		})

		uOpen, uBody, _ := readBatchMessages(t, uc)
		if uOpen.Params[1] != "draft/multiline" || len(uBody) != 2 {
			t.Fatalf("expected valid concat batch to reach upstream, got open=%v body=%v", uOpen, uBody)
		}
	})

	t.Run("sendBatchFail preserves original batch label without hijacking caller label", func(t *testing.T) {
		// Case A: opening a second batch with label L2 while L1 is open.
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "L1"},
			Command: "BATCH",
			Params:  []string{"+dup1", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "L2"},
			Command: "BATCH",
			Params:  []string{"+dup2", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-dup1"},
		})
		msgs := roundtrip(t, dc)
		if len(findMessages(msgs, "BATCH")) != 0 {
			t.Fatalf("L1 FAIL must not be wrapped inside an L2 labeled-response batch, got %v", msgs)
		}
		fails := findMessages(msgs, "FAIL")
		if len(fails) != 2 {
			t.Fatalf("expected 2 separate FAILs (L1 and L2), got %d: %v", len(fails), msgs)
		}
		if fails[0].Tags["label"] != "L1" || fails[1].Tags["label"] != "L2" {
			t.Fatalf("expected FAIL labels L1 then L2, got %q and %q (%v)", fails[0].Tags["label"], fails[1].Tags["label"], fails)
		}

		// Case B: unexpected labeled command L4 during open labeled batch L3.
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "L3"},
			Command: "BATCH",
			Params:  []string{"+stray1", "draft/multiline", "#room"},
		})
		dc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "L4"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "unexpected"},
		})
		dc.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-stray1"},
		})
		msgs = roundtrip(t, dc)
		fails = findMessages(msgs, "FAIL")
		acks := findMessages(msgs, "ACK")
		if len(fails) != 1 || fails[0].Tags["label"] != "L3" {
			t.Fatalf("expected single FAIL with @label=L3, got %v", msgs)
		}
		if len(acks) != 1 || acks[0].Tags["label"] != "L4" {
			t.Fatalf("expected ACK with @label=L4, got %v", msgs)
		}
	})

	t.Run("draft/multiline without batch cap is rejected", func(t *testing.T) {
		dcNoBatch := createTestDownstream(t, srv)
		defer dcNoBatch.Close()
		registerDownstreamCAP302(t, dcNoBatch, network, "message-tags draft/multiline")

		dcNoBatch.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"+nb1", "draft/multiline", "#room"},
		})
		dcNoBatch.WriteMessage(&irc.Message{
			Command: "BATCH",
			Params:  []string{"-nb1"},
		})
		msgs := roundtrip(t, dcNoBatch)
		fails := findMessages(msgs, "FAIL")
		if len(fails) != 1 || len(fails[0].Params) < 2 || fails[0].Params[0] != "BATCH" || fails[0].Params[1] != "UNKNOWN_TYPE" {
			t.Fatalf("expected FAIL BATCH UNKNOWN_TYPE without batch cap, got %v", msgs)
		}
	})
}

func TestMultiline_NestedUpstreamLabeledResponseRefCollision(t *testing.T) {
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
	registerUpstreamWithCaps(t, uc, "batch message-tags server-time echo-message labeled-response draft/multiline=max-bytes=4096,max-lines=100")
	joinChannelUpstream(t, uc, "#room")

	// Fresh downstream connection has dc.lastBatchRef == 0, so naive allocation
	// would pick "1" and collide with upstream's outer labeled-response ref "1".
	dc := createTestDownstream(t, srv)
	defer dc.Close()
	registerDownstreamCAP302(t, dc, network, "batch message-tags server-time echo-message labeled-response draft/multiline")

	dc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"label": "nested-lbl"},
		Command: "BATCH",
		Params:  []string{"+c1", "draft/multiline", "#room"},
	})
	dc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"batch": "c1"},
		Command: "PRIVMSG",
		Params:  []string{"#room", "first"},
	})
	dc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"batch": "c1"},
		Command: "PRIVMSG",
		Params:  []string{"#room", "second"},
	})
	dc.WriteMessage(&irc.Message{
		Command: "BATCH",
		Params:  []string{"-c1"},
	})

	uOpen, uBody, _ := readBatchMessages(t, uc)
	uLabel := uOpen.Tags["label"]

	selfPrefix := &irc.Prefix{Name: testUsername, User: testUsername, Host: "example.org"}
	uc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"label": uLabel},
		Prefix:  testServerPrefix,
		Command: "BATCH",
		Params:  []string{"+1", "labeled-response"},
	})
	uc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"batch": "1", "time": "2026-01-01T12:00:00.000Z"},
		Prefix:  selfPrefix,
		Command: "BATCH",
		Params:  []string{"+2", "draft/multiline", "#room"},
	})
	for _, m := range uBody {
		copyMsg := m.Copy()
		copyMsg.Prefix = selfPrefix
		copyMsg.Tags["batch"] = "2"
		uc.WriteMessage(copyMsg)
	}
	uc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"batch": "1"},
		Prefix:  selfPrefix,
		Command: "BATCH",
		Params:  []string{"-2"},
	})
	uc.WriteMessage(&irc.Message{
		Prefix:  testServerPrefix,
		Command: "BATCH",
		Params:  []string{"-1"},
	})
	roundtrip(t, uc)

	msgs := roundtrip(t, dc)
	assertNoInternalMultilineTag(t, msgs)
	batches := findMessages(msgs, "BATCH")
	if len(batches) != 4 {
		t.Fatalf("expected 4 BATCH messages (outer open, inner open, inner close, outer close), got %d: %v", len(batches), msgs)
	}
	if batches[0].Params[0] != "+1" || batches[0].Params[1] != "labeled-response" || batches[0].Tags["label"] != "nested-lbl" {
		t.Fatalf("unexpected outer labeled-response opener: %v", batches[0])
	}
	innerRef := strings.TrimPrefix(batches[1].Params[0], "+")
	if innerRef == "1" {
		t.Fatalf("inner draft/multiline ref collided with outer labeled-response ref \"1\": %v", batches)
	}
	if batches[1].Params[1] != "draft/multiline" || batches[1].Tags["batch"] != "1" {
		t.Fatalf("unexpected inner draft/multiline opener: %v", batches[1])
	}
	if batches[2].Params[0] != "-"+innerRef || batches[2].Tags["batch"] != "1" {
		t.Fatalf("unexpected inner draft/multiline closer: %v", batches[2])
	}
	if batches[3].Params[0] != "-1" {
		t.Fatalf("unexpected outer labeled-response closer: %v", batches[3])
	}
	privs := findMessages(msgs, "PRIVMSG")
	if len(privs) != 2 || privs[0].Tags["batch"] != innerRef || privs[1].Tags["batch"] != innerRef {
		t.Fatalf("expected 2 PRIVMSG lines with @batch=%s, got %v", innerRef, privs)
	}
}

func TestMultiline_StorageAndReplay(t *testing.T) {
	sendUpstreamMultiline := func(t *testing.T, uc ircConn, ref, msgid string, ts time.Time, lines []xirc.MultilineLine) {
		t.Helper()
		alice := &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"}
		uc.WriteMessage(&irc.Message{
			Tags: irc.Tags{
				"time":       xirc.FormatServerTime(ts),
				"msgid":      msgid,
				"+test/meta": "v1",
			},
			Prefix:  alice,
			Command: "BATCH",
			Params:  []string{"+" + ref, "draft/multiline", "#room"},
		})
		for _, line := range lines {
			tags := irc.Tags{"batch": ref}
			if line.Concat {
				tags["draft/multiline-concat"] = ""
			}
			uc.WriteMessage(&irc.Message{
				Tags:    tags,
				Prefix:  alice,
				Command: "PRIVMSG",
				Params:  []string{"#room", line.Text},
			})
		}
		uc.WriteMessage(&irc.Message{
			Prefix:  alice,
			Command: "BATCH",
			Params:  []string{"-" + ref},
		})
		roundtrip(t, uc)
	}

	sampleLines := []xirc.MultilineLine{
		{Text: "alpha"},
		{Text: ""},
		{Text: "joined"},
		{Text: "word", Concat: true},
		{Text: "omega"},
	}

	t.Run("db CHATHISTORY and SEARCH", func(t *testing.T) {
		db := createTempSqliteDB(t)
		user := createTestUser(t, db)
		network, upstreamLn := createTestUpstream(t, db, user)
		defer upstreamLn.Close()

		srv := NewServer(db)
		srv.Logger = newDebugLogger(t)
		cfg := *srv.Config()
		cfg.MsgStore = config.MsgStore{Driver: msgstore.DriverDB}
		srv.SetConfig(&cfg)
		if err := srv.Start(); err != nil {
			t.Fatalf("failed to start server: %v", err)
		}
		defer srv.Shutdown()

		uc := mustAccept(t, upstreamLn)
		defer uc.Close()
		registerUpstreamWithCaps(t, uc, "batch message-tags server-time echo-message labeled-response draft/multiline=max-bytes=4096,max-lines=100")
		joinChannelUpstream(t, uc, "#room")

		baseTime := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
		sendUpstreamMultiline(t, uc, "db1", "db-msg-1", baseTime, sampleLines)

		// Capable client: CHATHISTORY LATEST returns nested draft/multiline batch inside chathistory.
		dcCapable := createTestDownstream(t, srv)
		defer dcCapable.Close()
		registerDownstreamCAP302(t, dcCapable, network, "batch message-tags server-time labeled-response draft/multiline draft/chathistory soju.im/search")

		dcCapable.WriteMessage(&irc.Message{
			Command: "CHATHISTORY",
			Params:  []string{"LATEST", "#room", "*", "10"},
		})
		histMsgs := roundtrip(t, dcCapable)
		assertNoInternalMultilineTag(t, histMsgs)

		batches := findMessages(histMsgs, "BATCH")
		if len(batches) != 4 {
			t.Fatalf("expected 4 BATCH messages (chathistory open, multiline open, multiline close, chathistory close), got %d: %v", len(batches), histMsgs)
		}
		outerRef := strings.TrimPrefix(batches[0].Params[0], "+")
		if batches[0].Params[1] != "chathistory" {
			t.Fatalf("expected outer chathistory batch, got %v", batches[0])
		}
		if batches[1].Params[1] != "draft/multiline" || batches[1].Tags["batch"] != outerRef {
			t.Fatalf("expected inner draft/multiline batch nested in %q, got %v", outerRef, batches[1])
		}
		innerRef := strings.TrimPrefix(batches[1].Params[0], "+")
		if batches[2].Params[0] != "-"+innerRef || batches[2].Tags["batch"] != outerRef {
			t.Fatalf("expected inner close -%s with @batch=%s, got %v", innerRef, outerRef, batches[2])
		}
		if batches[3].Params[0] != "-"+outerRef {
			t.Fatalf("expected outer close -%s, got %v", outerRef, batches[3])
		}
		if batches[1].Tags["msgid"] != "db-msg-1" || batches[1].Tags["+test/meta"] != "v1" {
			t.Fatalf("expected preserved tags on replayed multiline opener, got %v", batches[1].Tags)
		}
		privs := findMessages(histMsgs, "PRIVMSG")
		if len(privs) != 5 {
			t.Fatalf("expected 5 lines inside replayed multiline batch, got %d: %v", len(privs), privs)
		}
		if privs[0].Params[1] != "alpha" || privs[1].Params[1] != "" || privs[2].Params[1] != "joined" || privs[3].Params[1] != "word" || privs[4].Params[1] != "omega" {
			t.Fatalf("unexpected replayed lines: %v", privs)
		}
		if _, ok := privs[3].Tags["draft/multiline-concat"]; !ok {
			t.Fatalf("expected draft/multiline-concat preserved on replayed line 3, got %v", privs[3])
		}

		// Labeled CHATHISTORY LATEST should properly nest labeled-response > chathistory > draft/multiline.
		dcCapable.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"label": "hist-lbl"},
			Command: "CHATHISTORY",
			Params:  []string{"LATEST", "#room", "*", "10"},
		})
		labeledHist := roundtrip(t, dcCapable)
		labeledBatches := findMessages(labeledHist, "BATCH")
		if len(labeledBatches) != 6 || labeledBatches[0].Params[1] != "labeled-response" || labeledBatches[0].Tags["label"] != "hist-lbl" {
			t.Fatalf("expected labeled-response > chathistory > draft/multiline nesting, got %v", labeledBatches)
		}

		// SEARCH matches concatenated word ("joinedword") and replays as draft/multiline inside soju.im/search.
		dcCapable.WriteMessage(&irc.Message{
			Command: "SEARCH",
			Params:  []string{"in=#room;text=joinedword"},
		})
		searchMsgs := roundtrip(t, dcCapable)
		assertNoInternalMultilineTag(t, searchMsgs)
		searchBatches := findMessages(searchMsgs, "BATCH")
		if len(searchBatches) != 4 || searchBatches[0].Params[1] != "soju.im/search" || searchBatches[1].Params[1] != "draft/multiline" {
			t.Fatalf("expected soju.im/search > draft/multiline batch for SEARCH, got %v", searchMsgs)
		}

		// Legacy client: CHATHISTORY LATEST returns only non-blank split lines inside chathistory batch.
		dcLegacy := createTestDownstream(t, srv)
		defer dcLegacy.Close()
		registerDownstreamCAP302(t, dcLegacy, network, "batch message-tags server-time draft/chathistory")

		dcLegacy.WriteMessage(&irc.Message{
			Command: "CHATHISTORY",
			Params:  []string{"LATEST", "#room", "*", "10"},
		})
		legacyHist := roundtrip(t, dcLegacy)
		assertNoInternalMultilineTag(t, legacyHist)
		legacyBatches := findMessages(legacyHist, "BATCH")
		if len(legacyBatches) != 2 || legacyBatches[0].Params[1] != "chathistory" {
			t.Fatalf("legacy CHATHISTORY should only have chathistory batch (no draft/multiline), got %v", legacyBatches)
		}
		legacyPrivs := findMessages(legacyHist, "PRIVMSG")
		if len(legacyPrivs) != 4 {
			t.Fatalf("expected 4 non-blank fallback lines in legacy CHATHISTORY, got %d: %v", len(legacyPrivs), legacyPrivs)
		}
		if legacyPrivs[0].Tags["msgid"] != "db-msg-1" || legacyPrivs[1].Tags["msgid"] != "" {
			t.Fatalf("expected msgid only on first legacy CHATHISTORY fallback line, got %v", legacyPrivs)
		}
	})

	t.Run("fs CHATHISTORY", func(t *testing.T) {
		db := createTempSqliteDB(t)
		user := createTestUser(t, db)
		network, upstreamLn := createTestUpstream(t, db, user)
		defer upstreamLn.Close()

		srv := NewServer(db)
		srv.Logger = newDebugLogger(t)
		cfg := *srv.Config()
		cfg.MsgStore = config.MsgStore{Driver: msgstore.DriverFS, Source: t.TempDir()}
		srv.SetConfig(&cfg)
		if err := srv.Start(); err != nil {
			t.Fatalf("failed to start server: %v", err)
		}
		defer srv.Shutdown()

		uc := mustAccept(t, upstreamLn)
		defer uc.Close()
		registerUpstreamWithCaps(t, uc, "batch message-tags server-time draft/multiline=max-bytes=4096,max-lines=100")
		joinChannelUpstream(t, uc, "#room")

		baseTime := time.Now().Add(-5 * time.Second).Truncate(time.Second)
		sendUpstreamMultiline(t, uc, "fs1", "fs-msg-1", baseTime, sampleLines)

		dc := createTestDownstream(t, srv)
		defer dc.Close()
		registerDownstreamCAP302(t, dc, network, "batch message-tags server-time draft/multiline draft/chathistory")

		dc.WriteMessage(&irc.Message{
			Command: "CHATHISTORY",
			Params:  []string{"LATEST", "#room", "*", "10"},
		})
		histMsgs := roundtrip(t, dc)
		assertNoInternalMultilineTag(t, histMsgs)
		privs := findMessages(histMsgs, "PRIVMSG")
		want := []string{"alpha", "joined", "word", "omega"}
		if len(privs) != len(want) {
			t.Fatalf("expected %d non-blank lines from fs CHATHISTORY, got %d: %v", len(want), len(privs), privs)
		}
		for i, w := range want {
			if privs[i].Params[1] != w {
				t.Errorf("fs CHATHISTORY[%d] = %q, want %q", i, privs[i].Params[1], w)
			}
		}
	})

	t.Run("memory backlog replay", func(t *testing.T) {
		db := createTempSqliteDB(t)
		user := createTestUser(t, db)
		network, upstreamLn := createTestUpstream(t, db, user)
		defer upstreamLn.Close()

		srv := NewServer(db)
		srv.Logger = newDebugLogger(t)
		cfg := *srv.Config()
		cfg.MsgStore = config.MsgStore{Driver: msgstore.DriverMemory}
		srv.SetConfig(&cfg)
		if err := srv.Start(); err != nil {
			t.Fatalf("failed to start server: %v", err)
		}
		defer srv.Shutdown()

		uc := mustAccept(t, upstreamLn)
		defer uc.Close()
		registerUpstreamWithCaps(t, uc, "batch message-tags server-time draft/multiline=max-bytes=4096,max-lines=100")
		joinChannelUpstream(t, uc, "#room")

		connectWithClientName := func(clientName, reqCaps string) (ircConn, []*irc.Message) {
			dc := createTestDownstream(t, srv)
			dc.WriteMessage(&irc.Message{Command: "CAP", Params: []string{"LS", "302"}})
			expectMessage(t, dc, "CAP")
			if reqCaps != "" {
				dc.WriteMessage(&irc.Message{Command: "CAP", Params: []string{"REQ", reqCaps}})
				expectMessage(t, dc, "CAP")
			}
			dc.WriteMessage(&irc.Message{Command: "PASS", Params: []string{testPassword}})
			dc.WriteMessage(&irc.Message{Command: "NICK", Params: []string{testUsername}})
			dc.WriteMessage(&irc.Message{Command: "USER", Params: []string{testUsername + "@" + clientName + "/" + network.Name, "0", "*", testUsername}})
			dc.WriteMessage(&irc.Message{Command: "CAP", Params: []string{"END"}})
			return dc, roundtrip(t, dc)
		}

		// Connect both clients, receive message 1, ACK PINGs, then disconnect.
		dcCap, _ := connectWithClientName("capclient", "batch message-tags server-time draft/multiline")
		dcLeg, _ := connectWithClientName("legclient", "message-tags server-time")

		uc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"time": xirc.FormatServerTime(time.Now().Add(-3 * time.Second))},
			Prefix:  &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"},
			Command: "PRIVMSG",
			Params:  []string{"#room", "seed message"},
		})
		roundtrip(t, uc)

		for _, c := range []ircConn{dcCap, dcLeg} {
			for _, m := range roundtrip(t, c) {
				if m.Command == "PING" {
					c.WriteMessage(&irc.Message{Command: "PONG", Params: m.Params})
				}
			}
			roundtrip(t, c)
			c.Close()
		}

		// Deliver a multiline message while both clients are offline.
		sendUpstreamMultiline(t, uc, "mem1", "mem-msg-1", time.Now().Add(-1*time.Second), sampleLines)

		// Reconnect capable client: expects nested draft/multiline inside chathistory backlog.
		dcCap2, capBacklog := connectWithClientName("capclient", "batch message-tags server-time draft/multiline")
		defer dcCap2.Close()
		assertNoInternalMultilineTag(t, capBacklog)
		capBatches := findMessages(capBacklog, "BATCH")
		if len(capBatches) != 4 || capBatches[0].Params[1] != "chathistory" || capBatches[1].Params[1] != "draft/multiline" {
			t.Fatalf("expected nested draft/multiline in memory backlog for capable client, got %v", capBatches)
		}
		if len(findMessages(capBacklog, "PRIVMSG")) != 5 {
			t.Fatalf("expected 5 lines in capable memory backlog, got %v", findMessages(capBacklog, "PRIVMSG"))
		}

		// Reconnect legacy client: expects split non-blank lines without BATCH.
		dcLeg2, legBacklog := connectWithClientName("legclient", "message-tags server-time")
		defer dcLeg2.Close()
		assertNoInternalMultilineTag(t, legBacklog)
		if len(findMessages(legBacklog, "BATCH")) != 0 {
			t.Fatalf("legacy memory backlog must not contain BATCH, got %v", findMessages(legBacklog, "BATCH"))
		}
		legPrivs := findMessages(legBacklog, "PRIVMSG")
		if len(legPrivs) != 4 {
			t.Fatalf("expected 4 non-blank lines in legacy memory backlog, got %d: %v", len(legPrivs), legPrivs)
		}
	})
}

func TestMultiline_DetachedChannel(t *testing.T) {
	db := createTempSqliteDB(t)
	user := createTestUser(t, db)
	network, upstreamLn := createTestUpstream(t, db, user)
	defer upstreamLn.Close()

	// Pre-configure #detached as detached with highlight relay.
	ch := &database.Channel{
		Name:          "#detached",
		Detached:      true,
		RelayDetached: database.FilterHighlight,
		ReattachOn:    database.FilterNone,
	}
	if err := db.StoreChannel(context.Background(), network.ID, ch); err != nil {
		t.Fatalf("failed to store channel: %v", err)
	}

	srv := NewServer(db)
	srv.Logger = newDebugLogger(t)
	if err := srv.Start(); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer srv.Shutdown()

	uc := mustAccept(t, upstreamLn)
	defer uc.Close()
	registerUpstreamWithCaps(t, uc, "batch message-tags server-time draft/multiline=max-bytes=4096,max-lines=100")
	joinChannelUpstream(t, uc, "#detached")

	dc := createTestDownstream(t, srv)
	defer dc.Close()
	registerDownstreamCAP302(t, dc, network, "batch message-tags server-time draft/multiline")

	alice := &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"}
	uc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"time": xirc.FormatServerTime(time.Now())},
		Prefix:  alice,
		Command: "BATCH",
		Params:  []string{"+det1", "draft/multiline", "#detached"},
	})
	uc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"batch": "det1"},
		Prefix:  alice,
		Command: "PRIVMSG",
		Params:  []string{"#detached", "first line"},
	})
	uc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"batch": "det1"},
		Prefix:  alice,
		Command: "PRIVMSG",
		Params:  []string{"#detached", "hey " + testUsername + " ping!"},
	})
	uc.WriteMessage(&irc.Message{
		Prefix:  alice,
		Command: "BATCH",
		Params:  []string{"-det1"},
	})
	roundtrip(t, uc)

	msgs := roundtrip(t, dc)
	assertNoInternalMultilineTag(t, msgs)
	if got := findMessages(msgs, "PRIVMSG"); len(got) != 0 {
		t.Fatalf("detached channel must not forward PRIVMSG directly, got %v", got)
	}
	notices := findMessages(msgs, "NOTICE")
	if len(notices) != 1 {
		t.Fatalf("expected 1 detached highlight relay NOTICE, got %v", msgs)
	}
	if !strings.Contains(notices[0].Params[1], "highlight in #detached:") || !strings.Contains(notices[0].Params[1], testUsername) {
		t.Fatalf("unexpected detached relay NOTICE: %v", notices[0])
	}
	if strings.ContainsAny(notices[0].Params[1], "\r\n") {
		t.Fatalf("detached relay NOTICE contains raw newline: %q", notices[0].Params[1])
	}
}

func TestMultiline_SpoofedInternalTagFromUpstream(t *testing.T) {
	db := createTempSqliteDB(t)
	user := createTestUser(t, db)
	network, upstreamLn := createTestUpstream(t, db, user)
	defer upstreamLn.Close()

	srv := NewServer(db)
	srv.Logger = newDebugLogger(t)
	cfg := *srv.Config()
	cfg.MsgStore = config.MsgStore{Driver: msgstore.DriverDB}
	srv.SetConfig(&cfg)
	if err := srv.Start(); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer srv.Shutdown()

	uc := mustAccept(t, upstreamLn)
	defer uc.Close()
	registerUpstreamWithCaps(t, uc, "batch message-tags server-time draft/multiline=max-bytes=4096,max-lines=100")
	joinChannelUpstream(t, uc, "#room")

	dcCapable := createTestDownstream(t, srv)
	defer dcCapable.Close()
	registerDownstreamCAP302(t, dcCapable, network, "batch message-tags server-time draft/multiline draft/chathistory")

	dcLegacy := createTestDownstream(t, srv)
	defer dcLegacy.Close()
	registerDownstreamCAP302(t, dcLegacy, network, "message-tags server-time")

	// Rogue upstream sends a normal PRIVMSG with a forged internal multiline tag.
	alice := &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"}
	uc.WriteMessage(&irc.Message{
		Tags: irc.Tags{
			"time":                    xirc.FormatServerTime(time.Now().Add(-5 * time.Second)),
			xirc.MultilineInternalTag: `[{"t":"spoofed"}]`,
		},
		Prefix:  alice,
		Command: "PRIVMSG",
		Params:  []string{"#room", "real text"},
	})
	roundtrip(t, uc)

	for name, dc := range map[string]ircConn{"capable": dcCapable, "legacy": dcLegacy} {
		msgs := roundtrip(t, dc)
		assertNoInternalMultilineTag(t, msgs)
		if batches := findMessages(msgs, "BATCH"); len(batches) != 0 {
			t.Fatalf("%s client must not receive BATCH for spoofed internal tag, got %v", name, batches)
		}
		privs := findMessages(msgs, "PRIVMSG")
		if len(privs) != 1 || privs[0].Params[1] != "real text" {
			t.Fatalf("%s client expected single PRIVMSG with \"real text\", got %v", name, privs)
		}
	}

	// CHATHISTORY replay must also serve the real single-line message, not spoofed lines.
	dcCapable.WriteMessage(&irc.Message{
		Command: "CHATHISTORY",
		Params:  []string{"LATEST", "#room", "*", "10"},
	})
	histMsgs := roundtrip(t, dcCapable)
	assertNoInternalMultilineTag(t, histMsgs)
	histBatches := findMessages(histMsgs, "BATCH")
	if len(histBatches) != 2 || histBatches[0].Params[1] != "chathistory" {
		t.Fatalf("CHATHISTORY must not contain a spoofed draft/multiline batch, got %v", histBatches)
	}
	histPrivs := findMessages(histMsgs, "PRIVMSG")
	if len(histPrivs) != 1 || histPrivs[0].Params[1] != "real text" {
		t.Fatalf("CHATHISTORY expected \"real text\", got %v", histPrivs)
	}
}

func TestMultiline_OversizedUpstreamBatchDropped(t *testing.T) {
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
	registerUpstreamWithCaps(t, uc, "batch message-tags server-time draft/multiline=max-bytes=4096,max-lines=100")
	joinChannelUpstream(t, uc, "#room")

	dc := createTestDownstream(t, srv)
	defer dc.Close()
	registerDownstreamCAP302(t, dc, network, "batch message-tags server-time draft/multiline")

	alice := &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"}

	// Case 1: upstream batch exceeding defensive byte ceiling (64 KiB).
	uc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"time": xirc.FormatServerTime(time.Now())},
		Prefix:  alice,
		Command: "BATCH",
		Params:  []string{"+bigbytes", "draft/multiline", "#room"},
	})
	chunk := strings.Repeat("a", 400)
	for i := 0; i < 170; i++ { // 170 * 401 > 65536 bytes
		uc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "bigbytes"},
			Prefix:  alice,
			Command: "PRIVMSG",
			Params:  []string{"#room", chunk},
		})
	}
	uc.WriteMessage(&irc.Message{
		Prefix:  alice,
		Command: "BATCH",
		Params:  []string{"-bigbytes"},
	})
	roundtrip(t, uc)

	// Case 2: upstream batch exceeding defensive line ceiling (1024 lines).
	uc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"time": xirc.FormatServerTime(time.Now())},
		Prefix:  alice,
		Command: "BATCH",
		Params:  []string{"+biglines", "draft/multiline", "#room"},
	})
	for i := 0; i < 1030; i++ {
		uc.WriteMessage(&irc.Message{
			Tags:    irc.Tags{"batch": "biglines"},
			Prefix:  alice,
			Command: "PRIVMSG",
			Params:  []string{"#room", "x"},
		})
	}
	uc.WriteMessage(&irc.Message{
		Prefix:  alice,
		Command: "BATCH",
		Params:  []string{"-biglines"},
	})
	roundtrip(t, uc)

	// Subsequent normal message should still be delivered cleanly.
	uc.WriteMessage(&irc.Message{
		Tags:    irc.Tags{"time": xirc.FormatServerTime(time.Now())},
		Prefix:  alice,
		Command: "PRIVMSG",
		Params:  []string{"#room", "after oversized"},
	})
	roundtrip(t, uc)

	msgs := roundtrip(t, dc)
	assertNoInternalMultilineTag(t, msgs)
	if batches := findMessages(msgs, "BATCH"); len(batches) != 0 {
		t.Fatalf("oversized upstream batches must be dropped, got BATCH: %v", batches)
	}
	privs := findMessages(msgs, "PRIVMSG")
	if len(privs) != 1 || privs[0].Params[1] != "after oversized" {
		t.Fatalf("expected only \"after oversized\" after dropping oversized batches, got %d messages: %v", len(privs), privs)
	}
}
