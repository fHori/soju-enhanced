package msgstore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/database"
	"codeberg.org/emersion/soju/msgstore/znclog"
	"codeberg.org/emersion/soju/xirc"
)

func TestFSStoreMultiline(t *testing.T) {
	root := t.TempDir()
	user := database.NewUser("alice")
	net := database.NewNetwork("ircs://irc.example.org")
	net.ID = 1
	net.Name = "testnet"

	store := NewFSStore(root, user)
	defer store.Close()

	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	lines := []xirc.MultilineLine{
		{Text: "first line"},
		{Text: ""},
		{Text: "second"},
		{Text: "part", Concat: true},
		{Text: ""},
	}
	encoded, err := xirc.EncodeMultilineLines(lines)
	if err != nil {
		t.Fatalf("EncodeMultilineLines failed: %v", err)
	}

	// Record offset before the multiline message.
	beforeID, err := store.LastMsgID(ctx, net, "#room", now)
	if err != nil {
		t.Fatalf("LastMsgID failed: %v", err)
	}

	msg := &irc.Message{
		Tags: irc.Tags{
			"time":                    xirc.FormatServerTime(now.Add(-2 * time.Second)),
			xirc.MultilineInternalTag: encoded,
		},
		Prefix:  &irc.Prefix{Name: "bob", User: "bob", Host: "example.org"},
		Command: "PRIVMSG",
		Params:  []string{"#room", xirc.SanitizeSingleLine(xirc.CombineMultilineLines(lines))},
	}

	afterMultilineID, err := store.Append(ctx, net, "#room", msg)
	if err != nil {
		t.Fatalf("Append multiline failed: %v", err)
	}

	// Verify the log file contains exactly 3 clean non-blank ZNC log lines.
	logPath := store.logPath(net, "#room", now.Add(-2*time.Second).In(time.Local))
	rawBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) failed: %v", filepath.Base(logPath), err)
	}
	logLines := strings.Split(strings.TrimSuffix(string(rawBytes), "\n"), "\n")
	if len(logLines) != 3 {
		t.Fatalf("expected 3 log lines for non-blank multiline parts, got %d: %q", len(logLines), logLines)
	}

	// LoadLatestID from before the multiline message should return all 3 non-blank lines.
	opts := &LoadMessageOptions{Network: net, Entity: "#room", Limit: 50}
	replayed, err := store.LoadLatestID(ctx, beforeID, opts)
	if err != nil {
		t.Fatalf("LoadLatestID(before) failed: %v", err)
	}
	if len(replayed) != 3 {
		t.Fatalf("expected 3 replayed lines from beforeID, got %d: %v", len(replayed), replayed)
	}
	wantTexts := []string{"first line", "second", "part"}
	for i, want := range wantTexts {
		if replayed[i].Params[1] != want {
			t.Errorf("replayed[%d] = %q, want %q", i, replayed[i].Params[1], want)
		}
	}

	// LoadLatestID from afterMultilineID should skip all 3 lines of the multiline message.
	replayedAfter, err := store.LoadLatestID(ctx, afterMultilineID, opts)
	if err != nil {
		t.Fatalf("LoadLatestID(after) failed: %v", err)
	}
	if len(replayedAfter) != 0 {
		t.Fatalf("expected 0 replayed lines after multiline msgID, got %d: %v", len(replayedAfter), replayedAfter)
	}

	// Appending a subsequent single-line message should be returned after afterMultilineID.
	followMsg := &irc.Message{
		Tags:    irc.Tags{"time": xirc.FormatServerTime(now.Add(-1 * time.Second))},
		Prefix:  &irc.Prefix{Name: "bob", User: "bob", Host: "example.org"},
		Command: "PRIVMSG",
		Params:  []string{"#room", "follow-up"},
	}
	if _, err := store.Append(ctx, net, "#room", followMsg); err != nil {
		t.Fatalf("Append follow-up failed: %v", err)
	}
	replayedFollow, err := store.LoadLatestID(ctx, afterMultilineID, opts)
	if err != nil {
		t.Fatalf("LoadLatestID(after follow-up) failed: %v", err)
	}
	if len(replayedFollow) != 1 || replayedFollow[0].Params[1] != "follow-up" {
		t.Fatalf("expected only follow-up after multiline msgID, got %v", replayedFollow)
	}
}

func TestZNCLogSanitizesNewlines(t *testing.T) {
	msg := &irc.Message{
		Prefix:  &irc.Prefix{Name: "bob"},
		Command: "PRIVMSG",
		Params:  []string{"#room", "line1\r\nline2\nline3"},
	}
	line := znclog.MarshalLine(msg, time.Date(2026, 1, 1, 12, 34, 56, 0, time.UTC))
	if strings.ContainsAny(line, "\r\n") {
		t.Fatalf("znclog.MarshalLine leaked raw CR/LF: %q", line)
	}
	if !strings.HasSuffix(line, "<bob> line1 line2 line3") {
		t.Fatalf("unexpected formatted log line: %q", line)
	}
}
