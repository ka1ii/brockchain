package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestConsolePresentationAndStructuredFormats(t *testing.T) {
	hash := strings.Repeat("0123456789abcdef", 4)
	for _, format := range []string{"console", "text", "json"} {
		t.Run(format, func(t *testing.T) {
			var output bytes.Buffer
			logger, err := newLogger(&output, slog.LevelInfo, format)
			if err != nil {
				t.Fatal(err)
			}
			logger = logger.With("node", "127.0.0.1:8081")
			logger.Debug("hidden event")
			logger.Info("block mined", "height", 30, "block", hash, "duration", 8104583*time.Nanosecond)
			text := output.String()
			if strings.Contains(text, "hidden event") || strings.Contains(text, "\x1b[") {
				t.Fatal("unexpected debug output or terminal codes in redirected output")
			}
			if !strings.Contains(text, "block mined") || !strings.Contains(text, "127.0.0.1:8081") {
				t.Fatal("event context missing")
			}
			if format == "console" {
				if strings.Contains(text, hash) || !strings.Contains(text, hash[:12]+"…"+hash[58:]) || !strings.Contains(text, "8.1ms") {
					t.Fatal("console attributes were not compacted", text)
				}
			} else if !strings.Contains(text, hash) {
				t.Fatal("structured log lost full hash")
			}
			if format == "json" {
				var record map[string]any
				if err := json.Unmarshal(output.Bytes(), &record); err != nil {
					t.Fatal(err)
				}
				if record["level"] != "INFO" || record["block"] != hash || record["duration"] != float64(8104583) {
					t.Fatal("JSON output changed exact structured values", record)
				}
			}
		})
	}
}

func TestLoggerRejectsUnknownFormat(t *testing.T) {
	if _, err := newLogger(new(bytes.Buffer), slog.LevelInfo, "invalid"); err == nil {
		t.Fatal("accepted unknown format")
	}
}

func TestConsoleOnlyAbbreviatesHexIdentifiers(t *testing.T) {
	value := strings.Repeat("z", 64)
	attr := consoleAttribute(nil, slog.String("block", value))
	if attr.Value.String() != value {
		t.Fatal("non-hex value changed")
	}
	hash := strings.Repeat("a", 64)
	attr = consoleAttribute(nil, slog.String("error", hash))
	if attr.Value.String() != hash {
		t.Fatal("unrelated value abbreviated")
	}
}
