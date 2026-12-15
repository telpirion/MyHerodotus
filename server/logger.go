package main

import (
	"log/slog"
	"os"
)

var logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
	ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		// Map slog's "level" key to Cloud Logging's "severity" field.
		if a.Key == slog.LevelKey {
			a.Key = "severity"
		}
		return a
	},
}))
