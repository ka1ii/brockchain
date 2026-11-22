package main

import (
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/lmittmann/tint"
	"github.com/mattn/go-isatty"
)

func newLogger(output io.Writer, level slog.Level, format string) (*slog.Logger, error) {
	switch strings.ToLower(format) {
	case "console":
		color := false
		if file, ok := output.(*os.File); ok {
			color = isatty.IsTerminal(file.Fd()) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
		}
		return slog.New(tint.NewTextHandler(output, &tint.Options{
			Level: level, TimeFormat: "15:04:05.000", NoColor: !color,
			ReplaceAttr: consoleAttribute,
		})), nil
	case "text":
		return slog.New(slog.NewTextHandler(output, &slog.HandlerOptions{Level: level})), nil
	case "json":
		return slog.New(slog.NewJSONHandler(output, &slog.HandlerOptions{Level: level})), nil
	default:
		return nil, fmt.Errorf("unknown log format %q; choose console, text, or json", format)
	}
}

// Abbreviations affect console presentation only. Text and JSON retain exact values.
func consoleAttribute(_ []string, attribute slog.Attr) slog.Attr {
	if attribute.Value.Kind() == slog.KindDuration {
		duration := attribute.Value.Duration()
		precision := 100 * time.Microsecond
		if duration < time.Millisecond && duration > -time.Millisecond {
			precision = time.Microsecond
		}
		return slog.String(attribute.Key, duration.Round(precision).String())
	}
	if attribute.Value.Kind() != slog.KindString {
		return attribute
	}
	switch attribute.Key {
	case "block", "tip", "previous_tip", "parent", "remote_tip", "chain_id", "transaction_id", "sender", "recipient", "reward_address", "target":
		value := attribute.Value.String()
		if len(value) == 64 {
			if _, err := hex.DecodeString(value); err == nil {
				return slog.String(attribute.Key, value[:12]+"…"+value[58:])
			}
		}
	}
	return attribute
}
