package xirc

import (
	"encoding/json"
	"strconv"
	"strings"
)

// MultilineInternalTag is an internal message tag used to preserve multiline
// batch structure across message stores and replay without altering storage
// schemas. It is always stripped before messages are sent to clients.
const MultilineInternalTag = "soju.im/multiline"

// MultilineLimits represents the limits advertised in a draft/multiline
// capability value. MaxLines == 0 means no line-count limit was specified.
type MultilineLimits struct {
	MaxBytes int
	MaxLines int
}

func parsePositiveDecimalInt(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// ParseMultilineLimits parses a draft/multiline capability value such as
// "max-bytes=4096,max-lines=100". max-bytes is required and must be positive;
// max-lines is optional and, if present, must be positive. Unknown parameters
// are ignored.
func ParseMultilineLimits(value string) (MultilineLimits, bool) {
	if value == "" {
		return MultilineLimits{}, false
	}

	var limits MultilineLimits
	var seenMaxBytes, seenMaxLines bool
	for _, token := range strings.Split(value, ",") {
		if token == "" {
			return MultilineLimits{}, false
		}
		key, val, hasVal := strings.Cut(token, "=")
		switch key {
		case "max-bytes":
			if !hasVal || seenMaxBytes {
				return MultilineLimits{}, false
			}
			n, ok := parsePositiveDecimalInt(val)
			if !ok {
				return MultilineLimits{}, false
			}
			limits.MaxBytes = n
			seenMaxBytes = true
		case "max-lines":
			if !hasVal || seenMaxLines {
				return MultilineLimits{}, false
			}
			n, ok := parsePositiveDecimalInt(val)
			if !ok {
				return MultilineLimits{}, false
			}
			limits.MaxLines = n
			seenMaxLines = true
		}
	}

	if !seenMaxBytes {
		return MultilineLimits{}, false
	}
	return limits, true
}

// MultilineLine represents a single line inside a draft/multiline batch.
type MultilineLine struct {
	Text   string `json:"t"`
	Concat bool   `json:"c,omitempty"`
}

// IsValidBatchRef reports whether ref is a valid IRCv3 batch reference tag
// (non-empty ASCII letters, digits, and hyphens).
func IsValidBatchRef(ref string) bool {
	if ref == "" {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

// CombineMultilineLines joins multiline batch lines into a single logical text
// payload, inserting '\n' between lines except when Concat is set.
func CombineMultilineLines(lines []MultilineLine) string {
	var b strings.Builder
	for i, line := range lines {
		if i > 0 && !line.Concat {
			b.WriteByte('\n')
		}
		b.WriteString(line.Text)
	}
	return b.String()
}

var singleLineSanitizer = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// SanitizeSingleLine replaces CR/LF sequences with spaces so text is safe in
// single-line IRC parameters and line-oriented logs.
func SanitizeSingleLine(s string) string {
	return singleLineSanitizer.Replace(s)
}

// EncodeMultilineLines serializes multiline lines for storage in
// MultilineInternalTag.
func EncodeMultilineLines(lines []MultilineLine) (string, error) {
	b, err := json.Marshal(lines)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// DecodeMultilineLines deserializes multiline lines from MultilineInternalTag.
func DecodeMultilineLines(raw string) ([]MultilineLine, bool) {
	if raw == "" {
		return nil, false
	}
	var lines []MultilineLine
	if err := json.Unmarshal([]byte(raw), &lines); err != nil || len(lines) == 0 {
		return nil, false
	}
	return lines, true
}
