package logs

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
)

// Parser extracts structured information from log lines.
type Parser interface {
	Parse(line string) (*ParsedLog, error)
}

// ParsedLog represents extracted structured data from a log line.
type ParsedLog struct {
	Level      string
	Timestamp  time.Time
	Message    string
	Attributes map[string]string
}

// The names the common logging libraries use, the earliest preferred; the level's
// are levelKeys. "status" is left out: it is an HTTP status as often as a level.
var (
	messageKeys   = []string{"message", "msg"}
	timestampKeys = []string{"timestamp", "@timestamp", "time", "ts"}
)

// numericLevels are the levels pino and bunyan write as numbers.
var numericLevels = map[string]string{
	"10": levelDebug, "20": levelDebug, "30": levelInfo, "40": levelWarn, "50": levelError, "60": levelFatal,
}

// JSONParser parses JSON log lines.
type JSONParser struct{}

// NewJSONParser creates a new JSON parser.
func NewJSONParser() *JSONParser { return &JSONParser{} }

// Parse parses a JSON log line.
func (p *JSONParser) Parse(line string) (*ParsedLog, error) {
	var data map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &data); err != nil {
		return nil, err
	}

	parsed := &ParsedLog{
		Attributes: make(map[string]string),
	}

	if level, ok := numericLevels[string(data["level"])]; ok {
		parsed.Level = level
		delete(data, "level")
	} else {
		parsed.Level = normalizeLevel(takeFirst(data, levelKeys, jsonText))
	}
	parsed.Message = takeFirst(data, messageKeys, jsonText)
	parsed.Timestamp = takeFirst(data, timestampKeys, jsonTime)

	// Every other field is an attribute: a string as its text, anything else as
	// it is written in the line, which keeps the digits of a large number.
	for k, raw := range data {
		if str, ok := jsonString(raw); ok {
			parsed.Attributes[k] = str
		} else if string(raw) != "null" {
			parsed.Attributes[k] = string(raw)
		}
	}

	// No recognized message field (e.g. Envoy access logs, which are structured
	// JSON with none of messageKeys) — keep the raw JSON line as the body instead of
	// losing it. The fields still live in attributes.
	if parsed.Message == "" {
		parsed.Message = line
	}

	return parsed, nil
}

// takeFirst removes from data the first of keys that read can use, and returns
// its value. The others stay, and become attributes.
func takeFirst[T any](data map[string]json.RawMessage, keys []string, read func(json.RawMessage) (T, bool)) T {
	for _, key := range keys {
		if value, ok := read(data[key]); ok {
			delete(data, key)
			return value
		}
	}
	var none T
	return none
}

// jsonText returns the text of a JSON string that has any.
func jsonText(raw json.RawMessage) (string, bool) {
	s, ok := jsonString(raw)
	return s, ok && s != ""
}

// jsonTime reads an RFC 3339 string, or a Unix time in seconds or milliseconds.
// A number that is neither, for a date from 2001 to 2286, is something else: a
// duration, often.
func jsonTime(raw json.RawMessage) (time.Time, bool) {
	if s, ok := jsonString(raw); ok {
		at, err := time.Parse(time.RFC3339, s)
		return at, err == nil
	}
	n, err := strconv.ParseFloat(string(raw), 64)
	switch {
	case err != nil:
		return time.Time{}, false
	case n >= 1e9 && n < 1e10:
		return time.UnixMicro(int64(math.Round(n * 1e6))), true
	case n >= 1e12 && n < 1e13:
		return time.UnixMicro(int64(math.Round(n * 1e3))), true
	}
	return time.Time{}, false
}

// jsonString returns the text of a JSON string, false for any other value.
func jsonString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// ParserByName returns the parser a `parser:` config value selects. The empty
// value is the auto-detecting default; ok is false for an unknown name.
func ParserByName(name string) (Parser, bool) {
	switch name {
	case "", "auto":
		return NewAutoParser(), true
	case "json":
		return NewJSONParser(), true
	case "cri":
		return NewCRIParser(), true
	default:
		return nil, false
	}
}

