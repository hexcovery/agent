package logs

import (
	"fmt"
	"maps"
	"testing"
	"time"
)

func TestJSONParser(t *testing.T) {
	parser := NewJSONParser()

	tests := []struct {
		name    string
		input   string
		wantMsg string
		wantLvl string
	}{
		{
			name:    "standard JSON log",
			input:   `{"level":"INFO","message":"Server started","port":8080}`,
			wantMsg: "Server started",
			wantLvl: "info",
		},
		{
			name:    "error level",
			input:   `{"level":"ERROR","message":"Connection failed"}`,
			wantMsg: "Connection failed",
			wantLvl: "error",
		},
		{
			name:    "with timestamp",
			input:   `{"timestamp":"2024-01-01T12:00:00Z","level":"WARN","message":"Slow query"}`,
			wantMsg: "Slow query",
			wantLvl: "warn",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := parser.Parse(tt.input)
			if err != nil {
				t.Fatalf("Parse() error: %v", err)
			}
			wantMsg := tt.wantMsg
			if wantMsg == "" {
				wantMsg = tt.input
			}
			if parsed.Message != wantMsg {
				t.Errorf("Message = %s, want %s", parsed.Message, wantMsg)
			}
			if parsed.Level != tt.wantLvl {
				t.Errorf("Level = %s, want %s", parsed.Level, tt.wantLvl)
			}
		})
	}
}

// TestJSONParser_NoMessageField: a JSON log without a "message" key (e.g. Envoy
// access logs) must keep the raw JSON line as the message — not leave it empty —
// while still exposing the fields as attributes.
func TestJSONParser_NoMessageField(t *testing.T) {
	parser := NewJSONParser()
	line := `{"authority":"api.example.com","response_code":200,"path":"/v1/orders"}`

	parsed, err := parser.Parse(line)
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}
	if parsed.Message != line {
		t.Errorf("Message = %q, want the raw JSON line %q", parsed.Message, line)
	}
	if parsed.Attributes["authority"] != "api.example.com" {
		t.Errorf("attributes[authority] = %q, want the parsed field", parsed.Attributes["authority"])
	}
}

func TestJSONParser_KeepsEveryField(t *testing.T) {
	line := `{"message":"done","level":"info","status":500,"id":12345678901234567890,"ratio":0.25,` +
		`"cached":false,"user":{"id":7,"name":"ann"},"tags":["a","b"],"empty":"","missing":null}`

	parsed, err := NewJSONParser().Parse(line)
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}
	want := map[string]string{
		"status": "500",
		"id":     "12345678901234567890",
		"ratio":  "0.25",
		"cached": "false",
		"user":   `{"id":7,"name":"ann"}`,
		"tags":   `["a","b"]`,
		"empty":  "",
	}
	if !maps.Equal(parsed.Attributes, want) {
		t.Errorf("Attributes = %v, want %v", parsed.Attributes, want)
	}
}

// A field the parser recognizes but cannot use is still the customer's data.
func TestJSONParser_KeepsWhatItCannotUse(t *testing.T) {
	// 12.5 is how long a request took, not a date.
	parsed, err := NewJSONParser().Parse(`{"message":"done","level":35,"severity":50,"timestamp":"28/Dec/2026 10:00","time":12.5}`)
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}
	if !parsed.Timestamp.IsZero() {
		t.Errorf("Timestamp = %v, want none", parsed.Timestamp)
	}
	if parsed.Level != "" {
		t.Errorf("Level = %q, want none", parsed.Level)
	}
	want := map[string]string{"level": "35", "severity": "50", "timestamp": "28/Dec/2026 10:00", "time": "12.5"}
	if !maps.Equal(parsed.Attributes, want) {
		t.Errorf("Attributes = %v, want %v", parsed.Attributes, want)
	}
}

