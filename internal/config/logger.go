package config

import (
	"log/slog"
	"os"
	"strings"
)

// SetupLogger は LOG_LEVEL と LOG_FORMAT 環境変数に基づいて slog.Default を設定する。
//
//	LOG_FORMAT: "text"（デフォルト）または "json"
//	LOG_LEVEL:  "debug", "info"（デフォルト）, "warn", "error"
func SetupLogger() {
	level := parseLevel(os.Getenv("LOG_LEVEL"))
	opts := &slog.HandlerOptions{Level: level}

	var handler slog.Handler
	if strings.EqualFold(os.Getenv("LOG_FORMAT"), "json") {
		handler = slog.NewJSONHandler(os.Stdout, opts)
	} else {
		handler = slog.NewTextHandler(os.Stdout, opts)
	}

	slog.SetDefault(slog.New(handler))
}

// parseLevel は文字列を slog.Level に変換する。未知の値は info を返す。
func parseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
