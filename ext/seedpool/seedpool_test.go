package seedpool

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/irc.v4"

	"codeberg.org/emersion/soju/xirc"
)

func TestChannelGroups(t *testing.T) {
	prefix := &irc.Prefix{Name: "SeedServ", User: "SeedServ", Host: "irc.seedpool.org"}
	payload := `{"groups":[{"name":"User","position":10,"users":["charlie","alice"]},{"name":"Sysop","position":100,"users":["bob"]}]}`

	groups, err := parseChannelGroups(prefix, payload, xirc.CaseMappingASCII)
	if err != nil {
		t.Fatalf("parseChannelGroups failed: %v", err)
	}

	// Move alice to VIP (unknown position -> below lowest existing position 10 -> 9),
	// rename bob -> bob2, remove charlie.
	groups.setMember(prefix, "alice", "VIP")
	groups.renameNick("bob", "bob2")
	groups.removeNick("charlie")

	msg, err := groups.toMessage("#seedpool", &irc.Prefix{Name: "fallback"})
	if err != nil {
		t.Fatalf("toMessage failed: %v", err)
	}
	if msg.Command != "SPGROUPS" {
		t.Fatalf("unexpected command %q", msg.Command)
	}
	if msg.Prefix == nil || msg.Prefix.Name != "SeedServ" {
		t.Fatalf("unexpected prefix: %+v", msg.Prefix)
	}
	if msg.Params[0] != "#seedpool" {
		t.Fatalf("unexpected channel param: %q", msg.Params[0])
	}

	var decoded GroupsPayload
	if err := json.Unmarshal([]byte(msg.Params[1]), &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	want := GroupsPayload{
		Groups: []GroupJSON{
			{Name: "Sysop", Position: 100, Users: []string{"bob2"}},
			{Name: "VIP", Position: 9, Users: []string{"alice"}},
		},
	}
	if !reflect.DeepEqual(decoded, want) {
		t.Fatalf("got %+v, want %+v", decoded, want)
	}

	// Updating nick casing should preserve the latest nick case and work after casemap change.
	groups.setCaseMapping(xirc.CaseMappingRFC1459)
	groups.setMember(prefix, "[Alice]", "Sysop")
	groups.renameNick("{alice}", "[ALICE]")
	groups.removeNick("bob2")

	msg, err = groups.toMessage("#seedpool", nil)
	if err != nil {
		t.Fatalf("toMessage failed after casemap change: %v", err)
	}
	if !strings.Contains(msg.Params[1], `"[ALICE]"`) {
		t.Fatalf("expected [ALICE] in payload, got %s", msg.Params[1])
	}

	// Empty channel serializes as {"groups":[]}.
	groups.removeNick("{alice}")
	groups.removeNick("alice")
	msg, err = groups.toMessage("#seedpool", nil)
	if err != nil {
		t.Fatalf("toMessage failed for empty groups: %v", err)
	}
	if msg.Params[1] != `{"groups":[]}` {
		t.Fatalf("got %s, want {\"groups\":[]}", msg.Params[1])
	}

	// Invalid payloads should return an error.
	if _, err := parseChannelGroups(prefix, `{not json`, xirc.CaseMappingASCII); err == nil {
		t.Fatalf("expected error for malformed JSON")
	}
	if _, err := parseChannelGroups(prefix, `{}`, xirc.CaseMappingASCII); err == nil {
		t.Fatalf("expected error when groups field is missing")
	}
}