const (
	levelFatal = "fatal"
	levelError = "error"
	levelWarn  = "warn"
	levelInfo  = "info"
	levelDebug = "debug"
)

// AutoParser attempts to detect the log format and parse accordingly.
type AutoParser struct {
	jsonParser *JSONParser
}

// NewAutoParser creates a new auto-detecting parser.
func NewAutoParser() *AutoParser {
	return &AutoParser{
		jsonParser: NewJSONParser(),
	}
}

// Parse auto-detects the format and parses the line.
func (p *AutoParser) Parse(line string) (*ParsedLog, error) {
	// Try JSON first
	if strings.HasPrefix(strings.TrimSpace(line), "{") {
		if parsed, err := p.jsonParser.Parse(line); err == nil {
			return parsed, nil
		}
	}

	return &ParsedLog{
		Message:    line,
		Level:      inferLevel(line),
		Attributes: make(map[string]string),
	}, nil
}

// inferLevel reads a text line's level the way Loki's detected_level does: a
// logfmt level key first, then the earliest level keyword, info without either.
func inferLevel(line string) string {
	if value, ok := logfmtLevel(line); ok {
		if level := normalizeLevel(value); isKnownLevel(level) {
			return level
		}
	}
	if level, ok := keywordLevel(line); ok {
		return level
	}
	return levelInfo
}

// levelKeys are Loki's default log_level_fields, the earliest preferred. In
// logfmt they match in any case.
var levelKeys = []string{"level", "log.level", "severity", "severitytext", "lvl", "severity_text"}

// logfmtLevel returns the value of the first of levelKeys the line has as a
// logfmt key. A quoted value is skipped whole: a key inside it is text.
func logfmtLevel(line string) (string, bool) {
	values := map[string]string{}
	for i := 0; i < len(line); {
		if line[i] == ' ' {
			i++
			continue
		}
		keyEnd := i
		for keyEnd < len(line) && !strings.ContainsRune(` ="`, rune(line[keyEnd])) {
			keyEnd++
		}
		if keyEnd == len(line) || line[keyEnd] != '=' || keyEnd == i {
			_, i = logfmtValue(line, keyEnd)
			continue
		}
		value, next := logfmtValue(line, keyEnd+1)
		if key := strings.ToLower(line[i:keyEnd]); values[key] == "" {
			values[key] = value
		}
		i = next
	}
	for _, key := range levelKeys {
		if value := values[key]; value != "" {
			return value, true
		}
	}
	return "", false
}

// logfmtValue reads the value starting at i — quoted, with backslash escapes,
// or up to the next space — and returns it with the index after it.
func logfmtValue(line string, i int) (string, int) {
	if i >= len(line) || line[i] != '"' {
		end := i
		for end < len(line) && line[end] != ' ' {
			end++
		}
		return line[i:end], end
	}
	for end := i + 1; end < len(line); end++ {
		switch line[end] {
		case '\\':
			end++
		case '"':
			return line[i+1 : end], end + 1
		}
	}
	return line[i+1:], len(line)
}

// levelKeywords in Loki's order, which breaks a tie at the same position.
var levelKeywords = []struct{ word, level string }{
	{"trace", levelDebug}, {"debug", levelDebug}, {"fatal", levelFatal}, {"critical", levelFatal},
	{"error", levelError}, {"err", levelError}, {"warning", levelWarn}, {"warn", levelWarn}, {"info", levelInfo},
}

// keywordLevel returns the level of the keyword found earliest in the line as
// a whole word.
func keywordLevel(line string) (string, bool) {
	lower := strings.ToLower(line)
	best, level := -1, ""
	for _, k := range levelKeywords {
		if at := wordIndex(lower, k.word); at >= 0 && (best < 0 || at < best) {
			best, level = at, k.level
		}
	}
	return level, best >= 0
}