// The names the common logging libraries give to the three fields.
func TestJSONParser_CommonFieldNames(t *testing.T) {
	at := time.Date(2026, 12, 29, 10, 0, 0, 250_000_000, time.UTC)
	tests := []struct {
		name  string
		line  string
		level string
		attrs map[string]string
	}{
		{"Go slog", `{"time":"2026-12-29T10:00:00.25Z","level":"ERROR","msg":"boom","order":7}`, "error", map[string]string{"order": "7"}},
		{"zap", `{"level":"warn","ts":1798538400.25,"msg":"boom"}`, "warn", nil},
		{"pino", `{"level":50,"time":1798538400250,"msg":"boom"}`, "error", nil},
		{"Elastic", `{"@timestamp":"2026-12-29T10:00:00.25Z","log.level":"info","message":"boom"}`, "info", nil},
		{"Google Cloud", `{"severity":"CRITICAL","time":"2026-12-29T10:00:00.25Z","message":"boom"}`, "fatal", nil},
		{"lvl", `{"lvl":"dbg","ts":"2026-12-29T10:00:00.25Z","msg":"boom"}`, "debug", nil},
		{"severity_text", `{"severity_text":"INFO","timestamp":1798538400250,"message":"boom"}`, "info", nil},
		{
			"the first name wins and the others are kept",
			`{"message":"boom","msg":"other","level":"error","severity":"low",` +
				`"timestamp":"2026-12-29T10:00:00.25Z","time":"2020-01-01T00:00:00Z"}`,
			"error",
			map[string]string{"msg": "other", "severity": "low", "time": "2020-01-01T00:00:00Z"},
		},
		{
			"an unusable name gives way to the next",
			`{"message":"","msg":"boom","level":"","severity":"error","timestamp":"today","ts":1798538400.25}`,
			"error",
			map[string]string{"message": "", "level": "", "timestamp": "today"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := NewJSONParser().Parse(tt.line)
			if err != nil {
				t.Fatalf("Parse() error: %v", err)
			}
			if parsed.Message != "boom" {
				t.Errorf("Message = %q, want boom", parsed.Message)
			}
			if parsed.Level != tt.level {
				t.Errorf("Level = %q, want %q", parsed.Level, tt.level)
			}
			if !parsed.Timestamp.Equal(at) {
				t.Errorf("Timestamp = %v, want %v", parsed.Timestamp, at)
			}
			if !maps.Equal(parsed.Attributes, tt.attrs) {
				t.Errorf("Attributes = %v, want %v", parsed.Attributes, tt.attrs)
			}
		})
	}
}

func TestJSONParser_NumericLevels(t *testing.T) {
	want := map[string]string{"10": "debug", "20": "debug", "30": "info", "40": "warn", "50": "error", "60": "fatal"}
	for number, level := range want {
		parsed, err := NewJSONParser().Parse(`{"level":` + number + `,"msg":"m"}`)
		if err != nil {
			t.Fatalf("Parse() error: %v", err)
		}
		if parsed.Level != level {
			t.Errorf("level %s = %q, want %q", number, parsed.Level, level)
		}
	}
}

func TestParserByName(t *testing.T) {
	want := map[string]string{
		"":     "*logs.AutoParser",
		"auto": "*logs.AutoParser",
		"json": "*logs.JSONParser",
		"cri":  "*logs.CRIParser",
	}
	for name, want := range want {
		p, ok := ParserByName(name)
		if !ok {
			t.Errorf("ParserByName(%q) not ok", name)
			continue
		}
		if got := fmt.Sprintf("%T", p); got != want {
			t.Errorf("ParserByName(%q) = %s, want %s", name, got, want)
		}
	}
	if _, ok := ParserByName("regex"); ok {
		t.Error("ParserByName(regex) must not be ok")
	}
}

