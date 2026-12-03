package xirc

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/irc.v4"
)

func TestParseMultilineLimits(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  MultilineLimits
		ok    bool
	}{
		{
			name:  "bytes and lines",
			value: "max-bytes=4096,max-lines=100",
			want:  MultilineLimits{MaxBytes: 4096, MaxLines: 100},
			ok:    true,
		},
		{
			name:  "bytes only",
			value: "max-bytes=2048",
			want:  MultilineLimits{MaxBytes: 2048, MaxLines: 0},
			ok:    true,
		},
		{
			name:  "unknown params ignored",
			value: "foo=bar,max-bytes=512,flag,max-lines=10",
			want:  MultilineLimits{MaxBytes: 512, MaxLines: 10},
			ok:    true,
		},
		{
			name:  "empty",
			value: "",
			ok:    false,
		},
		{
			name:  "missing max-bytes",
			value: "max-lines=10",
			ok:    false,
		},
		{
			name:  "zero max-bytes",
			value: "max-bytes=0",
			ok:    false,
		},
		{
			name:  "negative max-bytes",
			value: "max-bytes=-10",
			ok:    false,
		},
		{
			name:  "plus sign rejected",
			value: "max-bytes=+100",
			ok:    false,
		},
		{
			name:  "zero max-lines",
			value: "max-bytes=100,max-lines=0",
			ok:    false,
		},
		{
			name:  "duplicate max-bytes",
			value: "max-bytes=100,max-bytes=200",
			ok:    false,
		},
		{
			name:  "duplicate max-lines",
			value: "max-bytes=100,max-lines=5,max-lines=6",
			ok:    false,
		},
		{
			name:  "trailing comma",
			value: "max-bytes=100,",
			ok:    false,
		},
		{
			name:  "valueless max-bytes",
			value: "max-bytes",
			ok:    false,
		},
		{
			name:  "non-numeric max-lines",
			value: "max-bytes=100,max-lines=abc",
			ok:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseMultilineLimits(tc.value)
			if ok != tc.ok {
				t.Fatalf("ParseMultilineLimits(%q) ok = %v, want %v", tc.value, ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Fatalf("ParseMultilineLimits(%q) = %+v, want %+v", tc.value, got, tc.want)
			}
		})
	}
}

func TestIsValidBatchRef(t *testing.T) {
	valid := []string{"1", "abc", "ABC-123", "m0-9Z"}
	for _, ref := range valid {
		if !IsValidBatchRef(ref) {
			t.Errorf("IsValidBatchRef(%q) = false, want true", ref)
		}
	}

	invalid := []string{"", "a b", "bad!ref", "a_b", "+1", "ref/1", "é"}
	for _, ref := range invalid {
		if IsValidBatchRef(ref) {
			t.Errorf("IsValidBatchRef(%q) = true, want false", ref)
		}
	}
}

func TestMultilineCodecAndIRCRoundTrip(t *testing.T) {
	lines := []MultilineLine{
		{Text: "hello; world \\ \"quotes\""},
		{Text: ""},
		{Text: "part1"},
		{Text: "part2", Concat: true},
		{Text: "日本語 😀"},
		{Text: ""},
	}

	combined := CombineMultilineLines(lines)
	wantCombined := "hello; world \\ \"quotes\"\n\npart1part2\n日本語 😀\n"
	if combined != wantCombined {
		t.Fatalf("CombineMultilineLines = %q, want %q", combined, wantCombined)
	}

	sanitized := SanitizeSingleLine("a\r\nb\nc\rd")
	if sanitized != "a b c d" {
		t.Fatalf("SanitizeSingleLine = %q, want %q", sanitized, "a b c d")
	}

	encoded, err := EncodeMultilineLines(lines)
	if err != nil {
		t.Fatalf("EncodeMultilineLines failed: %v", err)
	}

	msg := &irc.Message{
		Tags: irc.Tags{
			"time":               "2026-01-01T00:00:00.000Z",
			"msgid":              "abc123",
			MultilineInternalTag: encoded,
		},
		Prefix:  &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"},
		Command: "PRIVMSG",
		Params:  []string{"#room", SanitizeSingleLine(combined)},
	}

	wire := msg.String()
	if strings.ContainsAny(wire, "\r\n") {
		t.Fatalf("wire message contains raw CR/LF: %q", wire)
	}

	parsed, err := irc.ParseMessage(wire)
	if err != nil {
		t.Fatalf("irc.ParseMessage failed: %v", err)
	}

	decoded, ok := DecodeMultilineLines(parsed.Tags[MultilineInternalTag])
	if !ok {
		t.Fatalf("DecodeMultilineLines returned false for %q", parsed.Tags[MultilineInternalTag])
	}
	if !reflect.DeepEqual(decoded, lines) {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded, lines)
	}
}