// Loki's word boundaries: a colon may follow a keyword ("ERROR: …") but not
// precede it ("misc:error" is not a level).
const (
	keywordLeftBounds  = " \t\n[({\"'=|"
	keywordRightBounds = " \t\n[](){}:,!\"'=|"
)

func wordIndex(s, word string) int {
	for from := 0; ; {
		at := strings.Index(s[from:], word)
		if at < 0 {
			return -1
		}
		at += from
		end := at + len(word)
		if (at == 0 || strings.IndexByte(keywordLeftBounds, s[at-1]) >= 0) &&
			(end == len(s) || strings.IndexByte(keywordRightBounds, s[end]) >= 0) {
			return at
		}
		from = at + 1
	}
}

func isKnownLevel(level string) bool {
	switch level {
	case levelFatal, levelError, levelWarn, levelInfo, levelDebug:
		return true
	}
	return false
}

// CRI stream values that mark the second token of a CRI log line.
const (
	criStreamStdout = "stdout"
	criStreamStderr = "stderr"
)

// CRIParser parses the Container Runtime Interface log format.
// Format: <timestamp> <stream> <flags> <message>
// Example: 2024-01-15T10:30:00.123456789Z stdout F {"level":"info","msg":"hello"}
type CRIParser struct {
	inner Parser // parses the message part (auto-detect JSON/text)
}

// NewCRIParser creates a CRI parser that delegates message parsing to an inner parser.
func NewCRIParser() *CRIParser {
	return &CRIParser{inner: NewAutoParser()}
}

// criLine is one line of the CRI log format: <timestamp> <stream> <flags> <message>.
// partial is the runtime's P flag: the line was split (at 16 KiB) and continues
// in the next entry of the same stream, until one flagged F.
type criLine struct {
	rawTimestamp string
	timestamp    time.Time
	stream       string
	partial      bool
	message      string
}

// parseCRILine splits a line into its CRI fields. ok is false when the line
// is not CRI (fewer than 4 fields, unknown stream, unparseable timestamp).
func parseCRILine(line string) (criLine, bool) {
	parts := strings.SplitN(line, " ", 4)
	if len(parts) < 4 {
		return criLine{}, false
	}
	if parts[1] != criStreamStdout && parts[1] != criStreamStderr {
		return criLine{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return criLine{}, false
	}
	return criLine{
		rawTimestamp: parts[0],
		timestamp:    ts,
		stream:       parts[1],
		partial:      parts[2] == "P",
		message:      parts[3],
	}, true
}

// Parse extracts timestamp, stream, and message from a CRI log line,
// then delegates message parsing to the inner parser. A non-CRI line falls
// through to the inner parser unchanged.
func (p *CRIParser) Parse(line string) (*ParsedLog, error) {
	cri, ok := parseCRILine(line)
	if !ok {
		return p.inner.Parse(line)
	}

	parsed, err := p.inner.Parse(cri.message)
	if err != nil {
		parsed = &ParsedLog{
			Message:    cri.message,
			Level:      levelInfo,
			Attributes: make(map[string]string),
		}
	}

	// The CRI timestamp beats the wall clock the tailer would otherwise use.
	parsed.Timestamp = cri.timestamp
	// log.iostream is the OTel semantic-convention name for the container
	// stdout/stderr stream marker.
	parsed.Attributes["log.iostream"] = cri.stream

	return parsed, nil
}

// normalizeLevel normalizes log level to standard values.
func normalizeLevel(level string) string {
	level = strings.ToLower(strings.TrimSpace(level))
	switch level {
	case "trace", levelDebug, "dbg":
		return levelDebug
	case "information", "informational", levelInfo:
		return levelInfo
	case "warning", levelWarn:
		return levelWarn
	case levelError, "err":
		return levelError
	case levelFatal, "critical", "crit":
		return levelFatal
	default:
		return level
	}
}