func TestAutoParser(t *testing.T) {
	parser := NewAutoParser()

	tests := []struct {
		name    string
		input   string
		wantMsg string
		wantLvl string
	}{
		{
			name:    "JSON log",
			input:   `{"level":"INFO","message":"Server started"}`,
			wantMsg: "Server started",
			wantLvl: "info",
		},
		{
			name:    "plain text with ERROR",
			input:   "ERROR: Connection failed",
			wantMsg: "ERROR: Connection failed",
			wantLvl: "error",
		},
		{
			name:    "plain text with WARN",
			input:   "WARN: Slow query detected",
			wantMsg: "WARN: Slow query detected",
			wantLvl: "warn",
		},
		{
			name:    "plain text no keyword",
			input:   "Application started successfully",
			wantMsg: "Application started successfully",
			wantLvl: "info",
		},
		{
			name: "logfmt level key beats an error field",
			input: `time=2026-01-15T10:30:00.123456789Z level=info msg="Unable to update the object, will retry" ` +
				`error="Operation cannot be fulfilled on widgets.example.com \"widget-a\": the object has been modified"`,
			wantLvl: "info",
		},
		{
			name:    "logfmt level key inside a quoted value is not the level",
			input:   `msg="retrying level=error" lvl=warn`,
			wantLvl: "warn",
		},
		{
			name:    "logfmt severity key, case-insensitive",
			input:   `ts=1 Severity=ERROR msg=boom`,
			wantLvl: "error",
		},
		{
			name:    "logfmt level key with an unknown value falls back to keywords",
			input:   `level=notice msg="disk warning"`,
			wantLvl: "warn",
		},
		{
			name:    "earliest keyword wins",
			input:   "[INFO] request failed with error",
			wantLvl: "info",
		},
		{
			name:    "keywords match whole words only",
			input:   "processed 3 items, errors_total unchanged, NoError",
			wantLvl: "info",
		},
		{
			name:    "a colon before the keyword is not a boundary",
			input:   "component misc:error happened",
			wantLvl: "info",
		},
		{
			name:    "malformed logfmt terminates",
			input:   `= "" == a"b level="unterminated`,
			wantLvl: "info",
		},
		{
			name:    "critical keyword",
			input:   "CRITICAL: disk full",
			wantLvl: "fatal",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := parser.Parse(tt.input)
			if err != nil {
				t.Fatalf("Parse() error: %v", err)
			}
			wantMsg := tt.wantMsg
			if wantMsg == "" {
				wantMsg = tt.input
			}
			if parsed.Message != wantMsg {
				t.Errorf("Message = %s, want %s", parsed.Message, wantMsg)
			}
			if parsed.Level != tt.wantLvl {
				t.Errorf("Level = %s, want %s", parsed.Level, tt.wantLvl)
			}
		})
	}
}

func TestNormalizeLevel(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"INFO", "info"},
		{"Information", "info"},
		{"WARN", "warn"},
		{"WARNING", "warn"},
		{"ERROR", "error"},
		{"ERR", "error"},
		{"DEBUG", "debug"},
		{"DBG", "debug"},
		{"FATAL", "fatal"},
		{"CRITICAL", "fatal"},
		{"unknown", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := normalizeLevel(tt.input)
			if got != tt.want {
				t.Errorf("normalizeLevel(%s) = %s, want %s", tt.input, got, tt.want)
			}
		})
	}
}

func TestParseCRILineFlags(t *testing.T) {
	partial, ok := parseCRILine("2024-01-15T10:30:00Z stdout P chunk")
	if !ok || !partial.partial || partial.message != "chunk" || partial.stream != "stdout" {
		t.Errorf("parseCRILine(P) = %+v, %v", partial, ok)
	}
	full, ok := parseCRILine("2024-01-15T10:30:00Z stderr F whole line")
	if !ok || full.partial || full.message != "whole line" {
		t.Errorf("parseCRILine(F) = %+v, %v", full, ok)
	}
	if _, ok := parseCRILine("2024-01-15T10:30:00Z nostream F x"); ok {
		t.Error("a line with an unknown stream must not parse as CRI")
	}
}

func TestCRIParser(t *testing.T) {
	p := NewCRIParser()

	t.Run("standard CRI line", func(t *testing.T) {
		line := `2024-01-15T10:30:00.123456789Z stdout F Hello world`
		parsed, err := p.Parse(line)
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		if parsed.Message != "Hello world" {
			t.Errorf("Message = %q, want %q", parsed.Message, "Hello world")
		}
		if parsed.Timestamp.IsZero() {
			t.Error("Timestamp should not be zero")
		}
		if parsed.Attributes["log.iostream"] != "stdout" {
			t.Errorf("log.iostream = %q, want stdout", parsed.Attributes["log.iostream"])
		}
	})

	t.Run("CRI with JSON message", func(t *testing.T) {
		line := `2024-01-15T10:30:00Z stderr F {"level":"error","message":"something failed"}`
		parsed, err := p.Parse(line)
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		if parsed.Level != "error" {
			t.Errorf("Level = %q, want error", parsed.Level)
		}
		if parsed.Attributes["log.iostream"] != "stderr" {
			t.Errorf("log.iostream = %q, want stderr", parsed.Attributes["log.iostream"])
		}
	})

	t.Run("non-CRI line falls through", func(t *testing.T) {
		line := `just a normal log line`
		parsed, err := p.Parse(line)
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		if parsed.Message != "just a normal log line" {
			t.Errorf("Message = %q, want original line", parsed.Message)
		}
	})

	t.Run("CRI partial format (too few fields)", func(t *testing.T) {
		line := `2024-01-15T10:30:00Z stdout`
		parsed, err := p.Parse(line)
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		// Should fall through to auto parser
		if parsed.Message == "" {
			t.Error("Message should not be empty")
		}
	})
}
